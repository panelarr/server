// SPDX-License-Identifier: GPL-3.0-or-later

package redact

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// longParts repeated are long messages that take the different paths of Clean.
var longParts = []string{
	"a", "key", ":", "@", "a:", "a@", "key=", "key= ", "keyword=", `key="`, "token: ", "password:", `"token":`, `"token":"`,
	"cookie ", "bearer ", "bearer token ", "bearer: ", "x.", "%25", `\`,
	"pass:", "a-pass:", "credentials: x ", "credentials: ", `password=\"`, "%22key%22%3a%22", "%22key%22:", "%0apwd:", "pwd: no ", "cookies:", "cookies: no ", "x-auth-key%3a", "%20", `password="\`, "authorization=token ",
}

// Messages come from plugins and may be long. This only guards against a hang:
// how long cleaning takes depends on the machine and on what else it runs, so
// the limit is many times what it takes and says nothing about how the time
// grows with the length. BenchmarkCleanLong does.
func TestCleanLong(t *testing.T) {
	t.Parallel()
	for _, part := range longParts {
		long := strings.Repeat(part, 8_000/len(part))
		start := time.Now()
		Clean(long)
		if took := time.Since(start); took > 90*time.Second {
			t.Fatalf("Clean of repeated %q took %v for 8_000 bytes", part, took)
		}
	}
}

// Cleaning takes linear time if the MB/s of a part are about the same at every
// length; quadratic work makes them fall about 3 times from 32000 bytes to
// 100000. (Some are higher at 2000: a regexp is quicker on a short text.)
func BenchmarkCleanLong(b *testing.B) {
	for _, part := range longParts {
		for _, length := range []int{2_000, 32_000, 100_000} {
			b.Run(fmt.Sprintf("%q/%d", part, length), func(b *testing.B) {
				long := strings.Repeat(part, length/len(part))
				b.SetBytes(int64(len(long)))
				for b.Loop() {
					Clean(long)
				}
			})
		}
	}
}
