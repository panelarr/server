// SPDX-License-Identifier: GPL-3.0-or-later

package redact

import (
	"strings"
	"testing"
	"time"
)

func TestClean(t *testing.T) {
	t.Parallel()
	check(t, map[string]string{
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
		"Cookie: session=abc123; expired":            "Cookie: (hidden)",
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
	})
}

// Headers, JSON and the other forms in which a secret follows its name.
func TestCleanNamedSecrets(t *testing.T) {
	t.Parallel()
	check(t, map[string]string{
		// Header names, and the settings named like them.
		"X-Api-Key: abc123 rejected":                            "X-Api-Key: (hidden) rejected",
		"x-api-key:abc123":                                      "x-api-key:(hidden)",
		"X-Auth-Token: abc123":                                  "X-Auth-Token: (hidden)",
		"password: hunter2 refused":                             "password: (hidden) refused",
		"DB_PASSWORD: 'two words' refused":                      "DB_PASSWORD: (hidden) refused",
		"{User:alice Password:hunter2}":                         "{User:alice Password:(hidden)",
		"client_secret:\n  abc123":                              "client_secret: (hidden)",
		"map[X-Api-Key:[abc123]] sent":                          "map[X-Api-Key:(hidden) sent",
		"Authorization: abc123 rejected":                        "Authorization: (hidden) rejected",
		"Authorization: Token abc123":                           "Authorization: Token (hidden)",
		`Authorization: Digest username="a", response="abc123"`: "Authorization: Digest (hidden)",
		"Proxy-Authorization: Bearer abc123 rejected":           "Proxy-Authorization: Bearer (hidden) rejected",
		// Quoted keys, as in JSON.
		`{"password":"hunter2","user":"alice"}`:  `{"password":"(hidden)","user":"alice"}`,
		`{"api_key": "two words", "page": 2}`:    `{"api_key": "(hidden)", "page": 2}`,
		`{"password":"pa\"ss word"} refused`:     `{"password":"(hidden)"} refused`,
		`{"token":12345}`:                        `{"token":(hidden)}`,
		`{'secret': 'abc123'}`:                   `{'secret': '(hidden)'}`,
		`body "{\"password\":\"hunter2\"}": 401`: `body "{\"password\":\"(hidden)\"}": 401`,
		`{\"password\":\"ab\\\"cd\",\"page\":2}`: `{\"password\":\"(hidden)\",\"page\":2}`,
		`{"Authorization":"Bearer abc123"}`:      `{"Authorization":"(hidden)"}`,
		`{"auth":{"user":"a","value":"abc123"}}`: `{"auth":(hidden)`,
		`{"tokens":["abc123","def456"]}`:         `{"tokens":(hidden)`,
		`{"password":"hunter2 cut off`:           `{"password":"(hidden)`,
		// Everything after a cookie header.
		"Cookie: a=abc123; b=def456":            "Cookie: (hidden)",
		"Set-Cookie: id=abc123; Path=/; Secure": "Set-Cookie: (hidden)",
		"request had Cookie:\n a=abc123":        "request had Cookie: (hidden)",
		// Authorization words with something between.
		"Bearer token abc123 rejected": "Bearer token (hidden) rejected",
		"Bearer token x":               "Bearer token (hidden)",
		"Bearer: x":                    "Bearer: (hidden)",
		"Bearer token: x":              "Bearer token: (hidden)",
		"Bearer%2520abc123 rejected":   "Bearer%2520(hidden) rejected",
		// Spaces around "=".
		"token = x rejected":    "token = (hidden) rejected",
		"api_key ='two words'":  "api_key =(hidden)",
		"author_token=abc123":   "author_token=(hidden)",
		"keyword=token=abc123":  "keyword=token=(hidden)",
		"monkey_key=abc123 end": "monkey_key=(hidden) end",
		// Credentials with no host, or encoded twice.
		"open user:pass@/db: refused":                        "open (credentials) refused",
		":hunter2@/db":                                       "(credentials)",
		"user%253Ahunter2%2540example.com refused":           "(credentials) refused",
		"GET https%253A%252F%252Fuser%253Ahunter2%2540x.com": "GET (credentials)",
		// Ordinary shapes don't shelter a secret next to them.
		"x:hunter2@example.com,app:1.4@sha256:…": "(credentials)",
		"to:x,user:hunter2@example.com":          "(credentials)",
		"user:hunter2@sha256":                    "(credentials)",
	})
}

