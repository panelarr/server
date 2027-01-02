// SPDX-License-Identifier: GPL-3.0-or-later

package queue_test

import (
	"context"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/panelarr/server/internal/limits"
	"github.com/panelarr/server/internal/queue"
)

// turnsFixture is a queue whose kind "demo.download" takes turns. Its tasks run
// until the test ends them, one at a time; those of the source "held" until the
// queue stops.
type turnsFixture struct {
	*fixture
	started chan string // "<limit key> <n>" of each task that starts
	end     chan struct{}
}

func newTurnsFixture(t *testing.T, places int) *turnsFixture {
	t.Helper()
	f := &turnsFixture{fixture: newFixture(t), started: make(chan string, 64), end: make(chan struct{})}
	f.q.Poll = time.Hour // only wake-ups
	run := func(ctx context.Context, task *queue.Task) (any, error) {
		var p payload
		if err := task.Decode(&p); err != nil {
			return nil, err
		}
		name := fmt.Sprintf("%s %d", task.LimitKey, p.N)
		if p.N < 0 {
			name = task.LimitKey + " check"
		}
		f.started <- name
		end := f.end
		if task.LimitKey == "held" {
			end = nil
		}
		select {
		case <-end:
		case <-ctx.Done():
		}
		return nil, ctx.Err()
	}
	f.q.Register("demo.download", queue.Kind{Concurrency: places, InTurns: true, Handler: run})
	f.q.Register("demo.other", queue.Kind{Concurrency: 8, Handler: run})
	return f
}

// add puts n due tasks of a key in the queue, numbered from 0 in the order they
// are due. Of two calls, the tasks of the one with more minutes are older.
func (f *turnsFixture) add(t *testing.T, kind, key string, n, minutes int) {
	t.Helper()
	if _, err := f.st.Pool.Exec(context.Background(),
		`INSERT INTO tasks (kind, limit_key, payload, run_after)
		 SELECT $1, $2, jsonb_build_object('n', i), now() - make_interval(mins => $4) + i * interval '1 millisecond'
		 FROM generate_series(0, $3::int - 1) AS i`, kind, key, n, minutes); err != nil {
		t.Fatal(err)
	}
}

// check puts one due task of another kind in the queue, "<key> check".
func (f *turnsFixture) check(t *testing.T, key string, minutes int) {
	t.Helper()
	if _, err := f.st.Pool.Exec(context.Background(),
		`INSERT INTO tasks (kind, limit_key, payload, run_after)
		 VALUES ('demo.other', $1, '{"n": -1}', now() - make_interval(mins => $2))`, key, minutes); err != nil {
		t.Fatal(err)
	}
}

func (f *turnsFixture) next(t *testing.T) string {
	t.Helper()
	select {
	case got := <-f.started:
		return got
	case <-time.After(20 * time.Second):
		t.Fatal("no task started")
		return ""
	}
}

// want ends a running task for each of these but the first, when none runs yet.
func (f *turnsFixture) want(t *testing.T, first bool, want ...string) {
	t.Helper()
	for i, w := range want {
		if !first || i > 0 {
			f.end <- struct{}{}
		}
		if got := f.next(t); got != w {
			t.Fatalf("start %d: %q, want %q", i, got, w)
		}
	}
}

// Sources with 1,000 tasks queued take turns, each in its own order. One that
// gets work later has its turn next, and then goes round with the others.
func TestSourcesTakeTurns(t *testing.T) {
	t.Parallel()
	f := newTurnsFixture(t, 1)
	for i, s := range []string{"a", "b", "c", "d"} {
		// All of a's are older than any of b's, and so on: more than a batch.
		f.add(t, "demo.download", s, 250, 100-10*i)
	}
	f.start(t)
	f.want(t, true, "a 0", "b 0", "c 0", "d 0", "a 1", "b 1")
	f.add(t, "demo.download", "late", 3, 1)
	f.want(t, false, "late 0", "c 1", "d 1", "a 2", "b 2", "late 1", "c 2", "d 2", "a 3", "b 3", "late 2", "c 3", "d 3", "a 4")
}

