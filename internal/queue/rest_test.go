// SPDX-License-Identifier: GPL-3.0-or-later

package queue_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/panelarr/server/internal/events"
	"github.com/panelarr/server/internal/limits"
	"github.com/panelarr/server/internal/queue"
	"github.com/panelarr/server/internal/store/db"
)

const (
	kindCheck  = "demo.check"
	kindSearch = "demo.search"
	badSource  = "source:bad"
	goodSource = "source:good"
)

// site is what the sources answer, per kind and limit key, and how often they
// were asked. By default they answer.
type site struct {
	mu      sync.Mutex
	answers map[string]func(n int) (queue.Answer, error)
	calls   map[string]int
	running map[string]int
	most    map[string]int // calls at once
}

func (s *site) handle(ctx context.Context, task *queue.Task) (any, error) {
	var p payload
	if err := task.Decode(&p); err != nil {
		return nil, err
	}
	k := task.Kind + " " + task.LimitKey
	s.mu.Lock()
	s.calls[k]++
	s.running[k]++
	s.most[k] = max(s.most[k], s.running[k])
	answer := s.answers[k]
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.running[k]--
		s.mu.Unlock()
	}()
	select {
	case <-time.After(time.Millisecond):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if answer == nil {
		task.Answer(queue.Answered)
		return nil, nil
	}
	a, err := answer(p.N)
	task.Answer(a)
	return nil, err
}

func (s *site) answer(kind, key string, f func(n int) (queue.Answer, error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.answers[kind+" "+key] = f
	s.most[kind+" "+key] = 0
}

func (s *site) asked(kind, key string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[kind+" "+key]
}

func (s *site) atOnce(kind, key string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.most[kind+" "+key]
}

var errUnreadable = errors.New("the list couldn't be read")

// unreadable fails for good, down in a way that may pass.
func unreadable(int) (queue.Answer, error) { return queue.NoAnswer, queue.Permanent(errUnreadable) }
func down(int) (queue.Answer, error)       { return queue.NoAnswer, errors.New("the site is down") }
func gone(int) (queue.Answer, error) {
	return queue.AboutOne, queue.Permanent(errors.New("no such series"))
}

func newSite(t *testing.T, rule queue.RestRule) (*fixture, *site) {
	t.Helper()
	f := newFixture(t)
	s := &site{answers: map[string]func(int) (queue.Answer, error){}, calls: map[string]int{}, running: map[string]int{}, most: map[string]int{}}
	f.q.Rest = rule
	s.register(f.q)
	for _, key := range []string{badSource, goodSource} {
		f.limits.Set(key, limits.Limit{Concurrency: 2})
	}
	return f, s
}

func (s *site) register(q *queue.Queue) {
	for _, kind := range []string{kindCheck, kindSearch} {
		q.Register(kind, queue.Kind{Handler: s.handle, Concurrency: 8, MaxAttempts: 3})
	}
}

func (f *fixture) add(t *testing.T, kind, key string, n int, priority int32) uuid.UUID {
	t.Helper()
	task, _, err := f.q.Enqueue(context.Background(), queue.NewTask{Kind: kind, LimitKey: key, Payload: payload{N: n}, Priority: priority})
	if err != nil {
		t.Fatal(err)
	}
	return task.ID
}

func (f *fixture) states(t *testing.T, kind, key string) map[string]int {
	t.Helper()
	rows, err := f.st.Pool.Query(context.Background(), "SELECT state, count(*) FROM tasks WHERE kind = $1 AND limit_key = $2 GROUP BY state", kind, key)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var state string
		var n int
		if err := rows.Scan(&state, &n); err != nil {
			t.Fatal(err)
		}
		out[state] = n
	}
	return out
}

// wait is until for what takes many tasks: it leaves the machine to them.
func wait(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(90 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out: " + what)
		}
	}
}

