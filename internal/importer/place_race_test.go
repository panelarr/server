// SPDX-License-Identifier: GPL-3.0-or-later

package importer

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/panelarr/server/internal/importer/mihonbackup/backuptest"
	"github.com/panelarr/server/internal/library"
	"github.com/panelarr/server/internal/queue"
	"github.com/panelarr/server/internal/store"
	"github.com/panelarr/server/internal/store/db"
	"github.com/panelarr/server/internal/store/storetest"
)

// raceFixture is a previewed backup of one series with chapter 1 read, on
// a work without chapters.
type raceFixture struct {
	st   *store.Store
	n    *node
	user uuid.UUID
	imp  db.Import
}

func newRaceFixture(t *testing.T) raceFixture {
	t.Helper()
	st := storetest.New(t)
	n := newNode(t, st, catalogue(t).URL, t.TempDir())
	user := newUser(t, st, "race")
	file := backuptest.Backup{Series: []backuptest.Series{{
		SourceID: 9999, URL: "/w/0", Title: "Work Number 0", Author: "A. Author", DateAdded: added,
		Chapters: []backuptest.Chapter{{URL: "/w/0/1", Number: 1, Read: true}},
	}}}.File()
	return raceFixture{st: st, n: n, user: user, imp: previewed(t, n, st, user, file)}
}

func (f raceFixture) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := f.st.Pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// chapterArrives adds chapter 1 to the series' work, as a chapter check
// does: the chapters are committed, then the importer is told.
func (f raceFixture) chapterArrives(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	var work uuid.UUID
	if err := f.st.Pool.QueryRow(ctx, `SELECT id FROM works WHERE meta_entry_id = 'e0'`).Scan(&work); err != nil {
		t.Fatal(err)
	}
	f.exec(t, `INSERT INTO chapters (work_id, number) VALUES ($1, 1)`, work)
	f.n.imp.WorkChaptersChanged(ctx, work)
}

func (f raceFixture) item(t *testing.T) db.ImportItem {
	t.Helper()
	it, err := f.st.GetImportItem(context.Background(), db.GetImportItemParams{ImportID: f.imp.ID, Idx: 0})
	if err != nil {
		t.Fatal(err)
	}
	return it
}

// placedOnce checks that chapter 1 is placed, and stays so when what
// waits is tried again.
func (f raceFixture) placedOnce(t *testing.T) {
	t.Helper()
	waitFor(t, "chapter 1 to be placed", func() bool { return f.item(t).Pending == 0 })
	if _, _, _, err := f.n.imp.placePending(context.Background(), f.imp.ID, 0, false); err != nil {
		t.Fatal(err)
	}
	if it := f.item(t); it.Placed != 1 || it.Unplaced != 0 || it.Result != ResultApplied {
		t.Fatalf("item %+v", it)
	}
	var read int
	if err := f.st.Pool.QueryRow(context.Background(), `SELECT count(*) FROM progress WHERE user_id = $1 AND completed`, f.user).Scan(&read); err != nil || read != 1 {
		t.Fatalf("%d chapters read (%v)", read, err)
	}
}

