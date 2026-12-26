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
	// The password ends where a cut after 2000 bytes would fall.
	long := "page 2: " + strings.Repeat("x ", 994) + "user:hunter2@example.com " + strings.Repeat("y ", 900) + "ąčę: the cause"
	got := truncate(long)
	if !strings.HasPrefix(got, "page 2: x") || !strings.HasSuffix(got, "ąčę: the cause") || strings.Contains(got, "hunt") || len([]rune(got)) > 2001 {
		t.Errorf("%d bytes: %q", len(got), got)
	}
}