func (f *fixture) rests(t *testing.T, kind, key string) {
	t.Helper()
	wait(t, "a rest", func() bool { return f.q.AtRest(kind, key) })
	wait(t, "running tasks to end", func() bool { return f.states(t, kind, key)["running"] == 0 })
}

var never = queue.RestRule{After: 10, First: time.Hour, Longest: time.Hour}

// Hundreds of tasks at a source that fails: a few calls, one at a time once
// it rests, the other source and the other kind of work go on, nothing ends as
// failed, and everything is done after the source answers again.
func TestFailingSourceRests(t *testing.T) {
	for name, failure := range map[string]func(int) (queue.Answer, error){"for good": unreadable, "may pass": down} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			n := 500
			if name == "may pass" {
				n = 100
			}
			// No try is due while the test runs, unless it asks for one, so
			// the counts don't depend on how fast the machine is.
			f, s := newSite(t, never)
			s.answer(kindCheck, badSource, failure)
			for i := range n {
				f.add(t, kindCheck, badSource, i, 0)
				f.add(t, kindCheck, goodSource, i, 0)
			}
			for i := range 20 {
				f.add(t, kindSearch, badSource, i, -6)
			}
			f.start(t)
			wait(t, "the healthy source and the other kind", func() bool {
				return f.states(t, kindCheck, goodSource)["succeeded"] == n && f.states(t, kindSearch, badSource)["succeeded"] == 20
			})
			f.rests(t, kindCheck, badSource)
			before := s.asked(kindCheck, badSource)
			if before < 10 || before > 12 {
				t.Errorf("asked %d times before the rest", before)
			}
			s.answer(kindCheck, badSource, failure) // counts calls at once anew
			for i := range 3 {
				f.q.TryNow(kindCheck, badSource)
				wait(t, "a try", func() bool { return s.asked(kindCheck, badSource) == before+1+i })
				f.rests(t, kindCheck, badSource)
			}
			if got := s.asked(kindCheck, badSource) - before; got != 3 {
				t.Errorf("%d calls for 3 tries", got)
			}
			if most := s.atOnce(kindCheck, badSource); most > 1 {
				t.Errorf("%d tries at once", most)
			}
			wait(t, "the tasks that failed to wait", func() bool { return f.states(t, kindCheck, badSource)["queued"] >= n-1 })
			if got := f.states(t, kindCheck, badSource); got["failed"] != 0 {
				t.Errorf("states %v", got)
			}
			r := f.q.Rests()
			if len(r) != 1 || r[0].Kind != kindCheck || r[0].Key != badSource || r[0].Since.IsZero() || r[0].Reason == "" {
				t.Errorf("rests %+v", r)
			}

			s.answer(kindCheck, badSource, nil)
			f.q.TryNow(kindCheck, badSource)
			wait(t, "everything to catch up", func() bool { return f.states(t, kindCheck, badSource)["succeeded"] == n })
			if r := f.q.Rests(); len(r) != 0 {
				t.Errorf("still rests: %+v", r)
			}
		})
	}
}

// Failures about one thing never count, and a success starts the count anew.
func TestWhatCountsForRest(t *testing.T) {
	t.Parallel()
	f, s := newSite(t, never)
	f.limits.Set(badSource, limits.Limit{Concurrency: 1})
	s.answer(kindCheck, badSource, func(n int) (queue.Answer, error) {
		switch {
		case n%10 == 9:
			return queue.Answered, nil
		case n >= 100:
			return gone(n)
		}
		return unreadable(n)
	})
	for i := range 160 {
		if i >= 100 && i%10 == 9 {
			continue // no success between the last ones
		}
		f.add(t, kindCheck, badSource, i, 0)
	}
	f.start(t)
	wait(t, "all to end", func() bool {
		return s.asked(kindCheck, badSource) == 154 && f.states(t, kindCheck, badSource)["failed"] == 144
	})
	if r := f.q.Rests(); len(r) != 0 {
		t.Fatalf("rests: %+v", r)
	}
	// Ten in a row, though series that are gone come between.
	for i := range 10 {
		f.add(t, kindCheck, badSource, 100, 0)
		f.add(t, kindCheck, badSource, i%9, 0)
	}
	f.rests(t, kindCheck, badSource)
}

