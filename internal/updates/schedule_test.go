// SPDX-License-Identifier: GPL-3.0-or-later

package updates

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// at sets the service's clock to hours after the database's now.
func (f *fixture) at(hours float64) {
	base := time.Now()
	f.s.now = func() time.Time { return base.Add(time.Duration(hours * float64(time.Hour))) }
}

func (f *fixture) look() {
	f.t.Helper()
	if err := f.s.schedule(context.Background()); err != nil {
		f.t.Fatal(err)
	}
}

// history is the runs for everyone, oldest first.
func (f *fixture) history() []string {
	f.t.Helper()
	return one[[]string](f, `SELECT coalesce(array_agg(kind || ' ' || state || ' ' || trigger ORDER BY started_at, id), '{}') FROM update_runs WHERE user_id IS NULL`)
}

func (f *fixture) wantHistory(what string, want ...string) {
	f.t.Helper()
	got := f.history()
	if len(got) != len(want) {
		f.t.Fatalf("%s: %q, want %q", what, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			f.t.Fatalf("%s: %q, want %q", what, got, want)
		}
	}
}

// endRuns finishes what is going on, as if its checks had run.
func (f *fixture) endRuns() {
	f.exec(`UPDATE tasks SET state = 'succeeded', result = '{"new_chapters": 0}', finished_at = now()`)
	f.settle()
}

// ago moves the start of the runs so far back.
func (f *fixture) ago(kind string, hours float64) {
	f.exec(`UPDATE update_runs SET started_at = now() - make_interval(secs => $2 * 3600) WHERE kind = $1 AND started_at = (SELECT max(started_at) FROM update_runs WHERE kind = $1)`, kind, hours)
}

// TestSchedule goes through the times at which updates meet.
func TestSchedule(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	w, _ := f.work("A", "releasing", f.alice)
	f.reads(f.alice, w)

	// Never made: due now. The full one checks what the other would.
	f.look()
	f.wantHistory("first", "full running schedule", "reading skipped schedule")
	f.look()
	f.wantHistory("nothing is due", "full running schedule", "reading skipped schedule")

	// Due while the full one goes on: left out until its next time.
	f.ago(KindFull, 10)
	f.ago(KindReading, 6.5)
	f.look()
	f.wantHistory("reading due", "full running schedule", "reading skipped schedule", "reading skipped schedule")
	f.look()
	f.wantHistory("not again", "full running schedule", "reading skipped schedule", "reading skipped schedule")
	f.endRuns()
	f.look()
	f.wantHistory("not made up for", "full finished schedule", "reading skipped schedule", "reading skipped schedule")
	f.ago(KindReading, 6.5)
	f.look()
	want := []string{"full finished schedule", "reading skipped schedule", "reading skipped schedule", "reading running schedule"}
	got := map[string]int{}
	for _, h := range f.history() {
		got[h]++
	}
	if got["reading running schedule"] != 1 || got["full finished schedule"] != 1 || len(f.history()) != len(want) {
		t.Fatalf("%v", f.history())
	}

	// A full one that comes due waits for it, and starts when it ends.
	f.ago(KindFull, 25)
	f.look()
	f.look()
	if n := len(f.history()); n != 4 {
		t.Fatalf("while the other goes on: %v", f.history())
	}
	if next, err := f.s.Next(context.Background()); err != nil || next.Full.After(time.Now().Add(time.Minute)) {
		t.Fatalf("next %v %v", next.Full, err)
	}
	f.endRuns()
	f.look()
	if a, err := f.s.Active(context.Background(), uuid.Nil); err != nil || a == nil || a.Kind != KindFull {
		t.Fatalf("active %+v %v", a, err)
	}
}

// TestIntervals: a change applies without a restart, a restart postpones
// nothing, and a kind that is turned off doesn't run.
func TestIntervals(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	f.look() // nothing to check: both end at once
	f.wantHistory("first", "full finished schedule", "reading finished schedule")
	f.ago(KindReading, 5)
	f.ago(KindFull, 20)
	f.look()
	if n := len(f.history()); n != 2 {
		t.Fatalf("not due: %v", f.history())
	}
	due := func() (reading, full time.Duration) {
		t.Helper()
		n, err := f.s.Next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return time.Until(*n.Reading).Round(time.Minute), time.Until(*n.Full).Round(time.Minute)
	}
	if r, full := due(); r != time.Hour || full != 4*time.Hour {
		t.Errorf("due in %v and %v", r, full)
	}
	f.newServer()
	if r, full := due(); r != time.Hour || full != 4*time.Hour {
		t.Errorf("after a restart due in %v and %v", r, full)
	}
	set := DefaultSettings
	set.Reading.IntervalHours, set.Full.Enabled = 4, false
	if err := f.s.SetSettings(ctx, uuid.Nil, set); err != nil {
		t.Fatal(err)
	}
	if n, err := f.s.Next(ctx); err != nil || n.Full != nil || time.Until(*n.Reading) > 0 {
		t.Errorf("after the change %+v %v", n, err)
	}
	f.at(1000)
	f.look()
	if h := f.history(); len(h) != 3 {
		t.Errorf("one more reading run, no full one: %v", h)
	}
}

