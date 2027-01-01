// SPDX-License-Identifier: GPL-3.0-or-later

package importer

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/panelarr/server/internal/queue"
	"github.com/panelarr/server/internal/store/db"
)

// chosenFixture is appliedLookFixture with series 5, which nothing was found
// for, ready to be chosen as series 1's work, which has chapters 1 and 2.
func chosenFixture(t *testing.T) (raceFixture, uuid.UUID) {
	t.Helper()
	f := appliedLookFixture(t)
	work := f.work(t, 1)
	f.exec(t, `INSERT INTO chapters (work_id, number) VALUES ($1, 1), ($1, 2)`, work)
	return f, work
}

// choose records e1 for series 5 as Resolve does, and stops there.
func (f raceFixture) choose(t *testing.T, work uuid.UUID) {
	t.Helper()
	it := f.stored(t, 5)
	n, err := f.st.SetImportItemChoice(context.Background(), db.SetImportItemChoiceParams{
		ImportID: f.imp.ID, Idx: 5, Outcome: OutcomeInLibrary, EntryID: "e1", WorkID: uuid.NullUUID{UUID: work, Valid: true},
		WasOutcome: it.Outcome, WasResult: it.Result, WasEntryID: it.EntryID,
	})
	if err != nil || n != 1 {
		t.Fatalf("chosen: %d (%v)", n, err)
	}
}

// restart is what a start does with the choices left: it queues them, and the
// task runs. It returns for how many imports.
func (f raceFixture) restart(t *testing.T) int {
	t.Helper()
	n, err := f.n.imp.ResumeChoices(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	f.applyChoices(t)
	return n
}

// applyChoices runs the task itself: queued, it waits before it starts.
func (f raceFixture) applyChoices(t *testing.T) {
	t.Helper()
	raw, err := json.Marshal(payload{ImportID: f.imp.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.n.imp.handleChoices(context.Background(), &queue.Task{Task: db.Task{Payload: raw}}); err != nil {
		t.Error(err)
	}
}

func (f raceFixture) count(t *testing.T, sql string, args ...any) (n int) {
	t.Helper()
	if err := f.st.Pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return n
}

// TestInterruptedChoiceIsApplied: a choice recorded and not applied is applied
// by the next start, once, also with two servers at it.
func TestInterruptedChoiceIsApplied(t *testing.T) {
	t.Parallel()
	f, work := chosenFixture(t)
	f.choose(t, work)
	if f.stored(t, 5).ChosenAt == nil {
		t.Fatal("not marked")
	}
	for range 2 {
		if n, err := f.n.imp.ResumeChoices(context.Background()); err != nil || n != 1 {
			t.Fatalf("%d imports (%v)", n, err)
		}
	}
	if n := f.count(t, `SELECT count(*) FROM tasks WHERE kind = $1`, KindChoices); n != 1 {
		t.Fatalf("%d tasks", n)
	}

	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() { f.applyChoices(t) })
	}
	wg.Wait()

	it := f.stored(t, 5)
	if it.Result != ResultApplied || it.ChosenAt != nil || it.Placed != 2 {
		t.Fatalf("series %+v", it)
	}
	if n := f.count(t, `SELECT count(*) FROM progress WHERE work_id = $1 AND completed`, work); n != 2 {
		t.Fatalf("%d chapters read", n)
	}
	// Nothing left: what the user marks unread stays so.
	f.exec(t, `DELETE FROM progress WHERE work_id = $1`, work)
	if n := f.restart(t); n != 0 {
		t.Fatalf("%d imports again", n)
	}
	if n := f.count(t, `SELECT count(*) FROM progress WHERE work_id = $1`, work); n != 0 {
		t.Fatalf("placed again: %d", n)
	}
}

// The statements older versions record a choice with, as they were.
const (
	// Before a choice was checked against the state it was made in.
	oldestChoice = `UPDATE import_items SET outcome = $1, result = $2, work_id = $3, entry_id = $4, source_id = $5,
    source_state = $6, message = $7
WHERE import_id = $8 AND idx = $9 AND result NOT IN ('applied', 'already_imported')
  AND EXISTS (SELECT 1 FROM imports WHERE imports.id = import_items.import_id AND imports.state NOT IN ('previewing', 'applying') FOR SHARE)`
	// The last without the mark.
	unmarkedChoice = `UPDATE import_items SET outcome = $1, result = $2, work_id = $3, entry_id = $4, source_id = $5,
    source_state = $6, message = $7
WHERE import_id = $8 AND idx = $9 AND result NOT IN ('applied', 'already_imported')
  AND import_items.outcome = $10 AND import_items.result = $11 AND import_items.entry_id = $12
  AND EXISTS (SELECT 1 FROM imports WHERE imports.id = import_items.import_id AND imports.state NOT IN ('previewing', 'applying')
      AND ($2 = 'skipped' OR (imports.state = 'preview') = $13::boolean) FOR SHARE)`
)

// TestOlderChoicesStay: choices that older versions left recorded look like
// interrupted ones and may be years old. No start touches them.
func TestOlderChoicesStay(t *testing.T) {
	t.Parallel()
	for name, sql := range map[string]string{"oldest": oldestChoice, "unmarked": unmarkedChoice} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, work := chosenFixture(t)
			// Refused by an apply once, as some were.
			f.exec(t, `UPDATE import_items SET applied_at = now() WHERE idx = 5`)
			it := f.stored(t, 5)
			args := []any{OutcomeInLibrary, "", work, "e1", "", "", "", f.imp.ID, 5}
			if sql == unmarkedChoice {
				args = append(args, it.Outcome, it.Result, it.EntryID, false)
			}
			f.exec(t, sql, args...)
			row := func() (s string) {
				if err := f.st.Pool.QueryRow(context.Background(), `SELECT i::text FROM import_items i WHERE idx = 5`).Scan(&s); err != nil {
					t.Fatal(err)
				}
				return s
			}
			before := row()
			if n := f.restart(t); n != 0 {
				t.Fatalf("%d imports", n)
			}
			if after := row(); after != before {
				t.Fatalf("changed\n%s\n%s", before, after)
			}
			if n := f.count(t, `SELECT count(*) FROM progress WHERE work_id = $1`, work); n != 0 {
				t.Fatalf("%d chapters placed", n)
			}
		})
	}
}

