// SPDX-License-Identifier: GPL-3.0-or-later

package users

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"math/big"
	"net/netip"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/panelarr/server/internal/auth"
)

// Until the first account exists, creating it takes a setup code that only
// someone who can read the server's log or configuration knows.

// ErrSetupCode: the setup code is missing or wrong.
var ErrSetupCode = errors.New("users: missing or wrong setup code")

const (
	// setupAlphabet leaves out what is easily read as something else
	// (0 O, 1 I L, 2 Z, 5 S, 8 B, U V).
	setupAlphabet = "ACDEFGHJKMNPQRTVWXY34679"
	// Four groups of four: about 73 bits.
	setupGroups   = 4
	setupGroupLen = 4
	// A code the operator chooses, counted without spaces and dashes,
	// and, as typed, no longer than the API takes.
	minSetupCode = 16
	maxSetupCode = 128
	// Wrong codes answered as such per client address and window; further
	// ones are told to wait. The right code is let in regardless, so nobody
	// else's guesses can keep the owner out: the code's length is what makes
	// guessing hopeless.
	setupTries  = 10
	setupWindow = time.Minute
)

// setupGate checks the setup code. It starts closed: with no code set,
// every code is wrong.
type setupGate struct {
	mu    sync.Mutex
	sum   *[sha256.Size]byte
	fails *auth.FailureLimiter
}

func newSetupGate() *setupGate {
	return &setupGate{fails: auth.NewFailureLimiter(setupTries, setupWindow)}
}

// PrepareSetup readies first-run setup when the server starts. While no
// account exists it takes chosen as the setup code, or makes a random one
// when chosen is empty, and returns it. Once an account exists it returns
// "" and does not look at chosen.
func (s *Service) PrepareSetup(ctx context.Context, chosen string) (string, error) {
	has, err := s.HasUsers(ctx)
	if err != nil || has {
		return "", err
	}
	code := chosen
	if code == "" {
		if code, err = newSetupCode(); err != nil {
			return "", err
		}
	} else if utf8.RuneCountInString(normalizeSetupCode(code)) < minSetupCode || utf8.RuneCountInString(code) > maxSetupCode {
		return "", fmt.Errorf("the setup code needs at least %d characters besides spaces and dashes, and at most %d in all", minSetupCode, maxSetupCode)
	}
	sum := sha256.Sum256([]byte(normalizeSetupCode(code)))
	s.setup.mu.Lock()
	defer s.setup.mu.Unlock()
	s.setup.sum = &sum
	return code, nil
}

// checkSetupCode compares code with the setup code in constant time. The
// right code always passes; wrong ones are limited per client. A missing
// code is refused but is not a try.
func (s *Service) checkSetupCode(ctx context.Context, code string, ci auth.ClientInfo) error {
	typed := normalizeSetupCode(code)
	if typed == "" {
		return ErrSetupCode
	}
	sum := sha256.Sum256([]byte(typed))
	// One at a time, so a burst can't slip past the limit.
	s.setup.mu.Lock()
	defer s.setup.mu.Unlock()
	if s.setup.sum != nil && subtle.ConstantTimeCompare(sum[:], s.setup.sum[:]) == 1 {
		return nil
	}
	key := setupClient(ci.IP)
	// A blocked client is neither counted nor logged again.
	if blocked, wait := s.setup.fails.Blocked(key); blocked {
		return &auth.RateLimitedError{RetryAfter: wait}
	}
	s.setup.fails.Fail(key)
	s.log.WarnContext(ctx, "first-run setup refused: wrong setup code", "component", "audit", "ip", ci.IP)
	return ErrSetupCode
}

// setupClient is whom wrong tries count against: the address, or an IPv6
// address's /64, which is usually one machine or household.
func setupClient(ip string) string {
	a, err := netip.ParseAddr(ip)
	if err != nil || !a.Is6() || a.Is4In6() {
		return ip
	}
	p, err := a.WithZone("").Prefix(64)
	if err != nil {
		return ip
	}
	return p.String()
}

// normalizeSetupCode forgives how a code is typed: letter case, spaces and
// dashes (also the long ones some keyboards put in).
func normalizeSetupCode(code string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || unicode.Is(unicode.Pd, r) {
			return -1
		}
		return unicode.ToUpper(r)
	}, code)
}

func newSetupCode() (string, error) {
	var b strings.Builder
	n := big.NewInt(int64(len(setupAlphabet)))
	for i := range setupGroups * setupGroupLen {
		if i > 0 && i%setupGroupLen == 0 {
			b.WriteByte('-')
		}
		k, err := rand.Int(rand.Reader, n)
		if err != nil {
			return "", fmt.Errorf("users: setup code: %w", err)
		}
		b.WriteByte(setupAlphabet[k.Int64()])
	}
	return b.String(), nil
}
