// SPDX-License-Identifier: GPL-3.0-or-later

package queue

import (
	"strings"
	"testing"
)

func TestTruncate(t *testing.T) {
	t.Parallel()
	if s := "dial http://example.com: refused"; truncate(s) != s {
		t.Errorf("a short error changed: %q", truncate(s))
	}
	// The kept end starts inside the password, so a cut before cleaning would
	// keep most of it.
	start, end := "unter2@example.com ", " ąčę: the cause"
	tail := start + strings.Repeat("y", 1500-len([]rune(start+end))) + end
	long := "page 2: " + strings.Repeat("x ", 994) + "user:h" + tail
	got := truncate(long)
	if kept := string([]rune(long)[len([]rune(long))-1500:]); !strings.HasPrefix(kept, "unter2@") {
		t.Fatalf("the kept end starts %q", kept[:20])
	}
	if !strings.HasPrefix(got, "page 2: x") || !strings.HasSuffix(got, "ąčę: the cause") || strings.Contains(got, "unter2") || len([]rune(got)) > 2001 {
		t.Errorf("%d bytes: %q", len(got), got)
	}
}
