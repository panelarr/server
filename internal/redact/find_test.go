// SPDX-License-Identifier: GPL-3.0-or-later

package redact

import (
	"math/rand/v2"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// findParts are what the generated texts of TestFind are made of: among them
// a long s, a Kelvin sign and broken UTF-8.
var findParts = []string{
	"a", "x", "25", "3a", "3d", "40", "2f", "2F", "_", ".", "-", "[", "]", "ſ", "K", "é", "\xff", "\xc5",
	"key", "Token", "secret", "password", "auth", "authorization", "api", "pass", "pwd", "credentials", "cookie", "set-", "bearer",
	":", "=", "@", "/", "//", "%", "%25", "%3a", "%3d", "%40", "%2f", "%20", "%0a", "%22",
	" ", " ", "\t", "\n", "\r", "\f", "\v", " ", `"`, "'", `\`, `\n`, "{", "}", "(", ")", "<", ">", ",", ";", "&",
	"https", "example.com", "mailto", "sha256:",
}

// Clean doesn't search for every pattern over the whole text. Whatever the
// text, it must find what that search finds.
func TestFind(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewPCG(1, 2))
	keep := func(string) string { return "(hidden)" }
	for range 20_000 {
		// Few parts in a text make the shapes the patterns look for likelier.
		few := make([]string, 2+r.IntN(12))
		for i := range few {
			few[i] = findParts[r.IntN(len(findParts))]
		}
		var b strings.Builder
		for range 1 + r.IntN(30) {
			b.WriteString(few[r.IntN(len(few))])
		}
		msg := b.String()
		for name, c := range map[string]struct {
			pattern *regexp.Regexp
			finder  finder
		}{"key": {keyPattern, keys}, "header": {headerPattern, headers}} {
			got, want := c.finder.FindAllStringSubmatchIndex(msg, -1), c.pattern.FindAllStringSubmatchIndex(msg, -1)
			if !slices.EqualFunc(got, want, slices.Equal[[]int]) {
				t.Fatalf("%s in %q: %v, want %v", name, msg, got, want)
			}
		}
		for name, c := range map[string]struct {
			pattern *regexp.Regexp
			may     func(string) bool
		}{"credential": {credentialPattern, mayHoldCredential}, "URL": {urlPattern, mayHoldURL}} {
			if got, want := replaceInWords(msg, c.pattern, c.may, keep), c.pattern.ReplaceAllStringFunc(msg, keep); got != want {
				t.Fatalf("%s in %q: %q, want %q", name, msg, got, want)
			}
		}
		if cookiePattern.MatchString(msg) && !named(msg, cookieWords) {
			t.Fatalf("cookie header in %q passed over", msg)
		}
		if shortPattern.MatchString(msg) && !named(msg, shortWords) {
			t.Fatalf("short name in %q passed over", msg)
		}
	}
}
