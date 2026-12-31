// SPDX-License-Identifier: GPL-3.0-or-later

package store_test

import (
	"context"
	"testing"

	"github.com/panelarr/server/internal/store/storetest"
)

// TestUpdateRunsMigration goes up and down with checks that are queued and
// running: they stay as they are.
func TestUpdateRunsMigration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := storetest.New(t)
	exec := func(sql string) {
		t.Helper()
		if _, err := s.Pool.Exec(ctx, sql); err != nil {
			t.Fatal(sql, err)
		}
	}
	tasks := func() string {
		t.Helper()
		var v string
		if err := s.Pool.QueryRow(ctx, `SELECT string_agg(concat_ws('|', id, state, priority, attempts, payload, run_after, lease_until, updated_at), E'\n' ORDER BY id) FROM tasks`).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	downTo(t, s, 31)
	exec(`INSERT INTO tasks (kind, payload, dedupe_key, limit_key, state, lease_until) VALUES
		('update.series', '{"series_id": "00000000-0000-4000-8000-000000000001"}', 'update:1', 'source:p:1', 'queued', NULL),
		('update.series', '{"series_id": "00000000-0000-4000-8000-000000000002"}', 'update:2', 'source:p:1', 'running', now() + interval '5 minutes'),
		('download.chapter', '{}', 'download:1', 'source:p:1', 'queued', NULL)`)
	before := tasks()
	if _, err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if got := tasks(); got != before {
		t.Errorf("up changed the tasks\n%s\n%s", before, got)
	}
	exec(`WITH r AS (INSERT INTO update_runs (kind, trigger) VALUES ('full', 'schedule') RETURNING id) UPDATE tasks SET run_id = r.id FROM r`)
	downTo(t, s, 31)
	if got := tasks(); got != before {
		t.Errorf("down changed the tasks\n%s\n%s", before, got)
	}
	if _, err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
}