// A restart forgets the rest, finds out again and loses no task.
func TestRestAfterRestart(t *testing.T) {
	t.Parallel()
	f, s := newSite(t, never)
	s.answer(kindCheck, badSource, unreadable)
	for i := range 100 {
		f.add(t, kindCheck, badSource, i, 0)
	}
	f.start(t)
	f.rests(t, kindCheck, badSource)
	f.stop()
	first := s.asked(kindCheck, badSource)

	again := func() {
		lim := limits.NewRegistry()
		lim.Set(badSource, limits.Limit{Concurrency: 2})
		q := queue.New(f.st, events.NewHub(), lim, nil, nil)
		q.Poll, q.Backoff, q.Rest = f.q.Poll, f.q.Backoff, f.q.Rest
		s.register(q)
		f.q, f.limits = q, lim
		f.start(t)
	}
	again()
	f.rests(t, kindCheck, badSource)
	if n := s.asked(kindCheck, badSource) - first; n < 10 || n > 12 {
		t.Errorf("asked %d times to find out again", n)
	}
	wait(t, "all to wait", func() bool { return f.states(t, kindCheck, badSource)["queued"] == 100 })
	f.stop()
	s.answer(kindCheck, badSource, nil)
	again()
	wait(t, "everything to catch up", func() bool { return f.states(t, kindCheck, badSource)["succeeded"] == 100 })
}

