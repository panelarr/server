// SPDX-License-Identifier: GPL-3.0-or-later

// Package redact takes secrets out of messages meant for people, and keeps
// them short. Its patterns run in linear time, and where they must choose they
// hide too much rather than leave part of a secret.
package redact

import (
	"regexp"
	"slices"
	"strings"
)

// colon follows the name of a header, also percent-encoded (more than once
// too), with the spaces around it.
const colon = `(?:\s*:\s*|(?:%(?:25)*20)*%(?:25)*3a(?:%(?:25)*20|\+|\s)*)`

// nameStart is where a short name may start: at a word's edge, or directly
// after an encoded space or line break, also one written as "\n".
const nameStart = `(?:\b|%(?:25)*(?:20|0a|0d)|\\+[nrt])`

// In percent-encoded JSON, encodedName is one character of a name and
// encodedSpace what may stand around the colon.
const (
	encodedName  = `(?:[a-z0-9_.-]|%(?:25)*(?:2d|2e|5f))`
	encodedSpace = `(?:%(?:25)*(?:20|09|0a|0d)|\+|\s)*`
)

// A secret here runs to the next space: a password may hold quotes, "<" or
// any other punctuation.
var (
	// cookiePattern is a cookie header, or "cookies:". All that follows it
	// may be cookies.
	cookiePattern = regexp.MustCompile(`(?i)` + nameStart + `(?:set-)?cookie(s?)` + colon)
	// quotedKeyPattern is a quoted name of a secret and its colon, as in
	// JSON, also JSON quoted inside a string.
	quotedKeyPattern = regexp.MustCompile(`(?i)\\*["']([a-z0-9_.-]*(?:` + secretWords + `)[a-z0-9_.-]*)\\*["']\s*:\s*`)
	// quotedValue is the value after a quoted key. An unclosed string runs to
	// the end.
	quotedValue = regexp.MustCompile(`^(?:"(?:[^"\\]|\\.)*"?|'(?:[^'\\]|\\.)*'?|\\+["']|[^\s,}\]]+)`)
	// encodedKeyPattern is a quoted name of a secret and its colon in
	// percent-encoded JSON (more than once too), also JSON quoted inside a
	// string.
	encodedKeyPattern = regexp.MustCompile(`(?i)%(?:25)*(?:22|27)(` + encodedName + `*(?:` + secretWords + `)` + encodedName + `*)(?:\\|%(?:25)*5c)*%(?:25)*(?:22|27)` +
		encodedSpace + `(?::|%(?:25)*3a)` + encodedSpace)
	// encodedQuote opens a string there, and encodedNest an object or a
	// list. encodedEnd ends any other value.
	encodedQuote = regexp.MustCompile(`(?i)^(?:\\|%(?:25)*5c)*%(?:25)*(?:22|27)`)
	encodedNest  = regexp.MustCompile(`(?i)^(?:[{\[]|%(?:25)*[57]b)`)
	encodedEnd   = regexp.MustCompile(`(?i)[\s,}\]]|%(?:25)*(?:2c|[57]d)`)
	// backslashEnd is an escape before an encoded quote.
	backslashEnd = regexp.MustCompile(`(?i)(?:\\|%(?:25)*5c)$`)
	// credentialPattern is user:password@host written without a scheme, also
	// percent-encoded (more than once too). The user may be empty, and the
	// password may itself hold "@" or "/".
	credentialPattern = regexp.MustCompile(`(?i)([^\s:@/"'<>()\[\]{}=,;]*)(?::|%(?:25)*3a)(\S*)(?:@|%(?:25)*40)([\p{L}\p{N}_%:/\[-][^\s"'<>(),;]*)`)
	// urlPattern is a URL, plain or percent-encoded (more than once too),
	// with the quote before it, if any.
	urlPattern = regexp.MustCompile(`(?i)"?[a-z][a-z0-9+.-]*(?::|%(?:25)*3a)(?:/|%(?:25)*2f){2}\S*`)
	// authPattern is what precedes the value of a Bearer or Basic
	// authorization.
	authPattern = regexp.MustCompile(`(?i)\b(?:(?:bearer|basic)(?:\s*:\s*|(?:\s|%(?:25)*20)+))+`)
	// keyPattern is a parameter that names a secret, such as "token=" or
	// "api_key =".
	keyPattern = regexp.MustCompile(`(?i)([a-z0-9_.\[\]-]*(?:` + secretWords + `)[a-z0-9_.\[\]-]*)(?:\s*=\s*|%(?:25)*3d)`)
	// headerPattern is a header or a setting that names a secret, with its
	// colon. Fewer words than for parameters: "auth: " or "key: " usually
	// lead to the cause of an error.
	headerPattern = regexp.MustCompile(`(?i)([a-z0-9_.-]*(?:password|passwd|secret|token|api[_-]?key|authorization)[a-z0-9_.-]*)` + colon)
	// shortPattern is a name of a secret that ordinary text uses too, so
	// some words after it are left alone (see shortValue). "pass", "pwd"
	// and "credentials" count only as a whole part of a name, not as the
	// end of one such as "bypass".
	shortPattern = regexp.MustCompile(`(?i)` + nameStart + `([a-z0-9_.-]*(?:auth[_-]?key|access[_-]?key|private[_-]?key|passphrase)[a-z0-9_.-]*|(?:[a-z0-9_.-]*[_.-])?(?:pass|pwd|credentials))` + colon)

	// firstWord is the next run without spaces, and wordValue a value that
	// may be quoted.
	firstWord = regexp.MustCompile(`^\S+`)
	// A quote inside quotes may be escaped. An unclosed quote runs to the end:
	// its closing one may have been cut off with what followed a cookie name.
	wordValue = regexp.MustCompile(`(?s)^(?:(?:"(?:[^"\\]|\\.)*(?:"|\\?$)|'(?:[^'\\]|\\.)*(?:'|\\?$))\S*|\S+)`)
	// escapedQuote opens a value whose quotes are escaped themselves.
	escapedQuote = regexp.MustCompile(`^\\+["']`)
	// nextWord is the word after "bearer token".
	nextWord = regexp.MustCompile(`^((?:\s|%(?:25)*20)+)(\S+)`)

	schemePattern = regexp.MustCompile(`(?i)^[a-z][a-z0-9+.-]*$`)
	// slashes is what follows the scheme of a URL.
	slashes = regexp.MustCompile(`(?i)^(?:/|%(?:25)*2f){2}`)
	// timeOfDay is what precedes the "@" in text such as "10:30@".
	timeOfDay = regexp.MustCompile(`^\d{1,2}:\d{2}(:\d{2}(\.\d+)?)?$`)
	// imageTag and imageDigest are the parts of an image reference around its
	// "@", the tag perhaps after a registry's port and a path.
	imageTag    = regexp.MustCompile(`^(?:\d+/[\w./-]+:)?\w[\w.-]*$`)
	imageDigest = regexp.MustCompile(`^sha(?:256|384|512):(?:[0-9a-f]{32,}|…|\.\.\.)`)
	// mailName and mailHost are the parts of an email address.
	mailName = regexp.MustCompile(`^[\p{L}\p{N}._+-]+$`)
	mailHost = regexp.MustCompile(`^[\p{L}\p{N}.-]+\.\p{L}{2,}[.:]*$`)
)