// TestChaptersArriveWhileApplyRecords: a work's chapters are committed
// after apply looked for them and before it commits the series as waiting,
// so the chapter check finds nothing that waits. The series is placed all
// the same, not only at import.pending's first try 5 minutes later.
func TestChaptersArriveWhileApplyRecords(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newRaceFixture(t)
	// Apply stops where it records the series, while the test holds the lock.
	f.exec(t, `CREATE FUNCTION hold() RETURNS trigger LANGUAGE plpgsql AS
		$$ BEGIN PERFORM pg_advisory_xact_lock(4711); RETURN NEW; END $$`)
	f.exec(t, `CREATE TRIGGER hold BEFORE UPDATE ON import_items FOR EACH ROW
		WHEN (OLD.applied_at IS NULL AND NEW.applied_at IS NOT NULL) EXECUTE FUNCTION hold()`)
	lock, err := f.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Rollback(ctx) }()
	if _, err := lock.Exec(ctx, `SELECT pg_advisory_xact_lock(4711)`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.n.imp.Apply(ctx, f.user, f.imp.ID, ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "apply to record the series", func() bool {
		var n int
		err := f.st.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND wait_event = 'advisory'`).Scan(&n)
		return err == nil && n == 1
	})
	f.chapterArrives(t)
	var queued int
	if err := f.st.Pool.QueryRow(ctx, `SELECT count(*) FROM tasks WHERE kind = $1`, KindPlace).Scan(&queued); err != nil || queued != 0 {
		t.Fatalf("%d place tasks: the chapter check saw the series (%v)", queued, err)
	}
	if err := lock.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	waitState(t, f.n.imp, f.user, f.imp.ID, is(StateDone))
	f.placedOnce(t)
}

// TestChaptersArriveWhilePlacing: a placing that is running may have looked
// for what waits already, so chapters that arrive ask for one more.
func TestChaptersArriveWhilePlacing(t *testing.T) {
	t.Parallel()
	f := newRaceFixture(t)
	if _, err := f.n.imp.Apply(context.Background(), f.user, f.imp.ID, ""); err != nil {
		t.Fatal(err)
	}
	waitState(t, f.n.imp, f.user, f.imp.ID, is(StateDone))
	var work uuid.UUID
	if err := f.st.Pool.QueryRow(context.Background(), `SELECT id FROM works WHERE meta_entry_id = 'e0'`).Scan(&work); err != nil {
		t.Fatal(err)
	}
	f.exec(t, `INSERT INTO tasks (kind, payload, dedupe_key, state, lease_until)
		VALUES ($1, jsonb_build_object('work_id', $2::uuid), 'import.place.' || $2::uuid, 'running', now() + interval '1 hour')`,
		KindPlace, work)
	f.chapterArrives(t)
	var again bool
	if err := f.st.Pool.QueryRow(context.Background(), `SELECT payload ? 'again' FROM tasks WHERE kind = $1`, KindPlace).Scan(&again); err != nil || !again {
		t.Fatalf("again %v (%v)", again, err)
	}
}

// TestChaptersArriveAfterApply is the other order: apply commits first,
// and the chapter check finds the series waiting.
func TestChaptersArriveAfterApply(t *testing.T) {
	t.Parallel()
	f := newRaceFixture(t)
	if _, err := f.n.imp.Apply(context.Background(), f.user, f.imp.ID, ""); err != nil {
		t.Fatal(err)
	}
	waitState(t, f.n.imp, f.user, f.imp.ID, is(StateDone))
	if it := f.item(t); it.Pending != 1 || it.Placed != 0 {
		t.Fatalf("before the chapters: %+v", it)
	}
	f.chapterArrives(t)
	f.placedOnce(t)
}

// TestApplySurvivesAFailedSecondLook: an error while looking for chapters
// again neither fails the apply, which is committed, nor loses what waits:
// import.pending still tries it later.
func TestApplySurvivesAFailedSecondLook(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newRaceFixture(t)
	// The chapter arrives inside apply's own transaction, after it looked,
	// and every later change of the series fails.
	f.exec(t, `CREATE FUNCTION arrive() RETURNS trigger LANGUAGE plpgsql AS
		$$ BEGIN INSERT INTO chapters (work_id, number) VALUES (NEW.work_id, 1); RETURN NEW; END $$`)
	f.exec(t, `CREATE TRIGGER arrive BEFORE UPDATE ON import_items FOR EACH ROW
		WHEN (OLD.applied_at IS NULL AND NEW.applied_at IS NOT NULL) EXECUTE FUNCTION arrive()`)
	f.exec(t, `CREATE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE 'refused'; END $$`)
	f.exec(t, `CREATE TRIGGER refuse BEFORE UPDATE ON import_items FOR EACH ROW
		WHEN (OLD.applied_at IS NOT NULL) EXECUTE FUNCTION refuse()`)
	// The work's match is held back until the retry is due, as a busy machine
	// may hold it: while it is to come, import.pending only waits.
	if err := f.n.q.SetPaused(library.KindMatchWork, true); err != nil {
		t.Fatal(err)
	}
	if _, err := f.n.imp.Apply(ctx, f.user, f.imp.ID, ""); err != nil {
		t.Fatal(err)
	}
	done := waitState(t, f.n.imp, f.user, f.imp.ID, is(StateDone, StateFailed))
	if it := f.item(t); done.State != StateDone || it.Result != ResultApplied || it.Pending != 1 || it.Placed != 0 {
		t.Fatalf("%s: %+v", done.State, it)
	}
	var retry db.Task
	waitFor(t, "the retry to be queued", func() bool {
		err := f.st.Pool.QueryRow(ctx, `SELECT id, state, run_after FROM tasks WHERE kind = $1`, KindPending).Scan(&retry.ID, &retry.State, &retry.RunAfter)
		return err == nil
	})
	if retry.State != queue.StateQueued || time.Until(retry.RunAfter) > pendingBackoff(1) {
		t.Fatalf("retry %+v", retry)
	}
	f.exec(t, `DROP TRIGGER refuse ON import_items`)
	if err := f.n.q.SetPaused(library.KindMatchWork, false); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the work's match to end", func() bool {
		tasks, err := f.st.WorkStartTasks(ctx, f.item(t).WorkID.UUID)
		return err == nil && len(tasks) == 0
	})
	f.exec(t, `UPDATE tasks SET run_after = now() WHERE id = $1`, retry.ID)
	f.placedOnce(t)
}
