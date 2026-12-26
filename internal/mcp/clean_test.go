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
		// Code points nothing is assigned to.
		{"a" + r(0x0378, 0x2FE0, 0x40000, 0xFFFF, 0x10FFFF) + "b", 100, "ab"},
		// Variation selectors are dropped wherever they are: a run of them,
		// or a choice between them, could carry a hidden message. An emoji
		// keeps its joiners and at most loses its style.
		{"a" + r(0xFE00, 0xFE01, 0xFE0E, 0xFE0F, 0x180B, 0x180C, 0x180D, 0x180F, 0xE0100) + "b", 100, "ab"},
		{r(0x1F3F3, 0xFE0F, zwj, 0x1F308), 100, r(0x1F3F3, zwj, 0x1F308)},
		{"a" + r(zwj, 0xFE0F, zwnj, 0xFE0F, zwj) + "b", 100, "a" + r(zwj) + "b"},
		// Ordinary titles pass unchanged: Japanese, Korean, Chinese,
		// Arabic, Thai, combining accents and emoji.
		{"ゴールデンカムイ 〜北の大地〜", 100, "ゴールデンカムイ 〜北の大地〜"},
		{"か" + r(0x3099) + "き", 100, "か" + r(0x3099) + "き"},
		{"나 혼자만 레벨업", 100, "나 혼자만 레벨업"},
		{"진격의 거인", 100, "진격의 거인"},
		{"鬼滅之刃：无限列车篇", 100, "鬼滅之刃：无限列车篇"},
		{"هٰجُومُ العَمَالِقَة", 100, "هٰجُومُ العَمَالِقَة"},
		{"می" + r(zwnj) + "خواهم", 100, "می" + r(zwnj) + "خواهم"},
		{"ดาบพิฆาตอสูร ที่สุด", 100, "ดาบพิฆาตอสูร ที่สุด"},
		{"Cafe" + r(0x301) + " Bokura no " + r(0x14D), 100, "Cafe" + r(0x301) + " Bokura no " + r(0x14D)},
		{r(0x1F408, 0x1F469, 0x1F3FD, zwj, 0x1F680, 0x1F1EF, 0x1F1F5), 100, r(0x1F408, 0x1F469, 0x1F3FD, zwj, 0x1F680, 0x1F1EF, 0x1F1F5)},
	} {
		if got := clean(tc.in, tc.limit); got != tc.want {
			t.Errorf("clean(%q, %d) = %q, want %q", tc.in, tc.limit, got, tc.want)
		}
	}
}

// Every default-ignorable code point (Unicode 18.0,
// DerivedCoreProperties.txt) is invisible and is dropped. The two joiners
// are the exception, tested above.
func TestCleanDefaultIgnorable(t *testing.T) {
	t.Parallel()
	ranges := [][2]rune{
		{0x00AD, 0x00AD},
		{0x034F, 0x034F},
		{0x061C, 0x061C},
		{0x115F, 0x1160},
		{0x17B4, 0x17B5},
		{0x180B, 0x180F},
		{0x200B, 0x200F},
		{0x202A, 0x202E},
		{0x2060, 0x206F},
		{0x3164, 0x3164},
		{0xFE00, 0xFE0F},
		{0xFEFF, 0xFEFF},
		{0xFFA0, 0xFFA0},
		{0xFFF0, 0xFFF8},
		{0x1BCA0, 0x1BCA3},
		{0x1D173, 0x1D17A},
		{0xE0000, 0xE0FFF},
	}
	for _, rg := range ranges {
		kept := 0
		for c := rg[0]; c <= rg[1]; c++ {
			if c != zwnj && c != zwj && clean("a"+string(c)+"b", 10) != "ab" {
				kept++
			}
		}
		if kept > 0 {
			t.Errorf("U+%04X to U+%04X: %d kept", rg[0], rg[1], kept)
		}
	}
}
