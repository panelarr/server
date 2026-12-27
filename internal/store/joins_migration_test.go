// SPDX-License-Identifier: GPL-3.0-or-later

package store_test

import (
	"context"
	"testing"

	"github.com/panelarr/server/internal/store/storetest"
)

// TestJoinRequestsMigrationDown rolls 00028 back while a work is kept apart
// from two others, is open with a fourth and "joins.automatic" is on. The
// older version knows one row per joined work: the open pair goes, one of the
// apart rows stays, and the setting goes.
func TestJoinRequestsMigrationDown(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := storetest.New(t)
	for {
		st, err := s.Status(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var top int64
		for _, m := range st {
			if m.Applied {
				top = max(top, m.Version)
			}
		}
		if top < 28 {
			break
		}
		if top == 28 {
			if _, err := s.Pool.Exec(ctx, `INSERT INTO work_joins (kept_work_id, joined_work_id, kept_entry_id, joined_entry_id, kept_title, joined_title, state)
				SELECT gen_random_uuid(), j, 'k', 'j', 'K', 'J', state
				FROM (SELECT gen_random_uuid() AS j) x, unnest(ARRAY['apart', 'found', 'apart']) state`); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Pool.Exec(ctx, `INSERT INTO settings (key, value) VALUES ('joins.automatic', 'true')`); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := s.MigrateDown(ctx); err != nil {
			t.Fatal(err)
		}
	}
	var states string
	if err := s.Pool.QueryRow(ctx, `SELECT string_agg(state, ' ') FROM work_joins`).Scan(&states); err != nil || states != "apart" {
		t.Fatalf("after rollback: %q %v", states, err)
	}
	var on int
	if err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM settings WHERE key = 'joins.automatic'`).Scan(&on); err != nil || on != 0 {
		t.Fatalf("automatic joining survived the rollback: %d %v", on, err)
	}
	if _, err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
}
