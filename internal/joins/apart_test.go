// SPDX-License-Identifier: GPL-3.0-or-later

package joins

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/panelarr/server/internal/library"
	"github.com/panelarr/server/internal/store/db"
)

// now is the work that has a work's things by now.
func (f *fixture) now(w uuid.UUID) uuid.UUID {
	f.t.Helper()
	return one[uuid.UUID](f, `SELECT coalesce((SELECT work_id FROM work_aliases WHERE old_id = $1), $1)`, w)
}

// stillApart checks that the works of each pair are two, and that the pair is
// listed where an admin can take it back, and only there.
func (f *fixture) stillApart(when string, pairs [][2]uuid.UUID) {
	f.t.Helper()
	open, apart := f.pairs(FilterOpen), f.pairs(FilterApart)
	for _, p := range pairs {
		a, b := f.now(p[0]), f.now(p[1])
		if a == b {
			f.t.Fatalf("%s: two works that are kept apart were joined", when)
		}
		is := func(l Pair) bool {
			return l.Kept.WorkID == a && l.Joined.WorkID == b || l.Kept.WorkID == b && l.Joined.WorkID == a
		}
		if !slices.ContainsFunc(apart, is) {
			f.t.Fatalf("%s: a pair that is kept apart isn't listed", when)
		}
		if slices.ContainsFunc(open, is) {
			f.t.Fatalf("%s: a pair that is kept apart is listed as open", when)
		}
	}
}

func (f *fixture) pairOf(filter string, a, b uuid.UUID) Pair {
	f.t.Helper()
	for _, p := range f.pairs(filter) {
		if p.Kept.WorkID == a && p.Joined.WorkID == b || p.Kept.WorkID == b && p.Joined.WorkID == a {
			return p
		}
	}
	f.t.Fatalf("%s: the pair isn't listed", filter)
	return Pair{}
}

// TestKeptApartWhileEntriesMerge: J and K are kept apart, then their entries go
// on merging: into M's, and that one into an entry no work has. Whichever work
// the pass reaches first and whoever asks for joins, J and K stay two.
func TestKeptApartWhileEntriesMerge(t *testing.T) {
	t.Parallel()
	for _, order := range [][3]int{{1, 2, 3}, {1, 3, 2}, {2, 1, 3}, {2, 3, 1}, {3, 1, 2}, {3, 2, 1}} {
		for _, automatic := range []bool{false, true} {
			t.Run(fmt.Sprint(order, automatic), func(t *testing.T) {
				t.Parallel()
				f, c := finder(t)
				ctx := context.Background()
				f.exec(`DELETE FROM works`)
				id := func(n int) uuid.UUID { return uuid.MustParse(fmt.Sprintf("00000000-0000-4000-8000-%012d", n)) }
				j, k, m := id(order[0]), id(order[1]), id(order[2])
				for w, e := range map[uuid.UUID]string{j: "ej", k: "ek", m: "em"} {
					f.exec(`INSERT INTO works (id, meta_entry_id, title, sort_title) VALUES ($1, $2, $2, $2)`, w, e)
				}
				run(t, f.q)
				f.step()
				if err := f.svc.KeepApart(ctx, f.A, f.pairOf(FilterSafe, j, k).ID); err != nil {
					t.Fatal(err)
				}
				if err := f.svc.SetAutomatic(ctx, automatic); err != nil {
					t.Fatal(err)
				}
				apart := [][2]uuid.UUID{{j, k}}
				for _, into := range [][2]string{{"ek", "em"}, {"em", "ex"}} {
					c.mu.Lock()
					c.merged[into[0]] = into[1]
					c.mu.Unlock()
					for range 2 {
						f.step()
						f.quiet()
						f.stillApart("merged into "+into[1], apart)
					}
				}
				// The setting turned on only now, with everything merged.
				if err := f.svc.SetAutomatic(ctx, true); err != nil {
					t.Fatal(err)
				}
				f.step()
				f.quiet()
				f.stillApart("turned on after the merges", apart)
				if err := f.svc.SetAutomatic(ctx, automatic); err != nil {
					t.Fatal(err)
				}
				if f.works() != 3 {
					t.Fatal("which of the two M belongs to was decided without an admin")
				}
				if _, n, err := f.svc.AskSafe(ctx, f.A, nil); err != nil || n != 0 {
					t.Fatal(n, err)
				}
				// The admin joins M with one of them, in spite of the reason.
				p := f.pairs(FilterHeld)[0]
				if !slices.Equal(p.Reasons, []string{ReasonApartFromThird}) {
					t.Fatalf("reasons %v", p.Reasons)
				}
				if _, err := f.svc.Ask(ctx, f.A, p.ID, p.Revision, true); err != nil {
					t.Fatal(err)
				}
				f.quiet()
				for range 2 {
					f.step()
					f.quiet()
				}
				f.stillApart("M joined", apart)
				if n := len(f.pairs(FilterOpen)); f.works() != 2 || n != 0 {
					t.Fatalf("%d works, %d open pairs", f.works(), n)
				}
				// Only an admin takes it back, and then they can be joined.
				if err := f.svc.AllowJoin(ctx, f.A, f.listed(FilterApart).ID); err != nil {
					t.Fatal(err)
				}
				f.step()
				if !automatic {
					p := f.listed(FilterSafe)
					if _, err := f.svc.Ask(ctx, f.A, p.ID, p.Revision, false); err != nil {
						t.Fatal(err)
					}
				}
				f.quiet()
				if f.works() != 1 {
					t.Fatalf("%d works after it was taken back", f.works())
				}
			})
		}
	}
}

