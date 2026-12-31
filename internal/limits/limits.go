// SPDX-License-Identifier: GPL-3.0-or-later

// Package limits caps work per key (a source, later a host): how many
// tasks run at once, and how fast requests go. The caps hold across all
// users' work. They live in memory, which fits a single server instance.
package limits

import (
	"context"
	"errors"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// Limit is the cap of one key.
type Limit struct {
	// Concurrency is how many tasks may hold the key at once (at least 1).
	Concurrency int
	// Every is the time between two requests; 0 means no rate limit.
	Every time.Duration
	// Burst is how many requests may go at once after a quiet spell.
	Burst int
}

// Default is the cap of keys nobody set: polite to sites that said
// nothing about their limits.
var Default = Limit{Concurrency: 2, Every: 500 * time.Millisecond, Burst: 4}

// Key is the live cap of one key: its slots and its rate. Those who wait for
// either stand in a line, which says who is next (see line).
//
// The slots are shared by callers that wait for one (Acquire) and by queued
// work, which takes one that is free when it looks (TryAcquire). Queued work
// that finds callers holding slots may have one kept for it (Keep): then it
// has a place in the line, too. So steady callers can't shut it out. It can't
// shut them out either: while it holds every slot, none is kept.
type Key struct {
	freed func() // tells the queue that a slot is kept for it

	mu         sync.Mutex
	size, used int // used includes a slot kept for queued work
	callers    int // how many of used are held through Acquire
	slots      line
	place      *waiter // of queued work in slots
	kept       bool    // a slot is free for queued work alone
	queueLast  bool    // queued work had the last background turn
	replaced   bool    // by a new cap: nothing is kept any more

	every   time.Duration // 0: no rate
	limiter *rate.Limiter
	rate    line
	timed   bool // a timer will let the next in rate go
}

// Registry holds the caps of every key.
type Registry struct {
	mu   sync.Mutex
	keys map[string]*Key
	set  map[string]Limit
	wake []func()
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry {
	return &Registry{keys: map[string]*Key{}, set: map[string]Limit{}}
}

func (r *Registry) newKey(l Limit) *Key {
	if l.Concurrency < 1 {
		l.Concurrency = 1
	}
	k := &Key{size: l.Concurrency, freed: r.notify}
	if l.Every > 0 {
		k.every, k.limiter = l.Every, rate.NewLimiter(rate.Every(l.Every), max(l.Burst, 1))
	}
	return k
}

// Set changes a key's cap. Work holding or waiting for the old cap finishes
// under it.
func (r *Registry) Set(key string, l Limit) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if old, ok := r.set[key]; ok && old == l {
		return
	}
	r.set[key] = l
	old := r.keys[key]
	r.keys[key] = r.newKey(l)
	if old != nil {
		old.replace()
	}
}

// Limit returns the cap set for key, if any.
func (r *Registry) Limit(key string) (Limit, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	l, ok := r.set[key]
	return l, ok
}

// For returns the live cap of key.
func (r *Registry) For(key string) *Key {
	r.mu.Lock()
	defer r.mu.Unlock()
	k, ok := r.keys[key]
	if !ok {
		k = r.newKey(Default)
		r.keys[key] = k
	}
	return k
}

// Full lists the keys whose slots are all taken by queued work, so that more
// of it can neither take nor keep one now. It is never nil.
func (r *Registry) Full() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	full := []string{}
	for name, k := range r.keys {
		k.mu.Lock()
		if k.used >= k.size && k.callers == 0 && !k.kept {
			full = append(full, name)
		}
		k.mu.Unlock()
	}
	return full
}

// OnQueued adds a function to call when a slot is free and kept for queued
// work. It must not block.
func (r *Registry) OnQueued(f func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.wake = append(r.wake, f)
}

func (r *Registry) notify() {
	r.mu.Lock()
	wake := r.wake
	r.mu.Unlock()
	for _, f := range wake {
		f()
	}
}

// Keep has a slot kept for queued work that TryAcquire refused one, and
// reports whether it does. It doesn't when queued work holds all slots
// itself. The slot is kept when its turn among the background work comes:
// next, or after one other if the last one was queued work already. Whoever
// asks takes the slot with TryAcquire once OnQueued tells, or gives it up with
// Withdraw.
func (k *Key) Keep() bool {
	k.mu.Lock()
	ok := !k.replaced && (k.kept || k.used < k.size || k.callers > 0)
	if ok && !k.kept && k.place == nil {
		at := 0
		if k.queueLast {
			at = 1
		}
		k.place = k.slots.join(Background, at)
	}
	free := k.hand()
	k.mu.Unlock()
	k.tell(free)
	return ok
}

// Withdraw stops keeping a slot for queued work.
func (k *Key) Withdraw() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.withdraw()
}

func (k *Key) withdraw() {
	if k.place != nil {
		k.slots.leave(k.place)
		k.place = nil
	}
	if k.kept {
		k.kept = false
		k.used--
	}
	k.hand()
}

