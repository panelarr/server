// SPDX-License-Identifier: GPL-3.0-or-later

package limits

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// wait starts an Acquire of background work and returns once it is in line.
func wait(ctx context.Context, t *testing.T, k *Key) <-chan error {
	t.Helper()
	return waitAs(ctx, t, k, Background)
}

func waitAs(ctx context.Context, t *testing.T, k *Key, who Class) <-chan error {
	t.Helper()
	before := k.Waiting()
	got := make(chan error, 1)
	go func() { got <- k.Acquire(ctx, who) }()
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
	if err := k.Acquire(context.Background(), Background); err != nil {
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
		if k.Acquire(ctx, Person) == nil {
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

// People, background callers and queued work at random, with a rate, and who
// waits may give up at any moment: the cap holds, everyone who stays gets
// through, and no slot is lost.
func TestTurnsAtRandom(t *testing.T) {
	for _, size := range []int{1, 2} {
		t.Run(fmt.Sprint(size), func(t *testing.T) { turnsAtRandom(t, size) })
	}
}

func turnsAtRandom(t *testing.T, size int) {
	r := NewRegistry()
	r.Set("k", Limit{Concurrency: size, Every: 20 * time.Microsecond, Burst: 1})
	k := r.For("k")
	var held atomic.Int32
	use := func(ctx context.Context, who Class) {
		if n := held.Add(1); int(n) > size {
			t.Errorf("%d slots held", n)
		}
		_ = k.Wait(ctx, who)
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
	for i := range 12 {
		who := Class(i % 2)
		callers.Go(func() {
			for n := range 200 {
				ctx, cancel := context.WithCancel(context.Background())
				if n%4 != 0 { // some stay until it is their turn
					time.AfterFunc(rand.N(500*time.Microsecond), cancel)
				}
				if err := k.Acquire(ctx, who); err == nil {
					use(ctx, who)
					k.Release()
				} else if n%4 == 0 {
					t.Error(err)
				}
				cancel()
			}
		})
	}
	stop := make(chan struct{})
	queued := 0
	queue.Go(func() {
		for {
			switch {
			case k.TryAcquire():
				queued++
				use(context.Background(), Background)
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
	if queued == 0 {
		t.Error("queued work never had a turn")
	}
	if n := acquire(k, size+1); n != size || k.Waiting() != 0 || k.rate.len() != 0 {
		t.Fatalf("%d slots left of %d, %d waiting, %d for the rate", n, size, k.Waiting(), k.rate.len())
	}
}
