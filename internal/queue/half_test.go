// SPDX-License-Identifier: GPL-3.0-or-later

package queue_test

import (
	"context"
	"testing"
	"time"

	"github.com/panelarr/server/internal/limits"
	"github.com/panelarr/server/internal/queue"
)

// halfFixture is a queue of which only wake-ups start claims, with sources
// that people or imports keep busy. Its tasks of the kind "demo.search" run
// until the test ends them; one without a source takes a worker and a place
// for the whole test.
type halfFixture struct {
	*fixture
	started chan string // the limit key of each task that starts
	end     chan struct{}
	sources map[string]*busySource
}

// busySource has one slot, which a caller holds while another waits for it.
type busySource struct {
	key *limits.Key
	got chan error
}

func newHalfFixture(t *testing.T, workers, places int) *halfFixture {
	t.Helper()
	f := &halfFixture{
		fixture: newFixture(t), started: make(chan string, 16), end: make(chan struct{}),
		sources: map[string]*busySource{},
	}
	f.q.Workers = workers
	f.q.Poll = time.Hour
	f.q.Register("demo.search", queue.Kind{Concurrency: places, Handler: func(ctx context.Context, task *queue.Task) (any, error) {
		f.started <- task.LimitKey
		end := f.end
		if task.LimitKey == "" {
			end = nil
		}
		select {
		case <-end:
		case <-ctx.Done():
		}
		return nil, ctx.Err()
	}})
	return f
}

func (f *halfFixture) busy(t *testing.T, name string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	f.limits.Set(name, limits.Limit{Concurrency: 1})
	s := &busySource{key: f.limits.For(name), got: make(chan error, 1)}
	if err := s.key.Acquire(ctx, limits.Background); err != nil {
		t.Fatal(err)
	}
	go func() { s.got <- s.key.Acquire(ctx, limits.Background) }()
	until(t, "a caller in line", func() bool { return s.key.Waiting() == 1 })
	f.sources[name] = s
}

func (f *halfFixture) next(t *testing.T, want string) {
	t.Helper()
	select {
	case got := <-f.started:
		if got != want {
			t.Fatalf("a task of %q started, want one of %q", got, want)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("no task of %q started", want)
	}
}

// callerNext ends the first caller's use of a source's slot and wants the
// waiting one to have it: no slot was kept for a task.
func (f *halfFixture) callerNext(t *testing.T, name string) {
	t.Helper()
	s := f.sources[name]
	s.key.Release()
	select {
	case err := <-s.got:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("%s: a slot was kept for its task", name)
	}
}

// taskNext ends the first caller's use of a source's slot and wants its task to
// start: the slot was kept for it.
func (f *halfFixture) taskNext(t *testing.T, name string) {
	t.Helper()
	f.sources[name].key.Release()
	f.next(t, name)
}

// inHalf leaves a task of one source running, a newer one of another source
// waiting with the only place in the half, and a task without a source running.
// There is room for one more.
func inHalf(t *testing.T, workers, places int) *halfFixture {
	t.Helper()
	f := newHalfFixture(t, workers, places)
	f.busy(t, "source:older")
	f.busy(t, "source:newer")
	insertWaiting(t, f.fixture, "demo.search", "source:older", 2)
	insertWaiting(t, f.fixture, "demo.search", "source:newer", 1)
	insertWaiting(t, f.fixture, "demo.search", "", 1)
	f.start(t)
	f.next(t, "")
	// The older source's first task runs; the newer one's gets the half.
	f.taskNext(t, "source:older")
	return f
}

// A source that has its task in line within the half keeps that place when an
// older task of another source is due again: else it could wait for that
// source's whole backlog.
func TestPlaceInHalfIsKept(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ workers, places int }{
		"half of the workers": {3, 8},
		"half of the places":  {8, 3},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := inHalf(t, c.workers, c.places)
			// Other work is due for the worker and place that are left.
			insertWaiting(t, f.fixture, "demo.search", "", 1)
			f.end <- struct{}{}
			f.next(t, "") // the claim after it has decided
			f.taskNext(t, "source:newer")
		})
	}
}

// A task with a higher priority still takes the place.
func TestHigherPriorityTakesPlaceInHalf(t *testing.T) {
	t.Parallel()
	f := inHalf(t, 3, 8)
	f.busy(t, "source:person")
	if _, _, err := f.q.Enqueue(context.Background(), queue.NewTask{Kind: "demo.search", LimitKey: "source:person", Priority: 10}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	f.callerNext(t, "source:newer")
	f.taskNext(t, "source:person")
}

// The last step of a claim gives the tasks beyond the half what is left, and no
// more: one for each free worker and place of the kind.
func TestNoPlaceBeyondWhatIsLeft(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ workers, places int }{
		"workers": {3, 8},
		"places":  {8, 3},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newHalfFixture(t, c.workers, c.places)
			for _, s := range []string{"source:a", "source:b", "source:c"} {
				f.busy(t, s)
				insertWaiting(t, f.fixture, "demo.search", s, 1)
			}
			insertWaiting(t, f.fixture, "demo.search", "", 1)
			f.start(t)
			f.next(t, "")
			// a's task is within the half and b's has what is left.
			f.callerNext(t, "source:c")
			f.taskNext(t, "source:b")
		})
	}
}
