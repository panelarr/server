// SPDX-License-Identifier: GPL-3.0-or-later

package queue_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/panelarr/server/internal/queue"
)

type againPayload struct {
	N     int  `json:"n,omitempty"`
	Force bool `json:"force,omitempty"`
}

// TestAgainWhileRunning: asking with Again while the task runs makes it run
// once more after it ends, however it ends unless cancelled, and no more
// than once however often it is asked.
func TestAgainWhileRunning(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		first    error // how the held run ends
		cancel   bool
		again    bool
		runs     int32
		state    string
		attempts int32 // of the last run
	}{
		"succeeds":           {again: true, runs: 2, state: queue.StateSucceeded, attempts: 1},
		"fails for good":     {first: queue.Permanent(errors.New("bad")), again: true, runs: 2, state: queue.StateSucceeded, attempts: 1},
		"is retried at once": {first: errors.New("not yet"), again: true, runs: 2, state: queue.StateSucceeded, attempts: 2},
		"is cancelled":       {first: context.Canceled, cancel: true, again: true, runs: 1, state: queue.StateCancelled, attempts: 1},
		"asked without":      {runs: 1, state: queue.StateSucceeded, attempts: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			// A retry that sat out its back-off would never end the test.
			f.q.Backoff = func(int32) time.Duration { return time.Hour }
			var runs atomic.Int32
			var last atomic.Value
			started, release := make(chan struct{}, 10), make(chan struct{})
			f.q.Register("demo.held", queue.Kind{Handler: func(_ context.Context, task *queue.Task) (any, error) {
				last.Store(string(task.Payload))
				started <- struct{}{}
				if runs.Add(1) == 1 {
					<-release
					return nil, c.first
				}
				return nil, nil
			}})
			ctx := context.Background()
			task, _, err := f.q.Enqueue(ctx, queue.NewTask{Kind: "demo.held", DedupeKey: "k", Payload: againPayload{N: 1}})
			if err != nil {
				t.Fatal(err)
			}
			f.start(t)
			let := func() { close(release) }
			t.Cleanup(func() {
				if let != nil {
					let()
				}
			})
			<-started
			for range 3 {
				got, created, err := f.q.Enqueue(ctx, queue.NewTask{
					Kind: "demo.held", DedupeKey: "k", Payload: againPayload{Force: true}, Priority: 7, Again: c.again,
				})
				if err != nil || created || got.ID != task.ID {
					t.Fatalf("asked again: %v %v %v", err, created, got.ID)
				}
			}
			if c.cancel {
				if _, err := f.q.Cancel(ctx, task.ID); err != nil {
					t.Fatal(err)
				}
			}
			let()
			let = nil
			if c.runs == 2 {
				<-started
			}
			done := waitState(t, f.st, task.ID, c.state)
			if runs.Load() != c.runs || done.Attempts != c.attempts || done.FinishedAt == nil {
				t.Fatalf("%d runs, task %+v", runs.Load(), done)
			}
			var stored map[string]any
			if err := json.Unmarshal(done.Payload, &stored); err != nil || stored["again"] != nil {
				t.Fatalf("payload %s (%v)", done.Payload, err)
			}
			if c.runs == 2 {
				var p againPayload
				if err := json.Unmarshal([]byte(last.Load().(string)), &p); err != nil || p != (againPayload{N: 1, Force: true}) || done.Priority != 7 {
					t.Fatalf("the second run: %s at priority %d (%v)", last.Load(), done.Priority, err)
				}
			}
		})
	}
}

// TestAgainWhileQueued: a queued task hasn't read anything yet, so it only
// takes what is asked for now and runs once.
func TestAgainWhileQueued(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.q.Register("demo.held", queue.Kind{Handler: func(context.Context, *queue.Task) (any, error) { return nil, nil }})
	ctx := context.Background()
	task, _, err := f.q.Enqueue(ctx, queue.NewTask{Kind: "demo.held", DedupeKey: "k", Payload: againPayload{N: 1}})
	if err != nil {
		t.Fatal(err)
	}
	got, created, err := f.q.Enqueue(ctx, queue.NewTask{Kind: "demo.held", DedupeKey: "k", Payload: againPayload{Force: true}, Again: true})
	if err != nil || created || got.ID != task.ID || string(got.Payload) != `{"n": 1, "force": true}` {
		t.Fatalf("%v %v %s", err, created, got.Payload)
	}
}
