// SPDX-License-Identifier: GPL-3.0-or-later

package importer

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/panelarr/server/internal/events"
	"github.com/panelarr/server/internal/library"
	"github.com/panelarr/server/internal/queue"
	"github.com/panelarr/server/internal/store/db"
)

// appliedLookFixture is newLookFixture applied, with the works matched: five
// series wait for chapters, and nothing runs on its own for some minutes.
func appliedLookFixture(t *testing.T) raceFixture {
	t.Helper()
	f := newLookFixture(t)
	f.apply(t)
	waitState(t, f.n.imp, f.user, f.imp.ID, is(StateDone))
	waitFor(t, "the works to be matched", func() bool {
		var n int
		err := f.st.Pool.QueryRow(context.Background(), `SELECT count(*) FROM tasks WHERE kind = ANY($1) AND state IN ('queued', 'running')`,
			[]string{library.KindMatchWork, library.KindMatchSource}).Scan(&n)
		return err == nil && n == 0
	})
	return f
}

func (f raceFixture) work(t *testing.T, idx int32) uuid.UUID {
	t.Helper()
	it := f.stored(t, idx)
	if !it.WorkID.Valid {
		t.Fatalf("series %d has no work", idx)
	}
	return it.WorkID.UUID
}

func (f raceFixture) stored(t *testing.T, idx int32) db.ImportItem {
	t.Helper()
	it, err := f.st.GetImportItem(context.Background(), db.GetImportItemParams{ImportID: f.imp.ID, Idx: idx})
	if err != nil {
		t.Fatal(err)
	}
	return it
}

// TestGivingUpPlacesFirst: past its deadline, what waits is placed where its
// chapters are there, and only the rest is given up.
func TestGivingUpPlacesFirst(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := appliedLookFixture(t)
	// Both of series 0's chapters are there, one of series 1's.
	part, all := f.work(t, 1), f.work(t, 0)
	f.exec(t, `INSERT INTO chapters (work_id, number) VALUES ($1, 1), ($1, 2), ($2, 1)`, all, part)
	// Read further since the backup was made.
	f.exec(t, `INSERT INTO progress (user_id, chapter_id, work_id, page, completed, updated_at)
		SELECT $1, id, work_id, 7, false, now() FROM chapters WHERE work_id = $2`, f.user, part)
	f.exec(t, `UPDATE import_items SET pending_until = now() - interval '1 hour' WHERE idx IN (0, 1)`)
	for _, idx := range []int32{0, 1} {
		if left, _, _, err := f.n.imp.placePending(ctx, f.imp.ID, idx, false); err != nil || left != 0 {
			t.Fatalf("series %d: %d left: %v", idx, left, err)
		}
	}
	if it := f.stored(t, 0); it.Placed != 2 || it.Unplaced != 0 || it.Pending != 0 || it.Message != "" || it.PendingChapters != nil {
		t.Fatalf("all there: %+v", it)
	}
	it := f.stored(t, 1)
	var kept []Chapter
	if err := json.Unmarshal(it.PendingChapters, &kept); err != nil {
		t.Fatal(err)
	}
	if it.Placed != 1 || it.Unplaced != 1 || it.Pending != 0 || it.PendingUntil == nil || len(kept) != 1 || kept[0].Number != 2 ||
		it.Message != notPlaced(1, true) {
		t.Fatalf("one there: %+v, kept %+v", it, kept)
	}
	var page int
	if err := f.st.Pool.QueryRow(ctx, `SELECT page FROM progress WHERE work_id = $1`, part).Scan(&page); err != nil || page != 7 {
		t.Fatalf("page %d %v", page, err)
	}
}

// synced drains the works a subscriber was told of by progress.synced.
func synced(t *testing.T, sub *events.Subscription) []uuid.UUID {
	t.Helper()
	var out []uuid.UUID
	for {
		select {
		case e, open := <-sub.C:
			if !open {
				t.Fatal("the subscription was dropped")
			}
			if e.Type == "progress.synced" {
				out = append(out, e.Data.(map[string]any)["work_id"].(uuid.UUID))
			}
		default:
			return out
		}
	}
}

