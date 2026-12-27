// SPDX-License-Identifier: GPL-3.0-or-later

package users

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/panelarr/server/internal/auth"
	"github.com/panelarr/server/internal/store/storetest"
)

func setupService(t *testing.T) *Service {
	t.Helper()
	st := storetest.New(t)
	hasher := auth.NewHasher(auth.Argon2Params{MemoryKiB: 64, Iterations: 1, Parallelism: 1}, 1)
	return NewService(st, auth.NewService(st, hasher, nil), nil)
}

func TestSetupCodeAcrossStarts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := setupService(t)
	ci := auth.ClientInfo{IP: "192.0.2.1"}
	owner := NewUser{Username: "owner", Password: "a long password"}

	// Before a code is prepared, nothing passes.
	if _, _, err := s.CreateFirstAdmin(ctx, "anything", owner, ci); !errors.Is(err, ErrSetupCode) {
		t.Fatalf("no code prepared: %v", err)
	}
	first, err := s.PrepareSetup(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile("^([" + setupAlphabet + "]{4}-){3}[" + setupAlphabet + "]{4}$").MatchString(first) {
		t.Fatalf("code %q", first)
	}
	// A restart is a new service on the same database.
	restarted := NewService(s.st, s.auth, nil)
	second, err := restarted.PrepareSetup(ctx, "")
	if err != nil || second == first {
		t.Fatalf("second start: %q %q %v", first, second, err)
	}
	if _, _, err := restarted.CreateFirstAdmin(ctx, first, owner, ci); !errors.Is(err, ErrSetupCode) {
		t.Fatalf("old code: %v", err)
	}
	typed := strings.ToLower(strings.ReplaceAll(second, "-", " "))
	if _, _, err := restarted.CreateFirstAdmin(ctx, typed, owner, ci); err != nil {
		t.Fatalf("new code: %v", err)
	}
	// An install with an admin has no code, and ignores a chosen one,
	// even one too short to be accepted.
	for _, chosen := range []string{"", "x", "a chosen code"} {
		if code, err := NewService(s.st, s.auth, nil).PrepareSetup(ctx, chosen); err != nil || code != "" {
			t.Fatalf("set up, chosen %q: %q %v", chosen, code, err)
		}
	}
}

func TestChosenSetupCode(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := setupService(t)
	for _, chosen := range []string{"short", "- - - - - - - - -", strings.Repeat("a", maxSetupCode+1)} {
		if _, err := s.PrepareSetup(ctx, chosen); err == nil {
			t.Fatalf("%q accepted", chosen)
		}
	}
	code, err := s.PrepareSetup(ctx, "My-Own Code-1")
	if err != nil || code != "My-Own Code-1" {
		t.Fatalf("chosen: %q %v", code, err)
	}
	if _, _, err := s.CreateFirstAdmin(ctx, "myowncode1", NewUser{Username: "owner", Password: "a long password"}, auth.ClientInfo{}); err != nil {
		t.Fatal(err)
	}
}

func TestSetupTriesPerClient(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := setupService(t)
	if _, err := s.PrepareSetup(ctx, "the right code"); err != nil {
		t.Fatal(err)
	}
	try := func(ip, code string) error { return s.checkSetupCode(ctx, code, auth.ClientInfo{IP: ip}) }
	// Addresses of one IPv6 /64 count together.
	for i := range setupTries {
		ip := "2001:db8::1"
		if i%2 == 1 {
			ip = "2001:db8::2"
		}
		if err := try(ip, "wrong"); !errors.Is(err, ErrSetupCode) {
			t.Fatalf("try %d: %v", i, err)
		}
	}
	var rl *auth.RateLimitedError
	if err := try("2001:db8::3", "the right code"); !errors.As(err, &rl) {
		t.Fatalf("same /64: %v", err)
	}
	// Someone else's wrong tries don't keep the owner out.
	for _, ip := range []string{"2001:db8:0:1::1", "192.0.2.7"} {
		if err := try(ip, "the right code"); err != nil {
			t.Fatalf("%s: %v", ip, err)
		}
	}
}
