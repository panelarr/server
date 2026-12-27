// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/panelarr/server/internal/auth"
)

// outsideAPI are the routes that aren't under BasePath. Each does its own
// check, or is open on purpose; a new one has to be added here.
var outsideAPI = []string{
	"/healthz", // open
	"/readyz",  // open
	"/metrics", // serveMetrics: metrics:read
	MCPPath,    // mcpCaller: an API key with read or write; off: 404
	MCPPath + "/*",
}

// openRoutes are the routes under BasePath that are no operation of the
// spec, so authorize doesn't guard them: anyone may call them.
var openRoutes = map[string]bool{policyKey(http.MethodGet, "/openapi.json"): true}

// Every route under BasePath has a policy from the spec, or is listed as
// open; every operation of the spec has its route.
func TestEveryRouteHasAPolicy(t *testing.T) {
	t.Parallel()
	pols, err := loadPolicies()
	if err != nil {
		t.Fatal(err)
	}
	for _, mcpOn := range []bool{true, false} {
		opts := []harnessOpt{withMetricsOnAPI()}
		if mcpOn {
			opts = append(opts, withMCP())
		}
		h := newHarness(t, opts...)
		routes, ok := h.srv.Config.Handler.(chi.Routes)
		if !ok {
			t.Fatalf("the handler is %T, not a router", h.srv.Config.Handler)
		}
		seen := map[string]bool{}
		err := chi.Walk(routes, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
			path, under := strings.CutPrefix(strings.Replace(route, "/*/", "/", 1), BasePath)
			switch {
			case !under:
				if !slices.Contains(outsideAPI, route) {
					t.Errorf("%s %s: not under %s and not listed as checking for itself", method, route, BasePath)
				}
			case openRoutes[policyKey(method, path)]:
			case pols[policyKey(method, path)] == nil:
				t.Errorf("%s %s has no policy", method, route)
			default:
				seen[policyKey(method, path)] = true
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		for k := range pols {
			if !seen[k] {
				t.Errorf("%s is in the spec and has no route", k)
			}
		}
	}
}

// A route that got into the router without a policy is refused.
func TestRouteWithoutPolicyIsRefused(t *testing.T) {
	t.Parallel()
	s := &Server{deps: Deps{Log: slog.New(slog.DiscardHandler)}, policies: policies{}}
	r := chi.NewRouter()
	r.Route(BasePath, func(r chi.Router) {
		r = r.With(s.authorize)
		r.Get("/forgotten", func(http.ResponseWriter, *http.Request) { t.Error("the handler ran") })
		r.Get("/forgotten/{name}", func(http.ResponseWriter, *http.Request) { t.Error("the handler ran") })
	})
	for _, path := range []string{"/forgotten", "/forgotten/a%2Fb"} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequestWithContext(context.Background(), http.MethodGet, BasePath+path, nil))
		if w.Code != http.StatusInternalServerError {
			t.Errorf("%s: %d %s", path, w.Code, w.Body)
		}
	}
}

const sendTimeout = 30 * time.Second

// send is a request of method to path, byte for byte as given.
func (c *client) send(method, path string) int {
	t := c.h.t
	t.Helper()
	// Far above what an answer takes, also on a busy machine: only a route
	// that never answers, such as a stream opened by mistake, reaches it.
	ctx, cancel := context.WithTimeout(context.Background(), sendTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, c.h.srv.URL, strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	req.URL.Opaque = path
	req.Header.Set("Content-Type", "application/json")
	if c.apiKey != "" {
		req.Header.Set(APIKeyHeader, c.apiKey)
	}
	if c.csrf != "" {
		req.Header.Set(CSRFHeader, c.csrf)
	}
	res, err := c.http.Do(req)
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("%s %s: no answer in %s", method, path, sendTimeout)
	}
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	return res.StatusCode
}

// Every operation that takes a parameter keeps its check when the
// parameter is encoded, in whatever way.
func TestEveryRouteIsCheckedWithEncodedParameters(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	admin, _ := h.setupAdmin()
	user, _ := h.createUser(admin, "reader", nil)
	anon := h.client()
	metricsOnly := h.keyClient(admin.newAPIKey("metrics:read"))
	pols, err := loadPolicies()
	if err != nil {
		t.Fatal(err)
	}
	// An encoded "/" in either case, encoded letters and dots, and what is
	// encoded twice.
	values := []string{"a%2Fb", "a%2fb", "%2F", "%2e%2e%2Fusers", "%61", "a%252Fb", "a%2Fb%3Fc%23d"}
	for _, pol := range pols {
		if pol.Access == AccessPublic {
			continue
		}
		method, template := pol.Route.Method, BasePath+pol.Route.Path
		paths := []string{template}
		if pathParam.MatchString(template) {
			paths = paths[:0]
			for _, v := range values {
				paths = append(paths, pathParam.ReplaceAllLiteralString(template, v))
			}
		}
		for _, p := range paths {
			if got := anon.send(method, p); got != http.StatusUnauthorized {
				t.Errorf("%s %s without credentials: %d, want 401", method, p, got)
			}
			if got := metricsOnly.send(method, p); got != http.StatusForbidden {
				t.Errorf("%s %s with a metrics:read key: %d, want 403", method, p, got)
			}
			if pol.Access == AccessAdmin {
				if got := user.send(method, p); got != http.StatusForbidden {
					t.Errorf("%s %s as a user: %d, want 403", method, p, got)
				}
			}
		}
	}
}

