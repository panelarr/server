// SPDX-License-Identifier: GPL-3.0-or-later

package limits

import (
	"context"
	"errors"
	"runtime"
	"testing"
	"time"
)

// wait starts an Acquire in the background and returns once it is in line.
func wait(ctx context.Context, t *testing.T, k *Key) <-chan error {
	t.Helper()
	before := k.Waiting()
	got := make(chan error, 1)
	go func() { got <- k.Acquire(ctx) }()
	for deadline := time.Now().Add(10 * time.Second); k.Waiting() == before; runtime.Gosched() {
		if time.Now().After(deadline) {
			t.Fatal("not in line")
		}
	}
	return got
}

// given reports whether the Acquire behind got has its slot. Slots are handed
// over before the call that frees one returns, so there is nothing to wait for.
func given(t *testing.T, k *Key, waiting int, got <-chan error) {
	t.Helper()
	if n := k.Waiting(); n != waiting {
		t.Fatalf("%d waiting, want %d", n, waiting)
	}
	if err := <-got; err != nil {
		t.Fatal(err)
	}
}

func oneSlot(size int) (*Registry, *Key, *int) {
	r := NewRegistry()
	woken := new(int)
	r.OnQueued(func() { *woken++ })
	r.Set("k", Limit{Concurrency: size})
	return r, r.For("k"), woken
}

func TestTurns(t *testing.T) {
	ctx := context.Background()
	r, k, woken := oneSlot(1)
	if err := k.Acquire(ctx); err != nil {
		t.Fatal(err)
	}
	first := wait(ctx, t, k)
	second := wait(ctx, t, k)
	r.SetQueued([]string{"k"})
	if *woken != 0 {
		t.Fatal("woken while the slot is taken")
	}

	// The queue was passed over: the slot is kept for it, not handed on.
	k.Release()
	if *woken != 1 || k.Waiting() != 2 {
		t.Fatalf("woken %d, %d waiting", *woken, k.Waiting())
	}
	if !k.TryAcquire() {
		t.Fatal("the kept slot isn't there for the queue")
	}
	// It still has work, but those waiting are next.
	r.SetQueued([]string{"k"})
	k.Release()
	given(t, k, 1, first)
	// And then the queue again.
	k.Release()
	if k.Waiting() != 1 || !k.TryAcquire() {
		t.Fatal("no second turn for the queue")
	}
	k.Release()
	given(t, k, 0, second)
}

// A slot kept for the queue goes to the next in line when the queue has
// nothing for it after all.
func TestTurnGivenUp(t *testing.T) {
	ctx := context.Background()
	r, k, _ := oneSlot(1)
	if err := k.Acquire(ctx); err != nil {
		t.Fatal(err)
	}
	got := wait(ctx, t, k)
	r.SetQueued([]string{"k"})
	k.Release()
	if k.Waiting() != 1 {
		t.Fatal("not kept")
	}
	r.SetQueued(nil)
	given(t, k, 0, got)
}

// With more than one slot, one is kept and the others are handed out.
func TestTurnsKeepOneSlot(t *testing.T) {
	ctx := context.Background()
	r, k, woken := oneSlot(2)
	for range 2 {
		if err := k.Acquire(ctx); err != nil {
			t.Fatal(err)
		}
	}
	first := wait(ctx, t, k)
	wait(ctx, t, k)
	r.SetQueued([]string{"k"})
	k.Release()
	k.Release()
	given(t, k, 1, first)
	if *woken == 0 || !k.TryAcquire() {
		t.Fatal("no slot for the queue")
	}
}

// Who gives up leaves the line, and passes on a slot given at that moment.
func TestAcquireCancelled(t *testing.T) {
	_, k, _ := oneSlot(1)
	if err := k.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	got := wait(ctx, t, k)
	cancel()
	if err := <-got; !errors.Is(err, context.Canceled) || k.Waiting() != 0 {
		t.Fatalf("%v, %d waiting", err, k.Waiting())
	}
	// Cancelled and released at once, whichever comes first.
	for range 500 {
		ctx, cancel := context.WithCancel(context.Background())
		got := wait(ctx, t, k)
		done := make(chan struct{})
		go func() { cancel(); close(done) }()
		k.Release()
		<-done
		if err := <-got; err != nil && !k.TryAcquire() {
			t.Fatal("a cancelled wait kept the slot")
		}
	}
}
