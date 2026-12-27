// SPDX-License-Identifier: GPL-3.0-or-later

package users

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"sync"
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
	for _, chosen := range []string{"", "x", "a chosen setup code"} {
		if code, err := NewService(s.st, s.auth, nil).PrepareSetup(ctx, chosen); err != nil || code != "" {
			t.Fatalf("set up, chosen %q: %q %v", chosen, code, err)
		}
	}
}

func TestChosenSetupCode(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := setupService(t)
	for _, chosen := range []string{"short", "- - - - - - - - - - - - - - - - -", "abcde-fghij-klmno", strings.Repeat("a", maxSetupCode+1)} {
		if _, err := s.PrepareSetup(ctx, chosen); err == nil {
			t.Fatalf("%q accepted", chosen)
		}
	}
	code, err := s.PrepareSetup(ctx, "My-Own Setup Code-12")
	if err != nil || code != "My-Own Setup Code-12" {
		t.Fatalf("chosen: %q %v", code, err)
	}
	if _, _, err := s.CreateFirstAdmin(ctx, "myownsetupcode12", NewUser{Username: "owner", Password: "a long password"}, auth.ClientInfo{}); err != nil {
		t.Fatal(err)
	}
}

func TestRightSetupCodeAmidWrongOnes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := setupService(t)
	const right = "the right setup code"
	if _, err := s.PrepareSetup(ctx, right); err != nil {
		t.Fatal(err)
	}
	ci := auth.ClientInfo{IP: "192.0.2.1"}
	try := func(code string) error { return s.checkSetupCode(ctx, code, ci) }
	for range setupTries {
		if err := try("wrong"); !errors.Is(err, ErrSetupCode) {
			t.Fatal(err)
		}
	}
	// More wrong codes keep coming from the same address, at once.
	stop := make(chan struct{})
	var started, done sync.WaitGroup
	for range 8 {
		started.Add(1)
		done.Go(func() {
			for first := true; ; first = false {
				if err := try("wrong"); !errors.As(err, new(*auth.RateLimitedError)) && !errors.Is(err, ErrSetupCode) {
					t.Errorf("wrong code: %v", err)
				}
				if first {
					started.Done()
				}
				select {
				case <-stop:
					return
				default:
				}
			}
		})
	}
	defer done.Wait()
	defer close(stop)
	started.Wait()
	if err := try("wrong"); !errors.As(err, new(*auth.RateLimitedError)) {
		t.Fatalf("wrong code while blocked: %v", err)
	}
	if _, _, err := s.CreateFirstAdmin(ctx, right, NewUser{Username: "owner", Password: "a long password"}, ci); err != nil {
		t.Fatalf("right code at the first try: %v", err)
	}
}

func TestFailedFirstAdminIsNotSetUp(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := setupService(t)
	code, err := s.PrepareSetup(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	exec := func(sql string) {
		t.Helper()
		if _, err := s.st.Pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	// Saving the session fails after the account was written.
	exec(`CREATE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'no'; END $$`)
	exec(`CREATE TRIGGER refuse BEFORE INSERT ON sessions FOR EACH ROW EXECUTE FUNCTION refuse()`)
	owner := NewUser{Username: "owner", Password: "a long password"}
	if _, _, err := s.CreateFirstAdmin(ctx, code, owner, auth.ClientInfo{}); err == nil {
		t.Fatal("created")
	}
	if has, err := s.HasUsers(ctx); err != nil || has {
		t.Fatalf("set up after a failure: %v %v", has, err)
	}
	exec(`DROP TRIGGER refuse ON sessions`)
	if _, _, err := s.CreateFirstAdmin(ctx, code, owner, auth.ClientInfo{}); err != nil {
		t.Fatal(err)
	}
}

func TestSetupTriesPerClient(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := setupService(t)
	if _, err := s.PrepareSetup(ctx, "the right setup code"); err != nil {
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
	if err := try("2001:db8::3", "wrong"); !errors.As(err, &rl) {
		t.Fatalf("same /64: %v", err)
	}
	// Other clients are not blocked.
	for _, ip := range []string{"2001:db8:0:1::1", "192.0.2.7"} {
		if err := try(ip, "wrong"); !errors.Is(err, ErrSetupCode) {
			t.Fatalf("%s: %v", ip, err)
		}
	}
	// The right code is never refused.
	if err := try("2001:db8::3", "the right setup code"); err != nil {
		t.Fatalf("blocked client, right code: %v", err)
	}
}
