// SPDX-License-Identifier: GPL-3.0-or-later

package expression

import (
	"regexp/syntax"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// A pattern of a few characters can stand for a very large one. Both limits
// are checked on what is written, before the regexp package works it out.
const (
	// maxPattern is how large the patterns of `matches` may be together, in
	// steps of the regexp package: matching takes that many for each character.
	maxPattern = 1000
	// maxFolded is how many characters the ranges of patterns that ignore case
	// may span together: the regexp package goes through them one by one, for
	// each range. Every alphabet fits many times, or everything once.
	maxFolded = 200_000
)

// patternSize is how many steps the regexp package makes of a pattern, or a
// few more. What is over maxPattern is only known to be that.
func patternSize(re *syntax.Regexp) int {
	const ends = 2 // a program has a step for failing and one for the match
	return ends + steps(re)
}

func steps(re *syntax.Regexp) int {
	n := 0
	for _, sub := range re.Sub {
		// Checked each time, so that nothing below overflows.
		if n += steps(sub); n > maxPattern {
			return maxPattern + 1
		}
	}
	switch re.Op {
	case syntax.OpLiteral:
		n = len(re.Rune)
	case syntax.OpCapture, syntax.OpStar:
		n += 2
	case syntax.OpPlus, syntax.OpQuest:
		n++
	case syntax.OpAlternate:
		n += len(re.Sub) - 1
	case syntax.OpRepeat:
		// x{2,4} becomes xx(x(x)?)?, and x{2,} becomes xx+.
		if re.Max < 0 {
			n = max(re.Min, 1)*n + 2
		} else {
			n = re.Max*n + re.Max - re.Min
		}
	}
	return min(max(n, 1), maxPattern+1)
}

// foldedRanges is how many characters the ranges in a pattern span at the most,
// when a part of it ignores case; otherwise reading them costs nothing.
func foldedRanges(pattern string) int {
	if !ignoresCase(pattern) {
		return 0
	}
	n := 0
	chars := []rune(pattern)
	for i := 1; i < len(chars)-1; i++ {
		if chars[i] != '-' {
			continue
		}
		from, to := chars[i-1], chars[i+1]
		// A } may end a number. One that can't be read counts as the widest.
		if from == '}' {
			from, _ = hexBefore(chars[:i])
		}
		if r, written, ok := hexAt(chars[i+1:]); written {
			to = r
			if !ok {
				from, to = 0, unicode.MaxRune
			}
		}
		// Nothing above the last letter has another case.
		n += max(min(int(to), maxLetter)-int(from), 0)
	}
	return n
}

// hexAt reads a \x{…} at the start of chars: whether one is written there, and
// whether it is a number of a character.
func hexAt(chars []rune) (r rune, written, ok bool) {
	if len(chars) < 3 || string(chars[:3]) != `\x{` {
		return 0, false, false
	}
	end := slices.Index(chars, '}')
	if end < 0 {
		return 0, true, false
	}
	n, err := strconv.ParseUint(string(chars[3:end]), 16, 32)
	if err != nil || n > unicode.MaxRune {
		return 0, true, false
	}
	return rune(n), true, true
}

// hexBefore reads a \x{…} that chars ends with. After another backslash, as in
// \\x{41}, those are characters of their own.
func hexBefore(chars []rune) (rune, bool) {
	start := len(chars) - 1
	for start >= 0 && chars[start] != '\\' {
		start--
	}
	slashes := 0
	for i := start; i >= 0 && chars[i] == '\\'; i-- {
		slashes++
	}
	if slashes%2 == 0 {
		return 0, false
	}
	// Its } is the last one: after \x{41}} a range begins at the second }.
	if slices.Index(chars[start:], '}') != len(chars)-1-start {
		return 0, false
	}
	r, _, ok := hexAt(chars[start:])
	return r, ok
}

// maxLetter is the last character that has an upper and a lower case.
const maxLetter = 0x1E943

// ignoresCase reports whether (?i) or the like is in a pattern.
func ignoresCase(pattern string) bool {
	for _, group := range strings.Split(pattern, "(?")[1:] {
		flags := group[:len(group)-len(strings.TrimLeft(group, "imsU-"))]
		if strings.Contains(flags, "i") {
			return true
		}
	}
	return false
}