// What is more urgent goes first, whose turn it is or not, and what is less
// urgent waits for all the rest.
func TestTurnsKeepPriority(t *testing.T) {
	t.Parallel()
	f := newTurnsFixture(t, 1)
	f.add(t, "demo.download", "a", 2, 20)
	f.add(t, "demo.download", "b", 2, 10)
	f.add(t, "demo.download", "low", 1, 60)
	if _, err := f.st.Pool.Exec(context.Background(), `UPDATE tasks SET priority = -1 WHERE limit_key = 'low'`); err != nil {
		t.Fatal(err)
	}
	f.start(t)
	f.want(t, true, "a 0")
	for n := range 2 {
		if _, _, err := f.q.Enqueue(context.Background(), queue.NewTask{
			Kind: "demo.download", LimitKey: "a", Payload: payload{N: 10 + n}, Priority: 1,
		}); err != nil {
			t.Fatal(err)
		}
	}
	f.want(t, false, "a 10", "a 11", "b 0", "a 1", "b 1", "low 0")
}

// The place of the oldest task of a kind that takes turns is used by the one
// whose turn it is; those of other kinds wait for no more tasks than are older.
func TestTurnsLeaveOtherKindsAlone(t *testing.T) {
	t.Parallel()
	f := newTurnsFixture(t, 1)
	f.q.Workers = 1
	f.add(t, "demo.download", "a", 1, 60)
	f.add(t, "demo.other", "x", 1, 50)
	f.add(t, "demo.download", "a", 1, 40)
	f.add(t, "demo.other", "x", 1, 30)
	f.add(t, "demo.download", "b", 1, 20)
	f.add(t, "demo.other", "y", 1, 10)
	f.start(t)
	// a's second task is older than x's, and still is after b's went instead.
	f.want(t, true, "a 0", "x 0", "b 0", "a 0", "x 0", "y 0")
}

// A source's turn doesn't take its downloads past an older task of its own,
// such as a check: with one slot, that one would wait for all of them.
func TestTurnsDontPassOwnOlderTask(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		backlog int // of the other source: its tasks are older than the check
		want    []string
	}{
		// b's turn comes once its check, at that place in the order, has started.
		"check among the candidates": {3, []string{"a 0", "a 1", "a 2", "b check", "b 0", "b 1"}},
		// More than a batch: the check isn't among the candidates at first.
		"check behind a batch": {60, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newTurnsFixture(t, 1)
			f.q.Workers = 1
			f.add(t, "demo.download", "a", c.backlog, 60)
			f.check(t, "b", 30)
			f.add(t, "demo.download", "b", 5, 20)
			want := c.want
			if want == nil {
				for n := range c.backlog {
					want = append(want, fmt.Sprintf("a %d", n))
				}
				want = append(want, "b check", "b 0")
			}
			f.start(t)
			f.want(t, true, want...)
		})
	}
}

// With a worker to spare, the older task of a source at its limit is the next
// to get the source's slot, and the download waits though it's the source's turn.
func TestOneSlotGoesToOwnOlderTask(t *testing.T) {
	t.Parallel()
	for name, backlog := range map[string]int{"check among the candidates": 3, "check behind a batch": 100} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newTurnsFixture(t, 2)
			for _, s := range []string{"held", "slow", "b"} {
				f.limits.Set(s, limits.Limit{Concurrency: 1})
			}
			// "held" keeps one of the two places, and "b" had its turn before
			// "slow" gets one.
			f.add(t, "demo.download", "held", 1, 100)
			f.add(t, "demo.download", "b", 1, 90)
			f.start(t)
			got := []string{f.next(t), f.next(t)}
			if slices.Sort(got); !slices.Equal(got, []string{"b 0", "held 0"}) {
				t.Fatalf("started %q", got)
			}
			f.add(t, "demo.download", "slow", 1, 80)
			f.want(t, false, "slow 0")
			f.add(t, "demo.download", "slow", backlog, 70)
			f.check(t, "b", 60)
			f.add(t, "demo.download", "b", 100, 50)
			// b's turn is the one longest ago. Its check takes the slot, and the
			// place is slow's.
			f.end <- struct{}{}
			got = []string{f.next(t), f.next(t)}
			if slices.Sort(got); !slices.Equal(got, []string{"b check", "slow 0"}) {
				t.Fatalf("started %q, want b's check and slow's next", got)
			}
		})
	}
}

