// SPDX-License-Identifier: GPL-3.0-or-later

package importer

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/panelarr/server/internal/queue"
	"github.com/panelarr/server/internal/store/db"
)

// A preview or an apply is over before its task is: the next run can be asked
// for as soon as the end is seen. The task of the run before, should it come
// again, leaves the new run alone.
func TestNextRunAsSoonAsTheLastIsOver(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newListFixture(t, listCatalogue(t))
	// hold stops the next run that ends, once its end is recorded, until
	// release is called. held gets a value when the run is there.
	holds, held := make(chan chan struct{}, 1), make(chan struct{}, 1)
	f.n.imp.afterEnd = func() {
		select {
		case release := <-holds:
			held <- struct{}{}
			<-release
		default:
		}
	}
	hold := func() (release func()) {
		ch := make(chan struct{})
		holds <- ch
		release = sync.OnceFunc(func() { close(ch) })
		t.Cleanup(release) // before the queue stops, which waits for the task
		return release
	}
	task := func(id uuid.UUID) db.Task {
		t.Helper()
		tk, err := f.n.q.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return tk
	}
	exec := func(sql string, id uuid.UUID) {
		t.Helper()
		if _, err := f.st.Pool.Exec(ctx, sql, id); err != nil {
			t.Fatal(err)
		}
	}
	over := func(id uuid.UUID) {
		t.Helper()
		waitFor(t, "a run's task to finish", func() bool { return task(id).State == queue.StateSucceeded })
	}
	// next asks for a run while the task of the one before, which is seen to
	// have ended in state, is still running.
	next := func(id uuid.UUID, state string, release func(), ask func() (db.Import, error)) {
		t.Helper()
		imp := waitState(t, f.n.imp, f.user, id, is(state))
		<-held
		before := task(imp.TaskID.UUID)
		if before.State != queue.StateRunning {
			t.Fatalf("the task is %s", before.State)
		}
		started, err := ask()
		if errors.Is(err, ErrRunning) {
			t.Fatalf("refused as running, right after the run was seen %s", state)
		}
		if err != nil {
			t.Fatal(err)
		}
		if started.TaskID.UUID == before.ID {
			t.Fatal("the next run got the task of the last")
		}
		release()
		over(before.ID)
		over(started.TaskID.UUID)
		// It comes again, as after a server that stopped before recording it,
		// while the new run waits for its turn.
		exec("UPDATE tasks SET state = 'queued', finished_at = NULL, run_after = now() + interval '1 hour' WHERE id = $1", started.TaskID.UUID)
		exec("UPDATE imports SET state = '"+started.State+"' WHERE id = $1", id)
		exec("UPDATE tasks SET state = 'queued', finished_at = NULL WHERE id = $1", before.ID)
		over(before.ID)
		if cur, err := f.n.imp.Get(ctx, f.user, id); err != nil || cur.State != started.State {
			t.Fatalf("after the task of the run before came again: %s %v, want %s", cur.State, err, started.State)
		}
		exec("UPDATE tasks SET run_after = now() WHERE id = $1", started.TaskID.UUID)
		over(started.TaskID.UUID) // past afterEnd, so it can't take the next hold
	}

	release := hold()
	id := f.draft(ListItem{Title: "No Such Work"})
	next(id, StatePreview, release, func() (db.Import, error) {
		return f.n.imp.Rematch(ctx, f.user, id, []string{OutcomeNotFound})
	})
	waitState(t, f.n.imp, f.user, id, is(StatePreview))

	release = hold()
	if _, err := f.n.imp.Apply(ctx, f.user, id, ""); err != nil {
		t.Fatal(err)
	}
	// As a series applied without its source leaves it.
	if _, err := f.st.Pool.Exec(ctx, "UPDATE import_items SET attach = 'wanted'"); err != nil {
		t.Fatal(err)
	}
	next(id, StateDone, release, func() (db.Import, error) {
		return f.n.imp.Attach(ctx, f.user, id)
	})
	waitState(t, f.n.imp, f.user, id, is(StateDone))
}

// Cancel and delete stop the task of the run they end, also when that run
// began after they had read the import.
func TestStoppingARunStartedMeanwhile(t *testing.T) {
	t.Parallel()
	for name, stop := range map[string]func(listFixture, uuid.UUID) error{
		"cancel": func(f listFixture, id uuid.UUID) error {
			_, err := f.n.imp.Cancel(context.Background(), f.user, id)
			return err
		},
		"delete": func(f listFixture, id uuid.UUID) error {
			_, err := f.n.imp.Delete(context.Background(), f.user, id)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newListFixture(t, listCatalogue(t))
			// No queue runs the preview. Pausing its kind isn't enough: a claim
			// that is under way may still take it.
			f.n.stop()
			id := f.draft(ListItem{Title: "No Such Work"})
			next, _, err := f.n.q.Enqueue(ctx, queue.NewTask{Kind: KindPreviewList, Payload: payload{ImportID: id}, RunAfter: time.Now().Add(time.Hour)})
			if err != nil {
				t.Fatal(err)
			}
			// The import is held: it can be read, ending its run waits.
			lock, err := f.st.Pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = lock.Rollback(ctx) }()
			if _, err := lock.Exec(ctx, "SELECT 1 FROM imports WHERE id = $1 FOR UPDATE", id); err != nil {
				t.Fatal(err)
			}
			stopped := make(chan error, 1)
			go func() { stopped <- stop(f, id) }()
			waitFor(t, "the run to be stopped", func() bool {
				var n int
				err := f.st.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
					WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n)
				return err == nil && n == 1
			})
			// Meanwhile the run ends and the next one begins.
			if _, err := lock.Exec(ctx, "UPDATE imports SET task_id = $1 WHERE id = $2", next.ID, id); err != nil {
				t.Fatal(err)
			}
			if err := lock.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-stopped; err != nil {
				t.Fatal(err)
			}
			if tk, err := f.n.q.Get(ctx, next.ID); err != nil || tk.State != queue.StateCancelled {
				t.Fatalf("the task of the next run is %s %v", tk.State, err)
			}
		})
	}
}
