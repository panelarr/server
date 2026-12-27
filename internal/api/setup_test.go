// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"net/http"
	"strconv"
	"testing"

	"github.com/panelarr/server/internal/api/apigen"
)

func setupBody(code string) map[string]string {
	body := map[string]string{"username": "owner", "password": adminPassword}
	if code != "" {
		body["setup_code"] = code
	}
	return body
}

func TestSetupCode(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c := h.client()
	const path = "/api/v1/setup/admin"

	if st := call[apigen.SetupStatus](c, http.MethodGet, "/api/v1/setup", nil, 200); !st.SetupCodeRequired {
		t.Fatalf("fresh: %+v", st)
	}
	for _, code := range []string{"", " - ", "not-the-code", setupCode + "x"} {
		p := c.expectProblem(http.MethodPost, path, setupBody(code), 403, "setup_code_invalid")
		if p.Errors == nil || (*p.Errors)[0].Field != "setup_code" {
			t.Fatalf("%q: no setup_code field: %+v", code, p)
		}
	}
	// A refused request created nothing.
	if info := call[apigen.SystemInfo](c, http.MethodGet, "/api/v1/system/info", nil, 200); !info.SetupRequired {
		t.Fatal("an account exists")
	}
	// Typed with other case, spaces and dashes.
	res := call[apigen.LoginResponse](c, http.MethodPost, path, setupBody(" TEST Setup–code 12 34 "), 201)
	if res.User.Role != apigen.RoleAdmin {
		t.Fatalf("first account: %+v", res.User)
	}
	if st := call[apigen.SetupStatus](c, http.MethodGet, "/api/v1/setup", nil, 200); st.SetupCodeRequired {
		t.Fatalf("after setup: %+v", st)
	}
	// Once set up, no code is asked for or checked.
	for _, code := range []string{"", "not-the-code", setupCode} {
		h.client().expectProblem(http.MethodPost, path, setupBody(code), 409, "already_set_up")
	}
}

func TestSetupCodeTries(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c := h.client()
	const path = "/api/v1/setup/admin"

	// Leaving the code out is not a try.
	for range 20 {
		c.expectProblem(http.MethodPost, path, setupBody(""), 403, "setup_code_invalid")
	}
	for range 10 {
		c.expectProblem(http.MethodPost, path, setupBody("wrong-code"), 403, "setup_code_invalid")
	}
	// Further wrong ones are told to wait, briefly.
	res := c.do(http.MethodPost, path, setupBody("wrong-code"))
	if res.status != 429 || res.problem(t).Code != "rate_limited" {
		t.Fatalf("blocked: %d %s", res.status, res.body)
	}
	if ra, err := strconv.Atoi(res.header.Get("Retry-After")); err != nil || ra <= 0 || ra > 60 {
		t.Fatalf("Retry-After %q", res.header.Get("Retry-After"))
	}
	// The right code still works at once.
	call[apigen.LoginResponse](c, http.MethodPost, path, setupBody(setupCode), 201)
}
