//go:build linux

// SPDX-License-Identifier: GPL-3.0-or-later

package redact

import (
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// threadTime is the CPU time the calling thread has used. Unlike the clock, it
// stands still while other processes have the processor.
func threadTime(t *testing.T) time.Duration {
	const clockThreadCPUTime = 3 // CLOCK_THREAD_CPUTIME_ID, which syscall does not name
	var ts syscall.Timespec
	if _, _, errno := syscall.Syscall(syscall.SYS_CLOCK_GETTIME, clockThreadCPUTime, uintptr(unsafe.Pointer(&ts)), 0); errno != 0 {
		t.Fatal(errno)
	}
	return time.Duration(ts.Nano())
}

// Messages come from plugins and may be long: cleaning one takes linear time.
// A short and a long one are compared, so that the machine's speed does not
// matter: 16 times the length takes about 16 times as long, and quadratic work
// 256 times. The limit is between them, as a regexp is quicker on a short
// text. A part that stays within 500 µs times the limit is not slow, whatever
// its ratio. Not parallel, so that no other test shares the processor's caches.
func TestCleanLong(t *testing.T) {
	// The CPU time read is one thread's.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	clean := func(part string, length int) time.Duration {
		long := strings.Repeat(part, length/len(part))
		start := threadTime(t)
		Clean(long)
		return threadTime(t) - start
	}
	for _, part := range []string{
		"a", "key", ":", "@", "a:", "a@", "key=", "key= ", "keyword=", `key="`, "token: ", "password:", `"token":`, `"token":"`,
		"cookie ", "bearer ", "bearer token ", "bearer: ", "x.", "%25", `\`,
		"pass:", "a-pass:", "credentials: x ", "credentials: ", `password=\"`, "%22key%22%3a%22", "%22key%22:", "%0apwd:", "pwd: no ", "cookies:", "cookies: no ", "x-auth-key%3a", "%20", `password="\`, "authorization=token ",
	} {
		short, long := time.Hour, time.Hour
		// A busy machine also slows the CPU time of one run, but hardly of
		// 5 in a row.
		for range 5 {
			short = min(short, clean(part, 2_000))
			long = min(long, clean(part, 32_000))
			if long <= 64*max(short, 500*time.Microsecond) {
				break
			}
		}
		if long > 64*max(short, 500*time.Microsecond) {
			t.Fatalf("Clean of repeated %q took %v of CPU time for 2_000 bytes and %v for 32_000", part, short, long)
		}
	}
}
