// SPDX-License-Identifier: GPL-3.0-or-later

package queue_test

import (
	"context"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/panelarr/server/internal/limits"
	"github.com/panelarr/server/internal/queue"
)

// until polls for ok.
func until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !ok(); runtime.Gosched() {
		if time.Now().After(deadline) {
			t.Error("timed out: " + what)
			return
		}
	}
}

// Callers who keep waiting for a source's slots, one always in line, don't
// keep its queued work from running.
func TestSteadyWaitingDoesNotShutOutTasks(t *testing.T) {
	t.Parallel()
	for name, slots := range map[string]int{"one slot": 1, "two slots": 2} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.limits.Set("source:a", limits.Limit{Concurrency: slots})
			key := f.limits.For("source:a")
			ctx, stop := context.WithCancel(context.Background())
			done := make(chan struct{})
			// One more caller than there are slots: each keeps its slot until
			// another waits for one, so none is ever just free.
			for range slots + 1 {
				go func() {
					defer func() { done <- struct{}{} }()
					for key.Acquire(ctx) == nil {
						for key.Waiting() == 0 && ctx.Err() == nil {
							time.Sleep(time.Millisecond)
						}
						key.Release()
					}
				}()
			}
			t.Cleanup(func() {
				stop()
				for range slots + 1 {
					<-done
				}
			})
			until(t, "the callers to line up", func() bool { return key.Waiting() > 0 })

			f.q.Register("demo.check", queue.Kind{Handler: func(context.Context, *queue.Task) (any, error) { return nil, nil }})
			f.start(t)
			task, _, err := f.q.Enqueue(ctx, queue.NewTask{Kind: "demo.check", LimitKey: "source:a"})
			if err != nil {
				t.Fatal(err)
			}
			waitState(t, f.st, task.ID, queue.StateSucceeded)
		})
	}
}

// A long line of due work doesn't shut out those who wait for a slot: they
// take turns.
func TestLongBacklogDoesNotShutOutWaiting(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	f := newFixture(t)
	f.limits.Set("source:a", limits.Limit{Concurrency: 1})
	key := f.limits.For("source:a")
	var started atomic.Int32
	step := make(chan struct{})
	f.q.Register("demo.download", queue.Kind{Handler: func(ctx context.Context, _ *queue.Task) (any, error) {
		started.Add(1)
		select {
		case <-step:
		case <-ctx.Done():
		}
		return nil, ctx.Err()
	}})
	insertWaiting(t, f, "demo.download", "source:a", 100)
	f.start(t)
	until(t, "the first task", func() bool { return started.Load() == 1 })

	for turn := range int32(3) {
		got := make(chan error, 1)
		go func() { got <- key.Acquire(ctx) }()
		until(t, "a caller in line", func() bool { return key.Waiting() == 1 })
		step <- struct{}{} // the running task ends
		if err := <-got; err != nil {
			t.Fatalf("turn %d: %v", turn, err)
		}
		if n := started.Load(); n != turn+1 {
			t.Fatalf("turn %d: %d tasks started", turn, n)
		}
		key.Release()
		until(t, "the next task", func() bool { return started.Load() == turn+2 })
	}
}
