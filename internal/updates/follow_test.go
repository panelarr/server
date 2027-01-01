// SPDX-License-Identifier: GPL-3.0-or-later

package updates

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/panelarr/server/internal/chapters"
	"github.com/panelarr/server/internal/events"
	"github.com/panelarr/server/internal/queue"
)

// TestRunFollowsItsChecks: each line tells how its check went, and the run ends
// with the last one.
func TestRunFollowsItsChecks(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	_, good := f.work("Good", "releasing", f.alice)
	_, bad := f.work("Bad", "releasing", f.alice)
	_, gone := f.work("Gone", "releasing", f.alice)
	f.check = func(_ context.Context, _ *queue.Task, series uuid.UUID) (int, error) {
		switch series {
		case bad:
			return 0, errBroken
		case gone:
			return 0, queue.Permanent(errors.New("not here"))
		}
		return 3, nil
	}
	mine := f.hub.Subscribe(events.Viewer{UserID: f.alice})
	admins := f.hub.Subscribe(events.Viewer{UserID: f.bob, Admin: true})
	r := f.own(f.alice, KindFull)
	if c := CountsOf(r); r.State != StateRunning || c.Total != 3 || c.Queued != 3 {
		t.Fatalf("at the start %+v", r)
	}
	f.start()
	f.eventually("the end", func() bool { return f.run(r.ID).State == StateFinished })
	r = f.run(r.ID)
	if c := CountsOf(r); c.Done != 1 || c.Failed != 2 || c.NewChapters != 3 || c.Total != 3 || r.FinishedAt == nil {
		t.Errorf("at the end %+v", r)
	}
	wantItem(t, "good", f.item(r.ID, good), "done 3 ")
	wantItem(t, "bad", f.item(r.ID, bad), "failed 0 broken")
	wantItem(t, "gone", f.item(r.ID, gone), "failed 0 not here")
	if n := f.checks(bad); n != chapters.UpdateAttempts {
		t.Errorf("%d tries", n)
	}
	// Its events are the owner's, not the admins'.
	f.eventually("the event", func() bool {
		for len(mine.C) > 0 {
			if e := <-mine.C; e.Type == "updates.run" && e.Data.(Event).State == StateFinished {
				return true
			}
		}
		return false
	})
	for len(admins.C) > 0 {
		if e := <-admins.C; e.Type == "updates.run" {
			t.Errorf("an admin got %+v", e.Data)
		}
	}
	// Somebody tries a failed check again: the run's line follows it.
	f.mu.Lock()
	f.check = nil
	f.mu.Unlock()
	if _, err := f.q.Retry(context.Background(), one[uuid.UUID](f, `SELECT id FROM tasks WHERE dedupe_key = 'update:' || $1::uuid`, bad)); err != nil {
		t.Fatal(err)
	}
	f.eventually("the retry", func() bool { return f.run(r.ID).Done == 2 })
	if r := f.run(r.ID); r.State != StateFinished || r.Failed != 1 {
		t.Errorf("after the retry %+v", r)
	}
}

// TestEventsOncePerSecond counts the events of a run whose checks end all the
// time.
func TestEventsOncePerSecond(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for i := range 60 {
		f.work(title(i), "releasing", f.alice)
	}
	f.check = func(context.Context, *queue.Task, uuid.UUID) (int, error) {
		time.Sleep(300 * time.Millisecond)
		return 0, nil
	}
	f.s.Every = time.Second
	sub := f.hub.Subscribe(events.Viewer{UserID: f.alice})
	f.start()
	begin := time.Now()
	r := f.own(f.alice, KindFull)
	f.eventually("the end", func() bool { return f.run(r.ID).State == StateFinished })
	time.Sleep(1200 * time.Millisecond)
	took, n := time.Since(begin), 0
	for len(sub.C) > 0 {
		if e := <-sub.C; e.Type == "updates.run" {
			n++
		}
	}
	if n < 2 || n > int(took/time.Second)+1 {
		t.Errorf("%d events in %v", n, took)
	}
}

