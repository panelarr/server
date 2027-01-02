// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"bufio"
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/panelarr/server/internal/api/apigen"
	"github.com/panelarr/server/internal/events"
	"github.com/panelarr/server/internal/sso"
)

// liveStream is an event stream that stays open until the server ends it.
type liveStream struct {
	c *client
	// events has the types as they come, and is closed when the stream ends.
	events chan string
}

// openStream opens the client's event stream and waits until it is ready.
func (c *client) openStream() *liveStream {
	t := c.h.t
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.h.srv.URL+"/api/v1/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.apiKey != "" {
		req.Header.Set(APIKeyHeader, c.apiKey)
	}
	res, err := c.http.Do(req) //nolint:bodyclose // closed below, once it ends
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusOK {
		_ = res.Body.Close()
		t.Fatalf("open the stream: %d", res.StatusCode)
	}
	s := &liveStream{c: c, events: make(chan string, 1000)}
	go func() {
		defer res.Body.Close()
		defer close(s.events)
		sc := bufio.NewScanner(res.Body)
		for sc.Scan() {
			if typ, ok := strings.CutPrefix(sc.Text(), "event: "); ok {
				s.events <- typ
			}
		}
	}()
	if got := s.until("ready"); !slices.Equal(got, []string{"ready"}) {
		t.Fatalf("the stream starts with %v", got)
	}
	return s
}

// until returns the events up to the first of the type, or all there were
// when the stream ends before.
func (s *liveStream) until(typ string) []string {
	t := s.c.h.t
	t.Helper()
	var got []string
	timeout := time.After(30 * time.Second) // only bounds a test that fails
	for {
		select {
		case e, ok := <-s.events:
			if !ok {
				return got
			}
			if got = append(got, e); e == typ {
				return got
			}
		case <-timeout:
			t.Fatalf("no %q and no end of the stream after %v", typ, got)
		}
	}
}

// ends waits for the server to end the stream.
func (s *liveStream) ends() {
	s.c.h.t.Helper()
	s.until("")
}

// stays checks that what happened up to now leaves the streams open. The
// rights of all streams are read together: when a second one ended after the
// change, a look that began after it is complete.
func (h *harness) stays(admin *client, streams ...*liveStream) {
	h.t.Helper()
	for range 2 {
		key := call[apigen.ApiKeyCreated](admin, http.MethodPost, "/api/v1/me/api-keys", map[string]any{"name": "probe", "scopes": []string{"read"}}, http.StatusCreated)
		probe := h.keyClient(key.Key).openStream()
		call[struct{}](admin, http.MethodDelete, "/api/v1/me/api-keys/"+key.ApiKey.Id.String(), nil, http.StatusNoContent)
		probe.ends()
	}
	h.hub.Publish("marker", nil, events.Audience{All: true})
	for i, s := range streams {
		if got := s.until("marker"); len(got) == 0 || got[len(got)-1] != "marker" {
			h.t.Errorf("stream %d ended, though its rights are the same", i)
		}
	}
}

