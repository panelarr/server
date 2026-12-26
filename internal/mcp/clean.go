// SPDX-License-Identifier: GPL-3.0-or-later

package mcp

import (
	"strings"
	"unicode"
)

// Longest texts passed on, in characters.
const (
	maxTitle       = 300
	maxName        = 200
	maxMessage     = 300
	maxDescription = 600
)

// The zero-width non-joiner and joiner.
const (
	zwnj = rune(0x200C)
	zwj  = rune(0x200D)
)

// clean makes a text from outside safe to hand to an assistant: control
// characters and line breaks become single spaces, characters that are
// invisible or reorder the text are dropped (they can hide instructions
// from the person reading along), and it is cut to limit characters.
func clean(s string, limit int) string {
	var b strings.Builder
	n := 0
	space, joiner := false, false
	for _, r := range strings.ToValidUTF8(s, "") {
		switch {
		case unicode.IsSpace(r) || unicode.IsControl(r):
			space = n > 0
			continue
		case r == zwnj || r == zwj:
			// Joiners are part of some scripts and emoji, one at a time.
			if joiner || n == 0 {
				continue
			}
		case hidden(r):
			continue
		}
		need := 1
		if space {
			need = 2
		}
		if n+need > limit {
			return b.String() + "…"
		}
		if space {
			b.WriteByte(' ')
		}
		b.WriteRune(r)
		n += need
		space, joiner = false, r == zwnj || r == zwj
	}
	return b.String()
}

// hidden reports format, private-use, unassigned and other invisible
// characters. Cf,
// Variation_Selector and Other_Default_Ignorable_Code_Point together cover
// all of Unicode's default-ignorable characters. An emoji may lose its
// style with its selector.
func hidden(r rune) bool {
	return unicode.In(r, unicode.Cf, unicode.Co, unicode.Cs, unicode.Cn, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point)
}