// TestRestartInTheMiddle stops the server while checks run, and one just after
// a check stored what it found and before its task ended.
func TestRestartInTheMiddle(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	var all []uuid.UUID
	for i := range 6 {
		_, s := f.work(title(i), "releasing", f.alice)
		all = append(all, s)
	}
	stored := make(chan struct{}, 1)
	f.check = func(ctx context.Context, t *queue.Task, series uuid.UUID) (int, error) {
		switch series {
		case all[0]:
			return 5, nil
		case all[1]:
			// What the chapters package does in its transaction; then the stop.
			f.exec(`UPDATE update_run_items SET checked = true, new_chapters = 4 WHERE task_id = $1`, t.ID)
			stored <- struct{}{}
			<-ctx.Done()
			return 0, ctx.Err()
		}
		<-ctx.Done()
		return 0, ctx.Err()
	}
	r := f.own(f.alice, KindFull)
	stop := f.start()
	<-stored
	f.eventually("the first two", func() bool { return f.run(r.ID).Done == 2 })
	stop()

	f.newServer()
	f.mu.Lock()
	f.check = func(_ context.Context, _ *queue.Task, series uuid.UUID) (int, error) {
		if series == all[1] {
			return 0, nil // they are stored already
		}
		return 1, nil
	}
	f.mu.Unlock()
	f.start()
	f.eventually("the end", func() bool { return f.run(r.ID).State == StateFinished })
	if c := CountsOf(f.run(r.ID)); c.Done != 6 || c.NewChapters != 5+4+4 {
		t.Errorf("%+v\n%s", c, f.dump())
	}
	if n := f.checks(all[0]); n != 1 {
		t.Errorf("a finished check ran %d times", n)
	}
}

// TestRestingSourceDoesNotHoldARunOpen: what waits for a source that keeps
// failing is told, and checked once the source is back.
func TestRestingSourceDoesNotHoldARunOpen(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.q.Rest = queue.RestRule{After: 2, First: time.Hour, Longest: time.Hour}
	broken := true
	var down []uuid.UUID
	for i := range 12 {
		w, _ := f.work(title(i), "releasing", f.alice)
		down = append(down, f.series(w, "p:2"))
	}
	isDown := map[uuid.UUID]bool{}
	for _, s := range down {
		isDown[s] = true
	}
	f.check = func(_ context.Context, t *queue.Task, series uuid.UUID) (int, error) {
		f.mu.Lock()
		b := broken
		f.mu.Unlock()
		if b && isDown[series] {
			t.Answer(queue.NoAnswer)
			return 0, errBroken
		}
		return 1, nil
	}
	r := f.everyone(KindFull)
	f.exec(`UPDATE tasks SET run_after = now()`)
	f.start()
	f.eventually("the end", func() bool { return f.run(r.ID).State == StateFinished })
	if c := CountsOf(f.run(r.ID)); c.Done != 12 || c.Waiting != 12 || c.Failed != 0 {
		t.Fatalf("%+v", c)
	}
	if got := f.item(r.ID, down[0]); got != "waiting 0 broken" && got != "waiting 0 " {
		t.Errorf("a waiting line: %q", got)
	}
	// The next run takes the waiting checks over and isn't held open either.
	r2 := f.everyone(KindFull)
	f.exec(`UPDATE tasks SET run_after = now()`)
	f.eventually("the second end", func() bool { return f.run(r2.ID).State == StateFinished })
	if _, run := f.task(down[0]); run.UUID != r2.ID {
		t.Errorf("the check belongs to %v", run)
	}
	f.mu.Lock()
	broken = false
	f.mu.Unlock()
	f.q.TryNow(chapters.KindUpdateSeries, "source:p:2")
	f.eventually("the source's checks", func() bool { return f.run(r2.ID).Done == 24 && f.run(r.ID).Done == 24 })
	if a, b := f.run(r.ID), f.run(r2.ID); a.State != StateFinished || a.Waiting != 0 || a.NewChapters != 24 || b.NewChapters != 24 {
		t.Errorf("%+v\n%+v", a, b)
	}
}

