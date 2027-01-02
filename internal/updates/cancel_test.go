// SPDX-License-Identifier: GPL-3.0-or-later

package updates

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/panelarr/server/internal/chapters"
	"github.com/panelarr/server/internal/queue"
	"github.com/panelarr/server/internal/store/db"
)

func (f *fixture) cancel(v uuid.UUID, id uuid.UUID) db.UpdateRun {
	f.t.Helper()
	r, err := f.s.Cancel(context.Background(), Viewer{UserID: v, Admin: v == uuid.Nil}, id)
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

// TestCancelledRunKeepsTheSchedule: it doesn't start again at once.
func TestCancelledRunKeepsTheSchedule(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.work("A", "releasing", f.alice)
	f.look()
	run, _ := f.s.Active(context.Background(), uuid.Nil)
	f.cancel(uuid.Nil, run.ID)
	f.look()
	f.wantHistory("after the cancel", "full cancelled schedule", "reading skipped schedule")
	f.at(23.9)
	next, err := f.s.Next(context.Background())
	if err != nil || next.Full.Sub(run.StartedAt) != 24*time.Hour {
		t.Fatalf("next %v %v", next.Full, err)
	}
	f.exec(`UPDATE settings SET value = jsonb_set(value, '{reading,enabled}', 'false')`)
	f.at(24.1)
	f.look()
	if a, _ := f.s.Active(context.Background(), uuid.Nil); a == nil || a.Kind != KindFull {
		t.Fatalf("a day later: %v", f.history())
	}
}

// TestCancelDropsQueuedChecks, and lets the running one finish.
func TestCancelDropsQueuedChecks(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for i := range 20 {
		f.work(title(i), "releasing", f.alice)
	}
	g := f.gate()
	f.q.Workers = 2
	r := f.own(f.alice, KindFull)
	f.start()
	a, b := g.entered(t), g.entered(t)
	got := f.cancel(f.alice, r.ID)
	if c := CountsOf(got); got.State != StateCancelled || c.Cancelled != 18 || c.Checking != 2 || got.FinishedAt == nil {
		t.Fatalf("after the cancel %+v", got)
	}
	if n := one[int](f, `SELECT count(*) FROM tasks WHERE state = 'queued'`); n != 0 {
		t.Errorf("%d checks still queued", n)
	}
	if _, err := f.s.Cancel(context.Background(), Viewer{UserID: f.alice}, r.ID); !errors.Is(err, ErrNotRunning) {
		t.Errorf("a second cancel: %v", err)
	}
	// One keeps its result; the other fails and isn't tried again.
	g.open <- nil
	g.open <- errBroken
	f.eventually("the running ones", func() bool { return f.run(r.ID).Checking == 0 })
	time.Sleep(100 * time.Millisecond)
	if c := CountsOf(f.run(r.ID)); c.Done != 1 || c.Failed != 1 || c.Cancelled != 18 || c.NewChapters != 2 {
		t.Errorf("at the end %+v", c)
	}
	if f.checks(a) != 1 || f.checks(b) != 1 {
		t.Errorf("checked %d and %d times", f.checks(a), f.checks(b))
	}
	if n := one[int](f, `SELECT count(*) FROM tasks WHERE state = 'failed' AND last_error = 'broken'`); n != 1 {
		t.Errorf("%d failed checks", n)
	}
	// The next run is an ordinary one again.
	f.mu.Lock()
	f.check = nil
	f.mu.Unlock()
	r = f.own(f.alice, KindFull)
	f.eventually("the next run", func() bool { return f.run(r.ID).State == StateFinished })
	if c := CountsOf(f.run(r.ID)); c.Done != 20 {
		t.Errorf("the next run %+v", c)
	}
}

// TestCancelledCheckFailsAtRest: a failure that starts a rest or falls into
// one doesn't leave the check waiting either.
func TestCancelledCheckFailsAtRest(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.q.Rest = queue.RestRule{After: 1, First: time.Millisecond, Longest: time.Millisecond}
	_, s := f.work("A", "releasing", f.alice)
	in, out := make(chan struct{}, 9), make(chan struct{})
	f.check = func(_ context.Context, t *queue.Task, _ uuid.UUID) (int, error) {
		in <- struct{}{}
		<-out
		t.Answer(queue.NoAnswer)
		return 0, errBroken
	}
	r := f.own(f.alice, KindFull)
	f.start()
	<-in
	f.cancel(f.alice, r.ID)
	close(out)
	f.eventually("the failure", func() bool { return f.run(r.ID).Failed == 1 })
	time.Sleep(100 * time.Millisecond)
	if st, _ := f.task(s); st != queue.StateFailed || f.checks(s) != 1 {
		t.Errorf("%s after %d checks", st, f.checks(s))
	}
}

// TestCancelledCheckCutOff: a check that a restart cut off after the cancel
// still finishes, once.
func TestCancelledCheckCutOff(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	_, s := f.work("A", "releasing", f.alice)
	g := f.gate()
	r := f.own(f.alice, KindFull)
	stop := f.start()
	g.entered(t)
	f.cancel(f.alice, r.ID)
	stop()
	// A claim under way at the stop may take the check once more and hand it
	// over already cancelled (see Queue.claim). Only what the next server
	// checks is counted.
	before := f.checks(s)
	f.newServer()
	f.settle()
	wantItem(t, "after the stop", f.item(r.ID, s)[:8], "checking")
	f.mu.Lock()
	f.check = func(context.Context, *queue.Task, uuid.UUID) (int, error) { return 0, errBroken }
	f.mu.Unlock()
	f.start()
	f.eventually("the failure", func() bool { return f.run(r.ID).Failed == 1 })
	if st, _ := f.task(s); st != queue.StateFailed || f.checks(s)-before != 1 {
		t.Errorf("%s after %d checks", st, f.checks(s)-before)
	}
}

// TestWhatSurvivesACancel: checks that aren't only the run's.
func TestWhatSurvivesACancel(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	add := func(name string) uuid.UUID { _, s := f.work(name, "releasing", f.alice, f.bob); return s }
	plain, askedBefore, askedAfter := add("plain"), add("asked before"), add("asked after")
	firstBefore, firstAfter, retried := add("first before"), add("first after"), add("retried")

	f.ask(askedBefore, 20, false)
	f.ask(firstBefore, -5, true)
	r := f.own(f.alice, KindFull)
	f.ask(askedAfter, 20, false)
	f.ask(firstAfter, 15, true)
	// It failed for good, and somebody tries it again.
	id := one[uuid.UUID](f, `UPDATE tasks SET state = 'failed', finished_at = now() WHERE dedupe_key = 'update:' || $1::uuid RETURNING id`, retried)
	f.settle()
	if _, err := f.q.Retry(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	c := CountsOf(f.cancel(f.alice, r.ID))
	if c.Total != 6 || c.Checking+c.Queued+c.Waiting != 0 {
		t.Errorf("%+v", c)
	}
	for name, s := range map[string]uuid.UUID{"asked before": askedBefore, "asked after": askedAfter, "first before": firstBefore, "first after": firstAfter, "retried": retried} {
		if st, run := f.task(s); st != queue.StateQueued || run.Valid {
			t.Errorf("%s: %s of run %v", name, st, run)
		}
	}
	if st, _ := f.task(plain); st != queue.StateCancelled {
		t.Errorf("plain: %s", st)
	}
	// They run, and the cancelled run stays as it was.
	f.start()
	f.eventually("the others", func() bool { return one[int](f, `SELECT count(*) FROM tasks WHERE state = 'succeeded'`) == 5 })
	f.settle()
	if got := CountsOf(f.run(r.ID)); got != c || f.checks(plain) != 0 {
		t.Errorf("%+v, was %+v", got, c)
	}
}

// TestAskedWhileItRuns: a person asks for a series whose check is running, and
// the run is cancelled: the check is done again, also when it fails first.
func TestAskedWhileItRuns(t *testing.T) {
	t.Parallel()
	for _, askFirst := range []bool{true, false} {
		f := newFixture(t)
		_, s := f.work("A", "releasing", f.alice)
		g := f.gate()
		r := f.own(f.alice, KindFull)
		stop := f.start()
		g.entered(t)
		if askFirst {
			f.ask(s, 20, false)
			f.cancel(f.alice, r.ID)
		} else {
			f.cancel(f.alice, r.ID)
			f.ask(s, 20, false)
		}
		g.open <- errBroken
		g.entered(t)
		g.open <- nil
		f.eventually("the check", func() bool { st, _ := f.task(s); return st == queue.StateSucceeded })
		if n := f.checks(s); n < 2 {
			t.Errorf("%d checks", n)
		}
		stop()
	}
}

// TestSharedCheckPassesOn: a check two runs need goes on for the other one.
func TestSharedCheckPassesOn(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	_, both := f.work("Both", "releasing", f.alice, f.bob)
	_, alices := f.work("Alice's", "releasing", f.alice)
	a := f.own(f.alice, KindFull)
	b := f.own(f.bob, KindFull)
	all := f.everyone(KindFull)
	if n := one[int](f, `SELECT count(*) FROM tasks`); n != 2 {
		t.Fatalf("%d checks", n)
	}
	f.cancel(f.alice, a.ID)
	if st, run := f.task(both); st != queue.StateQueued || run.UUID != b.ID {
		t.Fatalf("both: %s of %v", st, run)
	}
	if st, run := f.task(alices); st != queue.StateQueued || run.UUID != all.ID {
		t.Fatalf("alice's: %s of %v", st, run)
	}
	if p := one[int](f, `SELECT priority FROM tasks WHERE dedupe_key = 'update:' || $1::uuid`, alices); p != everyonePriority {
		t.Errorf("it goes on at priority %d", p)
	}
	f.cancel(uuid.Nil, all.ID)
	if st, _ := f.task(alices); st != queue.StateCancelled {
		t.Errorf("alice's after both cancels: %s", st)
	}
	f.start()
	f.eventually("bob's run", func() bool { return f.run(b.ID).State == StateFinished })
	wantItem(t, "bob's line", f.item(b.ID, both), "done 0 ")
	wantItem(t, "alice's line", f.item(a.ID, both), "cancelled 0 ")
}

// TestRunningSharedCheckIsRetriedForTheOther: also one that runs at the cancel.
func TestRunningSharedCheckIsRetriedForTheOther(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	_, s := f.work("Both", "releasing", f.alice, f.bob)
	g := f.gate()
	a, b := f.own(f.alice, KindFull), f.own(f.bob, KindFull)
	f.start()
	g.entered(t)
	f.cancel(f.alice, a.ID)
	g.open <- errBroken
	g.entered(t)
	g.open <- nil
	f.eventually("bob's run", func() bool { return f.run(b.ID).State == StateFinished })
	wantItem(t, "bob's line", f.item(b.ID, s), "done 2 ")
	if n := f.checks(s); n != 2 {
		t.Errorf("%d checks", n)
	}
}

// TestNewRunTakesARunningCheckOver: after a cancel, a new run counts on the
// check that is still running, which is then tried again as usual.
func TestNewRunTakesARunningCheckOver(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	_, s := f.work("A", "releasing", f.alice)
	g := f.gate()
	r := f.own(f.alice, KindFull)
	f.start()
	g.entered(t)
	f.cancel(f.alice, r.ID)
	r2 := f.own(f.alice, KindFull)
	g.open <- errBroken
	g.entered(t)
	g.open <- nil
	f.eventually("the new run", func() bool { return f.run(r2.ID).State == StateFinished })
	wantItem(t, "its line", f.item(r2.ID, s), "done 2 ")
}

// TestCancelKeepsWhatAFinishedRunWaitsFor: a person's own run takes over the
// checks a finished run for everyone still waits for, and cancelling it leaves
// them to that run.
func TestCancelKeepsWhatAFinishedRunWaitsFor(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	rest := queue.RestRule{After: 1, First: time.Hour, Longest: time.Hour}
	f.q.Rest = rest
	_, shared := f.work("Alice's too", "releasing", f.alice, f.bob)
	_, others := f.work("Bob's", "releasing", f.bob)
	f.check = func(_ context.Context, t *queue.Task, _ uuid.UUID) (int, error) {
		t.Answer(queue.NoAnswer)
		return 0, errBroken
	}
	all := f.everyone(KindFull)
	f.exec(`UPDATE tasks SET run_after = now()`)
	stop := f.start()
	f.eventually("the end", func() bool { return f.run(all.ID).State == StateFinished })
	if c := CountsOf(f.run(all.ID)); c.Waiting != 2 {
		t.Fatalf("%+v", c)
	}
	if err := f.q.SetPaused(chapters.KindUpdateSeries, true); err != nil {
		t.Fatal(err)
	}
	own := f.own(f.alice, KindFull)
	f.cancel(f.alice, own.ID)
	f.settle()
	wantItem(t, "the shared line", f.item(all.ID, shared)[:7], "waiting")
	if st, run := f.task(shared); st != queue.StateQueued || run.UUID != all.ID {
		t.Errorf("the check: %s of %v", st, run)
	}
	if p := one[int](f, `SELECT priority FROM tasks WHERE dedupe_key = 'update:' || $1::uuid`, shared); p != everyonePriority {
		t.Errorf("it goes on at priority %d", p)
	}

	// A look at lines that stand still writes nothing: not even a row lock.
	const rows = `SELECT string_agg(xmin::text || ' ' || xmax::text, ',' ORDER BY series_id) FROM update_run_items`
	before := one[string](f, rows)
	f.settle()
	if after := one[string](f, rows); after != before {
		t.Errorf("rows were written: %s, were %s", after, before)
	}

	// A restart forgets the rest. The finished run still waits.
	stop()
	f.newServer()
	f.settle()
	for _, series := range []uuid.UUID{shared, others} {
		wantItem(t, "after a restart", f.item(all.ID, series)[:7], "waiting")
	}
	if c := CountsOf(f.run(all.ID)); c.Waiting != 2 || c.Queued != 0 || c.Cancelled != 0 {
		t.Errorf("after a restart %+v", c)
	}
	f.mu.Lock()
	f.check = nil
	f.mu.Unlock()
	f.start()
	f.eventually("the checks", func() bool { return f.run(all.ID).Done == 2 })
}

// TestCancelLeavesWhatIsChecked: a run that has its result for a series
// doesn't count on the check any more.
func TestCancelLeavesWhatIsChecked(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.q.Backoff = func(int32) time.Duration { return time.Hour }
	_, both := f.work("Both", "releasing", f.alice, f.bob)
	f.work("Alice's", "releasing", f.alice)
	f.work("Bob's", "releasing", f.bob)
	f.check = func(ctx context.Context, t *queue.Task, series uuid.UUID) (int, error) {
		if series == both {
			// It stores what it found, and fails afterwards.
			if err := f.st.RecordUpdateResult(ctx, db.RecordUpdateResultParams{TaskID: uuid.NullUUID{UUID: t.ID, Valid: true}}); err != nil {
				return 0, err
			}
		}
		return 0, errBroken
	}
	a, b := f.own(f.alice, KindFull), f.own(f.bob, KindFull)
	f.start()
	f.eventually("the first tries", func() bool {
		return one[int](f, `SELECT count(*) FROM tasks WHERE state = 'queued' AND attempts = 1`) == 3
	})
	f.cancel(f.alice, a.ID)
	if st, run := f.task(both); st != queue.StateCancelled {
		t.Errorf("the check: %s of %v", st, run)
	}
	wantItem(t, "bob's line", f.item(b.ID, both), "done 0 ")
}

// TestAskedAfterACutOff: somebody asks for a series whose check a restart cut
// off after the cancel. It has its tries again.
func TestAskedAfterACutOff(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	_, s := f.work("A", "releasing", f.alice)
	g := f.gate()
	r := f.own(f.alice, KindFull)
	stop := f.start()
	g.entered(t)
	f.cancel(f.alice, r.ID)
	stop()
	before := f.checks(s) // see TestCancelledCheckCutOff
	f.newServer()
	f.ask(s, 20, false)
	f.mu.Lock()
	f.check = func(context.Context, *queue.Task, uuid.UUID) (int, error) { return 0, errBroken }
	f.mu.Unlock()
	f.start()
	f.eventually("the failure", func() bool { st, _ := f.task(s); return st == queue.StateFailed })
	// All of its tries, after the one that was cut off.
	if n := f.checks(s) - before; n != chapters.UpdateAttempts {
		t.Errorf("%d checks", n)
	}
}

// TestStartAfterADeadlock: something else holds one of the checks a new run
// counts on and then wants another. The run is made at the next try.
func TestStartAfterADeadlock(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for _, name := range []string{"A", "B"} {
		_, s := f.work(name, "releasing", f.alice)
		f.ask(s, 20, false)
	}
	ids := one[[]uuid.UUID](f, `SELECT array_agg(id ORDER BY id) FROM tasks`)
	ctx := context.Background()
	tx, err := f.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	const lock = `SELECT 1 FROM tasks WHERE id = $1 FOR UPDATE`
	if _, err := tx.Exec(ctx, lock, ids[1]); err != nil {
		t.Fatal(err)
	}
	started := make(chan error, 1)
	go func() {
		_, err := f.s.Start(ctx, Start{Kind: KindFull})
		started <- err
	}()
	// It holds the first check and waits for the second.
	f.eventually("the start to wait", func() bool {
		return one[int](f, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`) > 0
	})
	// Postgres ends the one that has waited longer: the start.
	if _, err := tx.Exec(ctx, lock, ids[0]); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-started; err != nil {
		t.Fatal(err)
	}
}

// TestCancelLocksChecksInIDOrder: as everything that locks several tasks, or a
// cancel could deadlock with a join or a person asking for a work.
func TestCancelLocksChecksInIDOrder(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for _, name := range []string{"A", "B"} {
		f.work(name, "releasing", f.alice)
	}
	run := f.own(f.alice, KindFull)
	// The one the cancel would meet first, being first in the table, gets the
	// higher ID.
	first, second := one[uuid.UUID](f, `SELECT id FROM tasks ORDER BY ctid LIMIT 1`), one[uuid.UUID](f, `SELECT id FROM tasks ORDER BY ctid DESC LIMIT 1`)
	low := uuid.MustParse("00000000-0000-4000-8000-000000000001")
	high := uuid.MustParse("ffffffff-ffff-4fff-bfff-ffffffffffff")
	for _, c := range [][2]uuid.UUID{{first, high}, {second, low}} {
		series := one[uuid.UUID](f, `SELECT series_id FROM update_run_items WHERE task_id = $1`, c[0])
		// The item lets go of the check while its ID changes.
		f.exec(`UPDATE update_run_items SET task_id = NULL WHERE series_id = $1`, series)
		f.exec(`UPDATE tasks SET id = $2 WHERE id = $1`, c[0], c[1])
		f.exec(`UPDATE update_run_items SET task_id = $2 WHERE series_id = $1`, series, c[1])
	}
	ctx := context.Background()
	tx, err := f.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	const lock = `SELECT 1 FROM tasks WHERE id = $1 FOR UPDATE`
	if _, err := tx.Exec(ctx, lock, low); err != nil {
		t.Fatal(err)
	}
	cancelled := make(chan error, 1)
	go func() {
		_, err := f.s.Cancel(ctx, Viewer{UserID: f.alice}, run.ID)
		cancelled <- err
	}()
	f.eventually("the cancel to wait", func() bool {
		return one[int](f, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`) > 0
	})
	if _, err := tx.Exec(ctx, lock+` NOWAIT`, high); err != nil {
		t.Errorf("the check with the higher ID was locked first: %v", err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-cancelled; err != nil {
		t.Fatal(err)
	}
}

// TestWhoMaySeeARun, and so cancel it.
func TestWhoMaySeeARun(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.work("A", "releasing", f.alice, f.bob)
	alices, all := f.own(f.alice, KindReading), f.everyone(KindFull)
	for _, c := range []struct {
		name string
		v    Viewer
		run  uuid.UUID
		ok   bool
	}{
		{"alice, hers", Viewer{UserID: f.alice}, alices.ID, true},
		{"bob, alice's", Viewer{UserID: f.bob}, alices.ID, false},
		{"an admin, alice's", Viewer{UserID: f.bob, Admin: true}, alices.ID, false},
		{"alice, everyone's", Viewer{UserID: f.alice}, all.ID, false},
		{"an admin, everyone's", Viewer{UserID: f.bob, Admin: true}, all.ID, true},
		{"an admin, none", Viewer{UserID: f.bob, Admin: true}, uuid.New(), false},
	} {
		if _, err := f.s.Get(context.Background(), c.v, c.run); (err == nil) != c.ok || (err != nil && !errors.Is(err, ErrNotFound)) {
			t.Errorf("%s: %v", c.name, err)
		}
		if !c.ok {
			if _, err := f.s.Cancel(context.Background(), c.v, c.run); !errors.Is(err, ErrNotFound) {
				t.Errorf("cancel, %s: %v", c.name, err)
			}
		}
	}
}
