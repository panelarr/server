// SPDX-License-Identifier: GPL-3.0-or-later

package queue_test

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/panelarr/server/internal/limits"
	"github.com/panelarr/server/internal/queue"
)

// insertWaiting puts n due download tasks of one limit key in the queue,
// older than anything enqueued later.
func insertWaiting(t *testing.T, f *fixture, kind, limitKey string, n int) {
	t.Helper()
	if _, err := f.st.Pool.Exec(context.Background(),
		`INSERT INTO tasks (kind, limit_key, run_after)
		 SELECT $1, $2, now() - interval '1 hour' FROM generate_series(1, $3::int)`, kind, limitKey, n); err != nil {
		t.Fatal(err)
	}
}

// More tasks than fit in a batch: each runs once and no source runs more
// than its limit, also with several claimers on one database, and one queue
// runs a source with one slot in the queue's order. (Claimers side by side
// skip each other's locked rows, so they keep no strict order.)
func TestClaimsOverManyBatches(t *testing.T) {
	t.Parallel()
	for _, claimers := range []int{1, 3} {
		t.Run(fmt.Sprintf("claimers=%d", claimers), func(t *testing.T) {
			t.Parallel()
			claimAll(t, claimers)
		})
	}
}

func claimAll(t *testing.T, claimers int) {
	t.Helper()
	ctx := context.Background()
	f := newFixture(t)
	const sources, perSource = 3, 80
	for i := range sources {
		f.limits.Set(fmt.Sprintf("source:%d", i), limits.Limit{Concurrency: 1})
	}
	var mu sync.Mutex
	ran := map[uuid.UUID]int{}
	running := map[string]int{}
	order := map[string][]int{}
	handler := func(_ context.Context, task *queue.Task) (any, error) {
		var p payload
		if err := task.Decode(&p); err != nil {
			return nil, err
		}
		mu.Lock()
		ran[task.ID]++
		running[task.LimitKey]++
		if running[task.LimitKey] > 1 {
			t.Errorf("%s: %d at once", task.LimitKey, running[task.LimitKey])
		}
		order[task.LimitKey] = append(order[task.LimitKey], p.N)
		mu.Unlock()
		time.Sleep(time.Millisecond)
		mu.Lock()
		running[task.LimitKey]--
		mu.Unlock()
		return nil, nil
	}
	// The claimers share the caps, so a limit holds across them.
	queues := []*queue.Queue{f.q}
	for range claimers - 1 {
		q := queue.New(f.st, f.hub, f.limits, nil, nil)
		q.Poll = f.q.Poll
		queues = append(queues, q)
	}
	for _, q := range queues {
		q.Register("demo.ordered", queue.Kind{Concurrency: 8, Handler: handler})
	}
	// N is the place in the queue's order: priority first, then age.
	want := make([]int, perSource)
	start := time.Now().Add(-time.Hour)
	for n := range perSource {
		want[n] = n
		for s := range sources {
			if _, _, err := f.q.Enqueue(ctx, queue.NewTask{
				Kind: "demo.ordered", Payload: payload{N: n}, LimitKey: fmt.Sprintf("source:%d", s),
				Priority: int32(2 - n*3/perSource), RunAfter: start.Add(time.Duration(n) * time.Second),
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, q := range queues {
		g := &fixture{st: f.st, q: q}
		g.start(t)
	}
	deadline := time.Now().Add(60 * time.Second)
	for {
		var left int
		if err := f.st.Pool.QueryRow(ctx, `SELECT count(*) FROM tasks WHERE state <> 'succeeded'`).Scan(&left); err != nil {
			t.Fatal(err)
		}
		if left == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d tasks left", left)
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(ran) != sources*perSource {
		t.Errorf("%d tasks ran, want %d", len(ran), sources*perSource)
	}
	for id, n := range ran {
		if n != 1 {
			t.Errorf("task %s ran %d times", id, n)
		}
	}
	for key, got := range order {
		if claimers == 1 && !slices.Equal(got, want) {
			t.Errorf("%s ran out of order: %v", key, got)
		}
	}
}

// A source at its limit with a long backlog holds up only its own tasks.
func TestBusySourceDoesNotHoldUpOthers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	f.limits.Set("source:busy", limits.Limit{Concurrency: 2})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	block := func(ctx context.Context, _ *queue.Task) (any, error) {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return nil, ctx.Err()
	}
	done := func(context.Context, *queue.Task) (any, error) { return nil, nil }
	f.q.Register("demo.download", queue.Kind{Concurrency: 4, Handler: block})
	f.q.Register("demo.match", queue.Kind{Handler: done})
	f.q.Register("demo.check", queue.Kind{Handler: done})
	// A kind that fills up in the middle of a batch leaves no one behind it
	// waiting either.
	f.q.Register("demo.move", queue.Kind{Concurrency: 1, Handler: block})
	insertWaiting(t, f, "demo.move", "", 200)
	insertWaiting(t, f, "demo.download", "source:busy", 1000)
	// Only wake-ups claim: the others must start without waiting for a poll.
	f.q.Poll = time.Hour
	// Behind the backlog: first checks and imported (negative) work included.
	var others []queue.NewTask
	for _, p := range []int32{0, -5, -20} {
		others = append(others,
			queue.NewTask{Kind: "demo.download", LimitKey: "source:other", Priority: p},
			queue.NewTask{Kind: "demo.match", Priority: p},
			queue.NewTask{Kind: "demo.check", LimitKey: "source:third", Priority: p})
	}
	var ids []string
	var waiting []func()
	for _, n := range others {
		task, _, err := f.q.Enqueue(ctx, n)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, task.ID.String())
		if n.Kind != "demo.download" {
			id := task.ID
			waiting = append(waiting, func() { waitState(t, f.st, id, queue.StateSucceeded) })
		}
	}
	f.start(t)
	for _, wait := range waiting {
		wait()
	}
	// Two of the busy source, and two of the other one, fill the kind's four.
	var busy, other int
	if err := f.st.Pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE limit_key = 'source:busy'),
		count(*) FILTER (WHERE limit_key = 'source:other') FROM tasks WHERE state = 'running'`).Scan(&busy, &other); err != nil {
		t.Fatal(err)
	}
	if busy != 2 || other != 2 {
		t.Fatalf("running: %d of the busy source, %d of the other; want 2 and 2 (%v)", busy, other, ids)
	}
}