// TestKeptApartAtRandom: 40 works whose entries merge in any order, with the
// pass, admins and the setting joining meanwhile. No pair that was kept apart
// is ever joined, and each stays listed.
func TestKeptApartAtRandom(t *testing.T) {
	t.Parallel()
	for seed := range uint64(6) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			r := rand.New(rand.NewPCG(seed, 1)) //nolint:gosec // a test's dice
			f, c := finder(t)
			ctx := context.Background()
			f.exec(`DELETE FROM works`)
			clear(c.merged)
			// Entries that weren't merged into another; every third has no work.
			var tops []string
			for i := range 60 {
				e := fmt.Sprint("e", i)
				tops = append(tops, e)
				if i%3 != 0 {
					id := uuid.UUID{0: byte(r.IntN(256)), 1: byte(r.IntN(256)), 15: byte(i)}
					f.exec(`INSERT INTO works (id, meta_entry_id, title, sort_title) VALUES ($1, $2, $2, $2)`, id, e)
				}
			}
			run(t, f.q)
			var apart [][2]uuid.UUID
			forced := 0
			for round := range 80 {
				if len(tops) > 4 && r.IntN(3) > 0 {
					i := r.IntN(len(tops))
					from := tops[i]
					tops = slices.Delete(tops, i, i+1)
					c.mu.Lock()
					c.merged[from] = tops[r.IntN(len(tops))]
					c.mu.Unlock()
				}
				if err := f.svc.SetAutomatic(ctx, r.IntN(5) == 0); err != nil {
					t.Fatal(err)
				}
				if _, _, err := f.svc.Step(ctx, 1+r.IntN(15)); err != nil {
					t.Fatal(err)
				}
				open := f.pairs(FilterOpen)
				if len(open) > 0 {
					p := open[r.IntN(len(open))]
					switch r.IntN(5) {
					case 0, 1:
						err := f.svc.KeepApart(ctx, f.A, p.ID)
						if err == nil {
							// As the works are by now: one may have been joined
							// with another since the list was read.
							apart = append(apart, [2]uuid.UUID{p.Kept.WorkID, p.Joined.WorkID})
						} else if !errors.Is(err, ErrJoined) && !errors.Is(err, ErrGone) {
							t.Fatal(err)
						}
					case 2, 3:
						_, err := f.svc.Ask(ctx, f.A, p.ID, p.Revision, true)
						if err == nil {
							forced++
						} else if !errors.Is(err, ErrJoined) && !errors.Is(err, ErrGone) && !errors.Is(err, ErrChanged) && !errors.Is(err, ErrApart) {
							t.Fatal(err)
						}
					default:
						if _, _, err := f.svc.AskSafe(ctx, f.A, nil); err != nil {
							t.Fatal(err)
						}
					}
				}
				f.quiet()
				f.stillApart(fmt.Sprint("round ", round), apart)
			}
			if len(apart) < 2 || forced < 2 || f.works() > 30 {
				t.Fatalf("too little happened: %d apart, %d asked for, %d works", len(apart), forced, f.works())
			}
			// Whatever is left, joined in spite of everything.
			for {
				f.step()
				f.quiet()
				open := f.pairs(FilterOpen)
				if len(open) == 0 {
					break
				}
				if err := f.svc.Join(ctx, open[0].ID, true); err != nil && !errors.Is(err, ErrGone) {
					t.Fatal(err)
				}
				f.stillApart("at the end", apart)
			}
		})
	}
}

// TestKeepApartMeetsJoin: "keep apart" of J and K while K is being joined into
// M waits for that, and then holds for M.
func TestKeepApartMeetsJoin(t *testing.T) {
	t.Parallel()
	f, _ := finder(t)
	ctx := context.Background()
	m := f.work("em", "Third")
	f.step()
	first := f.listed(FilterSafe)
	pair, err := f.svc.Found(ctx, f.work1(m), f.work1(f.K))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	f.svc.step = func(name string) error {
		if name != "commit" {
			return nil
		}
		go func() { done <- f.svc.KeepApart(ctx, f.A, first.ID) }()
		for !one[bool](f, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock')`) {
			time.Sleep(5 * time.Millisecond)
		}
		return nil
	}
	if err := f.svc.Join(ctx, pair.ID, false); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	f.stillApart("joined", [][2]uuid.UUID{{f.J, m}})
}