// keys and headers find the matches of keyPattern and headerPattern.
var (
	keys    = newAfterNames(keyPattern, nameRunes{brackets: true}, '=')
	headers = newAfterNames(headerPattern, nameRunes{}, ':')
)

// secretWords are what the name of a parameter or a quoted key holds when its
// value is a secret.
const secretWords = `token|key|secret|pass|pwd|auth|sig|session|cookie|credential`

var (
	// namingWords are secretWords one by one. authSchemes are the words
	// authPattern looks for.
	namingWords = strings.Split(secretWords, "|")
	authSchemes = []string{"bearer", "basic"}
	// cookieWords and shortWords are what the names that cookiePattern and
	// shortPattern find hold.
	cookieWords = []string{"cookie"}
	shortWords  = []string{"key", "pass", "pwd", "credentials"}
	// harmlessNames hold one of secretWords and name no secret.
	harmlessNames = []string{"author", "authors", "keyword", "keywords", "monkey", "monkeys"}
	secretName    = regexp.MustCompile(`(?i)` + secretWords)
	// readsOn is a word every name of a secret holds, or a quote that is not
	// escaped.
	readsOn = regexp.MustCompile(`(?i)` + secretWords + `|bearer|basic|(?:^|[^\\])["']`)
	// breakBefore ends text with an encoded line break.
	breakBefore = regexp.MustCompile(`(?i)(?:%(?:25)*0[ad]|\\+[nrt])$`)
	// mailLabels stand before an email address as a user does before a
	// password.
	mailLabels = []string{"author", "cc", "contact", "email", "err", "error", "from", "maintainer", "mailto", "owner", "to"}
	// authWords follow "bearer" or "basic" in ordinary text.
	authWords = []string{"auth", "authentication", "authorization", "challenge", "credential", "credentials", "realm", "scheme", "token", "tokens"}
	// afterToken follow "bearer token" in ordinary text. Anything else there
	// is taken for the token.
	afterToken = []string{
		"a", "an", "and", "are", "authentication", "authorization", "can", "could", "did", "does", "expired", "failed", "for",
		"format", "from", "had", "has", "have", "in", "invalid", "is", "may", "missing", "must", "no", "not", "of", "on", "or",
		"rejected", "required", "revoked", "scheme", "should", "the", "to", "type", "was", "will", "would",
	}
	// afterName follow a name such as "credentials:" in ordinary text,
	// besides the words that follow "bearer token".
	afterName = []string{"access", "bad", "cannot", "denied", "disabled", "empty", "error", "none", "not-set", "permission", "unable", "unauthorized", "unknown", "unsupported", "wrong"}
	// afterShortName are ordinary too after the names shortPattern finds,
	// but not after "cookies:".
	afterShortName = []string{"file", "incorrect", "open", "refused", "starting"}
	// outcomes end a message by saying what became of the credentials.
	outcomes = []string{"expired", "failed", "invalid", "refused", "rejected"}
	// otherSchemes may follow "Authorization:", with the secret after them.
	otherSchemes = []string{"apikey", "api-key", "aws4-hmac-sha256", "digest", "hmac", "key", "negotiate", "ntlm", "oauth", "token"}
)

