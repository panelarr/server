// SPDX-License-Identifier: GPL-3.0-or-later

package importer

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/panelarr/server/internal/store/db"
	"github.com/panelarr/server/internal/store/storetest"
)

// A choice made while an apply is starting waits for it and is refused:
// otherwise it could slip in after the revision was compared.
func TestChoiceWaitsForAStartingApply(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := storetest.New(t)
	n := newNode(t, st, catalogue(t).URL, t.TempDir())
	user := newUser(t, st, "choosing")
	imp := previewed(t, n, st, user, fiveSeries())

	apply, err := st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = apply.Rollback(ctx) }()
	if _, err := apply.Exec(ctx, `UPDATE imports SET state = 'applying' WHERE id = $1`, imp.ID); err != nil {
		t.Fatal(err)
	}
	chosen := make(chan error, 1)
	go func() {
		_, err := n.imp.Resolve(ctx, user, imp.ID, 0, Resolution{Skip: true})
		chosen <- err
	}()
	// Only once it waits: a choice that looks at the import after the commit
	// finds one that applies without a task, which counts as dead.
	waitFor(t, "the choice to wait for the apply", func() bool {
		select {
		case err := <-chosen:
			t.Fatalf("the choice didn't wait: %v", err)
		default:
		}
		var n int
		err := st.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n)
		return err == nil && n == 1
	})
	if err := apply.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-chosen; !errors.Is(err, ErrItemState) {
		t.Fatalf("choice after the apply started: %v", err)
	}
}

// TestChoiceIsAppliedOrRefused: things change between checking a choice and
// recording it. A choice that nothing would apply any more is refused, and can
// be made again.
func TestChoiceIsAppliedOrRefused(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	// meanwhile runs do once, before the next choice is recorded.
	meanwhile := func(s *Service, do func()) {
		s.beforeChoice = sync.OnceFunc(do)
	}

	t.Run("a whole apply goes by", func(t *testing.T) {
		t.Parallel()
		f := newLookFixture(t)
		meanwhile(f.n.imp, func() {
			f.apply(t)
			waitState(t, f.n.imp, f.user, f.imp.ID, is(StateDone))
		})
		choose := func() error {
			_, err := f.n.imp.Resolve(ctx, f.user, f.imp.ID, 5, Resolution{EntryID: "e1"})
			return err
		}
		if err := choose(); !errors.Is(err, ErrItemState) {
			t.Fatalf("chosen over an apply: %v", err)
		}
		if it := items(t, f.st, f.imp.ID)[5]; it.Outcome != OutcomeNotFound || it.Result != "" {
			t.Fatalf("refused: %+v", it)
		}
		if err := choose(); err != nil {
			t.Fatal(err)
		}
		if it := items(t, f.st, f.imp.ID)[5]; it.Result != ResultApplied {
			t.Fatalf("made again: %+v", it)
		}
	})
	t.Run("skipped over an apply", func(t *testing.T) {
		t.Parallel()
		f := newLookFixture(t)
		meanwhile(f.n.imp, func() {
			f.apply(t)
			waitState(t, f.n.imp, f.user, f.imp.ID, is(StateDone))
		})
		if it, err := f.n.imp.Resolve(ctx, f.user, f.imp.ID, 5, Resolution{Skip: true}); err != nil || it.Result != ResultSkipped {
			t.Fatalf("%+v %v", it, err)
		}
	})
	t.Run("matched again", func(t *testing.T) {
		t.Parallel()
		f := newListFixture(t, listCatalogue(t))
		id := f.draft(ListItem{Title: "No Such Work"})
		waitState(t, f.n.imp, f.user, id, is(StatePreview))
		if _, err := f.n.imp.Apply(ctx, f.user, id, ""); err != nil {
			t.Fatal(err)
		}
		waitState(t, f.n.imp, f.user, id, is(StateDone))
		meanwhile(f.n.imp, func() {
			if _, err := f.n.imp.Rematch(ctx, f.user, id, []string{OutcomeNotFound}); err != nil {
				t.Error(err)
			}
			waitState(t, f.n.imp, f.user, id, is(StatePreview))
		})
		if _, err := f.n.imp.Resolve(ctx, f.user, id, 0, Resolution{EntryID: "river"}); !errors.Is(err, ErrItemState) {
			t.Fatalf("chosen over a preview: %v", err)
		}
		if it, err := f.n.imp.Resolve(ctx, f.user, id, 0, Resolution{EntryID: "river"}); err != nil || it.Outcome != OutcomeReady || it.Result != "" {
			t.Fatalf("made again: %+v %v", it, err)
		}
	})
	for name, change := range map[string]string{
		"skipped":             `UPDATE import_items SET result = 'skipped' WHERE idx = 5`,
		"to be matched again": `UPDATE import_items SET outcome = 'pending' WHERE idx = 5`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newLookFixture(t)
			meanwhile(f.n.imp, func() { f.exec(t, change) })
			if _, err := f.n.imp.Resolve(ctx, f.user, f.imp.ID, 5, Resolution{EntryID: "e1"}); !errors.Is(err, ErrItemState) {
				t.Fatalf("chosen all the same: %v", err)
			}
		})
	}
	// One the catalogue didn't know, and one that goes to a work without an
	// entry, which takes an entry in place of it: only that differs then.
	for name, before := range map[string]string{"chosen otherwise": OutcomeNotFound, "replaced otherwise": OutcomeSourceMissing} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newLookFixture(t)
			f.exec(t, `UPDATE import_items SET outcome = $1 WHERE idx = 5`, before)
			f.n.imp.beforeChoice = func() {
				f.n.imp.beforeChoice = nil
				if _, err := f.n.imp.Resolve(ctx, f.user, f.imp.ID, 5, Resolution{EntryID: "e2"}); err != nil {
					t.Error(err)
				}
			}
			if _, err := f.n.imp.Resolve(ctx, f.user, f.imp.ID, 5, Resolution{EntryID: "e1"}); !errors.Is(err, ErrItemState) {
				t.Fatalf("chosen over another choice: %v", err)
			}
			if it, err := f.st.GetImportItem(ctx, db.GetImportItemParams{ImportID: f.imp.ID, Idx: 5}); err != nil || it.EntryID != "e2" {
				t.Fatalf("%q %v", it.EntryID, err)
			}
		})
	}
}