// Names that ordinary text uses too, escaped quotes, and encoded headers.
func TestCleanMoreNamedSecrets(t *testing.T) {
	t.Parallel()
	check(t, map[string]string{
		"pass: hunter2 refused":                     "pass: (hidden) refused",
		"DB_PASS: hunter2":                          "DB_PASS: (hidden)",
		"pwd: hunter2 refused":                      "pwd: (hidden) refused",
		"passphrase: 'two words' refused":           "passphrase: (hidden) refused",
		"credentials: abc123 rejected":              "credentials: (hidden) rejected",
		"X-Auth-Key: abc123 rejected":               "X-Auth-Key: (hidden) rejected",
		"access_key: abc123":                        "access_key: (hidden)",
		"ssh_private_key: abc123":                   "ssh_private_key: (hidden)",
		"private_key: -----BEGIN KEY----- abc123 x": "private_key: (hidden)",
		"cookies: a=abc123; b=def456":               "cookies: (hidden)",
		"cookies: disabled, Cookie: a=abc123":       "cookies: disabled, Cookie: (hidden)",
		// Escaped quotes.
		`password="a\" b c" refused`:  "password=(hidden) refused",
		`password: "a\" b c" refused`: "password: (hidden) refused",
		`secret='a\' b c' refused`:    "secret=(hidden) refused",
		// Percent-encoded headers.
		"X-Api-Key%3A%20abc123 rejected":          "X-Api-Key%3A%20(hidden) rejected",
		"Authorization%253A%2520Token%2520abc123": "Authorization%253A%2520(hidden)",
		"Authorization%3A+Token+abc123 rejected":  "Authorization%3A+(hidden) rejected",
		"Cookie%3A%20a%3Dabc123 rejected":         "Cookie%3A%20(hidden)",
		"sent%20pwd%3Ahunter2":                    "sent%20pwd%3A(hidden)",
		"X-Auth-Key%3aabc123":                     "X-Auth-Key%3a(hidden)",
		// A scheme after "=".
		"Authorization=Token abc123":                 "Authorization=Token (hidden)",
		"Proxy-Authorization = ApiKey abc123 def456": "Proxy-Authorization = ApiKey (hidden)",
	})
}

// Values of several words, escaped quotes, encoded line breaks and encoded
// JSON.
func TestCleanWholeValues(t *testing.T) {
	t.Parallel()
	check(t, map[string]string{
		// "credentials" are often a name and a secret.
		"credentials: name abc123":                   "credentials: (hidden)",
		"credentials: name abc123 rejected":          "credentials: (hidden) rejected",
		"DB_CREDENTIALS: alice abc123\ndial failed":  "DB_CREDENTIALS: (hidden) dial failed",
		"credentials=name abc123 refused":            "credentials=(hidden) refused",
		"credential = name abc123":                   "credential = (hidden)",
		"credentials: 'name abc123' is not accepted": "credentials: (hidden) is not accepted",
		// Quotes that are escaped themselves.
		`password=\"two words\" refused`:       `password=\"(hidden)\" refused`,
		`password: \"two words\" refused`:      `password: \"(hidden)\" refused`,
		`secret=\\\"a \\\\\\\"b c\\\" end`:     `secret=\\\"(hidden)\\\" end`,
		`token=\'two words\' refused`:          `token=\'(hidden)\' refused`,
		`credentials: \"name abc123\" expired`: `credentials: \"(hidden)\" expired`,
		`api_key=\"two words cut off`:          `api_key=\"(hidden)`,
		// Names directly after an encoded line break.
		"x%0Apwd%3Ahunter2":               "x%0Apwd%3A(hidden)",
		"x%0d%0apwd: hunter2 refused":     "x%0d%0apwd: (hidden) refused",
		"x%250Apass%253Ahunter2":          "x%250Apass%253A(hidden)",
		`got "x\npwd: hunter2" back`:      `got "x\npwd: (hidden) back`,
		"x%0ACookie%3A%20a%3Dabc123":      "x%0ACookie%3A%20(hidden)",
		`x\r\nCookie: a=abc123; b=def456`: `x\r\nCookie: (hidden)`,
		// Percent-encoded JSON.
		"%7B%22password%22%3A%22hunter2%22%7D":                          "%7B%22password%22%3A%22(hidden)%22%7D",
		"b=%7b%22api_key%22%3a+%22two+words%22%2c%22page%22%3a2%7d":     "b=%7b%22api_key%22%3a+%22(hidden)%22%2c%22page%22%3a2%7d",
		"%257B%2522token%2522%253A%2522abc123%2522%257D":                "%257B%2522token%2522%253A%2522(hidden)%2522%257D",
		"%7B%22token%22%3A12345%2C%22page%22%3A2%7D":                    "%7B%22token%22%3A(hidden)%2C%22page%22%3A2%7D",
		"%22password%22:%22ab%5C%22cd%22 end":                           "%22password%22:%22(hidden)%22 end",
		"%5C%22password%5C%22%3A%5C%22ab%5C%5C%5C%22cd%5C%22%7D":        "%5C%22password%5C%22%3A%5C%22(hidden)%5C%22%7D",
		"%7B%22auth%22%3A%7B%22u%22%3A%22a%22%2C%22v%22%3A%22abc123%22": "%7B%22auth%22%3A(hidden)",
		"%7B%22password%22%3A%22hunter2 cut off":                        "%7B%22password%22%3A%22(hidden)",
	})
}

