// SPDX-License-Identifier: GPL-3.0-or-later

package redact

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

// A regexp that may start with almost any byte is slow to search for, as it
// follows every possible start at once. What is here finds the same matches
// by trying a pattern only where one can be.

// spaces are what \s matches, and so \S doesn't.
const spaces = " \t\n\f\r"

// replaceInWords is pattern.ReplaceAllStringFunc for a pattern whose matches
// hold no space: it searches only the words of msg that may holds for.
func replaceInWords(msg string, pattern *regexp.Regexp, may func(word string) bool, replace func(string) string) string {
	var out strings.Builder
	for {
		end := strings.IndexAny(msg, spaces)
		word := msg
		if end >= 0 {
			word = msg[:end]
		}
		if may(word) {
			word = pattern.ReplaceAllStringFunc(word, replace)
		}
		out.WriteString(word)
		if end < 0 {
			return out.String()
		}
		out.WriteByte(msg[end])
		msg = msg[end+1:]
	}
}

// mayHoldCredential says whether word has an "@", perhaps percent-encoded.
func mayHoldCredential(word string) bool {
	return strings.Contains(word, "@") || strings.Contains(word, "40")
}

// mayHoldURL says whether word has a slash, perhaps percent-encoded.
func mayHoldURL(word string) bool {
	return strings.Contains(word, "/") || strings.Contains(word, "2f") || strings.Contains(word, "2F")
}

// nameRunes says what a name is written with. Ignoring case, [a-z] also takes
// a long s (U+017F) and the Kelvin sign (U+212A).
type nameRunes struct{ brackets bool }

func (n nameRunes) has(r rune) bool {
	switch {
	case 'a' <= r && r <= 'z', 'A' <= r && r <= 'Z', '0' <= r && r <= '9', r == '_', r == '.', r == '-', r == 0x17f, r == 0x212a:
		return true
	}
	return n.brackets && (r == '[' || r == ']')
}

// each calls f with every run of name runes that sep may follow, perhaps
// percent-encoded, until f returns false. f returns where to go on, if that
// is further than the end of the run.
func (n nameRunes) each(msg string, sep byte, f func(start, end int) (next int, more bool)) {
	start := -1
	for i := 0; i <= len(msg); {
		r, size := utf8.DecodeRuneInString(msg[i:])
		if size > 0 && n.has(r) {
			if start < 0 {
				start = i
			}
			i += size
			continue
		}
		if start >= 0 {
			rest := strings.TrimLeft(msg[i:], spaces)
			if rest != "" && (rest[0] == sep || rest[0] == '%') {
				next, more := f(start, i)
				if !more {
					return
				}
				if next > i {
					start, i = -1, next
					continue
				}
			}
			start = -1
		}
		i += max(size, 1)
	}
}

// named says whether a name with one of words in it stands where a colon may
// follow, as every match of a pattern for a header needs.
func named(msg string, words []string) bool {
	if !holds(msg, words) {
		return false
	}
	found := false
	nameRunes{}.each(msg, ':', func(start, end int) (int, bool) {
		found = holds(msg[start:end], words)
		return 0, !found
	})
	return found
}

// afterNames finds the matches of a pattern of a name, which its first group
// holds, followed by sep. The name takes all name runes before it, so a match
// starts where a run of them does, or where the match before it ended.
type afterNames struct {
	anchored *regexp.Regexp
	names    nameRunes
	sep      byte
}

func newAfterNames(pattern *regexp.Regexp, names nameRunes, sep byte) afterNames {
	return afterNames{regexp.MustCompile(`\A(?:` + pattern.String() + `)`), names, sep}
}

// FindAllStringSubmatchIndex is as that of the pattern, for n < 0.
func (p afterNames) FindAllStringSubmatchIndex(msg string, _ int) [][]int {
	var all [][]int
	p.names.each(msg, p.sep, func(start, end int) (int, bool) {
		// The name is the whole run, so it needs one of secretWords in it.
		if !holds(msg[start:end], namingWords) {
			return 0, true
		}
		m := p.anchored.FindStringSubmatchIndex(msg[start:])
		if m == nil {
			return 0, true
		}
		for i := range m {
			m[i] += start
		}
		all = append(all, m)
		return m[1], true
	})
	return all
}