// TestSharedChecksDontShow: a run for everyone looks the same when a person's
// own run counts on its checks, in its lines and its events.
func TestSharedChecksDontShow(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.q.Rest = queue.RestRule{After: 1, First: time.Hour, Longest: time.Hour}
	_, runs := f.work("Runs", "releasing", f.alice, f.bob)
	w, _ := f.work("Rests", "releasing", f.alice, f.bob)
	rests := f.series(w, "p:2")
	f.exec(`DELETE FROM source_series WHERE work_id = $1 AND source_id = 'p:1'`, w)
	in, out := make(chan struct{}, 9), make(chan struct{})
	f.check = func(_ context.Context, t *queue.Task, series uuid.UUID) (int, error) {
		if series == rests {
			t.Answer(queue.NoAnswer)
			return 0, errBroken
		}
		in <- struct{}{}
		<-out
		return 1, nil
	}
	admins := f.hub.Subscribe(events.Viewer{UserID: f.bob, Admin: true})
	f.own(f.alice, KindFull)
	stop := f.start()
	<-in // alice's check runs before the run for everyone begins
	// The rest is noted before the check is recorded as waiting.
	f.eventually("the check that waits", func() bool {
		st, _ := f.task(rests)
		return len(f.q.Rests()) == 1 && st == queue.StateQueued
	})
	all := f.everyone(KindFull)
	f.settle()
	if got := f.item(all.ID, rests); got[:7] != "waiting" {
		t.Errorf("the line that waits: %q", got)
	}
	// Alice asks again for what waits: a new run, over the same checks. None of
	// them begins before the look.
	if err := f.q.SetPaused(chapters.KindUpdateSeries, true); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE update_runs SET state = 'finished', finished_at = now() WHERE user_id = $1`, f.alice)
	before := CountsOf(f.run(all.ID))
	f.own(f.alice, KindFull)
	f.settle()
	if got := CountsOf(f.run(all.ID)); got != before {
		t.Errorf("counts %+v, were %+v", got, before)
	}
	if err := f.q.SetPaused(chapters.KindUpdateSeries, false); err != nil {
		t.Fatal(err)
	}
	close(out)
	f.eventually("the end", func() bool { return f.run(all.ID).State == StateFinished })
	if early := one[bool](f, `SELECT i.started_at < r.started_at FROM update_run_items i JOIN update_runs r ON r.id = i.run_id WHERE r.id = $1 AND i.series_id = $2`, all.ID, runs); early {
		t.Error("a line started before its run")
	}
	stop()
	for len(admins.C) > 0 {
		if e, ok := (<-admins.C).Data.(Event); ok && (e.RunID != all.ID || !e.Everyone || e.Counts.Total != 2) {
			t.Errorf("admins got %+v", e)
		}
	}
}

// TestPausedChecks: the run stays open and says so.
func TestPausedChecks(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.work("A", "releasing", f.alice)
	if err := f.q.SetPaused(chapters.KindUpdateSeries, true); err != nil {
		t.Fatal(err)
	}
	r := f.own(f.alice, KindFull)
	f.start()
	time.Sleep(200 * time.Millisecond)
	if r := f.run(r.ID); r.State != StateRunning || r.Queued != 1 || !f.s.Paused() {
		t.Errorf("%+v", r)
	}
	if err := f.q.SetPaused(chapters.KindUpdateSeries, false); err != nil {
		t.Fatal(err)
	}
	f.eventually("the end", func() bool { return f.run(r.ID).State == StateFinished })
}

// TestWorkGoneDuringARun: its line goes with it, and the run still ends.
func TestWorkGoneDuringARun(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	w, _ := f.work("A", "releasing", f.alice)
	r := f.own(f.alice, KindFull)
	f.exec(`DELETE FROM works WHERE id = $1`, w)
	f.settle()
	if r := f.run(r.ID); r.State != StateFinished || CountsOf(r).Total != 0 {
		t.Errorf("%+v", r)
	}
}
