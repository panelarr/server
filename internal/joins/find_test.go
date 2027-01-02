// SPDX-License-Identifier: GPL-3.0-or-later

package joins

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/panelarr/server/internal/events"
	"github.com/panelarr/server/internal/library"
	"github.com/panelarr/server/internal/queue"
	"github.com/panelarr/server/internal/store/db"
)

// catalog is the entries that were merged into another. Like the library, it
// gives a work the new entry unless another work has it.
type catalog struct {
	f      *fixture
	mu     sync.Mutex
	merged map[string]string
	fail   map[uuid.UUID]error
	asked  []uuid.UUID
}

func (c *catalog) CheckEntry(ctx context.Context, w db.Work) (library.EntryMove, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.asked = append(c.asked, w.ID)
	if err := c.fail[w.ID]; err != nil {
		return library.EntryMove{}, err
	}
	into := w.MetaEntryID.String
	for next, ok := c.merged[into]; ok; next, ok = c.merged[into] {
		into = next
	}
	if into == w.MetaEntryID.String {
		return library.EntryMove{Entry: into}, nil
	}
	if one[bool](c.f, `SELECT EXISTS (SELECT 1 FROM works WHERE meta_entry_id = $1)`, into) {
		return library.EntryMove{Entry: into, Taken: true}, nil
	}
	c.f.exec(`UPDATE works SET meta_entry_id = $2 WHERE id = $1`, w.ID, into)
	return library.EntryMove{Entry: into}, c.f.st.RenameJoinEntry(ctx, db.RenameJoinEntryParams{WorkID: w.ID, EntryID: into})
}

// finder is the fixture with a catalogue in which J's entry was merged into
// K's, and a queue that isn't running yet.
func finder(t *testing.T) (*fixture, *catalog) {
	t.Helper()
	f := newFixture(t)
	c := &catalog{f: f, merged: map[string]string{"ej": "ek"}, fail: map[uuid.UUID]error{}}
	f.svc.SetCatalog(c)
	f.q.Poll = 10 * time.Millisecond
	f.svc.SetQueue(f.q)
	return f, c
}

func run(t *testing.T, q *queue.Queue) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = q.Run(ctx) }()
	stop = func() { cancel(); <-done }
	t.Cleanup(stop)
	return stop
}

func (f *fixture) step() {
	f.t.Helper()
	if _, _, err := f.svc.Step(context.Background(), 100); err != nil {
		f.t.Fatal(err)
	}
}