func (k *Key) replace() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.replaced = true
	k.withdraw()
}

// hand gives free slots to those in line. It reports whether one is kept for
// queued work. Call with k.mu held.
func (k *Key) hand() bool {
	for k.used < k.size {
		w := k.slots.next()
		if w == nil {
			break
		}
		k.used++
		if w == k.place {
			k.place, k.kept = nil, true
			continue
		}
		k.callers++
		if w.who == Background {
			k.queueLast = false
		}
		close(w.ready)
	}
	return k.kept
}

func (k *Key) tell(free bool) {
	if free && k.freed != nil {
		k.freed()
	}
}

// Acquire waits for a concurrency slot; Release gives it back.
func (k *Key) Acquire(ctx context.Context, who Class) error {
	return k.AcquireIf(ctx, who, nil)
}

// AcquireIf is Acquire for a caller that may not want to stand in the line: ok
// is told how many wait in it, and unless it agrees the caller doesn't join and
// gets ErrTooLate. Both happen as one, so nobody joins in between. A nil ok
// always agrees. ok must not use this key.
func (k *Key) AcquireIf(ctx context.Context, who Class, ok func(waiting int) bool) error {
	k.mu.Lock()
	if ok != nil && !ok(k.slots.len()) {
		k.mu.Unlock()
		return ErrTooLate
	}
	w := k.slots.join(who, last)
	free := k.hand()
	k.mu.Unlock()
	k.tell(free)
	select {
	case <-w.ready:
		return nil
	case <-ctx.Done():
	}
	k.mu.Lock()
	left := k.slots.leave(w)
	k.mu.Unlock()
	if !left {
		k.Release() // given just now: pass it on
	}
	return ctx.Err()
}

// Release frees a slot taken with Acquire.
func (k *Key) Release() { k.release(true) }

// TryAcquire takes a concurrency slot for queued work, if one is free;
// ReleaseQueued gives it back.
func (k *Key) TryAcquire() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	if !k.kept {
		// Nobody is in line while a slot is free.
		if k.used >= k.size {
			return false
		}
		k.used++
	}
	k.kept, k.queueLast = false, true
	return true
}

// Free says whether TryAcquire would get a slot now.
func (k *Key) Free() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.kept || k.used < k.size
}

// ReleaseQueued frees a slot taken with TryAcquire.
func (k *Key) ReleaseQueued() { k.release(false) }

func (k *Key) release(caller bool) {
	k.mu.Lock()
	k.used--
	if caller {
		k.callers--
	}
	free := k.hand()
	k.mu.Unlock()
	k.tell(free)
}

// Slots is how many may hold the key at once.
func (k *Key) Slots() int { return k.size }

// Waiting is how many wait in Acquire.
func (k *Key) Waiting() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	n := k.slots.len()
	if k.place != nil {
		n--
	}
	return n
}

// ErrTooLate: the request's turn would come after the context's deadline.
var ErrTooLate = errors.New("limits: too many requests before this one")

// Wait blocks until the next request may go. It doesn't wait at all when its
// turn can't come before ctx's deadline.
func (k *Key) Wait(ctx context.Context, who Class) error {
	if err := ctx.Err(); err != nil || k.every == 0 {
		return err
	}
	k.mu.Lock()
	before := k.rate.waiting(who)
	w := k.rate.join(who, last)
	k.pace()
	if by, ok := ctx.Deadline(); ok && k.until(before+1) > time.Until(by) && k.rate.leave(w) {
		k.mu.Unlock()
		return ErrTooLate
	}
	k.mu.Unlock()
	select {
	case <-w.ready:
		return nil
	case <-ctx.Done():
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if !k.rate.leave(w) {
		return nil // it may go: that can't be taken back
	}
	return ctx.Err()
}

// TooLate tells whether the rate can't let a request go before ctx's deadline
// that comes after all who wait for it now and ahead more. It can still be too
// late when this says no: others may go before.
func (k *Key) TooLate(ctx context.Context, ahead int) bool {
	by, ok := ctx.Deadline()
	if !ok || k.every == 0 {
		return false
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.until(k.rate.len()+ahead+1) > time.Until(by)
}

// pace lets those in line for the rate go, as many as may now, and comes back
// when the next one may. Call with k.mu held.
func (k *Key) pace() {
	for k.rate.len() > 0 && k.limiter.Allow() {
		close(k.rate.next().ready)
	}
	if k.rate.len() == 0 || k.timed {
		return
	}
	k.timed = true
	time.AfterFunc(k.until(1), func() {
		k.mu.Lock()
		defer k.mu.Unlock()
		k.timed = false
		k.pace()
	})
}

// until is how long it is until n more requests may have gone.
func (k *Key) until(n int) time.Duration {
	return max(0, time.Duration((float64(n)-k.limiter.Tokens())*float64(k.every)))
}

// Delay is how long it is until a person's next request may go.
func (k *Key) Delay() time.Duration {
	if k.every == 0 {
		return 0
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.until(k.rate.waiting(Person) + 1)
}
