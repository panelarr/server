// SPDX-License-Identifier: GPL-3.0-or-later

package auth

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/panelarr/server/internal/store"
	"github.com/panelarr/server/internal/store/db"
	"github.com/panelarr/server/internal/store/storetest"
)

// watchLimit only bounds a test that fails.
const watchLimit = 30 * time.Second

type watchFixture struct {
	t    *testing.T
	st   *store.Store
	svc  *Service
	user db.User
}

// newWatchFixture has a service that never looks by the clock.
func newWatchFixture(t *testing.T) *watchFixture {
	t.Helper()
	st := storetest.New(t)
	svc := NewService(st, NewHasher(fast, 2), nil)
	svc.WatchEvery = time.Hour
	u, err := st.CreateUser(context.Background(), db.CreateUserParams{
		Username: "reader", PasswordHash: NoPassword, Role: RoleUser, ContentRatingCeiling: "safe", AllowedSources: []string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	return &watchFixture{t: t, st: st, svc: svc, user: u}
}

// elsewhere is another process on the same database: this one isn't told of
// what it changes.
func (f *watchFixture) elsewhere() *store.Store {
	f.t.Helper()
	st, err := store.Open(context.Background(), f.st.Pool.Config().ConnString())
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(st.Close)
	return st
}

func (f *watchFixture) session() *Principal {
	f.t.Helper()
	ctx := context.Background()
	sess, err := f.svc.StartSession(ctx, f.st.Queries, f.user, ClientInfo{})
	if err != nil {
		f.t.Fatal(err)
	}
	p, err := f.svc.AuthenticateSession(ctx, sess.Token)
	if err != nil || p == nil {
		f.t.Fatalf("session: %v, %v", p, err)
	}
	return p
}

func (f *watchFixture) key(expires *time.Time) *Principal {
	f.t.Helper()
	ctx := context.Background()
	_, key, err := f.svc.CreateAPIKey(ctx, f.user, "test", []string{ScopeRead}, expires)
	if err != nil {
		f.t.Fatal(err)
	}
	p, err := f.svc.AuthenticateAPIKey(ctx, key)
	if err != nil {
		f.t.Fatal(err)
	}
	return p
}

func (f *watchFixture) ends(w *Watch) {
	f.t.Helper()
	select {
	case <-w.Ended():
	case <-time.After(watchLimit):
		f.t.Fatal("still open")
	}
}

func isOpen(w *Watch) bool {
	select {
	case <-w.Ended():
		return false
	default:
		return true
	}
}

// A change this process isn't told of is found by looking.
func TestWatchFindsUntoldChange(t *testing.T) {
	t.Parallel()
	f := newWatchFixture(t)
	f.svc.WatchEvery = 5 * time.Millisecond
	told := make(chan struct{}, 1)
	w, k := f.svc.Watch(f.session()), f.svc.Watch(f.key(nil))
	defer w.Close()
	defer k.Close()
	f.st.OnAccountsChanged(func() { told <- struct{}{} })

	other := f.elsewhere()
	if err := other.DeleteSession(context.Background(), w.opened.SessionID); err != nil {
		t.Fatal(err)
	}
	f.ends(w)
	if !isOpen(k) {
		t.Fatal("the key's connection ended with the session")
	}
	if _, err := other.DeleteUser(context.Background(), f.user.ID); err != nil {
		t.Fatal(err)
	}
	f.ends(k)
	if len(told) != 0 {
		t.Fatal("told of the other process' change: the test shows nothing")
	}
}

// What changed between signing in and watching counts.
func TestWatchOpenedTooLate(t *testing.T) {
	t.Parallel()
	f := newWatchFixture(t)
	p := f.session()
	if err := f.elsewhere().DeleteSession(context.Background(), p.SessionID); err != nil {
		t.Fatal(err)
	}
	// Signing in told of a change; that must not be what makes it look.
	select {
	case <-f.svc.watches.wake:
	default:
	}
	w := f.svc.Watch(p)
	defer w.Close()
	f.ends(w)
}

// A key that runs out ends its connection then, without waiting for the next
// regular look.
func TestWatchKeyRunsOut(t *testing.T) {
	t.Parallel()
	f := newWatchFixture(t)
	soon := time.Now().Add(time.Second)
	w, lasting := f.svc.Watch(f.key(&soon)), f.svc.Watch(f.key(nil))
	defer w.Close()
	defer lasting.Close()
	f.ends(w)
	if time.Now().Before(soon) {
		t.Fatal("ended early")
	}
	if !isOpen(lasting) {
		t.Fatal("a key without an expiry ended")
	}
}

func TestUntilNextCheck(t *testing.T) {
	now := time.Unix(1000, 0)
	for name, tc := range map[string]struct {
		left []time.Duration
		want time.Duration
	}{
		"nothing runs out": {nil, time.Minute},
		"later":            {[]time.Duration{time.Hour}, time.Minute},
		"the first":        {[]time.Duration{time.Hour, 5 * time.Second, 7 * time.Second}, 5 * time.Second},
		// The database decides about sessions, by its own clock.
		"over by this clock": {[]time.Duration{-time.Hour}, time.Second},
	} {
		var at []time.Time
		for _, d := range tc.left {
			at = append(at, now.Add(d))
		}
		if got := untilNextCheck(now, time.Minute, at); got != tc.want {
			t.Errorf("%s: %s, want %s", name, got, tc.want)
		}
	}
}

// watchOnly registers a connection without starting the reader, so that a
// test makes each check itself.
func (f *watchFixture) watchOnly(p *Principal) *Watch {
	a := &f.svc.watches
	a.mu.Lock()
	defer a.mu.Unlock()
	w := &Watch{opened: p, ended: make(chan struct{}), all: a, confirmed: time.Now()}
	a.open[w] = struct{}{}
	return w
}

// While the rights can't be read, connections stay for a while and then end.
func TestWatchUnconfirmed(t *testing.T) {
	t.Parallel()
	f := newWatchFixture(t)
	fresh, old := f.watchOnly(f.session()), f.watchOnly(f.session())
	old.confirmed = time.Now().Add(-2 * f.svc.WatchEvery)
	f.st.Close()
	if again := f.svc.checkWatches(f.svc.watches.watched()); again != f.svc.WatchEvery/2 {
		t.Errorf("looks again after %s", again)
	}
	if !isOpen(fresh) {
		t.Error("one failed look ended a connection")
	}
	if isOpen(old) {
		t.Error("a connection outlasts rights nobody can confirm")
	}
}

// Whatever the number of connections, a check takes two queries.
func TestWatchCost(t *testing.T) {
	t.Parallel()
	f := newWatchFixture(t)
	ctx := context.Background()
	var open []*Watch
	for i := range 50 {
		u, err := f.st.CreateUser(ctx, db.CreateUserParams{
			Username: fmt.Sprintf("user%d", i), PasswordHash: NoPassword, Role: RoleUser, ContentRatingCeiling: "safe", AllowedSources: []string{},
		})
		if err != nil {
			t.Fatal(err)
		}
		f.user = u
		if i%2 == 0 {
			open = append(open, f.watchOnly(f.session()))
		} else {
			open = append(open, f.watchOnly(f.key(nil)))
		}
	}
	before := f.st.Pool.Stat().AcquireCount()
	f.svc.checkWatches(f.svc.watches.watched())
	if n := f.st.Pool.Stat().AcquireCount() - before; n != 2 {
		t.Errorf("%d queries for 50 connections", n)
	}
	for _, w := range open {
		if !isOpen(w) {
			t.Fatal("ended without a reason")
		}
	}
}

// The reader stops with the last connection and starts again with the next.
func TestWatchReaderStops(t *testing.T) {
	t.Parallel()
	f := newWatchFixture(t)
	for range 3 {
		p := f.session()
		a, b := f.svc.Watch(p), f.svc.Watch(p)
		a.Close()
		if err := f.st.DeleteSession(context.Background(), p.SessionID); err != nil {
			t.Fatal(err)
		}
		f.ends(b)
		b.Close()
		for stop := time.Now().Add(watchLimit); ; time.Sleep(time.Millisecond) {
			f.svc.watches.mu.Lock()
			running := f.svc.watches.running
			f.svc.watches.mu.Unlock()
			if !running {
				break
			}
			if time.Now().After(stop) {
				t.Fatal("the reader goes on with nothing open")
			}
		}
	}
}