// TestJoinAllOfAList joins what the admin saw: not a pair that got another
// staying work, became safe or changed otherwise since the list was read.
func TestJoinAllOfAList(t *testing.T) {
	t.Parallel()
	f, c := finder(t)
	ctx := context.Background()
	add := func(n string) (k, j uuid.UUID) {
		k, j = f.work("k"+n, "K"+n), f.work("j"+n, "J"+n)
		c.merged["j"+n] = "k" + n
		return k, j
	}
	add("same")
	_, moved := add("moved")
	_, newer := add("newer")
	other := f.work("other", "Other")
	heldK, heldJ := add("held")
	f.series(heldK, "s1", "season one", "attached", "auto", 1)
	f.series(heldJ, "s1", "season two", "attached", "auto", 1)
	f.step()
	seen := f.list(FilterOpen)
	if len(seen.Pairs) != 5 {
		t.Fatalf("%d pairs", len(seen.Pairs))
	}

	if _, err := f.svc.Found(ctx, f.work1(other), f.work1(moved)); err != nil {
		t.Fatal(err)
	}
	f.exec(`DELETE FROM source_series WHERE work_id = $1`, heldJ)
	f.series(newer, "s2", "another", "attached", "auto", 1)
	f.list(FilterOpen) // another admin's list
	_, n, err := f.svc.AskSafe(ctx, f.A, &seen.AsOf)
	if err != nil || n != 2 {
		t.Fatalf("%d asked for, not the two that are as they were: %v", n, err)
	}
	// One of them changes while it waits.
	f.series(f.J, "s2", "one more", "attached", "auto", 1)
	run(t, f.q)
	f.quiet()
	if p := f.listed(FilterJoined); p.Joined.Title != "Jsame" {
		t.Fatalf("joined %+v", p)
	}
	if p := f.pairOf(FilterSafe, f.K, f.J); p.Problem != "changed" {
		t.Fatalf("problem %q", p.Problem)
	}
	// Read again, the rest is as it was seen.
	seen = f.list(FilterOpen)
	if _, n, err := f.svc.AskSafe(ctx, f.A, &seen.AsOf); err != nil || n != 4 {
		t.Fatal(n, err)
	}
}

// TestJoinAllOfThree: three works on one list are joined one after the other.
func TestJoinAllOfThree(t *testing.T) {
	t.Parallel()
	f, _ := finder(t)
	ctx := context.Background()
	m := f.work("em", "Third")
	f.series(f.K, "s1", "one", "attached", "auto", 1)
	f.series(f.J, "s2", "two", "attached", "auto", 1)
	f.step()
	if _, err := f.svc.Found(ctx, f.work1(m), f.work1(f.K)); err != nil {
		t.Fatal(err)
	}
	seen := f.list(FilterSafe)
	if _, n, err := f.svc.AskSafe(ctx, f.A, &seen.AsOf); err != nil || n != 2 {
		t.Fatal(n, err)
	}
	run(t, f.q)
	f.quiet()
	if f.works() != 1 || f.now(f.J) != m {
		t.Fatalf("%d works", f.works())
	}
}

// TestJoinAllTakesOver: what the setting queued becomes the admin's, and is
// joined although the setting is turned off.
func TestJoinAllTakesOver(t *testing.T) {
	t.Parallel()
	f, _ := finder(t)
	ctx := context.Background()
	f.step()
	if err := f.svc.SetAutomatic(ctx, true); err != nil {
		t.Fatal(err)
	}
	seen := f.list(FilterQueued)
	if _, n, err := f.svc.AskSafe(ctx, f.A, &seen.AsOf); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if err := f.svc.SetAutomatic(ctx, false); err != nil {
		t.Fatal(err)
	}
	run(t, f.q)
	f.quiet()
	if p := f.listed(FilterJoined); p.Automatic {
		t.Fatal("joined for the setting")
	}
}

// silent is a catalogue that takes calls and never answers.
type silent struct{ calls int }

func (s *silent) CheckEntry(ctx context.Context, _ db.Work) (library.EntryMove, error) {
	s.calls++
	<-ctx.Done()
	return library.EntryMove{}, ctx.Err()
}

func TestSilentCatalog(t *testing.T) {
	t.Parallel()
	f, _ := finder(t)
	for i := range 10 {
		f.work(fmt.Sprint("n", i), "N")
	}
	c := &silent{}
	f.svc.SetCatalog(c)
	f.svc.entryTimeout = 10 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, _, err := f.svc.Step(ctx, 100); err == nil || ctx.Err() != nil || c.calls != maxFailures {
		t.Fatal(c.calls, err)
	}
}
