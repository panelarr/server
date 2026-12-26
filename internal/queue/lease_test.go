// SPDX-License-Identifier: GPL-3.0-or-later

package queue_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/panelarr/server/internal/queue"
)

// leaseFor keeps leases short enough for a test and long enough for a busy
// machine to renew them.
const leaseFor = 2 * time.Second

// lost leaves a task as a server killed while running it does.
func lost(t *testing.T, f *fixture, id uuid.UUID, attempts int, lease time.Duration) {
	t.Helper()
	if _, err := f.st.Pool.Exec(context.Background(),
		"UPDATE tasks SET state = 'running', attempts = $2, lease_until = now() + make_interval(secs => $3) WHERE id = $1",
		id, attempts, lease.Seconds()); err != nil {
		t.Fatal(err)
	}
}

// A server killed and started again at once finds the task's lease still
// good: it takes the task back once it runs out.
func TestTaskLostJustBeforeAStartRuns(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.q.Lease = leaseFor
	f.q.Register("demo.ok", queue.Kind{Handler: func(context.Context, *queue.Task) (any, error) { return nil, nil }})
	task, _, err := f.q.Enqueue(context.Background(), queue.NewTask{Kind: "demo.ok"})
	if err != nil {
		t.Fatal(err)
	}
	lost(t, f, task.ID, 1, time.Second)
	f.start(t)
	if got := waitState(t, f.st, task.ID, queue.StateSucceeded); got.Attempts != 2 {
		t.Fatalf("attempts %d", got.Attempts)
	}
}

// A task that takes the server down every time fails after its attempts.
func TestLostTaskKeepsItsAttemptsLimit(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.q.Lease = leaseFor
	var runs atomic.Int32
	f.q.Register("demo.crash", queue.Kind{MaxAttempts: 2, Handler: func(context.Context, *queue.Task) (any, error) {
		runs.Add(1)
		return nil, nil
	}})
	ctx := context.Background()
	atStart, _, _ := f.q.Enqueue(ctx, queue.NewTask{Kind: "demo.crash"})
	later, _, _ := f.q.Enqueue(ctx, queue.NewTask{Kind: "demo.crash"})
	lost(t, f, atStart.ID, 2, -time.Second)
	lost(t, f, later.ID, 2, time.Second)
	f.start(t)
	for _, id := range []uuid.UUID{atStart.ID, later.ID} {
		if got := waitState(t, f.st, id, queue.StateFailed); got.LastError != queue.ReasonGaveUp || got.FinishedAt == nil {
			t.Fatalf("given up: %+v", got)
		}
	}
	if n := runs.Load(); n != 0 {
		t.Fatalf("ran %d times", n)
	}
}

// longTask registers a task on each queue that counts its starts and runs
// until released, whatever its context says.
func longTask(starts *atomic.Int32, release <-chan struct{}, queues ...*queue.Queue) {
	for _, q := range queues {
		q.Lease = leaseFor
		q.Register("demo.long", queue.Kind{Handler: func(context.Context, *queue.Task) (any, error) {
			starts.Add(1)
			<-release
			return nil, nil
		}})
	}
}

// secondServer is another queue on the same database.
func secondServer(f *fixture) *fixture {
	q := queue.New(f.st, f.hub, f.limits, nil, nil)
	q.Poll = f.q.Poll
	return &fixture{st: f.st, q: q, hub: f.hub, limits: f.limits}
}

// A task still running is not started again, by its own server or another,
// also when it was asked to stop and goes on for a while.
func TestRunningTaskIsNotTakenBack(t *testing.T) {
	t.Parallel()
	for _, cancelled := range []bool{false, true} {
		name := "running"
		if cancelled {
			name = "stopping"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			other := secondServer(f)
			var starts atomic.Int32
			release := make(chan struct{})
			longTask(&starts, release, f.q, other.q)
			ctx := context.Background()
			f.start(t)
			task, _, err := f.q.Enqueue(ctx, queue.NewTask{Kind: "demo.long"})
			if err != nil {
				t.Fatal(err)
			}
			waitState(t, f.st, task.ID, queue.StateRunning)
			other.start(t)
			if cancelled {
				if _, err := f.q.Cancel(ctx, task.ID); err != nil {
					t.Fatal(err)
				}
			}
			time.Sleep(2 * leaseFor)
			got, err := f.st.GetTask(ctx, task.ID)
			close(release)
			if err != nil || got.State != queue.StateRunning || got.Attempts != 1 || starts.Load() != 1 {
				t.Fatalf("%+v, %d starts (%v)", got, starts.Load(), err)
			}
		})
	}
}

// A server whose lease renewals hang doesn't start its own task again.
func TestSlowDatabaseStartsNoTaskTwice(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	var starts atomic.Int32
	release := make(chan struct{})
	longTask(&starts, release, f.q)
	ctx := context.Background()
	f.start(t)
	task, _, err := f.q.Enqueue(ctx, queue.NewTask{Kind: "demo.long"})
	if err != nil {
		t.Fatal(err)
	}
	waitState(t, f.st, task.ID, queue.StateRunning)
	// The row is locked for longer than the lease, so no renewal gets
	// through, and the lease has run out when it is free again.
	tx, err := f.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "UPDATE tasks SET lease_until = now() - interval '1 minute' WHERE id = $1", task.ID); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * leaseFor)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	time.Sleep(leaseFor)
	close(release)
	if got := waitState(t, f.st, task.ID, queue.StateSucceeded); got.Attempts != 1 || starts.Load() != 1 {
		t.Fatalf("%+v, %d starts", got, starts.Load())
	}
}