// TestOlderVersionOverAMark: a server goes back to an older version, where the
// marked series is skipped and chosen for again. That choice is not the marked
// one, and stays as older choices do.
func TestOlderVersionOverAMark(t *testing.T) {
	t.Parallel()
	f, work := chosenFixture(t)
	f.choose(t, work)
	it := f.stored(t, 5)
	f.exec(t, unmarkedChoice, it.Outcome, ResultSkipped, it.WorkID, it.EntryID, "", "", "", f.imp.ID, 5, it.Outcome, "", it.EntryID, false)
	f.exec(t, unmarkedChoice, OutcomeInLibrary, "", work, "e1", "", "", "", f.imp.ID, 5, it.Outcome, ResultSkipped, it.EntryID, false)
	if now := f.stored(t, 5); now.Result != "" || now.ChosenAt != nil {
		t.Fatalf("series %+v", now)
	}
	if n := f.restart(t); n != 0 {
		t.Fatalf("%d imports", n)
	}
}

// TestLaterChangeWins: what the user did to the work after choosing stays, and
// the series is not applied over it.
func TestLaterChangeWins(t *testing.T) {
	t.Parallel()
	const (
		read     = `INSERT INTO progress (user_id, chapter_id, work_id, page) SELECT $1, id, work_id, 5 FROM chapters WHERE work_id = $2 AND number = 1`
		bookmark = `INSERT INTO bookmarks (user_id, chapter_id, work_id) SELECT $1, id, work_id FROM chapters WHERE work_id = $2 AND number = 1`
	)
	for name, c := range map[string]struct {
		before, after string
		// applied all the same.
		applied bool
	}{
		"read since":            {after: read},
		"bookmarked since":      {after: bookmark},
		"read mark taken away":  {before: read, after: `DELETE FROM progress WHERE user_id = $1 AND work_id = $2`},
		"bookmark taken away":   {before: bookmark, after: `DELETE FROM bookmarks WHERE user_id = $1 AND work_id = $2`},
		"removed from library":  {after: `DELETE FROM library_entries WHERE user_id = $1 AND work_id = $2`},
		"read before only":      {before: read, applied: true},
		"a chapter was removed": {before: read, after: `DELETE FROM chapters WHERE work_id = $2 AND number = 1 AND $1::uuid IS NOT NULL`, applied: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, work := chosenFixture(t)
			if c.before != "" {
				f.exec(t, c.before, f.user, work)
			}
			f.choose(t, work)
			if c.after != "" {
				f.exec(t, c.after, f.user, work)
			}
			entries := f.count(t, `SELECT count(*) FROM library_entries`)
			progress := f.count(t, `SELECT count(*) FROM progress`)
			f.restart(t)
			it := f.stored(t, 5)
			if it.ChosenAt != nil || (it.Result != "") != c.applied {
				t.Fatalf("series %+v", it)
			}
			if !c.applied && (f.count(t, `SELECT count(*) FROM library_entries`) != entries || f.count(t, `SELECT count(*) FROM progress`) != progress) {
				t.Fatal("changed the library or the reading")
			}
		})
	}
}