// TestPlacedLaterIsTold: reading an import places later is announced to its
// owner, once for each work, and to nobody else.
func TestPlacedLaterIsTold(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := appliedLookFixture(t)
	first, second := f.work(t, 0), f.work(t, 2)
	// Two series on each of two works.
	f.exec(t, `UPDATE import_items SET work_id = CASE idx WHEN 1 THEN $1::uuid ELSE $2::uuid END WHERE idx IN (1, 3)`, first, second)
	owner := f.n.imp.hub.Subscribe(events.Viewer{UserID: f.user})
	defer owner.Close()
	other := f.n.imp.hub.Subscribe(events.Viewer{UserID: newUser(t, f.st, "other"), Admin: true})
	defer other.Close()
	task := func(payload any) *queue.Task {
		b, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		return &queue.Task{Task: db.Task{ID: uuid.New(), DedupeKey: "test", Payload: b}}
	}
	told := func(when string, want ...uuid.UUID) {
		t.Helper()
		if got := synced(t, owner); !slices.Equal(got, want) {
			t.Fatalf("%s: told of %v, want %v", when, got, want)
		}
		if got := synced(t, other); len(got) != 0 {
			t.Fatalf("%s: somebody else was told of %v", when, got)
		}
	}

	f.exec(t, `INSERT INTO chapters (work_id, number) VALUES ($1, 1), ($1, 2)`, first)
	if _, err := f.n.imp.handlePlace(ctx, task(placePayload{WorkID: first})); err != nil {
		t.Fatal(err)
	}
	told("import.place", first)
	if _, err := f.n.imp.handlePlace(ctx, task(placePayload{WorkID: first})); err != nil {
		t.Fatal(err)
	}
	told("import.place with nothing left")

	f.exec(t, `INSERT INTO chapters (work_id, number) VALUES ($1, 1), ($1, 2)`, second)
	look := task(payload{ImportID: f.imp.ID})
	// Series 4 still waits, so the look comes again.
	if _, err := f.n.imp.handlePending(ctx, look); err == nil {
		t.Fatal("the look ended")
	}
	told("import.pending", second)
	if _, err := f.n.imp.handlePending(ctx, look); err == nil {
		t.Fatal("the look ended")
	}
	told("import.pending with nothing new")
}

// TestListPlacedLaterIsTold: the same for what a list waits for.
func TestListPlacedLaterIsTold(t *testing.T) {
	t.Parallel()
	f := newReadingFixture(t)
	work := f.work(0, 1)
	f.list(entryItem(0, through(3)))
	owner := f.n.imp.hub.Subscribe(events.Viewer{UserID: f.user})
	defer owner.Close()
	f.arrive(work, 2)
	if got := synced(t, owner); !slices.Equal(got, []uuid.UUID{work}) {
		t.Fatalf("told of %v", got)
	}
}

// TestResumeChoices: at startup a series chosen after the apply, whose
// applying never happened, is applied. Nothing else is started.
func TestResumeChoices(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := appliedLookFixture(t)
	resume := func(when string, want int) {
		t.Helper()
		if n, err := f.n.imp.ResumeChoices(ctx); err != nil || n != want {
			t.Fatalf("%s: %d runs (%v), want %d", when, n, err, want)
		}
	}
	resume("nothing chosen", 0)

	// As after an apply that refused it; then chosen, and the server stops.
	f.exec(t, `UPDATE import_items SET applied_at = now() WHERE idx = 5`)
	it := f.stored(t, 5)
	if n, err := f.st.SetImportItemChoice(ctx, db.SetImportItemChoiceParams{
		ImportID: f.imp.ID, Idx: 5, Outcome: OutcomeInLibrary, EntryID: "e1", WorkID: uuid.NullUUID{UUID: f.work(t, 1), Valid: true},
		WasOutcome: it.Outcome,
	}); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	// A run that was stopped is for its person to start again.
	f.exec(t, `UPDATE imports SET state = 'cancelled'`)
	resume("cancelled", 0)
	f.exec(t, `UPDATE imports SET state = 'done'`)
	// One import of a user runs at a time.
	f.exec(t, `INSERT INTO imports (user_id, format, file_sha256, state) VALUES ($1, 'mihon_backup', '', 'previewing')`, f.user)
	resume("another runs", 0)
	f.exec(t, `DELETE FROM imports WHERE id <> $1`, f.imp.ID)

	resume("chosen", 1)
	waitState(t, f.n.imp, f.user, f.imp.ID, is(StateDone))
	if it := f.stored(t, 5); it.Result != ResultApplied && it.Result != ResultAlreadyImported {
		t.Fatalf("not applied: %+v", it)
	}
	resume("applied", 0)
}
