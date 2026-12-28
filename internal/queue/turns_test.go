// SPDX-License-Identifier: GPL-3.0-or-later

package queue_test

import (
	"context"
	"fmt"
	"runtime"
	"sync"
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

// callSteadily keeps the slots of key taken and a caller in line, until the
// test ends: one more caller than there are slots, and each keeps its slot
// until another waits for one, so none is ever just free.
func callSteadily(t *testing.T, key *limits.Key, slots int, who limits.Class) {
	t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	var callers sync.WaitGroup
	for range slots + 1 {
		callers.Go(func() {
			for key.Acquire(ctx, who) == nil {
				for key.Waiting() == 0 && ctx.Err() == nil {
					time.Sleep(time.Millisecond)
				}
				key.Release()
			}
		})
	}
	t.Cleanup(func() {
		stop()
		callers.Wait()
	})
	until(t, "the callers to line up", func() bool { return key.Waiting() > 0 })
}

// Callers who keep waiting for a source's slots, one always in line, don't
// keep its queued work from running.
func TestSteadyWaitingDoesNotShutOutTasks(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		slots int
		who   limits.Class
	}{
		"one slot": {1, limits.Background}, "two slots": {2, limits.Background},
		"people, one slot": {1, limits.Person}, "people, two slots": {2, limits.Person},
	} {
		slots := c.slots
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.limits.Set("source:a", limits.Limit{Concurrency: slots})
			key := f.limits.For("source:a")
			ctx := context.Background()
			callSteadily(t, key, slots, c.who)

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
		go func() { got <- key.Acquire(ctx, limits.Background) }()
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

// Long tasks of other sources that hold the workers, or the places of a kind,
// don't keep a searched source's task waiting: once its turn comes, the worker
// stays free for it until a search ends.
func TestLongTasksElsewhereDoNotShutOutSearchedSource(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ workers, places, slots int }{
		"workers taken":            {1, 8, 1},
		"places taken":             {8, 1, 1},
		"workers taken, two slots": {1, 8, 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newFixture(t)
			f.q.Workers = c.workers
			f.q.Poll = time.Hour // only wake-ups
			f.limits.Set("source:searched", limits.Limit{Concurrency: c.slots})
			callSteadily(t, f.limits.For("source:searched"), c.slots, limits.Person)
			started, end := make(chan string), make(chan struct{})
			f.q.Register("demo.download", queue.Kind{Concurrency: c.places, Handler: func(ctx context.Context, task *queue.Task) (any, error) {
				select {
				case started <- task.LimitKey:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				select {
				case <-end:
				case <-ctx.Done():
				}
				return nil, ctx.Err()
			}})
			insertWaiting(t, f, "demo.download", "source:other", 5)
			f.start(t)
			next := func(want string) {
				t.Helper()
				select {
				case got := <-started:
					if got != want {
						t.Fatalf("a task of %s started, want one of %s", got, want)
					}
				case <-time.After(20 * time.Second):
					t.Fatalf("no task of %s started", want)
				}
			}
			next("source:other")
			for range 2 {
				if _, _, err := f.q.Enqueue(ctx, queue.NewTask{Kind: "demo.download", LimitKey: "source:searched", Priority: 5}); err != nil {
					t.Fatal(err)
				}
			}
			for _, want := range []string{"source:searched", "source:searched", "source:other"} {
				end <- struct{}{}
				next(want)
			}
		})
	}
}

// A few slow sources, whose tasks wait behind people, don't stop the work of
// others: it always finds a worker and a place. Where nothing else is due, all
// of them wait, so each gets its turn as early as it can.
func TestSlowSourcesDoNotStopOthers(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ workers, places, slow int }{
		"places":      {8, 4, 4},
		"workers":     {4, 8, 4},
		"both":        {8, 8, 8},
		"two workers": {2, 4, 2},
		"two places":  {8, 2, 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			f := newFixture(t)
			f.q.Workers = c.workers
			f.q.Poll = time.Hour // only wake-ups
			// One request holds the slot of each, and another waits for it.
			var keys []*limits.Key
			var callers sync.WaitGroup
			for i := range c.slow {
				name := fmt.Sprintf("source:slow%d", i)
				f.limits.Set(name, limits.Limit{Concurrency: 1})
				key := f.limits.For(name)
				keys = append(keys, key)
				if err := key.Acquire(ctx, limits.Background); err != nil {
					t.Fatal(err)
				}
				callers.Go(func() {
					if err := key.Acquire(ctx, limits.Background); err != nil {
						t.Error(err)
					}
				})
				until(t, "a caller in line", func() bool { return key.Waiting() == 1 })
				insertWaiting(t, f, "demo.download", name, 2)
			}
			var slow atomic.Int32
			other, end := make(chan struct{}), make(chan struct{})
			f.q.Register("demo.download", queue.Kind{Concurrency: c.places, Handler: func(ctx context.Context, task *queue.Task) (any, error) {
				c := end
				if task.LimitKey == "source:other" {
					c = other
				} else {
					slow.Add(1)
				}
				select {
				case <-c:
				case <-ctx.Done():
				}
				return nil, ctx.Err()
			}})
			// Behind all of theirs, and then once more when they all wait.
			insertWaiting(t, f, "demo.download", "source:other", 1)
			f.start(t)
			for range 2 {
				select {
				case other <- struct{}{}:
				case <-time.After(20 * time.Second):
					t.Fatal("the other source's task doesn't start")
				}
				time.Sleep(200 * time.Millisecond) // the claim after it
				if _, _, err := f.q.Enqueue(ctx, queue.NewTask{Kind: "demo.download", LimitKey: "source:other", Priority: -1}); err != nil {
					t.Fatal(err)
				}
			}
			other <- struct{}{}
			time.Sleep(200 * time.Millisecond)
			if n := slow.Load(); n != 0 {
				t.Fatalf("%d tasks started without a slot", n)
			}

			for _, key := range keys {
				key.Release()
			}
			until(t, "a task of each slow source", func() bool { return int(slow.Load()) == c.slow })
			for i, key := range keys {
				if key.Waiting() != 1 {
					t.Errorf("source %d: its task didn't wait in line", i)
				}
			}
			// And the rest, in turns with the callers.
			close(end)
			callers.Wait()
			for _, key := range keys {
				key.Release()
			}
			until(t, "the slow sources' tasks", func() bool { return int(slow.Load()) == 2*c.slow })
		})
	}
}