// Every way a right can end or change ends the streams opened with it, at
// once (the harness never looks by the clock), and no others. Connecting
// again gets what a new request gets.
func TestEventStreamEndsWithRights(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	admin, _ := h.setupAdmin()
	adminStream := admin.openStream()
	sql := func(query string, args ...any) {
		h.t.Helper()
		if _, err := h.st.Pool.Exec(context.Background(), query, args...); err != nil {
			h.t.Fatal(err)
		}
		h.auth.RightsChanged()
	}
	const password = "user password 1"
	patch := func(u apigen.User, body map[string]any) {
		h.t.Helper()
		call[apigen.User](admin, http.MethodPatch, "/api/v1/users/"+u.Id.String(), body, http.StatusOK)
	}
	sessionOf := func(c *client) string {
		h.t.Helper()
		for _, s := range call[apigen.SessionList](c, http.MethodGet, "/api/v1/me/sessions", nil, http.StatusOK).Sessions {
			if s.Current {
				return s.Id.String()
			}
		}
		h.t.Fatal("no current session")
		return ""
	}

	// The user has two sessions and a key, each with a stream.
	const (
		first = iota
		second
		key
	)
	for _, tc := range []struct {
		name string
		// admin makes the user one first.
		admin bool
		act   func(u apigen.User, first, second *client)
		ends  []int
		// again is what connecting again answers.
		again int
	}{
		{name: "sign-out", ends: []int{first}, again: 401, act: func(_ apigen.User, first, _ *client) {
			call[struct{}](first, http.MethodPost, "/api/v1/auth/logout", nil, http.StatusNoContent)
		}},
		{name: "a session revoked", ends: []int{first}, again: 401, act: func(_ apigen.User, first, second *client) {
			call[struct{}](second, http.MethodDelete, "/api/v1/me/sessions/"+sessionOf(first), nil, http.StatusNoContent)
		}},
		{name: "a session runs out", ends: []int{first}, again: 401, act: func(_ apigen.User, first, _ *client) {
			sql("UPDATE sessions SET expires_at = now() WHERE id = $1", sessionOf(first))
		}},
		{name: "the key deleted", ends: []int{key}, again: 401, act: func(u apigen.User, first, _ *client) {
			keys := call[apigen.ApiKeyList](first, http.MethodGet, "/api/v1/me/api-keys", nil, http.StatusOK).ApiKeys
			call[struct{}](first, http.MethodDelete, "/api/v1/me/api-keys/"+keys[0].Id.String(), nil, http.StatusNoContent)
		}},
		{name: "the key runs out", ends: []int{key}, again: 401, act: func(u apigen.User, _, _ *client) {
			sql("UPDATE api_keys SET expires_at = now() WHERE user_id = $1", u.Id)
		}},
		{name: "the key changed", ends: []int{key}, again: 403, act: func(u apigen.User, _, _ *client) {
			sql("UPDATE api_keys SET scopes = '{write}' WHERE user_id = $1", u.Id)
		}},
		{name: "the account disabled", ends: []int{first, second, key}, again: 401, act: func(u apigen.User, _, _ *client) {
			patch(u, map[string]any{"disabled": true})
		}},
		{name: "the account deleted", ends: []int{first, second, key}, again: 401, act: func(u apigen.User, _, _ *client) {
			call[struct{}](admin, http.MethodDelete, "/api/v1/users/"+u.Id.String(), nil, http.StatusNoContent)
		}},
		{name: "the password changed", ends: []int{second}, again: 401, act: func(_ apigen.User, first, _ *client) {
			call[struct{}](first, http.MethodPost, "/api/v1/me/password", map[string]any{"current_password": password, "new_password": "another password 2"}, http.StatusNoContent)
		}},
		{name: "the password reset by an admin", ends: []int{first, second}, again: 401, act: func(u apigen.User, _, _ *client) {
			patch(u, map[string]any{"password": "another password 2"})
		}},
		{name: "made an admin", ends: []int{first, second, key}, again: 200, act: func(u apigen.User, _, _ *client) {
			patch(u, map[string]any{"role": "admin"})
		}},
		{name: "no longer an admin", admin: true, ends: []int{first, second, key}, again: 200, act: func(u apigen.User, _, _ *client) {
			patch(u, map[string]any{"role": "user"})
		}},
		{name: "the rating limit changed", ends: []int{first, second, key}, again: 200, act: func(u apigen.User, _, _ *client) {
			patch(u, map[string]any{"grants": map[string]any{"content_rating_ceiling": "safe"}})
		}},
		{name: "the allowed sources changed", ends: []int{first, second, key}, again: 200, act: func(u apigen.User, _, _ *client) {
			patch(u, map[string]any{"grants": map[string]any{"all_sources": false, "allowed_sources": []string{}}})
		}},
		{name: "only the name changed", act: func(u apigen.User, _, _ *client) {
			patch(u, map[string]any{"display_name": "Somebody"})
		}},
	} {
		// One after the other: they share the admin's stream.
		t.Run(tc.name, func(st *testing.T) {
			h.t = st
			defer func() { h.t = t }()
			name := "u" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
			c1, u := h.createUser(admin, name, nil)
			if tc.admin {
				patch(u, map[string]any{"role": "admin"})
			}
			clients := []*client{c1, h.login(name, password), h.keyClient(c1.newAPIKey("read"))}
			var open []*liveStream
			for _, c := range clients {
				open = append(open, c.openStream())
			}

			tc.act(u, clients[first], clients[second])
			stay := []*liveStream{adminStream}
			for i, s := range open {
				if !slices.Contains(tc.ends, i) {
					stay = append(stay, s)
					continue
				}
				s.ends()
				if res := s.c.streamStart("/api/v1/events"); res.status != tc.again {
					st.Errorf("stream %d, connecting again: %d, want %d", i, res.status, tc.again)
				}
			}
			h.stays(admin, stay...)
		})
	}
}

// Somebody who is no longer an admin gets no more of what only admins get.
func TestEventStreamAfterDemotion(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	admin, _ := h.setupAdmin()
	c, u := h.createUser(admin, "helper", nil)
	role := func(r string) {
		call[apigen.User](admin, http.MethodPatch, "/api/v1/users/"+u.Id.String(), map[string]any{"role": r}, http.StatusOK)
	}
	role("admin")
	s := c.openStream()
	h.hub.Publish("for.admins", nil, events.Audience{Admins: true})
	if got := s.until("for.admins"); len(got) != 1 {
		t.Fatalf("an admin's stream: %v", got)
	}
	role("user")
	s.ends()
	s = c.openStream()
	h.hub.Publish("for.admins", nil, events.Audience{Admins: true})
	h.hub.Publish("for.all", nil, events.Audience{All: true})
	if got := s.until("for.all"); !slices.Equal(got, []string{"for.all"}) {
		t.Fatalf("after the change of role: %v", got)
	}
}

// What the sign-in provider changes ends streams like what an admin changes.
func TestEventStreamEndsWithSSO(t *testing.T) {
	t.Parallel()
	m := newMockOP(t)
	h := newHarness(t, withSSOConfig(m, func(c *sso.Config) { c.AdminGroups = []string{"admins"} }))
	admin, _ := h.setupAdmin()
	byPassword, u := h.createUser(admin, "reader", nil)
	h.link(m, u.Id, "s-reader")
	signIn := func(groups ...string) *client {
		b := h.browser()
		b.signedIn(b.ssoLogin(m, mockClaims{Subject: "s-reader", Groups: groups}, "/"), "/")
		return b
	}

	// A sign-in elsewhere brings another role.
	s, p := signIn("admins").openStream(), h.login("reader", "user password 1").openStream()
	b := signIn("readers")
	s.ends()
	p.ends()
	if res := s.c.streamStart("/api/v1/events"); res.status != http.StatusOK {
		t.Errorf("connecting again: %d", res.status)
	}

	// An admin unlinks the login.
	s, p = b.openStream(), byPassword.openStream()
	ids := call[apigen.IdentityList](admin, http.MethodGet, "/api/v1/users/"+u.Id.String()+"/identities", nil, http.StatusOK).Identities
	call[struct{}](admin, http.MethodDelete, "/api/v1/users/"+u.Id.String()+"/identities/"+ids[0].Id.String(), nil, http.StatusNoContent)
	s.ends()
	if res := s.c.streamStart("/api/v1/events"); res.status != http.StatusUnauthorized {
		t.Errorf("connecting again after the login was unlinked: %d", res.status)
	}
	h.stays(admin, p)
}
