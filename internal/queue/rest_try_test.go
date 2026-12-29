// SPDX-License-Identifier: GPL-3.0-or-later

package queue_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/panelarr/server/internal/queue"
)

// round queues a check of every series, as the schedule does: one that still
// waits is the same task. Then it lets the hours pass until every healthy
// series has been checked, and returns how many tries that took. While the
// source rests with the longest wait, an hour brings one try.
func round(t *testing.T, f *fixture, s *site, series []int, broken func(int) bool, done map[int]int) int {
	t.Helper()
	ctx := context.Background()
	want := map[int]int{}
	for _, n := range series {
		if _, _, err := f.q.Enqueue(ctx, queue.NewTask{
			Kind: kindCheck, LimitKey: badSource, DedupeKey: fmt.Sprint("series:", n), Payload: payload{N: n},
		}); err != nil {
			t.Fatal(err)
		}
		if !broken(n) {
			s.mu.Lock() // the last round's checks may still record
			want[n] = done[n] + 1
			s.mu.Unlock()
		}
	}
	checked := func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		for n, times := range want {
			if done[n] < times {
				return false
			}
		}
		return true
	}
	hours := 0
	// The round's healthy checks, and then the broken ones standing alone:
	// they fail until the source rests, or have no attempts left.
	wait(t, "the round", func() bool {
		ok := checked()
		if !f.q.AtRest(kindCheck, badSource) {
			st := f.states(t, kindCheck, badSource)
			return ok && st["queued"]+st["running"] == 0
		}
		if ok {
			return true
		}
		if hours++; hours > 24 {
			t.Fatalf("a day of tries and %d healthy series are still not checked", left(s, want, done))
		}
		f.q.TryNow(kindCheck, badSource)
		return false
	})
	return hours
}

func left(s *site, want, done map[int]int) (n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for series, times := range want {
		if done[series] < times {
			n++
		}
	}
	return n
}

// A few series that always fail, at a source that is fine, don't keep the
// healthy ones from their checks: a try takes a task that hasn't failed.
func TestBrokenSeriesDoNotStopAHealthySource(t *testing.T) {
	t.Parallel()
	const healthy, rounds = 200, 3
	for _, c := range []struct {
		name   string
		broken int
		// first puts the broken series ahead of the others in the queue;
		// allFailed starts with every waiting task having failed before.
		first, allFailed bool
	}{
		{name: "12 among them", broken: 12},
		{name: "25 among them", broken: 25},
		{name: "12 first", broken: 12, first: true},
		{name: "25 first", broken: 25, first: true},
		{name: "25 first, all failed before", broken: 25, first: true, allFailed: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f, s := newSite(t, never)
			f.q.Backoff = func(int32) time.Duration { return time.Millisecond }
			total := healthy + c.broken
			broken := func(n int) bool {
				if c.first {
					return n < c.broken
				}
				return n%(total/c.broken) == 0 && n/(total/c.broken) < c.broken
			}
			series := make([]int, total)
			for i := range series {
				series[i] = i
			}
			done := map[int]int{}
			s.answer(kindCheck, badSource, func(n int) (queue.Answer, error) {
				if broken(n) {
					return queue.NoAnswer, errors.New("the page couldn't be read")
				}
				s.mu.Lock()
				done[n]++
				s.mu.Unlock()
				return queue.Answered, nil
			})
			if c.allFailed {
				f.q.SetPaused(kindCheck, true) //nolint:errcheck // a known kind
				for _, n := range series {
					if _, _, err := f.q.Enqueue(context.Background(), queue.NewTask{
						Kind: kindCheck, LimitKey: badSource, DedupeKey: fmt.Sprint("series:", n), Payload: payload{N: n},
					}); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := f.st.Pool.Exec(context.Background(), "UPDATE tasks SET last_error = 'the site was down'"); err != nil {
					t.Fatal(err)
				}
				f.start(t)
				f.q.SetPaused(kindCheck, false) //nolint:errcheck // a known kind
			} else {
				f.start(t)
			}
			for i := range rounds {
				// A round is 6 hours.
				hours := round(t, f, s, series, broken, done)
				t.Logf("round %d: %d tries", i+1, hours)
				if hours > 6 {
					t.Errorf("round %d took %d tries", i+1, hours)
				}
			}
		})
	}
}

