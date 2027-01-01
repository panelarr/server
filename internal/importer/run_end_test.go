// SPDX-License-Identifier: GPL-3.0-or-later

package importer

import (
	"context"
	"errors"
	"sync"
	"testing"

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
