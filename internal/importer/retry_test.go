// SPDX-License-Identifier: GPL-3.0-or-later

package importer

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

// TestChoiceRepeatsAfterAJoin: a choice that fails as one can when a join of
// works runs at the same time is made once more.
func TestChoiceRepeatsAfterAJoin(t *testing.T) {
	t.Parallel()
	const (
		recording = `NEW.chosen_at IS NOT NULL`
		applying  = `NEW.result <> ''`
	)
	for _, c := range []struct {
		name, at, code string
		times          int
	}{
		{"deadlock while recording", recording, "40P01", 1},
		{"work gone while recording", recording, "23503", 1},
		{"deadlock while applying", applying, "40P01", 1},
		{"work gone while applying", applying, "23503", 1},
		{"twice", recording, "40P01", 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f, _ := chosenFixture(t)
			// A sequence counts on also when the statement is rolled back.
			f.exec(t, `CREATE SEQUENCE failures`)
			f.exec(t, fmt.Sprintf(`CREATE FUNCTION fail() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
				IF nextval('failures') <= %d THEN RAISE EXCEPTION 'join' USING ERRCODE = '%s'; END IF;
				RETURN NEW; END $$`, c.times, c.code))
			f.exec(t, `CREATE TRIGGER fail BEFORE UPDATE OF result ON import_items FOR EACH ROW WHEN (`+c.at+`) EXECUTE FUNCTION fail()`)
			it, err := f.n.imp.Resolve(context.Background(), f.user, f.imp.ID, 5, Resolution{EntryID: "e1"})
			if c.times > 1 {
				var pg *pgconn.PgError
				if !errors.As(err, &pg) || pg.Code != c.code {
					t.Fatalf("error %v", err)
				}
				return
			}
			if err != nil || it.Result != ResultApplied || it.ChosenAt != nil {
				t.Fatalf("series %+v (%v)", it, err)
			}
		})
	}
}

// TestChoiceTakenBackToAJoinedWork: the work a series had before a choice was
// joined into another while the choice failed: it goes back to that one.
func TestChoiceTakenBackToAJoinedWork(t *testing.T) {
	t.Parallel()
	f, work := chosenFixture(t)
	f.choose(t, work)
	kept, gone := f.work(t, 0), uuid.New()
	f.exec(t, `INSERT INTO work_aliases (old_id, work_id) VALUES ($1, $2)`, gone, kept)
	before := f.stored(t, 5)
	before.Outcome, before.EntryID, before.WorkID = OutcomeReady, "", uuid.NullUUID{UUID: gone, Valid: true}
	failed := errors.New("applying failed")
	if err := f.n.imp.keepOldChoice(context.Background(), before, "e1", failed); !errors.Is(err, failed) {
		t.Fatal(err)
	}
	if it := f.stored(t, 5); it.WorkID.UUID != kept || it.EntryID != "e0" || it.ChosenAt != nil {
		t.Fatalf("series %+v", it)
	}
}
