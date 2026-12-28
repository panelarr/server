// SPDX-License-Identifier: GPL-3.0-or-later

package queue_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/panelarr/server/internal/limits"
	"github.com/panelarr/server/internal/queue"
)

// freeSlots is how many slots of key can be taken now.
func freeSlots(key *limits.Key) int {
	n := 0
	for n < 100 && key.TryAcquire() {
		n++
	}
	for range n {
		key.ReleaseQueued()
	}
	return n
}

// downloads is a kind whose tasks give their slot back at once and then run
// until end gets a value.
type downloads struct {
	running, most atomic.Int32
	end           chan struct{}
}

func registerDownloads(f *fixture, places int) *downloads {
	d := &downloads{end: make(chan struct{})}
	f.q.Register("demo.download", queue.Kind{Concurrency: places, Handler: func(ctx context.Context, task *queue.Task) (any, error) {
		n := d.running.Add(1)
		defer d.running.Add(-1)
		for most := d.most.Load(); n > most && !d.most.CompareAndSwap(most, n); most = d.most.Load() {
		}
		task.ReleaseSlot()
		select {
		case <-d.end:
		case <-ctx.Done():
		}
		return nil, ctx.Err()
	}})
	return d
}

// While tasks run that gave their slots back, people have the slots at once.
// No more of the source's tasks run than it has slots, of whatever kind, and
// its long backlog doesn't hold up others.
func TestReleasedSlotServesPeople(t *testing.T) {
	t.Parallel()
	for name, slots := range map[string]int32{"one slot": 1, "two slots": 2} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			f := newFixture(t)
			f.q.Poll = time.Hour // only wake-ups
			f.q.Workers = int(slots) + 1
			f.limits.Set("source:a", limits.Limit{Concurrency: int(slots)})
			key := f.limits.For("source:a")
			d := registerDownloads(f, 4)
			f.q.Register("demo.check", queue.Kind{Handler: func(context.Context, *queue.Task) (any, error) { return nil, nil }})
			insertWaiting(t, f, "demo.download", "source:a", 1000)
			f.start(t)
			until(t, "the first tasks", func() bool { return d.running.Load() == slots })
			for range slots {
				if err := key.Acquire(ctx, limits.Person); err != nil {
					t.Fatal(err)
				}
			}
			own, _, err := f.q.Enqueue(ctx, queue.NewTask{Kind: "demo.check", LimitKey: "source:a", Priority: 5})
			if err != nil {
				t.Fatal(err)
			}
			for range slots {
				key.Release()
			}
			// The one worker left does what others have behind the backlog.
			for _, k := range []string{"source:b", ""} {
				task, _, err := f.q.Enqueue(ctx, queue.NewTask{Kind: "demo.check", LimitKey: k, Priority: -5})
				if err != nil {
					t.Fatal(err)
				}
				waitState(t, f.st, task.ID, queue.StateSucceeded)
			}
			waitState(t, f.st, own.ID, queue.StateQueued)
			for range 5 {
				d.end <- struct{}{}
				until(t, "the next task", func() bool { return d.running.Load() == slots })
			}
			waitState(t, f.st, own.ID, queue.StateSucceeded)
			if n := d.most.Load(); n != slots {
				t.Errorf("%d at once, want %d", n, slots)
			}
		})
	}
}

// Where a source runs as many tasks as it may, the next ones wait without
// taking a worker or a place from others, also when people hold its slots.
func TestTasksAtTheirCapDoNotWaitForSlot(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	f := newFixture(t)
	f.q.Poll = time.Hour // only wake-ups
	f.q.Workers = 2
	f.limits.Set("source:a", limits.Limit{Concurrency: 1})
	key := f.limits.For("source:a")
	d := registerDownloads(f, 2)
	insertWaiting(t, f, "demo.download", "source:a", 1000)
	f.start(t)
	until(t, "the first task", func() bool { return d.running.Load() == 1 })

	if err := key.Acquire(ctx, limits.Person); err != nil {
		t.Fatal(err)
	}
	// The other source's task takes the second place and the last worker.
	if _, _, err := f.q.Enqueue(ctx, queue.NewTask{Kind: "demo.download", LimitKey: "source:b", Priority: -5}); err != nil {
		t.Fatal(err)
	}
	until(t, "the other source's task", func() bool { return d.running.Load() == 2 })
	key.Release()
}

