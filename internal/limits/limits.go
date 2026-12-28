// SPDX-License-Identifier: GPL-3.0-or-later

// Package limits caps work per key (a source, later a host): how many
// tasks run at once, and how fast requests go. The caps hold across all
// users' work. They live in memory, which fits a single server instance.
package limits

import (
	"context"
	"slices"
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

// Key is the live cap of one key.
//
// Its slots are shared by callers that wait for one (Acquire) and by queued
// work, which takes one that is free when it looks (TryAcquire). Queued work
// that finds callers holding slots may have the next one kept for it (Keep):
// so steady callers can't shut it out. It can't shut them out either: once it
// holds every slot, the next one goes to who waits longest.
type Key struct {
	limiter *rate.Limiter
	freed   func() // tells the queue that a slot is kept for it

	mu         sync.Mutex
	size, used int
	callers    int             // how many of used are held through Acquire
	waiting    []chan struct{} // in Acquire, first come first
	kept       bool            // the next free slot is for queued work
	replaced   bool            // by a new cap: nothing is kept any more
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
	lim := rate.NewLimiter(rate.Inf, 1)
	if l.Every > 0 {
		burst := max(l.Burst, 1)
		lim = rate.NewLimiter(rate.Every(l.Every), burst)
	}
	return &Key{size: l.Concurrency, limiter: lim, freed: r.notify}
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
		if k.used >= k.size && k.callers == 0 {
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

// Keep keeps the next free slot for queued work that TryAcquire refused one,
// and reports whether it does. It doesn't when queued work holds all slots
// itself. Whoever asks takes the slot with TryAcquire once OnQueued tells, or
// gives it up with Withdraw.
func (k *Key) Keep() bool {
	k.mu.Lock()
	ok := !k.replaced && (k.used < k.size || k.callers > 0)
	k.kept = k.kept || ok
	free := k.hand()
	k.mu.Unlock()
	k.tell(free)
	return ok
}

// Withdraw stops keeping a slot for queued work.
func (k *Key) Withdraw() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.kept = false
	k.hand()
}

func (k *Key) replace() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.kept, k.replaced = false, true
	k.hand()
}

// hand gives free slots to those waiting in Acquire, in their order, but not
// the last one while it is kept for queued work. It reports whether a kept
// slot is free. Call with k.mu held.
func (k *Key) hand() bool {
	for k.used < k.size && len(k.waiting) > 0 {
		if k.kept && k.size-k.used == 1 {
			break
		}
		close(k.waiting[0])
		k.waiting = k.waiting[1:]
		k.used++
		k.callers++
	}
	return k.kept && k.used < k.size
}

func (k *Key) tell(free bool) {
	if free && k.freed != nil {
		k.freed()
	}
}

// Acquire waits for a concurrency slot; Release gives it back. Those waiting
// get one in the order they came, after a slot kept for queued work.
func (k *Key) Acquire(ctx context.Context) error {
	ready := make(chan struct{})
	k.mu.Lock()
	k.waiting = append(k.waiting, ready)
	k.hand()
	k.mu.Unlock()
	select {
	case <-ready:
		return nil
	case <-ctx.Done():
	}
	k.mu.Lock()
	i := slices.Index(k.waiting, ready)
	if i >= 0 {
		k.waiting = slices.Delete(k.waiting, i, i+1)
	}
	k.mu.Unlock()
	if i < 0 {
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
	// Whoever waits while a slot is free is behind the one kept for this.
	if k.used >= k.size {
		return false
	}
	k.used++
	k.kept = false
	return true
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

// Waiting is how many wait in Acquire.
func (k *Key) Waiting() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.waiting)
}

// Wait blocks until the next request may go.
func (k *Key) Wait(ctx context.Context) error { return k.limiter.Wait(ctx) }

// Delay is how long it is until the next request may go. Ask only when none
// may go now: else it uses that one up.
func (k *Key) Delay() time.Duration {
	r := k.limiter.Reserve()
	defer r.Cancel()
	return r.Delay()
}
