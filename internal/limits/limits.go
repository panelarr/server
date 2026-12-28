// SPDX-License-Identifier: GPL-3.0-or-later

// Package limits caps work per key (a source, later a host): how many
// tasks run at once, and how fast requests go. The caps hold across all
// users' work. They live in memory, which fits a single server instance.
package limits

import (
	"context"
	"maps"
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
// work, which only takes a slot that is free when it looks (TryAcquire). So
// that steady waiting can't shut queued work out, the queue says which keys
// it passed over (Registry.SetQueued); the two then take turns.
type Key struct {
	limiter *rate.Limiter
	freed   func() // tells the queue that a slot is kept for it

	mu         sync.Mutex
	size, used int
	waiting    []chan struct{} // in Acquire, first come first
	queued     bool            // queued work was passed over
	// queuedLast: the last slot taken went to queued work, so a waiting
	// caller is next.
	queuedLast bool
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

// Set changes a key's cap. Work holding the old cap finishes under it.
func (r *Registry) Set(key string, l Limit) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if old, ok := r.set[key]; ok && old == l {
		return
	}
	r.set[key] = l
	r.keys[key] = r.newKey(l)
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

// Full lists the keys that have no free concurrency slot now. It is never
// nil.
func (r *Registry) Full() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	full := []string{}
	for name, k := range r.keys {
		k.mu.Lock()
		if k.used >= k.size {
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

// SetQueued says which keys have queued work that is due and was passed over
// because their slots were taken: of each, the next slot it is the queue's
// turn for is kept free. It replaces what was said before, so a key left out
// keeps nothing free.
func (r *Registry) SetQueued(keys []string) {
	r.mu.Lock()
	all := maps.Clone(r.keys)
	r.mu.Unlock()
	for name, k := range all {
		k.setQueued(slices.Contains(keys, name))
	}
}

func (k *Key) setQueued(queued bool) {
	k.mu.Lock()
	k.queued = queued
	kept := k.hand()
	k.mu.Unlock()
	k.tell(kept)
}

// hand gives free slots to those waiting in Acquire, in their order, but
// keeps one free while it is the turn of queued work. It reports whether a
// slot is kept. Call with k.mu held.
func (k *Key) hand() (kept bool) {
	for k.used < k.size {
		if k.queued && !k.queuedLast && k.size-k.used == 1 {
			return true
		}
		if len(k.waiting) == 0 {
			return k.queued
		}
		close(k.waiting[0])
		k.waiting = k.waiting[1:]
		k.used++
		k.queuedLast = false
	}
	return false
}

func (k *Key) tell(kept bool) {
	if kept && k.freed != nil {
		k.freed()
	}
}

// Acquire waits for a concurrency slot; Release gives it back. Those waiting
// get one in the order they came, taking turns with passed-over queued work.
func (k *Key) Acquire(ctx context.Context) error {
	ready := make(chan struct{})
	k.mu.Lock()
	k.waiting = append(k.waiting, ready)
	kept := k.hand()
	k.mu.Unlock()
	k.tell(kept)
	select {
	case <-ready:
		return nil
	case <-ctx.Done():
	}
	k.mu.Lock()
	if i := slices.Index(k.waiting, ready); i >= 0 {
		k.waiting = slices.Delete(k.waiting, i, i+1)
	} else {
		k.used-- // given just now: pass it on
	}
	kept = k.hand()
	k.mu.Unlock()
	k.tell(kept)
	return ctx.Err()
}

// TryAcquire takes a concurrency slot for queued work, if one is free.
func (k *Key) TryAcquire() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	// Whoever waits while a slot is free is waiting for this turn.
	if k.used >= k.size {
		return false
	}
	k.used++
	k.queued, k.queuedLast = false, true
	k.hand()
	return true
}

// Release frees a slot taken with Acquire or TryAcquire.
func (k *Key) Release() {
	k.mu.Lock()
	k.used--
	kept := k.hand()
	k.mu.Unlock()
	k.tell(kept)
}

// Waiting is how many wait in Acquire.
func (k *Key) Waiting() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.waiting)
}

// Wait blocks until the next request may go.
func (k *Key) Wait(ctx context.Context) error { return k.limiter.Wait(ctx) }

// Delay is how long it is until the next request may go.
func (k *Key) Delay() time.Duration {
	r := k.limiter.Reserve()
	defer r.Cancel()
	return r.Delay()
}
