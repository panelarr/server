// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"net/http"
	"testing"

	"github.com/panelarr/server/internal/api/apigen"
)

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
