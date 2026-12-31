// SPDX-License-Identifier: GPL-3.0-or-later

package queue_test

import (
	"context"
	"testing"
	"time"

	"github.com/panelarr/server/internal/limits"
	"github.com/panelarr/server/internal/queue"
)

// A claim that goes on to a second batch starts the task that tries a resting
// source once: more than a batch of others wait for a source with one slot.
func TestATryStartsOnce(t *testing.T) {
	t.Parallel()
	f, s := newSite(t, queue.RestRule{After: 1, First: time.Hour, Longest: time.Hour})
	f.limits.Set(goodSource, limits.Limit{Concurrency: 1})
	s.answer(kindCheck, badSource, unreadable)
	f.add(t, kindCheck, badSource, 0, 0)
	f.start(t)
	f.rests(t, kindCheck, badSource)

	if err := f.q.SetPaused(kindCheck, true); err != nil {
		t.Fatal(err)
	}
	const others = 60
	for i := range others {
		f.add(t, kindCheck, goodSource, i, 0)
	}
	f.q.TryNow(kindCheck, badSource)
	if err := f.q.SetPaused(kindCheck, false); err != nil {
		t.Fatal(err)
	}
	wait(t, "the others", func() bool { return f.states(t, kindCheck, goodSource)["succeeded"] == others })
	f.rests(t, kindCheck, badSource)
	if n := s.asked(kindCheck, badSource); n != 2 {
		t.Errorf("the resting source was asked %d times, want once and one try", n)
	}
}

// A try that is due while callers hold every slot of its source has one kept
// for it, and runs when a caller lets go.
func TestATryWaitsForASlot(t *testing.T) {
	t.Parallel()
	f, s := newSite(t, queue.RestRule{After: 1, First: time.Hour, Longest: time.Hour})
	s.answer(kindCheck, badSource, unreadable)
	f.add(t, kindCheck, badSource, 0, 0)
	f.start(t)
	f.rests(t, kindCheck, badSource)

	key := f.limits.For(badSource)
	for range 2 {
		if err := key.Acquire(context.Background(), limits.Person); err != nil {
			t.Fatal(err)
		}
	}
	f.q.TryNow(kindCheck, badSource)
	time.Sleep(200 * time.Millisecond)
	if n := s.asked(kindCheck, badSource); n != 1 {
		t.Fatalf("asked %d times with no slot free", n)
	}
	// The next caller stands behind the try.
	got := make(chan error)
	go func() { got <- key.Acquire(context.Background(), limits.Background) }()
	for key.Waiting() == 0 {
		time.Sleep(time.Millisecond)
	}
	key.Release()
	wait(t, "the try", func() bool { return s.asked(kindCheck, badSource) == 2 })
	if err := <-got; err != nil {
		t.Fatal(err)
	}
	key.Release()
	key.Release()
}