// Other ways of writing a path, and other methods, reach nothing that
// needs a login without one.
func TestOtherSpellingsOfAPath(t *testing.T) {
	t.Parallel()
	h := newHarness(t, withMCP(), withMetricsOnAPI())
	h.setupAdmin()
	anon := h.client()
	pols, err := loadPolicies()
	if err != nil {
		t.Fatal(err)
	}
	refused := []int{http.StatusUnauthorized, http.StatusNotFound, http.StatusMethodNotAllowed}
	check := func(method, path string) {
		t.Helper()
		if got := anon.send(method, path); !slices.Contains(refused, got) {
			t.Errorf("%s %s: %d", method, path, got)
		}
	}
	for _, pol := range pols {
		if pol.Access == AccessPublic {
			continue
		}
		p := pathParam.ReplaceAllString(pol.Route.Path, "a")
		full := BasePath + p
		last := strings.LastIndex(full, "/")
		for _, spelled := range []string{
			full + "/", full + "%2F", full + "/.", full + "/..", BasePath + "/." + p, BasePath + "/x/.." + p,
			BasePath + "/" + p, "/" + full, full[:last] + "//" + full[last+1:], full[:last] + "%2F" + full[last+1:],
			strings.Replace(full, "/api/", "/%61pi/", 1), strings.Replace(full, "/v1/", "/v1%2F", 1),
			full[:last+1] + fmt.Sprintf("%%%02X", full[last+1]) + full[last+2:],
		} {
			check(pol.Route.Method, spelled)
		}
		check(http.MethodHead, full)
		check(http.MethodOptions, full)
	}
	for _, p := range []string{MCPPath, MCPPath + "/", MCPPath + "/a%2Fb", "/" + MCPPath, "/%6Dcp", "/metrics", "/metrics/", "//metrics", "/%6Detrics"} {
		for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodHead, http.MethodOptions} {
			check(method, p)
		}
	}
}

// With a login, an encoded "/" still arrives as part of its parameter.
func TestEncodedSlashWithALogin(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	admin, _ := h.setupAdmin()
	scope := BasePath + "/me/reader-settings/source%3Afake%3Aa%2Fb"
	if res := admin.do(http.MethodPut, scope, map[string]any{}); res.status != http.StatusNoContent {
		t.Errorf("PUT %s: %d %s", scope, res.status, res.body)
	}
	if res := admin.do(http.MethodDelete, scope, nil); res.status != http.StatusNoContent {
		t.Errorf("DELETE %s: %d %s", scope, res.status, res.body)
	}
	// And a session still needs its CSRF token there.
	forged := *admin
	forged.csrf = ""
	forged.expectProblem(http.MethodDelete, scope, nil, http.StatusForbidden, "csrf_failed")
}

// The event stream asks for what other reads ask for.
func TestEventStreamScope(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	admin, _ := h.setupAdmin()
	const path = BasePath + "/events"

	h.client().expectProblem(http.MethodGet, path, nil, http.StatusUnauthorized, "unauthenticated")
	for _, scope := range []string{string(auth.ScopeMetricsRead), string(auth.ScopeWrite)} {
		h.keyClient(admin.newAPIKey(scope)).expectProblem(http.MethodGet, path, nil, http.StatusForbidden, "insufficient_scope")
	}
	for name, c := range map[string]*client{"session": admin, "read key": h.keyClient(admin.newAPIKey("read"))} {
		res := c.streamStart(path)
		if res.status != http.StatusOK || res.header.Get("Content-Type") != "text/event-stream" || !strings.HasPrefix(string(res.body), "event: ready\n") {
			t.Errorf("%s: %d %q", name, res.status, res.body)
		}
	}
}

// streamStart is do for an answer that may never end: of a stream it reads
// only what comes first.
func (c *client) streamStart(path string) response {
	t := c.h.t
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.h.srv.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.apiKey != "" {
		req.Header.Set(APIKeyHeader, c.apiKey)
	}
	res, err := c.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close() //nolint:errcheck // a test's answer
	buf := make([]byte, 4096)
	n, err := res.Body.Read(buf)
	if err != nil && !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	return response{status: res.StatusCode, header: res.Header, body: buf[:n]}
}
