// SPDX-License-Identifier: GPL-3.0-or-later

package limits

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"
)

// People go first, and every fifth turn is background work's while it waits.
func TestLineOrder(t *testing.T) {
	var l line
	names := map[*waiter]string{}
	add := func(who Class, name string) *waiter {
		w := l.join(who, last)
		names[w] = name
		return w
	}
	order := func(n int) string {
		var got []string
		for range n {
			w := l.next()
			if w == nil {
				break
			}
			got = append(got, names[w])
		}
		return strings.Join(got, " ")
	}
	add(Background, "a")
	add(Background, "b")
	gone := add(Background, "gone")
	add(Background, "c")
	for _, n := range []string{"1", "2", "3", "4", "5", "6", "7", "8", "9"} {
		add(Person, n)
	}
	if !l.leave(gone) || l.leave(gone) {
		t.Fatal("leaving")
	}
	if got := order(99); got != "1 2 3 4 a 5 6 7 8 b 9 c" {
		t.Fatal(got)
	}
	// People who went while no background work waited don't count.
	for range 6 {
		add(Person, "p")
	}
	if got := order(5); got != "p p p p p" {
		t.Fatal(got)
	}
	add(Background, "d")
	if got := order(9); got != "p d" {
		t.Fatal(got)
	}
}

// People who went before background work that left don't count for the one that
// comes later.
func TestLineCountsAnew(t *testing.T) {
	var l line
	people := func(n int) {
		t.Helper()
		for range n {
			l.join(Person, last)
			if w := l.next(); w == nil || w.who != Person {
				t.Fatal("not a person's turn")
			}
		}
	}
	gone := l.join(Background, last)
	people(3)
	l.leave(gone)
	people(1)
	l.join(Background, last)
	people(4)
	l.join(Person, last)
	if l.next().who != Background {
		t.Fatal("not the background's turn")
	}
}

// A person gets the next free slot, before background callers and a slot
// kept for queued work, which take turns.
func TestPersonBeforeBackground(t *testing.T) {
	ctx := context.Background()
	_, k, _ := oneSlot(1)
	hold(t, k)
	first := wait(ctx, t, k)
	second := wait(ctx, t, k)
	k.Keep()
	person := waitAs(ctx, t, k, Person)
	k.Release()
	given(t, k, 2, person)
	k.Release() // queued work's turn, after one of the background
	if k.Waiting() != 2 || !k.TryAcquire() {
		t.Fatal("not kept")
	}
	person = waitAs(ctx, t, k, Person)
	k.ReleaseQueued()
	given(t, k, 2, person)
	// Queued work was the last of the background: another one is before it.
	k.Keep()
	k.Release()
	given(t, k, 1, first)
	k.Release()
	if k.Waiting() != 1 || !k.TryAcquire() {
		t.Fatal("not kept the second time")
	}
	k.ReleaseQueued()
	given(t, k, 0, second)
}

// waitRate starts a Wait and returns once it is in line.
func waitRate(ctx context.Context, t *testing.T, k *Key, who Class, done func(error)) {
	t.Helper()
	n := func() int { k.mu.Lock(); defer k.mu.Unlock(); return k.rate.waiting(who) }
	before := n()
	go func() { done(k.Wait(ctx, who)) }()
	for deadline := time.Now().Add(10 * time.Second); n() == before; runtime.Gosched() {
		if time.Now().After(deadline) {
			t.Fatal("not in line")
		}
	}
}

// The rate has the same order as the slots, and who gives up leaves the line
// without using it up.
func TestRateOrder(t *testing.T) {
	const every = 300 * time.Millisecond
	r := NewRegistry()
	r.Set("k", Limit{Concurrency: 1, Every: every, Burst: 1})
	k := r.For("k")
	start := time.Now()
	if err := k.Wait(context.Background(), Person); err != nil {
		t.Fatal(err)
	}
	got := make(chan string, 3)
	say := func(name string) func(error) {
		return func(err error) {
			if err != nil {
				name += ": " + err.Error()
			}
			got <- name
		}
	}
	gone, cancel := context.WithCancel(context.Background())
	waitRate(gone, t, k, Background, say("gone"))
	waitRate(context.Background(), t, k, Background, say("cover"))
	waitRate(context.Background(), t, k, Person, say("page"))
	cancel()
	for _, want := range []string{"gone: context canceled", "page", "cover"} {
		if g := <-got; g != want {
			t.Fatalf("%s, want %s", g, want)
		}
	}
	if took := time.Since(start); took < 2*every-10*time.Millisecond {
		t.Fatalf("too fast: %s", took)
	}
}

// Who can't have a turn in time is told so at once.
func TestWaitTooLate(t *testing.T) {
	r := NewRegistry()
	r.Set("k", Limit{Concurrency: 1, Every: time.Hour, Burst: 1})
	k := r.For("k")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := k.Wait(ctx, Background); err != nil {
		t.Fatal(err)
	}
	if err := k.Wait(ctx, Background); !errors.Is(err, ErrTooLate) || k.rate.len() != 0 {
		t.Fatalf("%v, %d in line", err, k.rate.len())
	}
	waitRate(context.Background(), t, k, Person, func(error) {})
	if d := k.Delay(); d < 119*time.Minute || d > 2*time.Hour {
		t.Fatalf("a second person's delay: %s", d)
	}
}
