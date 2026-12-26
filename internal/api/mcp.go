// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/panelarr/server/internal/auth"
)

// MCPPath is where the MCP server is, when it is on.
const MCPPath = "/mcp"

// The MCP endpoint is a way in of its own, for assistants: stricter than
// the API it calls. Only API keys count, so no page in a browser that is
// signed in can use it, and a request from a web page of another origin is
// refused before anything else.

// mcpRequest refuses a foreign Origin and drops the cookies: the session
// is never looked at.
func (s *Server) mcpRequest(next http.Handler) http.Handler {
	own := originOf(s.deps.PublicURL)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Clients other than browsers send no Origin. One that is there
		// must be the public URL's: the request's own Host proves nothing
		// (DNS rebinding).
		if o := r.Header.Values("Origin"); len(o) > 0 && (len(o) > 1 || own == "" || !strings.EqualFold(o[0], own)) {
			writeProblem(w, r, NewProblem(http.StatusForbidden, "origin_not_allowed", "requests from this web origin aren't allowed"))
			return
		}
		r.Header.Del("Cookie")
		// Removed once the caller is known (mcpCaller).
		w.Header().Set("WWW-Authenticate", `Bearer realm="panelarr"`)
		next.ServeHTTP(w, r)
	})
}

// mcpCaller requires an API key and keeps to the user's call rate. It runs
// after authenticate, which refuses a key that is unknown, expired or a
// disabled user's.
func (s *Server) mcpCaller(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := auth.FromContext(r.Context())
		if p == nil || p.Method != auth.MethodAPIKey {
			writeProblem(w, r, NewProblem(http.StatusUnauthorized, "unauthenticated", "send an API key in the Authorization: Bearer header"))
			return
		}
		w.Header().Del("WWW-Authenticate")
		if !p.HasScope(auth.ScopeRead) && !p.HasScope(auth.ScopeWrite) {
			writeProblem(w, r, NewProblem(http.StatusForbidden, "insufficient_scope", "the API key needs the read or write scope"))
			return
		}
		// The API calls a tool makes carry the same request ID.
		r.Header.Set(RequestIDHeader, RequestID(r.Context()))
		if ok, wait := s.mcp.Allow(p.User.ID); !ok {
			if s.mcp.RefuseCall(w, r, wait) {
				return
			}
			w.Header().Set("Retry-After", strconv.Itoa(wait))
			writeProblem(w, r, NewProblem(http.StatusTooManyRequests, "rate_limited", "too many calls; try again later"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// originOf is the web origin of a URL as browsers send it, or "".
func originOf(publicURL string) string {
	u, err := url.Parse(publicURL)
	if err != nil || u.Host == "" {
		return ""
	}
	host := u.Host
	if port := u.Port(); (u.Scheme == "https" && port == "443") || (u.Scheme == "http" && port == "80") {
		host = strings.TrimSuffix(host, ":"+port)
	}
	return strings.ToLower(u.Scheme + "://" + host)
}

// mcpOff answers MCP paths while it is off, or below its path: never the
// web app's page.
func mcpOff(w http.ResponseWriter, r *http.Request) {
	writeProblem(w, r, NewProblem(http.StatusNotFound, CodeNotFound, "no such endpoint"))
}
