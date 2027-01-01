// SPDX-License-Identifier: GPL-3.0-or-later

package importer

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/panelarr/server/internal/importer/mihonbackup/backuptest"
	"github.com/panelarr/server/internal/library"
	"github.com/panelarr/server/internal/queue"
	"github.com/panelarr/server/internal/store/db"
	"github.com/panelarr/server/internal/store/storetest"
)

// newLookFixture is a previewed backup of five works without chapters, each
// with chapters 1 and 2 read, and of a sixth series the catalogue doesn't
// know.
func newLookFixture(t *testing.T) raceFixture {
	t.Helper()
	st := storetest.New(t)
	n := newNode(t, st, catalogue(t).URL, t.TempDir())
	user := newUser(t, st, "looking")
	var b backuptest.Backup
	for i := range 6 {
		title, url := fmt.Sprintf("Work Number %d", i), fmt.Sprintf("/w/%d", i)
		if i == 5 {
			title = "Unheard Of"
		}
		b.Series = append(b.Series, backuptest.Series{
			SourceID: 9999, URL: url, Title: title, Author: "A. Author", DateAdded: added,
			Chapters: []backuptest.Chapter{{URL: url + "/1", Number: 1, Read: true}, {URL: url + "/2", Number: 2, Read: true}},
		})
	}
	return raceFixture{st: st, n: n, user: user, imp: previewed(t, n, st, user, b.File())}
}

// ruled makes the database refuse every commit after which a series of a
// backup waits without a live look.
func (f raceFixture) ruled(t *testing.T) {
	t.Helper()
	f.exec(t, `CREATE FUNCTION look_rule() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
		IF EXISTS (SELECT 1 FROM import_items i WHERE i.pending > 0 AND i.list IS NULL AND i.work_id IS NOT NULL AND NOT EXISTS (
			SELECT 1 FROM tasks WHERE dedupe_key = 'import.pending.' || i.import_id AND state IN ('queued', 'running')))
		THEN RAISE 'a series waits without a look'; END IF;
		RETURN NULL; END $$`)
	for _, table := range []string{"import_items", "tasks"} {
		f.exec(t, `CREATE CONSTRAINT TRIGGER look_rule AFTER INSERT OR UPDATE ON `+table+`
			DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION look_rule()`)
	}
}

