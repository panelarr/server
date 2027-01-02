// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/panelarr/server/internal/api/apigen"
	"github.com/panelarr/server/internal/sso"
)

// With password sign-in for admins only, an invite for anyone else can't be
// accepted with a password, which would make an account nobody can sign in to.
// It stays open for single sign-on; an admin invite takes a password.
func TestPasswordInvitesWhenAdminsOnly(t *testing.T) {
	t.Parallel()
	m := newMockOP(t)
	h := newHarness(t, withSSOConfig(m, func(c *sso.Config) { c.PasswordAdminsOnly = true }))
	admin, _ := h.setupAdmin()
	invite := func(role string) string {
		t.Helper()
		return call[apigen.InviteCreated](admin, http.MethodPost, "/api/v1/invites", map[string]any{"role": role}, http.StatusCreated).Token
	}
	accept := func(token, name string) map[string]any {
		return map[string]any{"token": token, "username": name, "password": "user password 1"}
	}
	users := func() int {
		t.Helper()
		return len(call[apigen.UserList](admin, http.MethodGet, "/api/v1/users", nil, http.StatusOK).Users)
	}

	token := invite("user")
	c := h.client()
	c.expectProblem(http.MethodPost, "/api/v1/auth/invites/accept", accept(token, "reader"), http.StatusForbidden, "password_admins_only")
	if c.cookie(SessionCookie) != nil || users() != 1 {
		t.Fatal("a refused invite made a session or an account")
	}
	b := h.browser()
	res302 := b.do(http.MethodGet, "/api/v1/auth/oidc/start?invite="+url.QueryEscape(token), nil)
	m.next = mockClaims{Subject: "s-reader", Username: "reader"}
	b.signedIn(b.do(http.MethodGet, m.authorize(res302.header.Get("Location")), nil), "/")
	call[apigen.Me](b, http.MethodGet, "/api/v1/me", nil, http.StatusOK)

	second := h.client()
	res := call[apigen.LoginResponse](second, http.MethodPost, "/api/v1/auth/invites/accept", accept(invite("admin"), "second"), http.StatusCreated)
	call[apigen.Me](second, http.MethodGet, "/api/v1/me", nil, http.StatusOK)
	if res.User.Role != "admin" || users() != 3 {
		t.Fatalf("admin invite: %+v", res.User)
	}
}

// Password sign-in limited to admins: everyone else's password sessions end,
// single sign-on sessions, admins and API keys stay.
func TestPasswordSessionsEndWhenAdminsOnly(t *testing.T) {
	t.Parallel()
	m := newMockOP(t)
	h := newHarness(t, withSSO(m))
	admin, _ := h.setupAdmin()
	byPassword, reader := h.createUser(admin, "reader", nil)
	h.link(m, reader.Id, "s-reader")
	bySSO := h.browser()
	bySSO.signedIn(bySSO.ssoLogin(m, mockClaims{Subject: "s-reader"}, "/"), "/")
	key := h.keyClient(byPassword.newAPIKey("read"))
	_, second := h.createUser(admin, "second", nil)
	call[apigen.User](admin, http.MethodPatch, "/api/v1/users/"+second.Id.String(), map[string]any{"role": "admin"}, http.StatusOK)
	former := h.login("second", "user password 1")

	gone := byPassword.openStream()
	formerStream := former.openStream()
	stay := []*liveStream{admin.openStream(), bySSO.openStream(), key.openStream()}

	// Every stream is open and stays so until the setting changes.
	h.stays(admin, append([]*liveStream{gone, formerStream}, stay...)...)

	// The harness never looks by the clock: the setting itself ends it.
	h.auth.SetPasswordAdminsOnly(true)
	gone.ends()
	h.stays(admin, append(stay, formerStream)...)

	me := func(c *client) {
		t.Helper()
		call[apigen.Me](c, http.MethodGet, "/api/v1/me", nil, http.StatusOK)
	}
	byPassword.expectProblem(http.MethodGet, "/api/v1/me", nil, http.StatusUnauthorized, "unauthenticated")
	byPassword.expectProblem(http.MethodGet, "/api/v1/events", nil, http.StatusUnauthorized, "unauthenticated")
	for _, c := range []*client{admin, former, bySSO, key} {
		me(c)
	}
	if list := call[apigen.SessionList](bySSO, http.MethodGet, "/api/v1/me/sessions", nil, http.StatusOK); len(list.Sessions) != 1 || !list.Sessions[0].Current {
		t.Errorf("sessions listed: %+v", list.Sessions)
	}

	// No longer an admin: their password session ends, with its stream.
	call[apigen.User](admin, http.MethodPatch, "/api/v1/users/"+second.Id.String(), map[string]any{"role": "user"}, http.StatusOK)
	formerStream.ends()
	former.expectProblem(http.MethodGet, "/api/v1/me", nil, http.StatusUnauthorized, "unauthenticated")

	// Admins still get in with a password.
	me(h.login("Admin", adminPassword))
}
