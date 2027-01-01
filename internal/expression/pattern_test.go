// SPDX-License-Identifier: GPL-3.0-or-later

package expression

import (
	"context"
	"errors"
	"regexp/syntax"
	"runtime"
	"strings"
	"testing"
)

// size is how many steps the regexp package makes of a pattern.
func size(t *testing.T, re *syntax.Regexp) int {
	t.Helper()
	p, err := syntax.Compile(re.Simplify())
	if err != nil {
		t.Fatal(err)
	}
	return len(p.Inst)
}

// TestPatternSize compares the estimate with what the regexp package makes: it
// may not be below that, and not far above.
func TestPatternSize(t *testing.T) {
	t.Parallel()
	for _, p := range []string{
		"", "a", "^(The|A) ", "(?i)^caught\\s", "a*", "(a*)*", "a+b?", "(?:a|bc|[x-z]|)", "a{3}", "a{3,}", "a{0,}", "a{1,}", "a{0}", "a{0,1}", "a{2,9}",
		"(ab?c){4,7}", "((a{9}){9}){9}", "(x|y){50}", "\\bvol\\.? ?[0-9]{1,3}\\b", "(?s).{300}", "[[:alpha:]]+ [^a-c]", "(?:.?){470}b", "^$", "(){9}", "(a|b){0,20}?",
	} {
		re, err := syntax.Parse(p, syntax.Perl)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := patternSize(re), size(t, re); got < want || got > want+want/4+4 {
			t.Errorf("%s: %d, in truth %d", p, got, want)
		}
	}
	re, err := syntax.Parse("((a?){1000}|b){1000}|c{1000}", syntax.Perl)
	if err == nil {
		t.Errorf("%d", patternSize(re))
	}
}

func FuzzPatternSize(f *testing.F) {
	for _, s := range []string{"(a?b*){2,5}|[c-f]+", "((x{3}|){4}y){5,}", "(?i)(^a$){0,3}"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		re, err := syntax.Parse(s, syntax.Perl)
		if err != nil {
			return
		}
		got := patternSize(re)
		if got > maxPattern {
			return
		}
		if want := size(t, re); got < want {
			t.Errorf("%q: %d, in truth %d", s, got, want)
		}
	})
}

// TestFoldedRanges: everyday patterns are far from the limit.
func TestFoldedRanges(t *testing.T) {
	t.Parallel()
	for p, want := range map[string]int{
		"[a-z]-[\\x{100}-\\x{1E943}]": 0, // nothing ignores case
		"(?P<in>[B-\U0001E921])":      0,
		"(?i)[a-z]":                   25,
		"(?i)[z-a]":                   0,
		"(?i)[\\w\\-\\.]+-[\\w-\\.]":  0,
		"(?i)[а-яё]":                  31,
		"(?i)[一-龥]":                   0x9fa5 - 0x4e00,
		"(?i)[\\x{41}-\\x{5a}]":       25,
		"(?i)[\\x{410}-\\x{44F}]":     63,
		"(?i)[\\x{00000041}-Z]":       25,
		"(?i)[A-\\x{5A}]":             25,
		"(?i)[\\x{5a}-\\x{41}]":       0,
		"(?i)[B-\\x{1E921}]":          0x1E921 - 'B',
		"(?i)[\\x{42}-\U0001E921]":    0x1E921 - 'B',
		"(?i)[\\x{0}-\\x{10FFFF}]":    maxLetter,
		"(?i)[a-\\x{110000}]":         maxLetter,
		"(?i)[a-\\x{100000000000}]":   maxLetter,
		"(?i)[a-\\x{41":               maxLetter,
		"(?i)[}-\\x{1E921}]":          0x1E921,
		// The range begins at the second }, not at the number before it.
		"(?i)[\\x{1e943}}-\U0001E921]": 0x1E921,
		// Not a number: a backslash, then x{1E000}.
		"(?i)[\\\\x{1E000}-\\x{1E921}]": 0x1E921,
		"(?s)a(?m-i:[B-\U0001E921])":    0x1E921 - 'B',
	} {
		if got := foldedRanges(p); got < want || got > want+100 {
			t.Errorf("%s: %d, want %d", p, got, want)
		}
	}
}

// TestRefusedEarly: a pattern that is too large isn't built to find that out.
// It counts the memory of the whole process, so it isn't parallel.
func TestRefusedEarly(t *testing.T) {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := Compile("title matches \"(a rather long title, ){1000}\"")
	runtime.ReadMemStats(&after)
	var bad *Error
	if !errors.As(err, &bad) || !strings.Contains(bad.Message, "too large") {
		t.Fatal(err)
	}
	if n := (after.TotalAlloc - before.TotalAlloc) / 1024; n > 512 {
		t.Errorf("%d KB for %v", n, err)
	}
}

// leaving is a context that ends after it was asked a number of times.
type leaving struct {
	context.Context
	left int
}

func (l *leaving) Err() error {
	if l.left--; l.left < 0 {
		return context.Canceled
	}
	return nil
}

// TestFilterStops: nothing more is looked at once nobody waits for it.
func TestFilterStops(t *testing.T) {
	t.Parallel()
	e, err := Compile("true")
	if err != nil {
		t.Fatal(err)
	}
	ctx := &leaving{Context: context.Background(), left: 2}
	if got, err := e.Filter(ctx, shelf, now); !errors.Is(err, context.Canceled) || got != nil || ctx.left != -1 {
		t.Errorf("%v, %v, %d", got, err, ctx.left)
	}
}