// looks are the import's live looks at what waits.
func (f raceFixture) looks(t *testing.T) []db.Task {
	t.Helper()
	rows, err := f.st.Pool.Query(context.Background(), `SELECT id, state, run_after, attempts FROM tasks
		WHERE kind = $1 AND dedupe_key = 'import.pending.' || $2::uuid AND state IN ('queued', 'running')`, KindPending, f.imp.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []db.Task
	for rows.Next() {
		var k db.Task
		if err := rows.Scan(&k.ID, &k.State, &k.RunAfter, &k.Attempts); err != nil {
			t.Fatal(err)
		}
		out = append(out, k)
	}
	return out
}

// oneLook checks that the import has one look, which comes after a pause.
func (f raceFixture) oneLook(t *testing.T, when string) db.Task {
	t.Helper()
	ls := f.looks(t)
	if len(ls) != 1 || ls[0].State != queue.StateQueued || time.Until(ls[0].RunAfter) < time.Minute {
		t.Fatalf("%s: looks %+v, want one that is queued for later", when, ls)
	}
	return ls[0]
}

func (f raceFixture) waiting(t *testing.T) int {
	t.Helper()
	w, err := f.n.imp.Waiting(context.Background(), f.imp.ID)
	if err != nil {
		t.Fatal(err)
	}
	return int(w.Series)
}

func (f raceFixture) apply(t *testing.T) db.Import {
	t.Helper()
	imp, err := f.n.imp.Apply(context.Background(), f.user, f.imp.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	return imp
}

func (f raceFixture) over(t *testing.T, id uuid.UUID) db.Task {
	t.Helper()
	var task db.Task
	waitFor(t, "a task to end", func() bool {
		var err error
		if task, err = f.n.q.Get(context.Background(), id); err != nil {
			t.Fatal(err)
		}
		return task.FinishedAt != nil
	})
	return task
}

// lockHeld takes the lock that hold(), a trigger function, waits for.
func (f raceFixture) lockHeld(t *testing.T) (release func()) {
	t.Helper()
	ctx := context.Background()
	f.exec(t, `CREATE FUNCTION hold() RETURNS trigger LANGUAGE plpgsql AS
		$$ BEGIN PERFORM pg_advisory_xact_lock(4711); RETURN NEW; END $$`)
	lock, err := f.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	release = sync.OnceFunc(func() { _ = lock.Rollback(ctx) })
	t.Cleanup(release)
	if _, err := lock.Exec(ctx, `SELECT pg_advisory_xact_lock(4711)`); err != nil {
		t.Fatal(err)
	}
	return release
}

func (f raceFixture) waitLocked(t *testing.T, what string, want int) {
	t.Helper()
	waitFor(t, what, func() bool {
		var n int
		err := f.st.Pool.QueryRow(context.Background(), `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n)
		return err == nil && n == want
	})
}

// TestWaitingSeriesHaveALook: whatever makes a series wait queues the look at
// it in the same transaction.
func TestWaitingSeriesHaveALook(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newLookFixture(t)
	f.ruled(t)

	// Applied. The end of the run has nothing to add: a server that stops
	// right after it loses nothing.
	var atEnd []db.Task
	f.n.imp.afterEnd = func() { atEnd = f.looks(t) }
	f.over(t, f.apply(t).TaskID.UUID)
	if imp := waitState(t, f.n.imp, f.user, f.imp.ID, is(StateDone, StateFailed)); imp.State != StateDone || f.waiting(t) != 5 || len(atEnd) != 1 {
		t.Fatalf("%s %q, %d series wait, %d looks at the end", imp.State, imp.Message, f.waiting(t), len(atEnd))
	}
	f.oneLook(t, "applied")

	// Chosen after the apply, where nothing waited before.
	f.exec(t, `UPDATE import_items SET pending = 0, pending_chapters = NULL`)
	f.exec(t, `DELETE FROM tasks WHERE kind = $1`, KindPending)
	if _, err := f.n.imp.Resolve(ctx, f.user, f.imp.ID, 5, Resolution{EntryID: "e1"}); err != nil {
		t.Fatal(err)
	}
	f.oneLook(t, "chosen")

	// Given up, and one of the chapters turns up: the other waits again.
	f.exec(t, `UPDATE import_items SET pending = 0, unplaced = 2, pending_until = now() - interval '1 hour' WHERE idx = 5`)
	f.exec(t, `DELETE FROM tasks WHERE kind = $1`, KindPending)
	var work uuid.UUID
	if err := f.st.Pool.QueryRow(ctx, `SELECT id FROM works WHERE meta_entry_id = 'e1'`).Scan(&work); err != nil {
		t.Fatal(err)
	}
	f.exec(t, `INSERT INTO chapters (work_id, number) VALUES ($1, 1)`, work)
	if left, _, _, err := f.n.imp.placePending(ctx, f.imp.ID, 5, false); err != nil || left != 1 {
		t.Fatalf("%d left: %v", left, err)
	}
	f.oneLook(t, "waiting again")
}

// TestStoppedApplyKeepsItsLook: an apply stopped midway, by its person or by
// an admin who stops the task, leaves a look for what waits by then.
func TestStoppedApplyKeepsItsLook(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		stop  func(raceFixture, db.Import) error
		state string
	}{
		"its person": {func(f raceFixture, imp db.Import) error {
			_, err := f.n.imp.Cancel(context.Background(), f.user, imp.ID)
			return err
		}, StateCancelled},
		"an admin": {func(f raceFixture, imp db.Import) error {
			_, err := f.n.q.Cancel(context.Background(), imp.TaskID.UUID)
			return err
		}, StateFailed},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newLookFixture(t)
			reached, release := make(chan struct{}), make(chan struct{})
			let := sync.OnceFunc(func() { close(release) })
			t.Cleanup(let)
			f.n.imp.afterApplyItem = func(idx int32) {
				if idx == 1 {
					close(reached)
					<-release
				}
			}
			imp := f.apply(t)
			<-reached
			f.oneLook(t, "midway")
			if err := c.stop(f, imp); err != nil {
				t.Fatal(err)
			}
			let()
			f.over(t, imp.TaskID.UUID)
			if cur := waitState(t, f.n.imp, f.user, imp.ID, is(c.state)); f.waiting(t) != 2 {
				t.Fatalf("%s: %d series wait", cur.State, f.waiting(t))
			}
			f.oneLook(t, "stopped")
		})
	}
}

// TestSeriesWaitsWhileALookEnds: a look that found nothing ends just when a
// series starts to wait. In every order there is a look afterwards, and it
// doesn't start over without a pause.
func TestSeriesWaitsWhileALookEnds(t *testing.T) {
	t.Parallel()
	// began queues a look, which finds nothing, and holds it before its end.
	began := func(t *testing.T, f raceFixture) (look uuid.UUID, end func()) {
		t.Helper()
		at, release := make(chan struct{}), make(chan struct{})
		end = sync.OnceFunc(func() { close(release) })
		t.Cleanup(end)
		var once sync.Once
		f.n.imp.beforeLookEnds = func() {
			once.Do(func() { close(at); <-release })
		}
		task, _, err := f.n.q.Enqueue(context.Background(), queue.NewTask{
			Kind: KindPending, Payload: payload{ImportID: f.imp.ID}, DedupeKey: "import.pending." + f.imp.ID.String(),
		})
		if err != nil {
			t.Fatal(err)
		}
		<-at
		return task.ID, end
	}
	paused := func(t *testing.T, f raceFixture, look uuid.UUID) {
		t.Helper()
		waitFor(t, "the look to stop", func() bool {
			task, err := f.n.q.Get(context.Background(), look)
			return err == nil && task.State != queue.StateRunning
		})
	}

	t.Run("waits before it ends", func(t *testing.T) {
		t.Parallel()
		f := newLookFixture(t)
		look, end := began(t, f)
		f.apply(t)
		waitState(t, f.n.imp, f.user, f.imp.ID, is(StateDone))
		end()
		paused(t, f, look)
		if got := f.oneLook(t, "after"); got.ID != look || f.waiting(t) != 5 {
			t.Fatalf("look %+v, %d series wait", got, f.waiting(t))
		}
	})
	t.Run("is about to commit", func(t *testing.T) {
		t.Parallel()
		f := newLookFixture(t)
		look, end := began(t, f)
		release := f.lockHeld(t)
		f.exec(t, `CREATE CONSTRAINT TRIGGER hold AFTER UPDATE ON import_items DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
			WHEN (OLD.pending = 0 AND NEW.pending > 0) EXECUTE FUNCTION hold()`)
		f.apply(t)
		f.waitLocked(t, "the series to be about to wait", 1)
		end()
		f.waitLocked(t, "the look to wait for the series", 2)
		release()
		waitState(t, f.n.imp, f.user, f.imp.ID, is(StateDone))
		paused(t, f, look)
		if got := f.oneLook(t, "after"); got.ID != look {
			t.Fatalf("look %+v", got)
		}
	})
	t.Run("comes while it ends", func(t *testing.T) {
		t.Parallel()
		f := newLookFixture(t)
		look, end := began(t, f)
		release := f.lockHeld(t)
		f.exec(t, `CREATE TRIGGER hold BEFORE UPDATE ON tasks FOR EACH ROW
			WHEN (OLD.dedupe_key LIKE 'import.pending.%' AND NEW.dedupe_key = '') EXECUTE FUNCTION hold()`)
		end()
		f.waitLocked(t, "the look to be about to end", 1)
		f.apply(t)
		f.waitLocked(t, "the series to wait for the look", 2)
		release()
		waitState(t, f.n.imp, f.user, f.imp.ID, is(StateDone))
		paused(t, f, look)
		if got := f.oneLook(t, "after"); got.ID == look {
			t.Fatal("the look that ended is the one that is left")
		}
		// The server stopped before the old one was recorded as finished.
		f.exec(t, `UPDATE tasks SET state = 'queued', finished_at = NULL WHERE id = $1`, look)
		if old := f.over(t, look); old.State != queue.StateSucceeded {
			t.Fatalf("the old look: %+v", old)
		}
		f.oneLook(t, "after the old one came again")
	})
}

// TestEndOfAnApplyIsRecorded: an apply that went through every series is done,
// also when recording that fails at first. Its task comes again, or, after the
// last attempt, the next look at the import settles it.
func TestEndOfAnApplyIsRecorded(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, c := range map[string]struct {
		failures, attempts int
		task               string
		left               bool
		want               string
	}{
		"comes again":                         {failures: 1, attempts: 5, task: queue.StateSucceeded, want: StateDone},
		"at the last attempt":                 {failures: 1, attempts: 1, task: queue.StateFailed, want: StateDone},
		"at the last attempt, nor failed":     {failures: 2, attempts: 1, task: queue.StateFailed, want: StateDone},
		"at the last attempt, with some left": {attempts: 1, task: queue.StateFailed, left: true, want: StateFailed},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newLookFixture(t)
			f.n.q.Register(KindApply, queue.Kind{Handler: f.n.imp.handleApply, MaxAttempts: c.attempts})
			// A sequence isn't rolled back with what fails.
			f.exec(t, `CREATE SEQUENCE ends`)
			f.exec(t, fmt.Sprintf(`CREATE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS
				$$ BEGIN IF nextval('ends') <= %d THEN RAISE 'not now'; END IF; RETURN NEW; END $$`, c.failures))
			f.exec(t, `CREATE TRIGGER refuse BEFORE UPDATE ON imports FOR EACH ROW
				WHEN (OLD.state = 'applying' AND NEW.state IN ('done', 'failed')) EXECUTE FUNCTION refuse()`)
			if c.left {
				f.exec(t, `CREATE FUNCTION broken() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE 'broken'; END $$`)
				f.exec(t, `CREATE TRIGGER broken BEFORE UPDATE ON import_items FOR EACH ROW
					WHEN (OLD.idx = 3 AND NEW.applied_at IS NOT NULL) EXECUTE FUNCTION broken()`)
			}
			id := f.apply(t).TaskID.UUID
			if c.attempts > 1 {
				waitFor(t, "the task to wait for another attempt", func() bool {
					task, err := f.n.q.Get(ctx, id)
					return err == nil && task.State != queue.StateRunning && task.Attempts == 1
				})
				if cur, err := f.n.imp.Get(ctx, f.user, f.imp.ID); err != nil || cur.State != StateApplying {
					t.Fatalf("before the next attempt: %s %v", cur.State, err)
				}
				f.exec(t, `UPDATE tasks SET run_after = now() WHERE id = $1`, id)
			}
			if task := f.over(t, id); task.State != c.task {
				t.Fatalf("the task %s: %s", task.State, task.LastError)
			}
			cur, err := f.n.imp.Get(ctx, f.user, f.imp.ID)
			if err != nil || cur.State != c.want || (cur.Message == "") != (c.want == StateDone) || cur.FinishedAt == nil {
				t.Fatalf("%s %q %v, want %s", cur.State, cur.Message, err, c.want)
			}
		})
	}
}

// TestPreviewEndIsRecorded: the same for a preview, whose task comes again.
func TestPreviewEndIsRecorded(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newListFixture(t, listCatalogue(t))
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := f.st.Pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE 'not now'; END $$`)
	exec(`CREATE TRIGGER refuse BEFORE UPDATE ON imports FOR EACH ROW
		WHEN (OLD.state = 'previewing' AND NEW.state = 'preview') EXECUTE FUNCTION refuse()`)
	id := f.draft(ListItem{Title: "River Song"})
	imp, err := f.n.imp.Get(ctx, f.user, id)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the task to wait for another attempt", func() bool {
		task, err := f.n.q.Get(ctx, imp.TaskID.UUID)
		return err == nil && task.State != queue.StateRunning && task.Attempts == 1
	})
	exec(`DROP TRIGGER refuse ON imports`)
	exec(`UPDATE tasks SET run_after = now() WHERE id = $1`, imp.TaskID.UUID)
	if cur := waitState(t, f.n.imp, f.user, id, is(StatePreview, StateFailed)); cur.State != StatePreview {
		t.Fatalf("%s %q", cur.State, cur.Message)
	}
}

// TestResumeLooking: at startup an import whose series wait without a look
// gets one, which goes by the usual rules. Every other import is left alone.
func TestResumeLooking(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newLookFixture(t)
	f.apply(t)
	waitState(t, f.n.imp, f.user, f.imp.ID, is(StateDone))
	waitFor(t, "the works to be matched", func() bool {
		var n int
		err := f.st.Pool.QueryRow(ctx, `SELECT count(*) FROM tasks WHERE kind = ANY($1) AND state IN ('queued', 'running')`,
			[]string{library.KindMatchWork, library.KindMatchSource}).Scan(&n)
		return err == nil && n == 0
	})
	resume := func(want int) {
		t.Helper()
		if n, err := f.n.imp.ResumeLooking(ctx); err != nil || n != want {
			t.Fatalf("%d looks queued (%v), want %d", n, err, want)
		}
	}
	look := f.oneLook(t, "applied")
	resume(0)
	if got := f.oneLook(t, "resumed with a look"); got.ID != look.ID || !got.RunAfter.Equal(look.RunAfter) {
		t.Fatalf("look %+v, was %+v", got, look)
	}

	// Lost, as by a version that queued it only after the end. Series 0 has its
	// deadline behind it, 1 has all its time left, 2 lost its work, 3 has no
	// deadline yet.
	f.exec(t, `DELETE FROM tasks WHERE kind = $1`, KindPending)
	f.exec(t, `UPDATE import_items SET pending_until = CASE idx WHEN 0 THEN now() - interval '3 days' WHEN 1 THEN now() + interval '20 hours' END`)
	f.exec(t, `UPDATE import_items SET work_id = NULL WHERE idx = 2`)
	resume(1)
	look = f.oneLook(t, "resumed")
	resume(0)
	f.exec(t, `UPDATE tasks SET run_after = now() WHERE id = $1`, look.ID)
	waitFor(t, "the look", func() bool {
		task, err := f.n.q.Get(ctx, look.ID)
		return err == nil && task.Attempts == 1 && task.State != queue.StateRunning
	})
	f.oneLook(t, "looked")
	for idx, c := range map[int32]struct {
		pending, unplaced int32
		until             time.Duration
	}{0: {0, 2, -72 * time.Hour}, 1: {2, 0, 20 * time.Hour}, 3: {2, 0, PendingFor}} {
		it, err := f.st.GetImportItem(ctx, db.GetImportItemParams{ImportID: f.imp.ID, Idx: idx})
		if err != nil {
			t.Fatal(err)
		}
		if it.Pending != c.pending || it.Unplaced != c.unplaced || it.PendingUntil == nil ||
			time.Until(*it.PendingUntil).Round(time.Hour) != c.until || (c.unplaced > 0) != strings.Contains(it.Message, "couldn't be placed") {
			t.Errorf("series %d: %d wait until %v, %d unplaced, %q", idx, it.Pending, it.PendingUntil, it.Unplaced, it.Message)
		}
	}

	// Only a series whose work is gone is left: nothing would ever come of it.
	f.exec(t, `UPDATE import_items SET pending = 0, pending_chapters = NULL WHERE idx <> 2`)
	f.exec(t, `DELETE FROM tasks WHERE kind = $1`, KindPending)
	resume(0)
	// A list waits without a deadline, and without a look.
	f.exec(t, `UPDATE import_items SET list = '{}', pending = 1 WHERE idx = 1`)
	resume(0)
}