// A quote may have lost its closing one, or be written escaped.
func TestCleanQuotes(t *testing.T) {
	t.Parallel()
	check(t, map[string]string{
		// The cookie rule cuts off the closing quote with the rest.
		`Authorization="Digest alice hunter2\nCookie: sid=1"`: `Authorization=(hidden)`,
		`credentials: "alice hunter2\ncookie: sid=1"`:         `credentials: (hidden)`,
		// Escaped single quotes after a quoted name.
		`{\'password\': \'hunter2\'}`: `{\'password\': \'(hidden)\'}`,
		// The quote taken in with a value of several words may have closed an
		// earlier one.
		`key=\" \"key= abc123`: `key=\"(hidden)`,
		// The percent-encoded JSON rule runs last, after the credentials are
		// found.
		"abc123%22key%22:@host": "(credentials)",
	})
}

// Text that only looks like one of the forms above stays.
func TestCleanKeeps(t *testing.T) {
	t.Parallel()
	for _, s := range []string{
		"pull foo:1.4.2@sha256:… failed",
		"pull registry.example.com:5000/foo:1.4.2@sha256:9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08",
		"error:bob@example.com",
		"from:alice@example.com to:bob@example.com",
		"keyword=salt page=2",
		"author=alice&monkey=1",
		"search_keyword=salt authors=2",
		`{"author":"alice","keyword":"salt"}`,
		"open /run/secrets/db_password: no such file or directory",
		"the bearer token is invalid",
		"the bearer token expired",
		"no bearer token, sign in",
		"invalid bearer token",
		"dial tcp: lookup example.com: no such host",
		"tls: failed to verify certificate: x509: certificate has expired",
		"oidc auth: session closed",
		"duplicate key value violates unique constraint",
		"the cookie expired",
		"bypass: disabled",
		"compass: north",
		"invalid credentials: access denied",
		"credentials: not found",
		"credentials: missing, sign in",
		"pass: failed to connect",
		"private_key: cannot read",
		"cookies: disabled by the browser",
		"passphrase: incorrect",
		"private_key: file is empty",
		"private_key: open failed",
		"credentials: refused by the server",
		"credentials: incorrect",
		"second pass: starting over",
		"%7B%22author%22%3A%22alice%22%2C%22keyword%22%3A%22salt%22%7D",
		"open /run/secrets/private_key: no such file or directory",
	} {
		if got := Clean(s); got != s {
			t.Errorf("Clean(%q) = %q, want it unchanged", s, got)
		}
	}
}

func check(t *testing.T, cases map[string]string) {
	t.Helper()
	for in, want := range cases {
		got := Clean(in)
		if got != want {
			t.Errorf("Clean(%q) = %q, want %q", in, got, want)
		}
		// The queue cleans a long error before storing it, and it is cleaned
		// again when shown.
		if again := Clean(got); again != got {
			t.Errorf("Clean(%q) = %q, cleaned twice", got, again)
		}
	}
}

// Ignoring case, the patterns take some letters that are not ASCII for ASCII
// ones: a long s (U+017F) for "s", the Kelvin sign for "k". A name or a scheme
// written with them hides its value too.
func TestCleanFoldedLetters(t *testing.T) {
	t.Parallel()
	const s, k = "\xc5\xbf", "\xe2\x84\xaa"
	check(t, map[string]string{
		"pa" + s + s + "word: hunter2": "pa" + s + s + "word: (hidden)",
		"to" + k + "en=hunter2":        "to" + k + "en=(hidden)",
		"Coo" + k + "ie: sid=hunter2":  "Coo" + k + "ie: (hidden)",
		"ba" + s + "ic hunter2":        "ba" + s + "ic (hidden)",
	})
}

// Messages come from plugins and may be long: cleaning one takes linear time.
// Each is timed against a shorter one, so that the machine's speed does not
// matter: 8 times the length takes about 8 times as long, and quadratic work
// 64 times. The limit is between them, as a regexp is quicker on a short
// text. A part that stays within 4 ms times the limit is not slow, whatever
// its ratio. Not parallel, so that other tests do not disturb the timing.
func TestCleanLong(t *testing.T) {
	clean := func(part string, length int) time.Duration {
		long := strings.Repeat(part, length/len(part))
		start := time.Now()
		Clean(long)
		return time.Since(start)
	}
	for _, part := range []string{
		"a", "key", ":", "@", "a:", "a@", "key=", "key= ", "keyword=", `key="`, "token: ", "password:", `"token":`, `"token":"`,
		"cookie ", "bearer ", "bearer token ", "bearer: ", "x.", "%25", `\`,
		"pass:", "a-pass:", "credentials: x ", "credentials: ", `password=\"`, "%22key%22%3a%22", "%22key%22:", "%0apwd:", "pwd: no ", "cookies:", "cookies: no ", "x-auth-key%3a", "%20", `password="\`, "authorization=token ",
	} {
		short := max(min(clean(part, 4_000), clean(part, 4_000)), 4*time.Millisecond)
		// A busy machine may stall one run, but hardly three.
		long := clean(part, 32_000)
		for range 2 {
			if long > 32*short {
				long = min(long, clean(part, 32_000))
			}
		}
		if long > 32*short {
			t.Errorf("Clean of repeated %q took %v for 4000 bytes and %v for 32000", part, short, long)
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