// However a task ends, its slot is given back once: with one more, too many
// tasks would run at the source, and with one less, none.
func TestSlotGivenBackOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const key = "source:a"
	for _, early := range []bool{false, true} {
		for name, c := range map[string]struct {
			end   func(ctx context.Context) error
			do    func(t *testing.T, f *fixture, id [16]byte)
			state string
		}{
			"done":   {state: queue.StateSucceeded},
			"failed": {end: func(context.Context) error { return queue.Permanent(errors.New("no")) }, state: queue.StateFailed},
			"panic":  {end: func(context.Context) error { panic("oh") }, state: queue.StateFailed},
			"cancelled": {
				end: func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() },
				do: func(t *testing.T, f *fixture, id [16]byte) {
					t.Helper()
					if _, err := f.q.Cancel(ctx, id); err != nil {
						t.Error(err)
					}
				}, state: queue.StateCancelled,
			},
			"server stopped": {
				end:   func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() },
				do:    func(_ *testing.T, f *fixture, _ [16]byte) { f.stop() },
				state: queue.StateQueued,
			},
		} {
			if early {
				name += ", released before"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				f := newFixture(t)
				f.limits.Set(key, limits.Limit{Concurrency: 2})
				reached := make(chan struct{}, 1)
				f.q.Register("demo.download", queue.Kind{Handler: func(ctx context.Context, task *queue.Task) (any, error) {
					if early {
						task.ReleaseSlot()
						task.ReleaseSlot()
						if n := freeSlots(f.limits.For(key)); n != 2 {
							t.Errorf("%d free slots after the release, want 2", n)
						}
					}
					reached <- struct{}{}
					if c.end != nil {
						return nil, c.end(ctx)
					}
					return nil, nil
				}})
				task, _, err := f.q.Enqueue(ctx, queue.NewTask{Kind: "demo.download", LimitKey: key})
				if err != nil {
					t.Fatal(err)
				}
				f.start(t)
				<-reached
				if c.do != nil {
					c.do(t, f, task.ID)
				}
				waitState(t, f.st, task.ID, c.state)
				if n := freeSlots(f.limits.For(key)); n != 2 {
					t.Errorf("%d free slots at the end, want 2", n)
				}
			})
		}
	}
}

// A task whose lease was lost, so that it is due again while it still runs,
// doesn't run beside itself at a source with one slot, and its slot comes
// back once.
func TestReleasedSlotWithLostLease(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	f.limits.Set("source:a", limits.Limit{Concurrency: 1})
	d := registerDownloads(f, 4)
	task, _, err := f.q.Enqueue(ctx, queue.NewTask{Kind: "demo.download", LimitKey: "source:a"})
	if err != nil {
		t.Fatal(err)
	}
	f.start(t)
	until(t, "the task", func() bool { return d.running.Load() == 1 })
	if _, err := f.st.Pool.Exec(ctx, "UPDATE tasks SET state = 'queued', lease_until = NULL WHERE id = $1", task.ID); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond) // several claims
	d.end <- struct{}{}
	until(t, "its end", func() bool { return d.running.Load() == 0 || d.most.Load() > 1 })
	if n := d.most.Load(); n != 1 {
		t.Errorf("%d at once", n)
	}
	f.stop()
	if n := freeSlots(f.limits.For("source:a")); n != 1 {
		t.Errorf("%d free slots, want 1", n)
	}
}

// The next attempt of a task that gave its slot back has a slot again, also
// where the source has only one and other tasks and people want it.
func TestRetryAfterReleaseTakesSlotAgain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	f.limits.Set("source:a", limits.Limit{Concurrency: 1})
	key := f.limits.For("source:a")
	callSteadily(t, key, 1, limits.Person)
	f.q.Register("demo.download", queue.Kind{Concurrency: 4, Handler: func(_ context.Context, task *queue.Task) (any, error) {
		if key.TryAcquire() {
			t.Error("the task runs without the slot")
			key.ReleaseQueued()
		}
		task.ReleaseSlot()
		if task.Attempts < 3 {
			return nil, errors.New("not yet")
		}
		return nil, nil
	}})
	for range 5 {
		if _, _, err := f.q.Enqueue(ctx, queue.NewTask{Kind: "demo.download", LimitKey: "source:a"}); err != nil {
			t.Fatal(err)
		}
	}
	f.start(t)
	until(t, "all tasks", func() bool {
		var left int
		if err := f.st.Pool.QueryRow(ctx, "SELECT count(*) FROM tasks WHERE state <> 'succeeded'").Scan(&left); err != nil {
			t.Error(err)
			return true
		}
		return left == 0
	})
}

// Giving a slot back wakes the queue: a task that is due takes a free slot of
// the source without waiting for the next poll.
func TestReleaseSlotWakesQueue(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.q.Poll = time.Hour // only wake-ups
	f.limits.Set("source:a", limits.Limit{Concurrency: 2})
	release, started := make(chan struct{}), make(chan struct{}, 2)
	f.q.Register("demo.download", queue.Kind{Handler: func(ctx context.Context, task *queue.Task) (any, error) {
		started <- struct{}{}
		select {
		case <-release:
			task.ReleaseSlot()
		case <-ctx.Done():
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}})
	next := func(what string) {
		t.Helper()
		select {
		case <-started:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out: " + what)
		}
	}
	insertWaiting(t, f, "demo.download", "source:a", 1)
	f.start(t)
	next("the first task")
	// Due without a wake-up of its own.
	insertWaiting(t, f, "demo.download", "source:a", 1)
	release <- struct{}{}
	next("the second task")
}
