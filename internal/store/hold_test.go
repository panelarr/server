// SPDX-License-Identifier: GPL-3.0-or-later

package store_test

import (
	"context"
	"testing"

	"github.com/panelarr/server/internal/store/db"
	"github.com/panelarr/server/internal/store/storetest"
)

// TestHold: a held lock is seen by others until it is given back, and holding
// works again after the connection it uses was lost.
func TestHold(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := storetest.Open(t)
	// 4712 stands for any lock.
	lock := func(ctx context.Context, q *db.Queries) error {
		return q.HoldImportChoice(ctx, db.HoldImportChoiceParams{Idx: 4712})
	}
	unlock := func(ctx context.Context, q *db.Queries) error {
		return q.ReleaseImportChoice(ctx, db.ReleaseImportChoiceParams{Idx: 4712})
	}
	held := func() (n int) {
		t.Helper()
		if err := st.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_locks l JOIN pg_database d ON d.oid = l.database
			WHERE d.datname = current_database() AND l.locktype = 'advisory'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	take := func() func() {
		t.Helper()
		release, err := st.Hold(ctx, lock, unlock)
		if err != nil {
			t.Fatal(err)
		}
		if n := held(); n != 1 {
			t.Fatalf("%d locks held", n)
		}
		return release
	}
	take()()
	if n := held(); n != 0 {
		t.Fatalf("%d locks left", n)
	}
	var ended bool
	if err := st.Pool.QueryRow(ctx, `SELECT pg_terminate_backend(pid, 10000) FROM pg_stat_activity
		WHERE datname = current_database() AND pid <> pg_backend_pid() AND query LIKE '-- name: ReleaseImportChoice %'`).Scan(&ended); err != nil || !ended {
		t.Fatalf("connection not ended: %v (%v)", ended, err)
	}
	take()()
}
