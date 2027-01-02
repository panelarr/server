// SPDX-License-Identifier: GPL-3.0-or-later

// Package events fans server events out to connected clients (the
// server-sent event stream). Every event says who may see it, so each
// user's stream only carries their own and shared events.
package events

import (
	"slices"
	"sync"
	"sync/atomic"

	"github.com/google/uuid"
)

// Audience says who may receive an event.
type Audience struct {
	// All users.
	All bool
	// Admins (always included when All).
	Admins bool
	// Users by ID.
	Users []uuid.UUID
}

// Event is one server event.
type Event struct {
	// ID increases across the server's life.
	ID   int64
	Type string
	Data any
	To   Audience
}

// Viewer is a subscriber's identity.
type Viewer struct {
	UserID uuid.UUID
	Admin  bool
}

// Notice is an event and who it is for, before that audience is narrowed to
// those who may see what it is about.
type Notice struct {
	Type string
	Data any
	To   Audience
}

// Allows reports whether the audience includes v.
func (a Audience) Allows(v Viewer) bool {
	if a.All || (a.Admins && v.Admin) {
		return true
	}
	return slices.Contains(a.Users, v.UserID)
}

// Hub fans events out. Publishing never blocks: a subscriber that falls
// behind is dropped (its stream ends, and the client reconnects and
// refetches).
type Hub struct {
	seq  atomic.Int64
	mu   sync.RWMutex
	subs map[*Subscription]struct{}
}

// NewHub returns an empty hub.
func NewHub() *Hub { return &Hub{subs: map[*Subscription]struct{}{}} }

// Subscription receives the events its viewer may see.
type Subscription struct {
	C      chan Event
	viewer Viewer
	hub    *Hub
	once   sync.Once
}

// subscriberBuffer is how many events a subscriber may fall behind.
const subscriberBuffer = 256

// manyUsers is the audience size from which Publish looks users up in a set.
const manyUsers = 16

// Subscribe starts receiving events for v. Call Close when done.
func (h *Hub) Subscribe(v Viewer) *Subscription {
	s := &Subscription{C: make(chan Event, subscriberBuffer), viewer: v, hub: h}
	h.mu.Lock()
	h.subs[s] = struct{}{}
	h.mu.Unlock()
	return s
}

// Close stops the subscription and closes C.
func (s *Subscription) Close() {
	s.once.Do(func() {
		s.hub.mu.Lock()
		delete(s.hub.subs, s)
		s.hub.mu.Unlock()
		close(s.C)
	})
}

// Publish sends an event to every subscriber allowed to see it. Safe on a
// nil hub.
func (h *Hub) Publish(typ string, data any, to Audience) {
	if h == nil {
		return
	}
	e := Event{ID: h.seq.Add(1), Type: typ, Data: data, To: to}
	allows := to.Allows
	if len(to.Users) > manyUsers {
		users := make(map[uuid.UUID]bool, len(to.Users))
		for _, u := range to.Users {
			users[u] = true
		}
		rest := Audience{All: to.All, Admins: to.Admins}
		allows = func(v Viewer) bool { return users[v.UserID] || rest.Allows(v) }
	}
	h.mu.RLock()
	var slow []*Subscription
	for s := range h.subs {
		if !allows(s.viewer) {
			continue
		}
		select {
		case s.C <- e:
		default:
			slow = append(slow, s)
		}
	}
	h.mu.RUnlock()
	for _, s := range slow {
		s.Close()
	}
}

// Users returns the users with a live subscription, each once.
func (h *Hub) Users() []uuid.UUID {
	h.mu.RLock()
	defer h.mu.RUnlock()
	seen := make(map[uuid.UUID]bool, len(h.subs))
	var out []uuid.UUID
	for s := range h.subs {
		if id := s.viewer.UserID; id != uuid.Nil && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// Subscribers counts live subscriptions.
func (h *Hub) Subscribers() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.subs)
}
