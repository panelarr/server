// SPDX-License-Identifier: GPL-3.0-or-later

package mcp

import "testing"

func TestClean(t *testing.T) {
	t.Parallel()
	r := func(runes ...rune) string { return string(runes) }
	for _, tc := range []struct {
		in    string
		limit int
		want  string
	}{
		{"  A  plain\r\n\ttitle ", 100, "A plain title"},
		{"a\x00b\x1b[31mc\x7f", 100, "a b [31mc"},
		{"a" + r(0x2028) + "b" + r(0x85) + "c" + r(0xA0) + "d", 100, "a b c d"},
		{"a" + r(0x202E, 0x2066, 0x200B, 0xFEFF, 0x2060, 0xE000, 0xE0001, 0xE0061, 0xE0100, 0x3164) + "b", 100, "ab"},
		{"bad \xff utf-8", 100, "bad utf-8"},
		// One joiner stays; a run of them could carry a hidden message.
		{"a" + r(zwj) + "b" + r(zwnj, zwj, zwnj) + "c", 100, "a" + r(zwj) + "b" + r(zwnj) + "c"},
		{"漫画の題名", 3, "漫画の…"},
		{"abc", 3, "abc"},
		{"ab cd", 3, "ab…"},
		{"", 3, ""},
	} {
		if got := clean(tc.in, tc.limit); got != tc.want {
			t.Errorf("clean(%q, %d) = %q, want %q", tc.in, tc.limit, got, tc.want)
		}
	}
}
