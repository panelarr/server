// SPDX-License-Identifier: GPL-3.0-or-later

package library_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	sourcev1 "github.com/panelarr/source-api/gen/panelarr/source/v1"

	"github.com/panelarr/server/internal/library"
	"github.com/panelarr/server/internal/store/db"
)

// TestImportAttachAndMatchingQueue: an import attaches a series, which holds
// the work's lock, while the work's matching records the source as pending.
// Both insert the same work_source_matches row, and an insert locks its work
// for the foreign key only after the row is in. So the row has to take the
// work's lock first: else matching holds the row and waits on the work, and the
// import holds the work and waits on the row, a deadlock (SQLSTATE 40P01).
func TestImportAttachAndMatchingQueue(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	added, err := f.lib.Add(ctx, f.user, "e2", nil)
	if err != nil {
		t.Fatal(err)
	}
	w := waitMatched(t, f, added.Work.ID)
	k := sourceOf(t, w, "fake:1001").Candidates[0]

	// A gate: the import's attach stops at its series, with the work locked
	// and before it records the match.
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := f.st.Pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	// As for a source the work was never matched on: both sides insert its row.
	// (The other sources keep theirs, which matching only updates.)
	exec(`DELETE FROM work_source_matches WHERE work_id = $1 AND source_id = $2`, w.ID, k.SourceID)
	exec(`CREATE FUNCTION gate() RETURNS trigger LANGUAGE plpgsql AS
		$$ BEGIN PERFORM pg_advisory_xact_lock(1); RETURN NEW; END $$`)
	exec(`CREATE TRIGGER gate BEFORE INSERT ON source_series FOR EACH ROW
		WHEN (NEW.origin = 'import') EXECUTE FUNCTION gate()`)
	gate, err := f.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = gate.Rollback(ctx) })
	if _, err := gate.Exec(ctx, `SELECT pg_advisory_xact_lock(1)`); err != nil {
		t.Fatal(err)
	}
	until := func(what, query string, args ...any) {
		t.Helper()
		eventually(t, what, func() bool {
			var ok bool
			if err := f.st.Pool.QueryRow(ctx, query, args...).Scan(&ok); err != nil {
				t.Fatal(err)
			}
			return ok
		})
	}
	// waiting waits until the named query waits on a lock.
	waiting := func(query string) {
		t.Helper()
		until(query+" to wait", `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database()
			AND wait_event_type = 'Lock' AND query LIKE '-- name: ' || $1 || ' %')`, query)
	}
	// Nothing of the add's own matching is left to get in the way.
	until("the queue to be idle", `SELECT NOT EXISTS (SELECT 1 FROM tasks WHERE state IN ('queued', 'running'))`)

	attached := make(chan error, 1)
	go func() {
		_, err := f.lib.AttachImported(ctx, f.user, w.ID, k.SourceID, k.Key, f.lib.QueuedSeries)
		attached <- err
	}()
	waiting("UpsertSourceSeries")
	task, err := f.lib.Rematch(ctx, w.ID, f.user.UserID, false)
	if err != nil {
		t.Fatal(err)
	}
	waiting("UpsertWorkSourceMatch")
	if err := gate.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	// Either of the two may be the one PostgreSQL ends, so look at both.
	if err := <-attached; err != nil {
		t.Errorf("import's attach: %v", err)
	}
	until("the match to have run", `SELECT attempts > 0 AND state <> 'running' FROM tasks WHERE id = $1`, task.ID)
	var state, failure string
	if err := f.st.Pool.QueryRow(ctx, `SELECT state, last_error FROM tasks WHERE id = $1`, task.ID).Scan(&state, &failure); err != nil {
		t.Fatal(err)
	}
	if state != "succeeded" {
		t.Errorf("matching: %s: %s", state, failure)
	}
}