// A source whose older task starts in a claim still has its turn in that claim,
// behind it, and doesn't lose it to a second download of another one.
func TestTurnFollowsOwnOlderTask(t *testing.T) {
	t.Parallel()
	f := newTurnsFixture(t, 2)
	for _, s := range []string{"a", "b"} {
		f.limits.Set(s, limits.Limit{Concurrency: 3})
	}
	f.check(t, "b", 60)
	f.add(t, "demo.download", "b", 5, 50)
	f.add(t, "demo.download", "a", 5, 40)
	f.start(t)
	got := []string{f.next(t), f.next(t), f.next(t)}
	if slices.Sort(got); !slices.Equal(got, []string{"a 0", "b 0", "b check"}) {
		t.Fatalf("started %q, want the check and the first download of each", got)
	}
}

// Only a task that may run holds up its source's downloads: not one of a kind
// that is paused, nor one with another priority.
func TestTurnsPassTasksThatMayNotRun(t *testing.T) {
	t.Parallel()
	for name, sql := range map[string]string{
		"paused":        "",
		"less urgent":   `UPDATE tasks SET priority = -1 WHERE kind = 'demo.other'`,
		"not due":       `UPDATE tasks SET run_after = now() + interval '1 hour' WHERE kind = 'demo.other'`,
		"other sources": `UPDATE tasks SET limit_key = 'a' WHERE kind = 'demo.other'`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newTurnsFixture(t, 1)
			f.q.Workers = 1
			f.add(t, "demo.download", "a", 60, 60)
			f.check(t, "b", 30)
			f.add(t, "demo.download", "b", 1, 20)
			if sql == "" {
				if err := f.q.SetPaused("demo.other", true); err != nil {
					t.Fatal(err)
				}
			} else if _, err := f.st.Pool.Exec(ctx, sql); err != nil {
				t.Fatal(err)
			}
			f.start(t)
			f.want(t, true, "a 0", "b 0", "a 1")
		})
	}
}

// Nor does one that waits while its work rests: a source that fails its checks
// may still have its chapters downloaded.
func TestTurnsPassRestingTasks(t *testing.T) {
	t.Parallel()
	f := newTurnsFixture(t, 1)
	f.q.Rest = queue.RestRule{After: 1, First: time.Hour, Longest: time.Hour}
	f.q.Register("demo.failing", queue.Kind{Handler: func(_ context.Context, task *queue.Task) (any, error) {
		task.Answer(queue.NoAnswer)
		return nil, errUnreadable
	}})
	f.add(t, "demo.failing", "b", 1, 40)
	f.start(t)
	until(t, "the rest", func() bool { return len(f.q.Rests()) == 1 })
	f.add(t, "demo.failing", "b", 1, 30)
	f.add(t, "demo.download", "b", 1, 20)
	f.add(t, "demo.download", "a", 60, 60)
	f.q.Wake()
	f.want(t, true, "a 0", "b 0", "a 1")
}

// A task that is among the candidates and the first of its source as well is
// in the line once: else a source with free slots would start it twice.
func TestTurnsStartATaskOnce(t *testing.T) {
	t.Parallel()
	f := newTurnsFixture(t, 4)
	f.limits.Set("a", limits.Limit{Concurrency: 1})
	f.limits.Set("b", limits.Limit{Concurrency: 4})
	f.add(t, "demo.download", "b", 1, 20)
	f.add(t, "demo.download", "a", 20, 10)
	f.start(t)
	got := []string{f.next(t), f.next(t)}
	if slices.Sort(got); !slices.Equal(got, []string{"a 0", "b 0"}) {
		t.Fatalf("started %q, want the first of each", got)
	}
	// Both came from one claim, which has ended: it counted each start.
	var most int
	if err := f.st.Pool.QueryRow(context.Background(), `SELECT max(attempts) FROM tasks`).Scan(&most); err != nil {
		t.Fatal(err)
	}
	if most != 1 {
		t.Fatalf("a task was started %d times in one claim", most)
	}
}