const hidden = "(hidden)"

// Clean is msg on one line, without URLs, credentials, authorization values,
// cookies or the values of parameters, headers and keys that name a secret.
func Clean(msg string) string {
	// Running a pattern over a long message is slow, so each rule runs only
	// if the message holds something that all its matches hold. A rule that
	// looks for a name of a secret needs one of secretWords in it.
	msg = hideCookies(msg)
	msg = hideAfter(msg, namingWords, quotedKeyPattern, quotedKeyValue)
	// Credentials go before URLs: a password may look like the start of one.
	// They need an "@", and URLs two slashes, either perhaps percent-encoded.
	if strings.ContainsAny(msg, "@%") {
		msg = replaceInWords(msg, credentialPattern, mayHoldCredential, hideCredential)
	}
	if strings.ContainsAny(msg, "/%") {
		msg = replaceInWords(msg, urlPattern, mayHoldURL, hideURL)
	}
	// Before keys: in "auth=Bearer x" the value is "x".
	msg = hideAfter(msg, authSchemes, authPattern, authValue)
	msg = hideAfter(msg, namingWords, keys, keyValue)
	msg = hideAfter(msg, namingWords, headers, headerValue)
	if named(msg, shortWords) {
		msg = hideAfter(msg, shortWords, shortPattern, shortValue)
	}
	// Last: a value found here may end where one of the rules above still
	// needs to read on.
	msg = hideAfter(msg, namingWords, encodedKeyPattern, encodedKeyValue)
	return strings.Join(strings.Fields(msg), " ")
}

