// SPDX-License-Identifier: GPL-3.0-or-later

package queue_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/panelarr/server/internal/queue"
	"github.com/panelarr/server/internal/store/db"
)

type targetPayload struct {
	To string `json:"to"`
}

// sameTarget accepts a live task that does the same thing, here: moves to to.
func sameTarget(to string) func(*queue.Task) bool {
	return func(live *queue.Task) bool {
		var p targetPayload
		return live.Decode(&p) == nil && p.To == to
	}
}

func liveTo(t *testing.T, task db.Task) string {
	t.Helper()
	var p targetPayload
	if err := (&queue.Task{Task: task}).Decode(&p); err != nil {
		t.Fatal(err)
	}
	return p.To
}

// A refused request doesn't bring the waiting task forward: asking for
// another target with a higher priority must leave the queued task's time
// and priority as they were.
func TestEnqueueSameRefusalLeavesTheWaitingTaskAlone(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.q.Register("demo.ok", queue.Kind{Handler: func(context.Context, *queue.Task) (any, error) { return nil, nil }})
	ctx := context.Background()
	live, _, err := f.q.Enqueue(ctx, queue.NewTask{
		Kind: "demo.ok", DedupeKey: "k", Payload: targetPayload{To: "x"}, RunAfter: time.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	before, err := f.st.GetTask(ctx, live.ID)
	if err != nil {
		t.Fatal(err)
	}

	got, err := f.q.EnqueueSame(ctx, queue.NewTask{
		Kind: "demo.ok", DedupeKey: "k", Payload: targetPayload{To: "y"}, Priority: 7,
	}, sameTarget("y"))
	if !errors.Is(err, queue.ErrDiffers) || got.ID != live.ID {
		t.Fatalf("refused: %v, task %s (want %s)", err, got.ID, live.ID)
	}
	after, err := f.st.GetTask(ctx, live.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !after.RunAfter.Equal(before.RunAfter) || after.Priority != before.Priority || !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatalf("the waiting task was brought forward: run after %v -> %v, priority %d -> %d",
			before.RunAfter, after.RunAfter, before.Priority, after.Priority)
	}
	if liveTo(t, after) != "x" {
		t.Fatalf("the waiting task changed its target to %q", liveTo(t, after))
	}
}

// Two different requests at the same moment: one task is made, every caller
// for its target gets it, and the others are refused. Neither is answered
// with the other's task.
func TestEnqueueSameTwoTargetsAtTheSameMoment(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.q.Register("demo.ok", queue.Kind{Handler: func(context.Context, *queue.Task) (any, error) { return nil, nil }})
	ctx := context.Background()
	const rounds, callers = 100, 8
	type answer struct {
		to   string
		task db.Task
		err  error
	}
	for r := range rounds {
		key := fmt.Sprintf("round-%d", r)
		start := make(chan struct{})
		answers := make([]answer, callers)
		var wg sync.WaitGroup
		for i := range callers {
			to := "x"
			if i%2 == 1 {
				to = "y"
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				task, err := f.q.EnqueueSame(ctx, queue.NewTask{
					Kind: "demo.ok", DedupeKey: key, Payload: targetPayload{To: to},
				}, sameTarget(to))
				answers[i] = answer{to: to, task: task, err: err}
			}()
		}
		close(start)
		wg.Wait()

		id := answers[0].task.ID
		for _, a := range answers {
			if a.task.ID != id {
				t.Fatalf("round %d: two tasks for one key (%s and %s)", r, id, a.task.ID)
			}
			switch {
			case a.err == nil && liveTo(t, a.task) != a.to:
				t.Fatalf("round %d: a request for %q got the task for %q", r, a.to, liveTo(t, a.task))
			case errors.Is(a.err, queue.ErrDiffers) && liveTo(t, a.task) == a.to:
				t.Fatalf("round %d: a request for %q was refused with the task for %q", r, a.to, a.to)
			case a.err != nil && !errors.Is(a.err, queue.ErrDiffers):
				t.Fatalf("round %d: %v", r, a.err)
			}
		}
	}
}
