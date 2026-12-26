// SPDX-License-Identifier: GPL-3.0-or-later

package redact

import "testing"

func TestClean(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		// Credentials without a scheme.
		"user:pass@example.com:8080/path failed": "(credentials) failed",
		":hunter2@example.com refused":           "(credentials) refused",
		"proxy :hunter2@10.0.0.1":                "proxy (credentials)",
		`user:pa"ss@example.com refused`:         "(credentials) refused",
		"user:pa<ss>word@example.com refused":    "(credentials) refused",
		"user:pa'ss@example.com refused":         "(credentials) refused",
		"user:pa://ss@example.com refused":       "(credentials) refused",
		"user%3Ahunter2%40example.com refused":   "(credentials) refused",
		"mailto:x,user:hunter2@example.com":      "(credentials)",
		// URLs.
		"see https://user:pass@example.com/x":                         "see (URL)",
		`see https://user:pa"ss<w@example.com/x now`:                  "see (URL) now",
		`Get "http://user:pa\"ss@example.com/x": EOF`:                 `Get "(URL)": EOF`,
		"GET https%3A%2F%2Fuser%3Ahunter2%40example.com%2Fx failed":   "GET (credentials) failed",
		"next=https%253a%252f%252fexample.com%252f%253fk%253d1 ended": "next=(URL) ended",
		"at https:%2F%2Fuser:hunter2@example.com":                     "at (URL)",
		// Parameters that name a secret.
		"GET /api?token=abc123 failed":               "GET /api?token=(hidden) failed",
		"/api?q=1&api_key=abc123&page=2: status 401": "/api?q=1&api_key=(hidden) status 401",
		"access_token=ab&cd refused":                 "access_token=(hidden) refused",
		`password="two words" refused`:               "password=(hidden) refused",
		`client_secret=ab"c<d refused`:               "client_secret=(hidden) refused",
		"next=%2Fx%3Fapikey%3Dabc123 ended":          "next=%2Fx%3Fapikey%3D(hidden) ended",
		"Cookie: session=abc123; expired":            "Cookie: session=(hidden) expired",
		"user:abkey=hunter2@example.com":             "(credentials)",
		"auth=Bearer abc123":                         "auth=(hidden) (hidden)",
		// Authorization values.
		"Authorization: Bearer eyJhbGc.e30.sig rejected": "Authorization: Bearer (hidden) rejected",
		"sent basic dXNlcjpodW50ZXIy, got 401":           "sent basic (hidden) got 401",
		"Bearer%20abc123 rejected":                       "Bearer%20(hidden) rejected",
		"Bearer Basic abc123":                            "Bearer Basic (hidden)",
		// Ordinary text stays.
		"basic auth is required":                "basic auth is required",
		"the bearer token expired":              "the bearer token expired",
		"write to alice@example.com":            "write to alice@example.com",
		"mailto:alice@example.com":              "mailto:alice@example.com",
		"failed at 10:30@example.com":           "failed at 10:30@example.com",
		"failed at 10:30:05@worker":             "failed at 10:30:05@worker",
		"at 10:30@… again":                      "at 10:30@… again",
		"package name@1.2.3: not found":         "package name@1.2.3: not found",
		"HTTP 403: blocked,\n  see the source":  "HTTP 403: blocked, see the source",
		"status=500 page=2 keys are missing":    "status=500 page=2 keys are missing",
		"the token is invalid; pass a password": "the token is invalid; pass a password",
		"dial tcp 10.0.0.1:8080: refused":       "dial tcp 10.0.0.1:8080: refused",
	} {
		if got := Clean(in); got != want {
			t.Errorf("Clean(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestShorten(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{"abcdef": "abcdef", "abcdefgh": "ab…efgh", "ąčęėįšųū": "ąč…įšųū"} {
		if got := Shorten(in, 2, 4); got != want {
			t.Errorf("Shorten(%q) = %q, want %q", in, got, want)
		}
	}
}