// hideCookies hides all that follows the first cookie header.
func hideCookies(msg string) string {
	if !named(msg, cookieWords) {
		return msg
	}
	for _, m := range cookiePattern.FindAllStringSubmatchIndex(msg, -1) {
		plural := m[3] > m[2]
		if m[1] == len(msg) || (plural && ordinary(msg[m[1]:])) {
			continue
		}
		// A password written before an encoded line break may reach past the
		// name, to its "@", which is about to be cut off.
		for _, c := range credentialPattern.FindAllStringIndex(msg, -1) {
			if c[0] < m[0] && c[1] > m[1] {
				return msg[:c[0]] + hidden
			}
		}
		return msg[:m[1]] + hidden
	}
	return msg
}

// holds says whether msg has one of words in it, in any case, as the patterns
// see it.
func holds(msg string, words []string) bool {
	// Ignoring case, a pattern also takes a long s (U+017F) for "s", which
	// ToLower leaves. The Kelvin sign, which it takes for "k", ToLower turns
	// into one.
	lower := strings.ReplaceAll(strings.ToLower(msg), "\xc5\xbf", "s")
	return slices.ContainsFunc(words, func(w string) bool { return strings.Contains(lower, w) })
}

// ordinary says whether rest starts with a word that ordinary text has after
// the name of a secret.
func ordinary(rest string) bool {
	word := startWord(rest)
	return slices.Contains(afterToken, word) || slices.Contains(afterName, word)
}

// startWord is the plain word rest starts with, unless it is longer than any
// word of ordinary text. It looks only at the start of rest, so that asking at
// every name takes linear time.
func startWord(rest string) string {
	v := firstWord.FindString(rest[:min(len(rest), 32)])
	if len(v) == 32 {
		return ""
	}
	return plainWord(v)
}

// reach is where hiding ends for a value found to go on over spaces, from
// from to to. If that takes in the name of another secret, or a quote that
// may close an earlier value, the rules that follow can no longer tell where
// that one ends, so all of rest is hidden.
func reach(rest string, from, to int) int {
	if part := rest[from:to]; strings.ContainsAny(part, " \t\r\n\f") && readsOn.MatchString(part) {
		return len(rest)
	}
	return to
}

// finder finds the matches of a pattern, as a *regexp.Regexp does.
type finder interface {
	FindAllStringSubmatchIndex(msg string, n int) [][]int
}

// hideAfter hides a part of what follows each match of pattern. Every match
// holds one of words. value is given the name the pattern's group found, if it
// has one, and what stands before and after the match; it returns where in the
// latter the secret starts and ends, an empty span for none. A match inside
// what is already hidden is passed over, so this reads msg once.
func hideAfter(msg string, words []string, pattern finder, value func(name, before, rest string) (int, int)) string {
	if !holds(msg, words) {
		return msg
	}
	var out strings.Builder
	done := 0
	for _, m := range pattern.FindAllStringSubmatchIndex(msg, -1) {
		if m[0] < done {
			continue
		}
		// What stands before the name, which may start with an encoded line
		// break, or else before the match.
		var name string
		start := m[0]
		if len(m) > 2 {
			name, start = msg[m[2]:m[3]], m[2]
		}
		from, to := value(name, msg[:start], msg[m[1]:])
		if from == to {
			continue
		}
		out.WriteString(msg[done : m[1]+from])
		out.WriteString(hidden)
		done = m[1] + to
	}
	out.WriteString(msg[done:])
	return out.String()
}

// harmless says whether a name holds one of secretWords only as part of an
// ordinary word, as "keyword" does.
func harmless(name string) bool {
	for _, part := range strings.FieldsFunc(strings.ToLower(name), func(r rune) bool { return strings.ContainsRune("_.-[]", r) }) {
		if secretName.MatchString(part) && !slices.Contains(harmlessNames, part) {
			return false
		}
	}
	return true
}

