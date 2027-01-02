// SPDX-License-Identifier: GPL-3.0-or-later

package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/panelarr/server/internal/store/db"
	"github.com/panelarr/server/internal/store/storetest"
)

// A committed change to users, sessions or API keys is told of, once others
// can read it; nothing else is.
func TestOnAccountsChanged(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := storetest.New(t)
	told := 0
	s.OnAccountsChanged(func() { told++ })
	exec := func(sql string) {
		t.Helper()
		if _, err := s.Pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}

	for _, sql := range []string{
		"UPDATE users SET disabled = true",
		"DELETE FROM users",
		"delete from sessions",
		"UPDATE api_keys SET scopes = '{}'",
		"WITH gone AS (DELETE FROM sessions RETURNING id) SELECT count(*) FROM gone",
	} {
		told = 0
		if exec(sql); told != 1 {
			t.Errorf("%s: told %d times", sql, told)
		}
	}

	told = 0
	exec("SELECT * FROM users FOR UPDATE")
	exec("UPDATE user_preferences SET preferences = '{}'")
	exec("DELETE FROM user_identities")
	if told != 0 {
		t.Errorf("told %d times of what changes no account", told)
	}

	err := s.InTx(ctx, func(q *db.Queries, tx pgx.Tx) error {
		if _, err := q.DeleteExpiredSessions(ctx); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "SELECT 1"); err != nil {
			return err
		}
		if told != 0 {
			t.Error("told before the commit")
		}
		return nil
	})
	if err != nil || told != 1 {
		t.Errorf("transaction: told %d times, %v", told, err)
	}

	// The mark doesn't outlast a transaction that was rolled back.
	stop := errors.New("stop")
	if err := s.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		_, err := q.DeleteExpiredSessions(ctx)
		return errors.Join(err, stop)
	}); !errors.Is(err, stop) {
		t.Fatal(err)
	}
	told = 0
	for range storetest.PoolMaxConns {
		exec("SELECT 1")
	}
	if told != 0 {
		t.Errorf("told %d times after a rollback", told)
	}
}
