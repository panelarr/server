// SPDX-License-Identifier: GPL-3.0-or-later

package limits

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
)

// ErrCrowded: a person asks for more at once than they may, or nothing got
// free for them in time. Nothing was done; they can try again shortly.
var ErrCrowded = errors.New("limits: too much at once")

// People shares a few places between people, for work that costs this server
// rather than a source. One person holds one place at most, so that whatever
// they send leaves the others to everyone else. People with waiting requests
// take turns, however many each has sent.
type People struct {
	each int           // requests of one person, holding a place or waiting
	wait time.Duration // the longest wait for a place

	mu      sync.Mutex
	free    int
	people  map[uuid.UUID]*person // those with requests, or whose turn counts
	waiting []*turn
	round   int // of the last one let in
}

type person struct {
	asking int // requests, waiting or not
	inside bool
	round  int // of their last request
	taken  int // of their last request that was let in
}

// turn is a waiting request. The lowest round is next: a person's requests are
// in rounds of their own, one after the other, beginning with the current one.
type turn struct {
	who   *person
	round int
	ready chan struct{} // closed when it has a place
}

// NewPeople returns places for all, of which one person has one at a time.
// each is how many requests a person may have here at once, with those that
// wait, and wait is the longest they do.
func NewPeople(places, each int, wait time.Duration) *People {
	return &People{each: each, wait: wait, free: places, people: map[uuid.UUID]*person{}}
}

// Enter waits for a place. Whoever gets one calls leave when they are done.
// Otherwise the error is ErrCrowded, or that of ctx.
func (p *People) Enter(ctx context.Context, id uuid.UUID) (leave func(), err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	t, err := p.join(id)
	if err != nil {
		return nil, err
	}
	leave = sync.OnceFunc(func() { p.leave(t) })
	late := time.NewTimer(p.wait)
	defer late.Stop()
	select {
	case <-t.ready:
		return leave, nil
	case <-ctx.Done():
		err = ctx.Err()
	case <-late.C:
		err = ErrCrowded
	}
	leave()
	return nil, err
}

func (p *People) join(id uuid.UUID) (*turn, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	who := p.people[id]
	if who == nil {
		who = &person{round: p.round - 1, taken: p.round - 1}
		p.people[id] = who
	}
	if who.asking >= p.each {
		return nil, ErrCrowded
	}
	who.asking++
	who.round = max(who.round+1, p.round)
	t := &turn{who: who, round: who.round, ready: make(chan struct{})}
	p.waiting = append(p.waiting, t)
	p.admit()
	return t, nil
}

// leave gives t's place back, or takes t out of those who wait.
func (p *People) leave(t *turn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if i := slices.Index(p.waiting, t); i >= 0 {
		p.waiting = slices.Delete(p.waiting, i, i+1)
	} else {
		t.who.inside = false
		p.free++
	}
	if t.who.asking--; t.who.asking == 0 {
		// A request that gave up took no turn.
		t.who.round = t.who.taken
	}
	p.admit()
	p.forget()
}

// forget drops who has no requests and no turn to remember. While others wait,
// someone who had their turn in this round asks again for the next one, not
// for this one once more. A turn of an earlier round changes nothing.
func (p *People) forget() {
	for id, who := range p.people {
		if who.asking == 0 && (len(p.waiting) == 0 || who.round < p.round) {
			delete(p.people, id)
		}
	}
}

// admit lets in whoever is next, while there are places.
func (p *People) admit() {
	for p.free > 0 {
		next := -1
		for i, t := range p.waiting {
			if !t.who.inside && (next < 0 || t.round < p.waiting[next].round) {
				next = i
			}
		}
		if next < 0 {
			return
		}
		t := p.waiting[next]
		p.waiting = slices.Delete(p.waiting, next, next+1)
		p.free--
		t.who.inside, t.who.taken, p.round = true, t.round, max(p.round, t.round)
		close(t.ready)
	}
}