// A try that finds its series gone has had an answer: the next one tries soon,
// not after the whole wait, and not at once either when all are gone.
func TestTryOfAGoneSeries(t *testing.T) {
	t.Parallel()
	const first, many = 50 * time.Millisecond, 40
	f, s := newSite(t, queue.RestRule{After: 3, First: first, Longest: time.Hour})
	s.answer(kindCheck, badSource, down)
	for i := range 3 {
		f.add(t, kindCheck, badSource, i, 0)
	}
	f.start(t)
	// Tries that fail until the wait is long.
	wait(t, "a long wait", func() bool {
		r := f.q.Rests()
		return len(r) == 1 && time.Until(r[0].NextTry) > 2*time.Second
	})

	// The source is back, and what is first to be tried is gone.
	s.answer(kindCheck, badSource, func(n int) (queue.Answer, error) {
		if n >= 100 && n < 100+many {
			return gone(n)
		}
		return queue.Answered, nil
	})
	f.q.SetPaused(kindCheck, true) //nolint:errcheck // a known kind
	for i := range many {
		id := f.add(t, kindCheck, badSource, 100+i, 0)
		if _, err := f.st.Pool.Exec(context.Background(), "UPDATE tasks SET run_after = now() - interval '1 hour' WHERE id = $1", id); err != nil {
			t.Fatal(err)
		}
	}
	before := s.asked(kindCheck, badSource)
	begin := time.Now()
	f.q.SetPaused(kindCheck, false) //nolint:errcheck // a known kind
	f.q.TryNow(kindCheck, badSource)
	wait(t, "the gone series and the others", func() bool {
		return f.states(t, kindCheck, badSource)["failed"] == many && f.states(t, kindCheck, badSource)["succeeded"] == 3
	})
	if took := time.Since(begin); took < (many-1)*first {
		t.Errorf("%d gone series were asked in %s, more than one per %s", many, took, first)
	}
	if got := s.asked(kindCheck, badSource) - before; got != many+3 {
		t.Errorf("asked %d times", got)
	}
}

// A source that asks to be left alone for longer than the rest's wait is.
func TestRestKeepsALongerRetryAfter(t *testing.T) {
	t.Parallel()
	f, s := newSite(t, queue.RestRule{After: 3, First: time.Millisecond, Longest: time.Millisecond})
	limited := func(int) (queue.Answer, error) {
		return queue.NoAnswer, &queue.RetryAfterError{Err: errors.New("slow down"), After: time.Hour}
	}
	s.answer(kindCheck, badSource, limited)
	for i := range 3 {
		f.add(t, kindCheck, badSource, i, 0)
	}
	f.start(t)
	wait(t, "a rest", func() bool { return len(f.q.Rests()) == 1 })
	long := func(at string) {
		t.Helper()
		f.rests(t, kindCheck, badSource)
		if next := time.Until(f.q.Rests()[0].NextTry); next < 30*time.Minute {
			t.Errorf("%s: the next try is in %s", at, next)
		}
	}
	long("at the start")
	before := s.asked(kindCheck, badSource)
	f.q.TryNow(kindCheck, badSource)
	wait(t, "a try", func() bool { return s.asked(kindCheck, badSource) == before+1 })
	long("after a try")
}

// What waits with a person's priority, from before the rest, isn't asked for
// again because the schedule or an import comes by.
func TestScheduleDoesNotWakeWhatWaits(t *testing.T) {
	t.Parallel()
	f, s := newSite(t, never)
	s.answer(kindCheck, badSource, unreadable)
	enqueue := func(n int, priority int32) {
		t.Helper()
		if _, _, err := f.q.Enqueue(context.Background(), queue.NewTask{
			Kind: kindCheck, LimitKey: badSource, DedupeKey: fmt.Sprint("series:", n), Payload: payload{N: n}, Priority: priority,
		}); err != nil {
			t.Fatal(err)
		}
	}
	const n = 30
	for i := range n {
		enqueue(i, 20)
	}
	f.start(t)
	f.rests(t, kindCheck, badSource)
	asked := func() (at time.Time) {
		t.Helper()
		if err := f.st.Pool.QueryRow(context.Background(),
			"SELECT coalesce(max(updated_at), 'epoch') FROM tasks WHERE state = 'queued' AND priority > 0").Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	before, calls := asked(), s.asked(kindCheck, badSource)
	for i := range n {
		enqueue(i, 0)
		enqueue(i, -6)
	}
	if after := asked(); !after.Equal(before) {
		t.Errorf("tasks count as asked for at %s, was %s", after, before)
	}
	time.Sleep(300 * time.Millisecond)
	if got := s.asked(kindCheck, badSource) - calls; got != 0 {
		t.Errorf("asked %d times", got)
	}
}

// A try takes a task that hasn't failed, though many that have are ahead of it.
func TestTryPrefersWhatHasNotFailed(t *testing.T) {
	t.Parallel()
	f, s := newSite(t, never)
	s.answer(kindCheck, badSource, func(n int) (queue.Answer, error) {
		if n == 1000 {
			return queue.Answered, nil
		}
		return unreadable(n)
	})
	for i := range 40 {
		f.add(t, kindCheck, badSource, i, 0)
	}
	f.start(t)
	f.rests(t, kindCheck, badSource)
	if _, err := f.st.Pool.Exec(context.Background(), "UPDATE tasks SET last_error = 'failed before' WHERE state = 'queued'"); err != nil {
		t.Fatal(err)
	}
	id := f.add(t, kindCheck, badSource, 1000, -6) // last in the queue
	f.q.TryNow(kindCheck, badSource)
	waitState(t, f.st, id, "succeeded")
}
