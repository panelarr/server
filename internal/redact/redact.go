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

// A secret here runs to the next space: a password may hold quotes, "<" or
// any other punctuation.
var (
	// credentialPattern is user:password@host written without a scheme, also
	// percent-encoded. The user may be empty, and the password may itself
	// hold "@" or "/".
	credentialPattern = regexp.MustCompile(`(?i)([^\s:@/"'<>()\[\]{}=,;]*)(?::|%3a)(\S*)(?:@|%40)[\p{L}\p{N}_%:\[-][^\s"'<>(),;]*`)
	// urlPattern is a URL, plain or percent-encoded (more than once too),
	// with the quote before it, if any.
	urlPattern = regexp.MustCompile(`(?i)"?[a-z][a-z0-9+.-]*(?::|%(?:25)*3a)(?:/|%(?:25)*2f){2}\S*`)
	// authPattern is the value of a Bearer or Basic authorization.
	authPattern = regexp.MustCompile(`(?i)\b((?:(?:bearer|basic)(?:\s|%20)+)+)(\S+)`)
	// keyPattern is a parameter that names a secret, such as "token=" or
	// "api_key=", with its value and whatever follows it up to a space.
	keyPattern = regexp.MustCompile(`(?i)((?:token|key|secret|pass|pwd|auth|sig|session|cookie|credential)[a-z0-9_.\[\]-]*(?:=|%(?:25)*3d))` +
		`(?:(?:"[^"]*"|'[^']*')\S*|\S+)`)

	schemePattern = regexp.MustCompile(`(?i)^[a-z][a-z0-9+.-]*$`)
	// slashes is what follows the scheme of a URL.
	slashes = regexp.MustCompile(`(?i)^(?:/|%(?:25)*2f){2}`)
	// timeOfDay is what precedes the "@" in text such as "10:30@".
	timeOfDay = regexp.MustCompile(`^\d{1,2}:\d{2}(:\d{2}(\.\d+)?)?$`)
)

// authWords follow "bearer" or "basic" in ordinary text.
var authWords = []string{"auth", "authentication", "authorization", "challenge", "credential", "credentials", "realm", "scheme", "token", "tokens"}

const hidden = "(hidden)"

// Clean is msg on one line, without URLs, credentials, authorization values
// or parameters that name a secret.
func Clean(msg string) string {
	// Credentials go first: a password may look like the start of a URL.
	msg = credentialPattern.ReplaceAllStringFunc(msg, hideCredential)
	msg = urlPattern.ReplaceAllStringFunc(msg, hideURL)
	// Before keys: in "auth=Bearer x" the value is "x".
	msg = authPattern.ReplaceAllStringFunc(msg, hideAuth)
	msg = keyPattern.ReplaceAllString(msg, "${1}"+hidden)
	return strings.Join(strings.Fields(msg), " ")
}

func hideCredential(match string) string {
	m := credentialPattern.FindStringSubmatch(match)
	user, password := m[1], m[2]
	switch {
	// A URL, which urlPattern hides.
	case slashes.MatchString(password) && schemePattern.MatchString(user),
		strings.EqualFold(user, "mailto") && !strings.ContainsAny(password, ":@"),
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

func hideAuth(match string) string {
	m := authPattern.FindStringSubmatch(match)
	if slices.Contains(authWords, strings.ToLower(strings.TrimRight(m[2], ".,:;"))) {
		return match
	}
	return m[1] + hidden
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
