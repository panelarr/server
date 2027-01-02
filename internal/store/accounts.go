// SPDX-License-Identifier: GPL-3.0-or-later

package store

import (
	"context"
	"regexp"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"
)

// accountTables hold who may do what, and what they sign in with.
var accountTables = []string{"users", "sessions", "api_keys"}

var accountWrite = regexp.MustCompile(`(?i)\b(?:UPDATE|DELETE\s+FROM)\s+(?:ONLY\s+)?(?:` + strings.Join(accountTables, "|") + `)\b`)

// writesAccounts reports whether a statement changes or removes rows of the
// account tables. It runs for every statement, hence the cheap look first.
func writesAccounts(sql string) bool {
	for _, t := range accountTables {
		if strings.Contains(sql, t) {
			return accountWrite.MatchString(sql)
		}
	}
	return false
}

// accountTracer tells its listeners when this process committed a change to
// the account tables. It watches the connections rather than the functions
// that make such changes, so that a new one can't leave the notice out.
// Changes another process makes aren't seen here.
type accountTracer struct {
	mu        sync.RWMutex
	listeners []func()
}

// accountsTouched marks a connection whose transaction wrote the tables.
const accountsTouched = "panelarr.accounts_touched"

func (t *accountTracer) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if writesAccounts(data.SQL) {
		conn.PgConn().CustomData()[accountsTouched] = true
	}
	return ctx
}

// TraceQueryEnd also runs for the COMMIT of a transaction: only then can
// others read what it changed.
func (t *accountTracer) TraceQueryEnd(_ context.Context, conn *pgx.Conn, _ pgx.TraceQueryEndData) {
	c := conn.PgConn()
	if c.CustomData()[accountsTouched] == nil || c.TxStatus() != 'I' {
		return
	}
	delete(c.CustomData(), accountsTouched)
	t.mu.RLock()
	defer t.mu.RUnlock()
	for _, f := range t.listeners {
		f()
	}
}

// OnAccountsChanged calls f after each committed change to a user, session or
// API key made through this store (a rolled back one may call it too). f runs
// on the connection that made the change, so it must return at once. It is a
// hint, not a guarantee: a change whose COMMIT got no answer isn't told.
func (s *Store) OnAccountsChanged(f func()) {
	s.accounts.mu.Lock()
	defer s.accounts.mu.Unlock()
	s.accounts.listeners = append(s.accounts.listeners, f)
}
