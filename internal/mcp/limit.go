// SPDX-License-Identifier: GPL-3.0-or-later

package mcp

import (
	"math"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/time/rate"
)

// The call rate of one user, over all their keys: a request costs one, and
// a tool call one per API call it makes.
const (
	callBurst     = 120
	callPerSecond = 2
)

// limiter keeps each user's rate. Only authenticated users get an entry,
// so it stays as small as the user list.
type limiter struct {
	mu    sync.Mutex
	users map[uuid.UUID]*rate.Limiter
}

func newLimiter() *limiter { return &limiter{users: map[uuid.UUID]*rate.Limiter{}} }

// take spends n calls of the user's rate, or reports after how many
// seconds they can be.
func (l *limiter) take(userID uuid.UUID, n int) (bool, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	u := l.users[userID]
	if u == nil {
		u = rate.NewLimiter(callPerSecond, callBurst)
		l.users[userID] = u
	}
	now := time.Now()
	if u.AllowN(now, n) {
		return true, 0
	}
	return false, max(int(math.Ceil((float64(n)-u.TokensAt(now))/callPerSecond)), 1)
}
