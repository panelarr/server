// SPDX-License-Identifier: GPL-3.0-or-later

package limits

import "slices"

// Class is who waits.
type Class int

const (
	// Person is somebody who is looking at the screen.
	Person Class = iota
	// Background is work nobody waits for right now, or that may come after
	// what people wait for: imports, downloads, update checks, covers.
	Background
)

// peopleInARow is how many people go before waiting background work until one
// of it does.
const peopleInARow = 4

// last is the place at the end of a class.
const last = -1

// line is the one way of ordering those who wait at a key, for its slots and
// for its rate: people first, each class in the order they came. Background
// work that waits has every fifth turn at the least, so people can't shut it
// out for good.
type line struct {
	classes [2][]*waiter
	people  int // in a row that went while background work waited
}

type waiter struct {
	who   Class
	ready chan struct{} // closed when it is their turn
}

// join adds a waiter to its class, before the one at index at if there is one.
func (l *line) join(who Class, at int) *waiter {
	w := &waiter{who: who, ready: make(chan struct{})}
	if n := len(l.classes[who]); at == last || at > n {
		at = n
	}
	l.classes[who] = slices.Insert(l.classes[who], at, w)
	return w
}

// next takes out whose turn it is; nil when nobody waits.
func (l *line) next() *waiter {
	who := Person
	switch {
	case len(l.classes[Background]) == 0:
		l.people = 0
	case len(l.classes[Person]) == 0 || l.people >= peopleInARow:
		who, l.people = Background, 0
	default:
		l.people++
	}
	if len(l.classes[who]) == 0 {
		return nil
	}
	w := l.classes[who][0]
	l.classes[who] = slices.Delete(l.classes[who], 0, 1)
	return w
}

// leave takes w out, and reports whether it still waited.
func (l *line) leave(w *waiter) bool {
	i := slices.Index(l.classes[w.who], w)
	if i < 0 {
		return false
	}
	l.classes[w.who] = slices.Delete(l.classes[w.who], i, i+1)
	return true
}

func (l *line) waiting(who Class) int { return len(l.classes[who]) }

func (l *line) len() int { return l.waiting(Person) + l.waiting(Background) }