// keptFixture has a queue with two workers and a searched source with one
// slot: a caller holds it and another waits. Tasks of the kind "demo.search"
// are the source's; one of "demo.other", queued behind them, runs until the
// test ends: once it started, the claim has decided about those before it.
type keptFixture struct {
	*fixture
	key          *limits.Key
	got          chan error
	ran, started chan struct{}
	claimed      func() bool // tells that the queue decided, if not by started
}

func newKeptFixture(t *testing.T, task queue.NewTask, prepare func(f *keptFixture)) *keptFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	f := &keptFixture{fixture: newFixture(t), got: make(chan error, 1), ran: make(chan struct{}, 1), started: make(chan struct{}, 2)}
	f.q.Workers = 2
	f.q.Poll = time.Hour // only wake-ups
	f.limits.Set("source:a", limits.Limit{Concurrency: 1})
	f.key = f.limits.For("source:a")
	if err := f.key.Acquire(ctx, limits.Background); err != nil {
		t.Fatal(err)
	}
	go func() { f.got <- f.key.Acquire(ctx, limits.Background) }()
	until(t, "a caller in line", func() bool { return f.key.Waiting() == 1 })

	f.q.Register("demo.search", queue.Kind{Handler: func(context.Context, *queue.Task) (any, error) {
		f.ran <- struct{}{}
		return nil, nil
	}})
	f.q.Register("demo.other", queue.Kind{Handler: func(ctx context.Context, _ *queue.Task) (any, error) {
		f.started <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	}})
	if prepare != nil {
		prepare(f)
	}
	task.Kind, task.LimitKey, task.Priority = "demo.search", "source:a", 5
	for _, n := range []queue.NewTask{task, {Kind: "demo.other"}} {
		if _, _, err := f.q.Enqueue(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	f.start(t)
	if f.claimed != nil {
		until(t, "a claim", f.claimed)
	} else {
		f.receive(t, "the other task", f.started)
	}
	// Queueing the tasks woke the queue once more: let that claim end, so that
	// only what the test does next decides.
	time.Sleep(200 * time.Millisecond)
	return f
}

func (f *keptFixture) receive(t *testing.T, what string, c <-chan struct{}) {
	t.Helper()
	select {
	case <-c:
	case <-time.After(20 * time.Second):
		t.Fatal("timed out: " + what)
	}
}

func (f *keptFixture) exec(t *testing.T, sql string) {
	t.Helper()
	if _, err := f.st.Pool.Exec(context.Background(), sql); err != nil {
		t.Fatal(err)
	}
}

// breakTasks makes every claim fail until the test ends.
func (f *keptFixture) breakTasks(t *testing.T) {
	t.Helper()
	f.exec(t, `ALTER TABLE tasks RENAME TO tasks_away`)
	t.Cleanup(func() { f.exec(t, `ALTER TABLE tasks_away RENAME TO tasks`) })
}

// waiterServed ends the caller's use of the slot and wants it to go to the
// one waiting.
func (f *keptFixture) waiterServed(t *testing.T) {
	t.Helper()
	f.key.Release()
	if err := <-f.got; err != nil {
		t.Fatal(err)
	}
	f.key.Release()
}

// The queue is woken for a slot kept for it.
func TestKeptSlotWakesQueue(t *testing.T) {
	t.Parallel()
	f := newKeptFixture(t, queue.NewTask{}, nil)
	f.key.Release()
	f.receive(t, "the source's task", f.ran)
	if err := <-f.got; err != nil {
		t.Fatal(err)
	}
	f.key.Release()
}

// Only a task that is due and may run gets a slot kept.
func TestNoSlotKeptForTaskThatCannotRun(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		task    queue.NewTask
		prepare func(f *keptFixture)
	}{
		"not due": {task: queue.NewTask{RunAfter: time.Now().Add(time.Hour)}},
		"paused": {prepare: func(f *keptFixture) {
			if err := f.q.SetPaused("demo.search", true); err != nil {
				t.Error(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newKeptFixture(t, c.task, c.prepare)
			f.key.Release()
			if n := f.key.Waiting(); n != 0 {
				t.Fatal("the slot was kept")
			}
			if err := <-f.got; err != nil {
				t.Fatal(err)
			}
			f.key.Release()
		})
	}
}

// A slot is kept only while a task can take it: when one that is due before
// takes the worker, the kinds are paused, or the queue can't claim or stops,
// the slot goes to who waits.
func TestKeptSlotGivenUp(t *testing.T) {
	t.Parallel()
	t.Run("worker taken", func(t *testing.T) {
		t.Parallel()
		f := newKeptFixture(t, queue.NewTask{}, nil)
		if _, _, err := f.q.Enqueue(context.Background(), queue.NewTask{Kind: "demo.other", Priority: 10}); err != nil {
			t.Fatal(err)
		}
		f.receive(t, "the task due before", f.started)
		f.waiterServed(t)
	})
	t.Run("kinds paused", func(t *testing.T) {
		t.Parallel()
		f := newKeptFixture(t, queue.NewTask{}, nil)
		for _, kind := range f.q.Kinds() {
			if err := f.q.SetPaused(kind, true); err != nil {
				t.Fatal(err)
			}
		}
		f.waiterServed(t)
	})
	t.Run("claim fails", func(t *testing.T) {
		t.Parallel()
		f := newKeptFixture(t, queue.NewTask{}, nil)
		f.breakTasks(t)
		f.waiterServed(t)
	})
	t.Run("claim that kept it fails", func(t *testing.T) {
		t.Parallel()
		// Starting the other task fails, after the slot was kept. The sequence
		// tells so from outside: it isn't rolled back.
		f := newKeptFixture(t, queue.NewTask{}, func(f *keptFixture) {
			f.exec(t, `CREATE SEQUENCE failed`)
			f.exec(t, `CREATE FUNCTION fail() RETURNS trigger LANGUAGE plpgsql AS
				$$ BEGIN PERFORM nextval('failed'); RAISE 'made to fail'; END $$`)
			f.exec(t, `CREATE TRIGGER fail BEFORE UPDATE ON tasks FOR EACH ROW
				WHEN (NEW.kind = 'demo.other' AND NEW.state = 'running') EXECUTE FUNCTION fail()`)
			f.claimed = func() bool {
				var failed bool
				if err := f.st.Pool.QueryRow(context.Background(), `SELECT is_called FROM failed`).Scan(&failed); err != nil {
					t.Error(err)
				}
				return failed
			}
		})
		f.breakTasks(t)
		f.waiterServed(t)
	})
	t.Run("queue stops", func(t *testing.T) {
		t.Parallel()
		f := newKeptFixture(t, queue.NewTask{}, nil)
		f.stop()
		f.waiterServed(t)
	})
}