// What a person asks for during a rest is tried at once. When it fails it
// waits like the others, and when it succeeds the others go on.
func TestPersonDuringRest(t *testing.T) {
	t.Parallel()
	f, s := newSite(t, never)
	s.answer(kindCheck, badSource, unreadable)
	for i := range 50 {
		f.add(t, kindCheck, badSource, i, 0)
	}
	f.start(t)
	f.rests(t, kindCheck, badSource)
	before := s.asked(kindCheck, badSource)

	id := f.add(t, kindCheck, badSource, 1000, 20)
	wait(t, "the person's task", func() bool { return s.asked(kindCheck, badSource) == before+1 })
	task := waitState(t, f.st, id, "queued")
	if task.Priority != 0 || task.Attempts != 0 || task.LastError != errUnreadable.Error() {
		t.Errorf("task after its try: %+v", task)
	}
	// Asked for together, they need only a few calls to find out.
	if err := f.st.InTx(context.Background(), func(dbq *db.Queries, _ pgx.Tx) error {
		for i := range 300 {
			if _, _, err := f.q.EnqueueWith(context.Background(), dbq, queue.NewTask{
				Kind: kindCheck, LimitKey: badSource, Payload: payload{N: i}, Priority: 20,
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f.q.TryNow(kindSearch, badSource) // nothing rests there
	wait(t, "the first of many", func() bool { return s.asked(kindCheck, badSource) > before+1 })
	time.Sleep(500 * time.Millisecond)
	if n := s.asked(kindCheck, badSource) - before - 1; n > 4 {
		t.Errorf("asking for 300 at once asked the source %d times", n)
	}

	s.answer(kindCheck, badSource, nil)
	f.add(t, kindCheck, badSource, 1001, 20)
	wait(t, "everything to catch up", func() bool { return f.states(t, kindCheck, badSource)["succeeded"] == 352 })
}

// A person who retries a task by hand at a source that rests gets it tried, and
// a try brought forward runs now without making the wait longer.
func TestRetryByHandAndTryNow(t *testing.T) {
	t.Parallel()
	f, s := newSite(t, queue.RestRule{After: 3, First: time.Hour, Longest: 4 * time.Hour})
	s.answer(kindCheck, badSource, gone)
	id := f.add(t, kindCheck, badSource, 0, -6)
	f.start(t)
	waitState(t, f.st, id, "failed")
	s.answer(kindCheck, badSource, unreadable)
	for i := range 5 {
		f.add(t, kindCheck, badSource, i, 0)
	}
	f.rests(t, kindCheck, badSource)

	before := s.asked(kindCheck, badSource)
	if _, err := f.q.Retry(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	wait(t, "the retry", func() bool { return s.asked(kindCheck, badSource) == before+1 })
	f.rests(t, kindCheck, badSource)

	for i := range 3 {
		f.q.TryNow(kindCheck, badSource)
		wait(t, "a try", func() bool { return s.asked(kindCheck, badSource) == before+2+i })
		f.rests(t, kindCheck, badSource)
	}
	if next := time.Until(f.q.Rests()[0].NextTry); next > time.Hour {
		t.Errorf("the next try is in %s", next)
	}
}

// A try that is cancelled, or finds nothing to ask, leaves its turn to the next
// task instead of using it up.
func TestTryThatAsksNothing(t *testing.T) {
	t.Parallel()
	f, s := newSite(t, queue.RestRule{After: 3, First: time.Hour, Longest: time.Hour})
	s.answer(kindCheck, badSource, unreadable)
	for i := range 3 {
		f.add(t, kindCheck, badSource, i, 0)
	}
	f.start(t)
	f.rests(t, kindCheck, badSource)

	started := make(chan struct{}, 1)
	release := make(chan struct{})
	s.answer(kindCheck, badSource, func(n int) (queue.Answer, error) {
		switch n {
		case 100:
			started <- struct{}{}
			<-release
			return queue.NoAnswer, context.Canceled
		case 101:
			return queue.AskedNothing, nil
		}
		return queue.Answered, nil
	})
	cut := f.add(t, kindCheck, badSource, 100, 0)
	f.add(t, kindCheck, badSource, 101, 0)
	first := func(id uuid.UUID, at string) {
		if _, err := f.st.Pool.Exec(context.Background(), "UPDATE tasks SET run_after = now() - $2::interval WHERE id = $1", id, at); err != nil {
			t.Fatal(err)
		}
	}
	first(cut, "1 hour")
	f.q.TryNow(kindCheck, badSource)
	<-started
	if r := f.q.Rests(); len(r) != 1 || !r[0].NextTry.IsZero() {
		t.Errorf("during a try: %+v", r)
	}
	if _, err := f.q.Cancel(context.Background(), cut); err != nil {
		t.Fatal(err)
	}
	close(release)
	wait(t, "the others", func() bool { return f.states(t, kindCheck, badSource)["succeeded"] == 4 })
	if got := f.states(t, kindCheck, badSource); got["cancelled"] != 1 {
		t.Errorf("states %v", got)
	}
}

// A task asked for again while it runs is tried once more when it fails.
func TestAskedAgainDuringTry(t *testing.T) {
	t.Parallel()
	f, s := newSite(t, queue.RestRule{After: 1, First: time.Hour, Longest: time.Hour})
	started, release := make(chan struct{}, 4), make(chan struct{}, 4)
	s.answer(kindCheck, badSource, func(n int) (queue.Answer, error) {
		started <- struct{}{}
		<-release
		return unreadable(n)
	})
	ask := func() db.Task {
		task, _, err := f.q.Enqueue(context.Background(), queue.NewTask{Kind: kindCheck, LimitKey: badSource, DedupeKey: "one", Payload: payload{}, Priority: 20, Again: true})
		if err != nil {
			t.Fatal(err)
		}
		return task
	}
	task := ask()
	f.start(t)
	<-started
	ask()
	release <- struct{}{}
	<-started
	release <- struct{}{}
	f.rests(t, kindCheck, badSource)
	time.Sleep(100 * time.Millisecond)
	if got := waitState(t, f.st, task.ID, "queued"); got.Priority != 0 || s.asked(kindCheck, badSource) != 2 {
		t.Errorf("asked %d times, task %+v", s.asked(kindCheck, badSource), got)
	}
}