// TestMatchingAndAttachByHandQueue: matching replaces a work's candidates
// while someone attaches one of them by hand. Both take the work's lock
// first, so they run one after the other. Before matching took it, the
// attach held the work and waited on the dropped candidate while matching's
// insert waited on the work: a deadlock (SQLSTATE 40P01).
func TestMatchingAndAttachByHandQueue(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	added, err := f.lib.Add(ctx, f.user, "e2", nil)
	if err != nil {
		t.Fatal(err)
	}
	w := waitMatched(t, f, added.Work.ID)
	en := sourceOf(t, w, "fake:1001")
	if len(en.Candidates) != 1 {
		t.Fatalf("candidates: %+v", en)
	}
	k := en.Candidates[0]

	attached := make(chan error, 1)
	pause := func() {
		// Matching has dropped the candidate and holds it: attach it by
		// hand now, and go on once the attach waits on a lock.
		go func() {
			_, err := f.lib.AttachRef(ctx, f.user, w.ID, library.SourceRef{SourceID: k.SourceID, Key: k.Key}, library.OriginManual)
			attached <- err
		}()
		deadline := time.Now().Add(10 * time.Second)
		for {
			var waiting int
			if err := f.st.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
				WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
				t.Error(err)
				return
			}
			if waiting > 0 {
				return
			}
			if time.Now().After(deadline) {
				t.Error("the attach never waited")
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	saved := library.SaveMatchesPaused(ctx, f.lib, w.ID, k.SourceID, pause,
		&sourcev1.Series{Key: "/series/9", Title: "Salt and Iron?"}, &sourcev1.Series{Key: k.Key, Title: k.Title})
	if saved != nil {
		t.Fatalf("matching: %v", saved)
	}
	if err := <-attached; err != nil {
		t.Fatalf("attach by hand: %v", err)
	}
	got := sourceOf(t, waitMatched(t, f, w.ID), k.SourceID)
	if got.Attached == nil || got.Attached.Key != k.Key || got.Attached.Origin != library.OriginManual {
		t.Fatalf("after both: %+v", got)
	}
}

// TestSingleStatementsLockTheWorkFirst: a statement of its own that inserts a
// row referring to a work meets a transaction which holds the work and then
// writes the same row, as matching to an entry and joining do. Had the
// statement written its row before locking the work, each would wait for the
// other: a deadlock (SQLSTATE 40P01).
func TestSingleStatementsLockTheWorkFirst(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()

	for _, tc := range []struct {
		name  string // of the query
		write func(q *db.Queries, work uuid.UUID) error
	}{
		// A work's details row is missing only after some ways back to an
		// older version; InsertUnmatchedWork alone makes such a work.
		{"EnsureSourceDetails", func(q *db.Queries, work uuid.UUID) error {
			return q.EnsureSourceDetails(ctx, work)
		}},
		{"HideHistory", func(q *db.Queries, work uuid.UUID) error {
			return q.HideHistory(ctx, db.HideHistoryParams{UserID: f.user.UserID, WorkID: work})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, err := f.st.InsertUnmatchedWork(ctx, db.InsertUnmatchedWorkParams{Title: tc.name, SortTitle: tc.name})
			if err != nil {
				t.Fatal(err)
			}
			holder, err := f.st.Pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = holder.Rollback(ctx) })
			q := db.New(holder)
			if _, err := q.LockWorkRow(ctx, w.ID); err != nil {
				t.Fatal(err)
			}
			alone := make(chan error, 1)
			go func() { alone <- tc.write(f.st.Queries, w.ID) }()
			eventually(t, tc.name+" to wait", func() bool {
				var ok bool
				if err := f.st.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
					WHERE datname = current_database() AND wait_event_type = 'Lock'
					AND query LIKE '-- name: ' || $1 || ' %')`, tc.name).Scan(&ok); err != nil {
					t.Fatal(err)
				}
				return ok
			})

			// Either of the two may be the one PostgreSQL ends.
			if err := tc.write(q, w.ID); err != nil {
				t.Errorf("holding the work: %v", err)
				_ = holder.Rollback(ctx)
			} else if err := holder.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-alone; err != nil {
				t.Errorf("on its own: %v", err)
			}
		})
	}
}