// A less urgent task doesn't hold up a download of its source either, also
// when both priorities have downloads and the older task is behind a batch.
func TestTurnsPassLessUrgentTasks(t *testing.T) {
	t.Parallel()
	f := newTurnsFixture(t, 1)
	f.q.Workers = 1
	f.add(t, "demo.download", "a", 3, 70)
	f.add(t, "demo.download", "b", 1, 20)
	if _, err := f.st.Pool.Exec(context.Background(), `UPDATE tasks SET priority = 1`); err != nil {
		t.Fatal(err)
	}
	f.add(t, "demo.download", "a", 60, 60)
	f.check(t, "b", 30)
	f.start(t)
	f.want(t, true, "a 0", "b 0", "a 1", "a 2", "a 0")
}

// No place stays empty while a source may run more: it gets a second turn in
// the same claim.
func TestTurnsLeaveNoPlaceEmpty(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		slots map[string]int // of sources with a backlog
		want  []string
	}{
		"one source":         {map[string]int{"a": 4}, []string{"a 0", "a 1", "a 2", "a 3"}},
		"two sources":        {map[string]int{"a": 4, "b": 4}, []string{"a 0", "a 1", "b 0", "b 1"}},
		"one can't run more": {map[string]int{"a": 1, "b": 4}, []string{"a 0", "b 0", "b 1", "b 2"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newTurnsFixture(t, 4)
			for s, slots := range c.slots {
				f.limits.Set(s, limits.Limit{Concurrency: slots})
				f.add(t, "demo.download", s, 100, 10)
			}
			f.start(t)
			var got []string
			for range c.want {
				got = append(got, f.next(t))
			}
			if slices.Sort(got); !slices.Equal(got, c.want) {
				t.Fatalf("started %q, want %q", got, c.want)
			}
		})
	}
}

// A source that runs as many tasks as it may has no turn, though its last one
// is longest ago: it would use up the place of the only task that may start.
func TestFullSourceHasNoTurn(t *testing.T) {
	t.Parallel()
	f := newTurnsFixture(t, 2)
	f.limits.Set("held", limits.Limit{Concurrency: 1})
	f.add(t, "demo.download", "held", 100, 20)
	f.start(t)
	f.want(t, true, "held 0")
	for range 3 {
		f.add(t, "demo.download", "other", 1, 10)
		f.q.Wake()
		f.want(t, true, "other 0")
		f.end <- struct{}{}
	}
}

// A source that rests has no turn.
func TestRestingSourceHasNoTurn(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.q.Rest = queue.RestRule{After: 1, First: time.Hour, Longest: time.Hour}
	var bad atomic.Int32
	f.q.Register("demo.check", queue.Kind{Concurrency: 1, InTurns: true, Handler: func(_ context.Context, task *queue.Task) (any, error) {
		if task.LimitKey == badSource {
			bad.Add(1)
			task.Answer(queue.NoAnswer)
			return nil, errUnreadable
		}
		task.Answer(queue.Answered)
		return nil, nil
	}})
	f.add(t, "demo.check", badSource, 0, 0)
	f.start(t)
	until(t, "the rest", func() bool { return len(f.q.Rests()) == 1 })
	insertWaiting(t, f, "demo.check", badSource, 10)
	for n := range 3 {
		waitState(t, f.st, f.add(t, "demo.check", goodSource, n, 0), queue.StateSucceeded)
	}
	if n := bad.Load(); n != 1 {
		t.Fatalf("the resting source was asked %d times", n)
	}
}

// Tasks that another server is claiming are passed over, without waiting for it
// and without leaving the place empty.
func TestTurnsPassOverLockedTasks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newTurnsFixture(t, 1)
	f.add(t, "demo.download", "a", 1, 20)
	f.add(t, "demo.download", "b", 3, 10)
	tx, err := f.st.Pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// All of a's, and as many of b's as a claim for one place looks up.
	if _, err := tx.Exec(ctx, `SELECT 1 FROM tasks WHERE payload = '{"n": 0}' FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	f.start(t)
	f.want(t, true, "b 1")
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	f.want(t, false, "a 0", "b 0", "b 2")
}