// TestSimultaneousStarts: ten at once give one run, and everyone else hears
// which.
func TestSimultaneousStarts(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for i := range 50 {
		f.work(title(i), "releasing", f.alice, f.bob)
	}
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		started = map[uuid.UUID][]uuid.UUID{}
		refused = map[uuid.UUID][]uuid.UUID{}
	)
	works := one[[]uuid.UUID](f, `SELECT array_agg(id) FROM works`)
	for i := range 30 {
		user := []uuid.UUID{uuid.Nil, f.alice, f.bob}[i%3]
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := f.s.Start(context.Background(), Start{Kind: KindFull, User: user, Works: works})
			mu.Lock()
			defer mu.Unlock()
			var active *ActiveError
			switch {
			case errors.As(err, &active):
				refused[user] = append(refused[user], active.Run.ID)
			case err != nil:
				t.Error(err)
			default:
				started[user] = append(started[user], r.ID)
			}
		}()
	}
	wg.Wait()
	for _, user := range []uuid.UUID{uuid.Nil, f.alice, f.bob} {
		if len(started[user]) != 1 || len(refused[user]) != 9 {
			t.Fatalf("%d started, %d refused", len(started[user]), len(refused[user]))
		}
		for _, id := range refused[user] {
			if id != started[user][0] {
				t.Error("refused with another run's ID")
			}
		}
		if n := len(f.items(started[user][0])); n != 50 {
			t.Errorf("%d items", n)
		}
	}
	if n := one[int](f, `SELECT count(*) FROM tasks`); n != 50 {
		t.Errorf("%d checks of 50 series", n)
	}
	// Two servers looking at once start one scheduled run.
	f.endRuns()
	f.exec(`UPDATE update_runs SET started_at = now() - interval '25 hours'`)
	last := one[uuid.UUID](f, `SELECT id FROM update_runs WHERE user_id IS NULL`)
	if _, err := f.s.Start(context.Background(), Start{Kind: KindFull, scheduled: true, last: last}); err != nil {
		t.Fatal(err)
	}
	f.endRuns()
	if _, err := f.s.Start(context.Background(), Start{Kind: KindFull, scheduled: true, last: last}); !errors.Is(err, errNotDue) {
		t.Errorf("the second server: %v", err)
	}
}

// TestNoHalfRun: a stop while a run is made leaves nothing of it.
func TestNoHalfRun(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for i := range 20 {
		f.work(title(i), "releasing", f.alice)
	}
	// The connection goes when the tasks are in and the items get theirs.
	f.exec(`CREATE FUNCTION die() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM pg_terminate_backend(pg_backend_pid()); RETURN NEW; END $$`)
	f.exec(`CREATE TRIGGER die BEFORE UPDATE ON update_run_items FOR EACH ROW EXECUTE FUNCTION die()`)
	if _, err := f.s.Start(context.Background(), Start{Kind: KindFull}); err == nil {
		t.Fatal("started")
	}
	if n := one[int](f, `SELECT (SELECT count(*) FROM update_runs) + (SELECT count(*) FROM update_run_items) + (SELECT count(*) FROM tasks)`); n != 0 {
		t.Fatalf("%d rows left", n)
	}
	f.exec(`DROP TRIGGER die ON update_run_items`)
	if c := CountsOf(f.everyone(KindFull)); c.Queued != 20 {
		t.Errorf("%+v", c)
	}
}

func TestPrune(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.work("A", "releasing", f.alice)
	old, week := f.own(f.alice, KindFull), f.own(f.bob, KindFull)
	f.endRuns()
	going := f.everyone(KindFull)
	f.exec(`UPDATE update_runs SET finished_at = now() - interval '31 days' WHERE id = $1`, old.ID)
	f.exec(`UPDATE update_runs SET user_id = $2, finished_at = now() - interval '8 days' WHERE id = $1`, week.ID, f.alice)
	f.exec(`INSERT INTO update_run_items (run_id, series_id, state) SELECT $1, id, 'done' FROM source_series`, week.ID)
	f.exec(`UPDATE update_runs SET started_at = now() - interval '40 days' WHERE id = $1`, going.ID)
	f.exec(`UPDATE update_runs SET done = 7 WHERE id = $1`, week.ID)
	runs, items, err := f.s.Prune(context.Background())
	if err != nil || runs != 1 || items != 2 {
		t.Fatalf("%d runs, %d items: %v", runs, items, err)
	}
	f.settle()
	if r := f.run(week.ID); r.Done != 7 {
		t.Errorf("the counts went with the items: %+v", r)
	}
	if n := len(f.items(going.ID)); n != 1 {
		t.Errorf("the going run has %d items", n)
	}
}