// quiet waits until no task is due.
func (f *fixture) quiet() {
	f.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for one[bool](f, `SELECT EXISTS (SELECT 1 FROM tasks WHERE state = 'running' OR state = 'queued' AND run_after <= now())`) {
		if time.Now().After(deadline) {
			f.t.Fatal("tasks are left")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (f *fixture) pairs(filter string) []Pair {
	f.t.Helper()
	return f.list(filter).Pairs
}

func (f *fixture) list(filter string) Page {
	f.t.Helper()
	p, err := f.svc.List(context.Background(), filter, nil, 100)
	if err != nil {
		f.t.Fatal(err)
	}
	return p
}

func (f *fixture) listed(filter string) Pair {
	f.t.Helper()
	p := f.pairs(filter)
	if len(p) != 1 {
		f.t.Fatalf("%s: %d pairs", filter, len(p))
	}
	return p[0]
}

func (f *fixture) works() int { return one[int](f, `SELECT count(*) FROM works`) }

// TestNothingJoinedUnasked: with the setting off, finding, confirming and
// starting up only list the pair.
func TestNothingJoinedUnasked(t *testing.T) {
	t.Parallel()
	f, _ := finder(t)
	f.follow(f.A, f.K, day(1), day(1))
	f.series(f.J, "s1", "one", "attached", "auto", 1, 2)
	f.follow(f.B, f.J, day(1), day(1))
	before := f.dump()
	run(t, f.q)
	if f.svc.Automatic(context.Background()) {
		t.Fatal("automatic before anyone turned it on")
	}
	f.step()
	if err := f.svc.Confirmed(context.Background(), "ek", "ej"); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.Settle(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.quiet()
	p := f.listed(FilterSafe)
	if p.Kept.WorkID != f.K || p.Joined.WorkID != f.J || p.State != StateFound || p.Revision == "" {
		t.Fatalf("pair %+v", p)
	}
	if c := p.Joined.Counts; c == nil || c.Followers != 1 || c.Chapters != 2 || c.Files != 0 || c.Sources != 1 {
		t.Fatalf("counts %+v", p.Joined.Counts)
	}
	if n := one[int](f, `SELECT count(*) FROM tasks WHERE kind = 'works.join'`); n != 0 || f.works() != 2 {
		t.Fatalf("%d tasks, %d works", n, f.works())
	}
	// Finding changes nothing but where the pass is.
	f.exec(`DELETE FROM settings WHERE key = 'joins.find_cursor'`)
	f.want("database", f.dump(), before)
}

// TestAutomatic: turned on, safe pairs are joined and held ones stay.
func TestAutomatic(t *testing.T) {
	t.Parallel()
	f, c := finder(t)
	// A second pair whose works a source knows as two series.
	k, j := f.work("hk", "Held kept"), f.work("hj", "Held joined")
	f.series(k, "s1", "season one", "attached", "auto", 1)
	f.series(j, "s1", "season two", "attached", "auto", 1)
	c.merged["hj"] = "hk"
	f.step()
	if f.listed(FilterSafe).Kept.WorkID != f.K || f.listed(FilterHeld).Kept.WorkID != k {
		t.Fatal("not one safe and one held")
	}
	run(t, f.q)
	sub := f.svc.hub.Subscribe(events.Viewer{Admin: true})
	defer sub.Close()
	// Who may see the work is judged by the library, which this test has not.
	f.svc.SetAnnouncer(func(_ uuid.UUID, notices ...events.Notice) {
		for _, n := range notices {
			f.svc.hub.Publish(n.Type, n.Data, n.To)
		}
	})
	if err := f.svc.SetAutomatic(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	f.quiet()
	p := f.listed(FilterJoined)
	if p.Joined.WorkID != f.J || !p.Automatic || p.Forced || p.JoinedAt == nil || p.Kept.Counts != nil {
		t.Fatalf("joined %+v", p)
	}
	if held := f.listed(FilterHeld); held.Kept.WorkID != k || len(held.Reasons) != 1 || held.Reasons[0] != ReasonDifferentSeries {
		t.Fatalf("held %+v", held)
	}
	for {
		select {
		case e := <-sub.C:
			if e.Type == EventJoined {
				return
			}
		case <-time.After(time.Second):
			t.Fatal("no work.joined")
		}
	}
}

// TestTurnedOffBeforeItsTurn: what the setting queued is dropped.
func TestTurnedOffBeforeItsTurn(t *testing.T) {
	t.Parallel()
	f, _ := finder(t)
	ctx := context.Background()
	f.step()
	if err := f.svc.SetAutomatic(ctx, true); err != nil {
		t.Fatal(err)
	}
	f.listed(FilterQueued)
	if err := f.svc.SetAutomatic(ctx, false); err != nil {
		t.Fatal(err)
	}
	run(t, f.q) // as after a restart
	f.quiet()
	f.listed(FilterSafe)
	if f.works() != 2 {
		t.Fatal("joined with the setting off")
	}
}

// TestJoinAllAfterRestart: stopped in the middle, the task goes on with the
// pairs that are left.
func TestJoinAllAfterRestart(t *testing.T) {
	t.Parallel()
	f, c := finder(t)
	for _, n := range []string{"1", "2"} {
		f.work("k"+n, "K"+n)
		f.work("j"+n, "J"+n)
		c.merged["j"+n] = "k" + n
	}
	f.step()
	ctx, stopFirst := context.WithCancel(context.Background())
	commits := 0
	f.svc.step = func(name string) error {
		if name == "commit" {
			if commits++; commits == 2 {
				stopFirst()
				return ctx.Err()
			}
		}
		return nil
	}
	task, n, err := f.svc.AskSafe(context.Background(), f.A, nil)
	if err != nil || n != 3 {
		t.Fatal(n, err)
	}
	done := make(chan struct{})
	go func() { defer close(done); _ = f.q.Run(ctx) }()
	<-done
	if f.works() != 5 || len(f.pairs(FilterQueued)) != 2 {
		t.Fatalf("stopped with %d works, %d pairs queued", f.works(), len(f.pairs(FilterQueued)))
	}

	q := queue.New(f.st, events.NewHub(), nil, nil, nil)
	q.Poll = 10 * time.Millisecond
	svc := NewService(f.st, f.chs, events.NewHub(), func(context.Context) bool { return false }, nil)
	svc.SetQueue(q)
	if err := svc.Settle(context.Background()); err != nil {
		t.Fatal(err)
	}
	run(t, q)
	f.quiet()
	got := one[string](f, `SELECT state || ' ' || (result->>'pairs') || ' ' || (result->>'joined') || ' ' || (progress->>'done') || '/' || (progress->>'total')
		FROM tasks WHERE id = $1`, task)
	f.want("task", got, "succeeded 3 3 3/3")
	if f.works() != 3 || len(f.pairs(FilterJoined)) != 3 {
		t.Fatalf("%d works", f.works())
	}
}

// TestAskedPairThatChanged isn't joined on what the admin saw before.
func TestAskedPairThatChanged(t *testing.T) {
	t.Parallel()
	f, _ := finder(t)
	ctx := context.Background()
	f.series(f.K, "s1", "one", "attached", "auto", 1)
	f.step()
	seen := f.listed(FilterSafe)
	f.series(f.J, "s2", "two", "attached", "auto", 1)
	if _, err := f.svc.Ask(ctx, f.A, seen.ID, seen.Revision, false); !errors.Is(err, ErrChanged) {
		t.Fatal("asked on an old list:", err)
	}
	seen = f.listed(FilterSafe)
	task, err := f.svc.Ask(ctx, f.A, seen.ID, seen.Revision, false)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := f.svc.Ask(ctx, f.A, seen.ID, seen.Revision, false); err != nil || again != task {
		t.Fatal("asked twice:", again, err)
	}
	// It changes while the task waits.
	f.series(f.J, "s3", "three", "attached", "manual", 1)
	run(t, f.q)
	f.quiet()
	if p := f.listed(FilterSafe); p.Problem != "changed" || f.works() != 2 {
		t.Fatalf("problem %q, %d works", p.Problem, f.works())
	}
}

// TestForcedAndKeptApart: a held pair needs force; a pair kept apart stays
// so, however often it is found, until that is taken back.
func TestForcedAndKeptApart(t *testing.T) {
	t.Parallel()
	f, _ := finder(t)
	ctx := context.Background()
	f.series(f.K, "s1", "season one", "attached", "auto", 1)
	f.series(f.J, "s1", "season two", "attached", "auto", 1)
	f.step()
	p := f.listed(FilterHeld)
	var held *HeldError
	if _, err := f.svc.Ask(ctx, f.A, p.ID, p.Revision, false); !errors.As(err, &held) {
		t.Fatal("held pair asked without force:", err)
	}
	if _, n, err := f.svc.AskSafe(ctx, f.A, nil); err != nil || n != 0 {
		t.Fatal("held pair among the safe ones", n, err)
	}
	if err := f.svc.KeepApart(ctx, f.A, p.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.SetAutomatic(ctx, true); err != nil {
		t.Fatal(err)
	}
	f.step()
	f.listed(FilterApart)
	if _, err := f.svc.Ask(ctx, f.A, p.ID, p.Revision, true); !errors.Is(err, ErrApart) {
		t.Fatal(err)
	}
	if err := f.svc.AllowJoin(ctx, f.A, p.ID); err != nil {
		t.Fatal(err)
	}
	p = f.listed(FilterHeld)
	if _, err := f.svc.Ask(ctx, f.A, p.ID, p.Revision, true); err != nil {
		t.Fatal(err)
	}
	run(t, f.q)
	f.quiet()
	if p := f.listed(FilterJoined); !p.Forced || f.works() != 1 {
		t.Fatalf("%+v", p)
	}
	if err := f.svc.KeepApart(ctx, f.A, p.ID); !errors.Is(err, ErrJoined) {
		t.Fatal(err)
	}
}

// TestCancelledJoin: a pair whose task ended without it is open again.
func TestCancelledJoin(t *testing.T) {
	t.Parallel()
	f, _ := finder(t)
	f.step()
	task, _, err := f.svc.AskSafe(context.Background(), f.A, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.q.Cancel(context.Background(), task); err != nil {
		t.Fatal(err)
	}
	f.listed(FilterSafe)
}

// TestSteps: a step asks about its share of the works, goes on where the last
// one stopped and isn't held up by one the catalogue can't answer for.
func TestSteps(t *testing.T) {
	t.Parallel()
	f, c := finder(t)
	ctx := context.Background()
	f.exec(`INSERT INTO works (meta_entry_id, title, sort_title) SELECT 'n' || i, 'n', 'n' FROM generate_series(1, 298) i`)
	// Works without an entry have nothing to ask about and don't count.
	f.exec(`INSERT INTO works (title, sort_title) SELECT 'u', 'u' FROM generate_series(1, 200)`)
	for range 100 {
		if n, _, err := f.svc.Step(ctx, 0); err != nil || n != 3 {
			t.Fatal(n, err) // 300 works over 144 steps
		}
	}
	asked := map[uuid.UUID]bool{}
	for _, id := range c.asked {
		asked[id] = true
	}
	if len(c.asked) != 300 || len(asked) != 300 {
		t.Fatalf("%d asked, %d of them different", len(c.asked), len(asked))
	}
	c.fail[f.K] = errors.New("broken entry")
	if n, _, err := f.svc.Step(ctx, 1000); err != nil || n != 299 {
		t.Fatal(n, err)
	}
	for _, id := range c.asked {
		c.fail[id] = errors.New("down")
	}
	c.asked = nil
	if _, _, err := f.svc.Step(ctx, 1000); err == nil || len(c.asked) != maxFailures {
		t.Fatal(len(c.asked), err)
	}
}
