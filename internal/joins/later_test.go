// SPDX-License-Identifier: GPL-3.0-or-later

package joins

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/panelarr/server/internal/library"
	"github.com/panelarr/server/internal/store/db"
)

// propose records J, which has no entry, as one with K, as matching it to K's
// entry does.
func (f *fixture) propose(by uuid.UUID, ask bool) library.JoinLook {
	f.t.Helper()
	ctx := context.Background()
	var look library.JoinLook
	err := f.st.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		var err error
		if look, err = f.svc.LookAt(ctx, q, f.work1(f.K), f.work1(f.J), false); err != nil {
			return err
		}
		return f.svc.Propose(ctx, q, by, f.work1(f.K), f.work1(f.J), look, ask)
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return look
}

func (f *fixture) counts() db.CountJoinsRow {
	f.t.Helper()
	c, err := f.svc.Counts(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	return c
}

// TestUnmatchedPair: a pair with a work without an entry is listed, counted,
// held, kept apart and joined like any other.
func TestUnmatchedPair(t *testing.T) {
	t.Parallel()
	f, _ := finder(t)
	ctx := context.Background()
	f.unmatch(f.J)
	f.series(f.K, "s1", "k", "attached", "auto", 1)
	f.follow(f.B, f.J, day(1), day(1))
	look := f.propose(f.A, false)
	if look.Apart || len(look.Reasons) != 0 {
		t.Fatalf("look %+v", look)
	}
	p := f.listed(FilterSafe)
	if p.Kept.WorkID != f.K || p.Joined.WorkID != f.J || p.Revision != look.Revision || p.Kept.Counts.Unmatched || !p.Joined.Counts.Unmatched || p.Joined.Counts.Followers != 1 {
		t.Fatalf("pair %+v", p)
	}
	if c := f.counts(); c.Safe != 1 || c.Held+c.Queued+c.Apart+c.Joined != 0 {
		t.Fatalf("counts %+v", c)
	}

	// The daily pass doesn't drop it, and the setting doesn't join it: only a
	// person says that the two are one.
	if err := f.svc.SetAutomatic(ctx, true); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		f.exec(`DELETE FROM settings WHERE key = 'joins.find_cursor'`)
		f.step()
	}
	if got := f.listed(FilterSafe); got.ID != p.ID {
		t.Fatalf("another pair %+v", got)
	}

	// A reason against it that comes up holds it.
	f.series(f.J, "s1", "j", "attached", "manual", 1)
	if got := f.listed(FilterOpen); got.Revision == p.Revision || !slices.Equal(got.Reasons, []string{ReasonDifferentSeries}) {
		t.Fatalf("held %+v", got)
	}
	if c := f.counts(); c.Held != 1 || c.Safe != 0 {
		t.Fatalf("counts %+v", c)
	}
	var held *HeldError
	if _, err := f.svc.Ask(ctx, f.A, p.ID, f.listed(FilterHeld).Revision, false); !errors.As(err, &held) {
		t.Fatalf("ask: %v", err)
	}
	if _, err := f.svc.Ask(ctx, f.A, p.ID, p.Revision, true); !errors.Is(err, ErrChanged) {
		t.Fatalf("ask with the old revision: %v", err)
	}

	// Kept apart, which answers who asked for the match, and allowed again.
	f.exec(`INSERT INTO work_entry_requests (work_id, entry_id) VALUES ($1, 'ek')`, f.J)
	if err := f.svc.KeepApart(ctx, f.A, p.ID); err != nil {
		t.Fatal(err)
	}
	if n := one[int](f, `SELECT count(*) FROM work_entry_requests`); n != 0 {
		t.Fatalf("%d requests still wait", n)
	}
	f.step()
	f.stillApart("kept apart", [][2]uuid.UUID{{f.J, f.K}})
	if c := f.counts(); c.Apart != 1 || c.Held != 0 {
		t.Fatalf("counts %+v", c)
	}
	if err := f.svc.AllowJoin(ctx, f.A, p.ID); err != nil {
		t.Fatal(err)
	}
	f.exec(`DELETE FROM source_series WHERE work_id = $1`, f.J)

	// "Join all" has it.
	f.listed(FilterOpen)
	if _, n, err := f.svc.AskSafe(ctx, f.A, nil); err != nil || n != 1 {
		t.Fatalf("join all: %d %v", n, err)
	}
	if c := f.counts(); c.Queued != 1 {
		t.Fatalf("counts %+v", c)
	}
	run(t, f.q)
	f.quiet()
	if p := f.listed(FilterJoined); p.Forced || f.works() != 1 || f.now(f.J) != f.K {
		t.Fatalf("joined %+v", p)
	}
}

// TestUnmatchedPairAsked: asked for along with the match, it is joined as it
// was seen or not at all.
func TestUnmatchedPairAsked(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]bool{"as seen": false, "changed": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, _ := finder(t)
			f.unmatch(f.J)
			f.propose(f.A, true)
			if c := f.counts(); c.Queued != 1 {
				t.Fatalf("counts %+v", c)
			}
			if change {
				f.series(f.J, "s2", "j", "attached", "manual", 1)
			}
			run(t, f.q)
			f.quiet()
			if change {
				if p := f.listed(FilterSafe); p.Problem != "changed" || f.works() != 2 {
					t.Fatalf("%+v", p)
				}
				return
			}
			f.listed(FilterJoined)
		})
	}
}

// TestUnmatchedStaysGone: a work without an entry is only ever the one that
// is joined into the other.
func TestUnmatchedStaysGone(t *testing.T) {
	t.Parallel()
	f, _ := finder(t)
	ctx := context.Background()
	f.step()
	p := f.listed(FilterSafe)
	if err := f.svc.KeepApart(ctx, f.A, p.ID); err != nil {
		t.Fatal(err)
	}
	// The kept one loses its entry, as when its match is taken back.
	f.unmatch(f.K)
	f.exec(`UPDATE work_joins SET kept_entry_id = ''`)
	f.stillApart("without an entry", [][2]uuid.UUID{{f.J, f.K}})
	if err := f.svc.AllowJoin(ctx, f.A, p.ID); err != nil {
		t.Fatal(err)
	}
	if n := one[int](f, `SELECT count(*) FROM work_joins`); n != 0 {
		t.Fatalf("%d pairs", n)
	}
}
