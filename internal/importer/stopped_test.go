// SPDX-License-Identifier: GPL-3.0-or-later

package importer

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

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

// start is what a start does with the choices left. It returns how many series
// it skipped.
func (f raceFixture) start(t *testing.T) int64 {
	t.Helper()
	n, err := f.n.imp.SkipStoppedChoices(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func (f raceFixture) count(t *testing.T, sql string, args ...any) (n int) {
	t.Helper()
	if err := f.st.Pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return n
}

// TestInterruptedChoiceIsAskedAgain: a choice recorded and not applied is
// skipped by the next start, which changes nothing else, and choosing again
// applies it once.
func TestInterruptedChoiceIsAskedAgain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f, work := chosenFixture(t)
	f.exec(t, `INSERT INTO progress (user_id, chapter_id, work_id, page) SELECT $1, id, work_id, 5 FROM chapters WHERE work_id = $2 AND number = 1`, f.user, work)
	f.choose(t, work)
	if f.stored(t, 5).ChosenAt == nil {
		t.Fatal("not marked")
	}
	// Since the stop: marked unread, and the work removed from the library.
	f.exec(t, `DELETE FROM progress WHERE work_id = $1`, work)
	f.exec(t, `DELETE FROM library_entries WHERE work_id = $1`, work)

	if n := f.start(t); n != 1 {
		t.Fatalf("%d series skipped", n)
	}
	it := f.stored(t, 5)
	if it.Result != ResultSkipped || it.Message != whyStopped || it.ChosenAt != nil || it.EntryID != "e1" {
		t.Fatalf("series %+v", it)
	}
	if n := f.count(t, `SELECT (SELECT count(*) FROM progress WHERE work_id = $1) + (SELECT count(*) FROM library_entries WHERE work_id = $1)`, work); n != 0 {
		t.Fatalf("the start wrote %d rows", n)
	}
	if n := f.start(t); n != 0 {
		t.Fatalf("%d series skipped again", n)
	}

	it, err := f.n.imp.Resolve(ctx, f.user, f.imp.ID, 5, Resolution{EntryID: "e1"})
	if err != nil || it.Result != ResultApplied || it.Placed != 2 || it.Message == whyStopped || it.ChosenAt != nil {
		t.Fatalf("chosen again: %+v (%v)", it, err)
	}
	if n := f.count(t, `SELECT count(*) FROM progress WHERE work_id = $1 AND completed`, work); n != 2 {
		t.Fatalf("%d chapters read", n)
	}
	if _, err := f.n.imp.Resolve(ctx, f.user, f.imp.ID, 5, Resolution{EntryID: "e1"}); !errors.Is(err, ErrItemState) {
		t.Fatalf("applied twice: %v", err)
	}
}

// TestStartDuringAChoice: a server that starts while another one applies a
// choice, before anything locks the series' row, asks for it again only until
// the choice is applied.
func TestStartDuringAChoice(t *testing.T) {
	t.Parallel()
	f, work := chosenFixture(t)
	// Applying adds the work to the library again, and waits there.
	f.exec(t, `DELETE FROM library_entries WHERE work_id = $1`, work)
	release := f.lockHeld(t)
	f.exec(t, `CREATE TRIGGER hold BEFORE INSERT ON library_entries FOR EACH ROW EXECUTE FUNCTION hold()`)
	done := f.resolving()
	f.waitLocked(t, "the choice to be applied", 1)
	if n := f.start(t); n != 1 {
		t.Fatalf("%d series skipped", n)
	}
	if it := f.stored(t, 5); it.Result != ResultSkipped || it.Message != whyStopped || it.ChosenAt != nil {
		t.Fatalf("meanwhile %+v", it)
	}
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if it := f.stored(t, 5); it.Result != ResultApplied || it.Placed != 2 || it.Message == whyStopped || it.ChosenAt != nil {
		t.Fatalf("series %+v", it)
	}
}

// TestStartPassesOverAHeldSeries: a start doesn't wait for a series that another
// transaction holds, and a later start takes it.
func TestStartPassesOverAHeldSeries(t *testing.T) {
	t.Parallel()
	f, work := chosenFixture(t)
	f.choose(t, work)
	// Only guards against a hang: nothing lets go of the row before the start
	// has returned.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	tx, err := f.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, `SELECT 1 FROM import_items WHERE import_id = $1 AND idx = 5 FOR UPDATE`, f.imp.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := f.n.imp.SkipStoppedChoices(ctx); err != nil || n != 0 {
		t.Fatalf("%d series skipped (%v)", n, err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if n := f.start(t); n != 1 {
		t.Fatalf("%d series skipped later", n)
	}
}

// resolving chooses e1 for series 5 meanwhile.
func (f raceFixture) resolving() <-chan error {
	done := make(chan error, 1)
	go func() {
		_, err := f.n.imp.Resolve(context.Background(), f.user, f.imp.ID, 5, Resolution{EntryID: "e1"})
		done <- err
	}()
	return done
}

// TestNothingWaitsForAChoiceBeingApplied: while a choice holds the series' row,
// marking chapters of the work unread, removing it from the library and a
// server starting all go through.
func TestNothingWaitsForAChoiceBeingApplied(t *testing.T) {
	t.Parallel()
	f, work := chosenFixture(t)
	f.exec(t, `INSERT INTO chapters (work_id, number) VALUES ($1, 3)`, work)
	f.exec(t, `INSERT INTO progress (user_id, chapter_id, work_id, page) SELECT $1, id, work_id, 5 FROM chapters WHERE work_id = $2 AND number = 3`, f.user, work)
	release := f.lockHeld(t)
	f.exec(t, `CREATE TRIGGER hold BEFORE UPDATE OF result ON import_items FOR EACH ROW WHEN (NEW.result = 'applied') EXECUTE FUNCTION hold()`)
	done := f.resolving()
	f.waitLocked(t, "the choice to be recorded as applied", 1)

	// Only guards against a hang.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for _, sql := range []string{
		`DELETE FROM progress WHERE work_id = $1 AND chapter_id IN (SELECT id FROM chapters WHERE number = 3)`,
		`DELETE FROM library_entries WHERE work_id = $1`,
	} {
		if _, err := f.st.Pool.Exec(ctx, sql, work); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	if n, err := f.n.imp.SkipStoppedChoices(ctx); err != nil || n != 0 {
		t.Fatalf("%d series skipped (%v)", n, err)
	}
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if it := f.stored(t, 5); it.Result != ResultApplied || it.ChosenAt != nil {
		t.Fatalf("series %+v", it)
	}
}

// TestStartLeavesAnApplyRun: a marked series of an import that applies is the
// run's to take.
func TestStartLeavesAnApplyRun(t *testing.T) {
	t.Parallel()
	f, work := chosenFixture(t)
	f.choose(t, work)
	f.exec(t, `UPDATE imports SET state = 'applying' WHERE id = $1`, f.imp.ID)
	if n := f.start(t); n != 0 {
		t.Fatalf("%d series skipped", n)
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
			if n := f.start(t); n != 0 {
				t.Fatalf("%d series skipped", n)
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
