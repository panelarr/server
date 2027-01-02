// SPDX-License-Identifier: GPL-3.0-or-later

package auth

import (
	"context"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/panelarr/server/internal/store/db"
)

// A request is judged once, when it comes in. A connection that stays open
// after that (an event stream) is watched instead: it ends as soon as the
// session or API key it was opened with would be refused, or would be let in
// with other rights. It never goes on with changed rights: the client connects
// again and gets what it may have now.
//
// One reader looks after all of them. It reads what their sessions, keys and
// users are now, in at most two queries whatever their number, and decides by
// the same functions as a new request. It reads at once after
// RightsChanged and after a connection was opened, when one of them runs out,
// and otherwise every WatchEvery. The regular look finds a change nobody told
// of (made by another process, say).

const (
	// defaultWatchEvery bounds how long a change nobody told of stays
	// unnoticed.
	defaultWatchEvery = 10 * time.Second
	// watchTimeout is how long reading the rights may take.
	watchTimeout = 5 * time.Second
)

// Watch is a connection that is open on the rights of its caller.
type Watch struct {
	opened *Principal
	ended  chan struct{}
	all    *watches
	// confirmed is when the rights were last read and still the same.
	confirmed time.Time
}

type watches struct {
	mu   sync.Mutex
	open map[*Watch]struct{}
	// running: the reader runs, which it does only while some are open.
	running bool
	wake    chan struct{}
}

// Watch watches the rights of p, the caller of a connection that stays open,
// until Close. What was changed since p was authenticated counts too.
func (s *Service) Watch(p *Principal) *Watch {
	all := &s.watches
	w := &Watch{opened: p, ended: make(chan struct{}), all: all, confirmed: time.Now()}
	all.mu.Lock()
	all.open[w] = struct{}{}
	if !all.running {
		all.running = true
		go s.readWatches()
	}
	all.mu.Unlock()
	all.check()
	return w
}

// Ended is closed when the connection has to end.
func (w *Watch) Ended() <-chan struct{} { return w.ended }

// Close stops watching.
func (w *Watch) Close() {
	w.all.mu.Lock()
	delete(w.all.open, w)
	last := len(w.all.open) == 0
	w.all.mu.Unlock()
	if last {
		w.all.check() // lets the reader stop
	}
}

func (w *Watch) end() {
	w.all.mu.Lock()
	delete(w.all.open, w)
	w.all.mu.Unlock()
	close(w.ended)
}

// RightsChanged has the rights of open connections read at once. Code that takes
// a right away, or changes one, calls it after the commit; a forgotten call
// leaves the connections open for up to WatchEvery (10 s).
func (s *Service) RightsChanged() { s.watches.check() }

// check has the reader read once more, also when it is reading right now. It
// never blocks.
func (a *watches) check() {
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

// watched returns the open connections; none stops the reader.
func (a *watches) watched() []*Watch {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.open) == 0 {
		a.running = false
		return nil
	}
	out := make([]*Watch, 0, len(a.open))
	for w := range a.open {
		out = append(out, w)
	}
	return out
}

func (s *Service) readWatches() {
	timer := time.NewTimer(s.WatchEvery)
	defer timer.Stop()
	for {
		select {
		case <-s.watches.wake:
		case <-timer.C:
		}
		open := s.watches.watched()
		if len(open) == 0 {
			return
		}
		timer.Reset(s.checkWatches(open))
	}
}

// checkWatches ends those whose rights are no longer what they were opened
// with, and returns when to look again.
func (s *Service) checkWatches(open []*Watch) time.Duration {
	began := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), watchTimeout)
	defer cancel()
	now, expiries, err := s.rightsNow(ctx, open)
	if err != nil {
		s.log.WarnContext(ctx, "read the rights of open connections", "err", err)
		// A short outage ends nothing. But rights nobody can confirm
		// don't last either.
		for _, w := range open {
			if time.Since(w.confirmed) >= 2*s.WatchEvery {
				w.end()
			}
		}
		return s.WatchEvery / 2
	}
	for _, w := range open {
		if p := now[w.opened.credential()]; p == nil || !sameRights(w.opened, p) {
			w.end()
			continue
		}
		w.confirmed = began
	}
	return untilNextCheck(s.now(), s.WatchEvery, expiries)
}

// rightsNow returns the callers the connections' sessions and keys stand for
// now, by session or key, and when those run out.
func (s *Service) rightsNow(ctx context.Context, open []*Watch) (map[uuid.UUID]*Principal, []time.Time, error) {
	var sessions, keys []uuid.UUID
	now := make(map[uuid.UUID]*Principal, len(open))
	for _, w := range open {
		id := w.opened.credential()
		if _, seen := now[id]; seen {
			continue
		}
		now[id] = nil
		if w.opened.Method == MethodAPIKey {
			keys = append(keys, id)
		} else {
			sessions = append(sessions, id)
		}
	}
	var expiries []time.Time
	if len(sessions) > 0 {
		rows, err := s.st.LiveSessions(ctx, sessions)
		if err != nil {
			return nil, nil, err
		}
		for _, r := range rows {
			now[r.Session.ID] = s.sessionPrincipal(r.Session, r.User)
			expiries = append(expiries, r.Session.ExpiresAt)
		}
	}
	if len(keys) > 0 {
		rows, err := s.st.APIKeysByID(ctx, keys)
		if err != nil {
			return nil, nil, err
		}
		at := s.now()
		for _, r := range rows {
			now[r.ApiKey.ID] = apiKeyPrincipal(r.ApiKey, r.User, at)
			if r.ApiKey.ExpiresAt != nil {
				expiries = append(expiries, *r.ApiKey.ExpiresAt)
			}
		}
	}
	return now, expiries, nil
}

// untilNextCheck is how long to wait for the next check: until the first of
// the expiries, but at most every.
func untilNextCheck(now time.Time, every time.Duration, expiries []time.Time) time.Duration {
	wait := every
	for _, e := range expiries {
		left := e.Sub(now)
		if left <= 0 {
			// Over by this clock but not by the database's.
			left = time.Second
		}
		wait = min(wait, left)
	}
	return wait
}

// credential is the ID of what the caller signed in with: a session or an API
// key.
func (p *Principal) credential() uuid.UUID {
	if p.Method == MethodAPIKey {
		return p.APIKeyID
	}
	return p.SessionID
}

// sameRights reports whether the same session or key still gives the caller
// what it gave.
func sameRights(a, b *Principal) bool {
	return slices.Equal(a.Scopes, b.Scopes) && reflect.DeepEqual(rightsOf(a.User), rightsOf(b.User))
}

// rightsOf is u without the fields that say nothing about what they may do.
// What isn't named here counts as a right, so a new one counts by itself.
func rightsOf(u db.User) db.User {
	u.Username, u.DisplayName, u.PasswordHash = "", "", ""
	u.CreatedAt, u.UpdatedAt, u.PasswordChangedAt, u.LastLoginAt = time.Time{}, time.Time{}, time.Time{}, nil
	return u
}
