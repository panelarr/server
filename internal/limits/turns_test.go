// SPDX-License-Identifier: GPL-3.0-or-later

package limits

import (
	"context"
	"errors"
	"math/rand/v2"
	"runtime"
	"sync"
	"sync/atomic"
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

func hold(t *testing.T, k *Key) {
	t.Helper()
	if err := k.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestTurns(t *testing.T) {
	ctx := context.Background()
	_, k, woken := oneSlot(1)
	hold(t, k)
	first := wait(ctx, t, k)
	second := wait(ctx, t, k)
	if k.TryAcquire() || !k.Keep() || *woken != 0 {
		t.Fatal("no slot kept, or woken while it is taken")
	}

	// The slot is kept for the queue, not handed on.
	k.Release()
	if *woken != 1 || k.Waiting() != 2 {
		t.Fatalf("woken %d, %d waiting", *woken, k.Waiting())
	}
	if !k.TryAcquire() {
		t.Fatal("the kept slot isn't there for the queue")
	}
	// It has more work, but holds every slot: those waiting are next.
	if k.Keep() {
		t.Fatal("a second turn in a row")
	}
	k.ReleaseQueued()
	given(t, k, 1, first)
	// And then the queue again.
	if !k.Keep() {
		t.Fatal("no second turn for the queue")
	}
	k.Release()
	if k.Waiting() != 1 || !k.TryAcquire() {
		t.Fatal("the second kept slot isn't there")
	}
	k.ReleaseQueued()
	given(t, k, 0, second)
}

// A kept slot goes to the next in line when the queue has nothing for it
// after all.
func TestTurnGivenUp(t *testing.T) {
	_, k, _ := oneSlot(1)
	hold(t, k)
	got := wait(context.Background(), t, k)
	k.Keep()
	k.Release()
	if k.Waiting() != 1 {
		t.Fatal("not kept")
	}
	k.Withdraw()
	given(t, k, 0, got)
}

// With more than one slot, one is kept and the others are handed out.
func TestTurnsKeepOneSlot(t *testing.T) {
	ctx := context.Background()
	_, k, woken := oneSlot(2)
	hold(t, k)
	hold(t, k)
	first := wait(ctx, t, k)
	wait(ctx, t, k)
	k.Keep()
	k.Release()
	k.Release()
	given(t, k, 1, first)
	if *woken == 0 || !k.TryAcquire() {
		t.Fatal("no slot for the queue")
	}
}

// A slot that freed between looking for one and asking to keep it is kept,
// and the queue is told.
func TestKeepFreeSlot(t *testing.T) {
	_, k, woken := oneSlot(1)
	if !k.Keep() || *woken != 1 || !k.TryAcquire() {
		t.Fatalf("not kept, woken %d", *woken)
	}
}

// A new cap doesn't strand those who wait for the old one: nothing is kept
// of it any more, now or later.
func TestSetWhileKept(t *testing.T) {
	ctx := context.Background()
	for _, freedFirst := range []bool{true, false} {
		r, k, _ := oneSlot(1)
		hold(t, k)
		got := wait(ctx, t, k)
		k.Keep()
		if freedFirst {
			k.Release()
		}
		r.Set("k", Limit{Concurrency: 3})
		if !freedFirst {
			if k.Keep() {
				t.Fatal("a slot of the old cap kept")
			}
			k.Release()
		}
		given(t, k, 0, got)
		if n := acquire(r.For("k"), 4); n != 3 {
			t.Fatalf("%d slots of the new cap", n)
		}
	}
}

// Who gives up leaves the line.
func TestAcquireCancelled(t *testing.T) {
	_, k, _ := oneSlot(1)
	hold(t, k)
	ctx, cancel := context.WithCancel(context.Background())
	got := wait(ctx, t, k)
	cancel()
	if err := <-got; !errors.Is(err, context.Canceled) || k.Waiting() != 0 {
		t.Fatalf("%v, %d waiting", err, k.Waiting())
	}
}

// Who gives up at the moment they are given a slot passes it on. With the
// slot free and the context done, Go picks either at random: 200 tries see
// both, and one slot lost would leave none for the next.
func TestAcquireGivenAndCancelled(t *testing.T) {
	_, k, _ := oneSlot(1)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	gaveUp := 0
	for range 200 {
		if k.Acquire(ctx) == nil {
			k.Release()
		} else {
			gaveUp++
		}
		if !k.TryAcquire() {
			t.Fatal("a cancelled wait kept the slot")
		}
		k.ReleaseQueued()
	}
	if gaveUp == 0 || gaveUp == 200 {
		t.Fatalf("gave up %d times of 200", gaveUp)
	}
}

// Callers and queued work at random: the cap holds, and no slot is lost.
func TestTurnsAtRandom(t *testing.T) {
	const size = 2
	r := NewRegistry()
	r.Set("k", Limit{Concurrency: size})
	k := r.For("k")
	var held atomic.Int32
	use := func() {
		if n := held.Add(1); n > size {
			t.Errorf("%d slots held", n)
		}
		time.Sleep(rand.N(50 * time.Microsecond))
		held.Add(-1)
	}
	woken := make(chan struct{}, 1)
	r.OnQueued(func() {
		select {
		case woken <- struct{}{}:
		default:
		}
	})
	var callers, queue sync.WaitGroup
	for range 5 {
		callers.Go(func() {
			for range 300 {
				ctx, cancel := context.WithTimeout(context.Background(), rand.N(300*time.Microsecond))
				if k.Acquire(ctx) == nil {
					use()
					k.Release()
				}
				cancel()
			}
		})
	}
	stop := make(chan struct{})
	queue.Go(func() {
		for {
			switch {
			case k.TryAcquire():
				use()
				k.ReleaseQueued()
			case k.Keep() && rand.N(4) == 0:
				k.Withdraw()
			}
			select {
			case <-stop:
				k.Withdraw()
				return
			case <-woken:
			case <-time.After(rand.N(100 * time.Microsecond)):
			}
		}
	})
	callers.Wait()
	close(stop)
	queue.Wait()
	if n := acquire(k, size+1); n != size || k.Waiting() != 0 {
		t.Fatalf("%d slots left of %d, %d waiting", n, size, k.Waiting())
	}
}