// quotedKeyValue keeps the quotes around a string.
func quotedKeyValue(name, _, rest string) (int, int) {
	if harmless(name) || rest == "" {
		return 0, 0
	}
	// An object or a list may hold the secret under any name.
	if rest[0] == '{' || rest[0] == '[' {
		return 0, len(rest)
	}
	v := quotedValue.FindString(rest)
	switch {
	case strings.HasPrefix(v, `\`):
		return len(v), escapedEnd(rest, len(v))
	case strings.HasPrefix(v, `"`), strings.HasPrefix(v, "'"):
		if len(v) > 1 && v[len(v)-1] == v[0] {
			return 1, len(v) - 1
		}
		return 1, len(v)
	}
	return 0, len(v)
}

// encodedKeyValue is quotedKeyValue for percent-encoded JSON.
func encodedKeyValue(name, _, rest string) (int, int) {
	if harmless(name) || rest == "" {
		return 0, 0
	}
	if encodedNest.MatchString(rest) {
		return 0, len(rest)
	}
	quote := encodedQuote.FindString(rest)
	if quote == "" {
		if m := encodedEnd.FindStringIndex(rest); m != nil {
			return 0, m[0]
		}
		return 0, len(rest)
	}
	// The string ends at the next quote escaped like the opening one; a
	// quote inside it is escaped more.
	for i := len(quote); ; i++ {
		next := strings.Index(rest[i:], quote)
		if next < 0 {
			return len(quote), len(rest)
		}
		i += next
		if !backslashEnd.MatchString(rest[max(0, i-8):i]) {
			return len(quote), i
		}
	}
}

// escapedEnd is where a string ends whose quotes are escaped, as in JSON
// quoted inside a string: at the next quote escaped like the opening one (a
// quote inside the string is escaped more), or else at the end. opening is
// the length of the opening quote with its backslashes.
func escapedEnd(s string, opening int) int {
	// The quote is ' or "; quotedKeyValue also comes with other text after a
	// backslash, which a " closes.
	quote := byte('"')
	if s[opening-1] == '\'' {
		quote = '\''
	}
	slashes := 0
	for i := opening; i < len(s); i++ {
		switch s[i] {
		case '\\':
			slashes++
			continue
		case quote:
			if slashes == opening-1 {
				return i - slashes
			}
		}
		slashes = 0
	}
	return len(s)
}

func authValue(_, _, rest string) (int, int) {
	v := firstWord.FindString(rest)
	word := plainWord(v)
	if strings.EqualFold(strings.TrimRight(v, ":"), "token") {
		if m := nextWord.FindStringSubmatch(rest[len(v):]); m != nil && !slices.Contains(afterToken, plainWord(m[2])) {
			return len(v) + len(m[1]), len(v) + len(m[0])
		}
	}
	if slices.Contains(authWords, word) {
		return 0, 0
	}
	return 0, len(v)
}

func plainWord(s string) string { return strings.ToLower(strings.TrimRight(s, ".,:;")) }

func keyValue(name, _, rest string) (int, int) {
	if harmless(name) {
		return 0, 0
	}
	if from, to, ok := escapedValue(rest); ok {
		return from, to
	}
	v := wordValue.FindString(rest)
	if from, ok := afterScheme(name, v, rest); ok {
		return from, len(rest)
	}
	if isPair(name, v) {
		return 0, reach(rest, 0, pairEnd(rest))
	}
	return 0, len(v)
}

// escapedValue is what a value with escaped quotes holds between them, and
// whatever follows the closing quote without a space.
func escapedValue(rest string) (int, int, bool) {
	n := len(escapedQuote.FindString(rest))
	if n == 0 {
		return 0, 0, false
	}
	end := escapedEnd(rest, n)
	if end < len(rest) {
		// The closing quote is as long as the opening one.
		if tail := firstWord.FindString(rest[end+n:]); tail != "" {
			end += n + len(tail)
		}
	}
	return n, reach(rest, n, end), true
}

// isPair says whether the value of name, starting with v, may be a name and
// a secret, as "credentials" often are, without quotes around them.
func isPair(name, v string) bool {
	name = strings.ToLower(name)
	if !strings.HasSuffix(name, "credential") && !strings.HasSuffix(name, "credentials") {
		return false
	}
	// What is hidden already stays as it is when cleaned again.
	return v != "" && !strings.ContainsRune(`"'\`, rune(v[0])) && !strings.HasPrefix(v, hidden)
}

// pairEnd is where such a pair ends: with its line, but before a last word
// that says what became of it.
func pairEnd(rest string) int {
	line := rest
	if i := strings.IndexAny(line, "\r\n"); i >= 0 {
		line = line[:i]
	}
	line = strings.TrimRight(line, " \t")
	if i := strings.LastIndexAny(line, " \t"); i >= 0 && slices.Contains(outcomes, plainWord(line[i+1:])) {
		line = strings.TrimRight(line[:i], " \t")
	}
	return len(line)
}

// afterScheme is where the credentials start when v, the value of name,
// is an authorization scheme with them after it. Some schemes take several
// words, so all of rest is taken then.
func afterScheme(name, v, rest string) (int, bool) {
	if !strings.HasSuffix(strings.ToLower(name), "authorization") || !slices.Contains(otherSchemes, strings.ToLower(v)) {
		return 0, false
	}
	after := rest[len(v):]
	return len(v) + len(after) - len(strings.TrimLeft(after, " \t\r\n")), true
}

func headerValue(name, before, rest string) (int, int) {
	// A file's path, as in "open /run/secrets/db_password: …".
	if strings.HasSuffix(before, "/") {
		return 0, 0
	}
	if from, to, ok := escapedValue(rest); ok {
		return from, to
	}
	v := wordValue.FindString(rest)
	// authPattern has seen to these.
	if word := plainWord(v); word == "bearer" || word == "basic" {
		return 0, 0
	}
	if from, ok := afterScheme(name, v, rest); ok {
		return from, len(rest)
	}
	return 0, len(v)
}

func shortValue(name, before, rest string) (int, int) {
	if ordinary(rest) || slices.Contains(afterShortName, startWord(rest)) {
		return 0, 0
	}
	// A key in PEM form goes on over spaces.
	if strings.HasPrefix(rest, "-----BEGIN") {
		return 0, len(rest)
	}
	from, to := headerValue(name, before, rest)
	// A name found only because it follows an encoded line break must not
	// take in the name of another secret, which would then not be read.
	if from != to && breakBefore.MatchString(before[max(0, len(before)-32):]) && secretName.MatchString(rest[from:to]) {
		return from, len(rest)
	}
	if from != to && isPair(name, rest) {
		return 0, reach(rest, 0, pairEnd(rest))
	}
	return from, to
}

func hideCredential(match string) string {
	m := credentialPattern.FindStringSubmatch(match)
	user, password, host := m[1], m[2], m[3]
	switch {
	// A URL, which urlPattern hides.
	case slashes.MatchString(password) && schemePattern.MatchString(user),
		strings.EqualFold(user, "mailto") && !strings.ContainsAny(password, ":@"),
		slices.Contains(mailLabels, strings.ToLower(user)) && mailName.MatchString(password) && mailHost.MatchString(host),
		imageTag.MatchString(password) && imageDigest.MatchString(host),
		timeOfDay.MatchString(user + ":" + password):
		return match
	}
	return "(credentials)"
}

// hideURL keeps the quotes around a quoted URL.
func hideURL(match string) string {
	if !strings.HasPrefix(match, `"`) {
		return "(URL)"
	}
	for _, end := range []string{`"`, `":`} {
		if strings.HasSuffix(match, end) {
			return `"(URL)` + end
		}
	}
	return `"(URL)`
}

// Shorten keeps the first head and the last tail runes of a long msg, as the
// cause of an error is at its end. Clean msg first: cutting may leave half of
// a secret that can no longer be recognised.
func Shorten(msg string, head, tail int) string {
	r := []rune(msg)
	if len(r) <= head+tail {
		return msg
	}
	return string(r[:head]) + "…" + string(r[len(r)-tail:])
}
