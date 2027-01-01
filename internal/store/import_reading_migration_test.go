// SPDX-License-Identifier: GPL-3.0-or-later

package store_test

import (
	"context"
	"testing"

	"github.com/panelarr/server/internal/store/storetest"
)

// TestImportReadingMigrationKeepsRows applies the migration for the
// reading of lists (00025) over applied backups and lists: no value of
// theirs changes, up or down, and progress isn't touched.
func TestImportReadingMigrationKeepsRows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := storetest.Open(t)
	if _, err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	downTo24 := func() {
		t.Helper()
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
			if top <= 24 {
				return
			}
			if _, err := s.MigrateDown(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
	exec := func(sql string) {
		t.Helper()
		if _, err := s.Pool.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	// Every row as text, without the columns the migration adds.
	rows := func() string {
		t.Helper()
		var out string
		if err := s.Pool.QueryRow(ctx, `SELECT
			(SELECT string_agg(to_jsonb(p)::text, E'\n' ORDER BY p.chapter_id) FROM progress p) || E'\n' ||
			(SELECT string_agg((to_jsonb(x) - 'added' - 'read_numbers' - 'read_marked' - 'attach' - 'chosen_at')::text, E'\n' ORDER BY x.import_id, x.idx) FROM import_items x)`).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	downTo24()
	exec(`INSERT INTO users (username, display_name, password_hash, role) VALUES ('user1', 'U', 'x', 'user')`)
	exec(`INSERT INTO works (meta_entry_id, title, sort_title) VALUES ('e1', 'W', 'w')`)
	exec(`INSERT INTO chapters (work_id, number) SELECT id, n FROM works, generate_series(1, 3) n`)
	exec(`INSERT INTO progress (user_id, chapter_id, work_id, completed) SELECT u.id, c.id, c.work_id, true FROM users u, chapters c`)
	exec(`INSERT INTO imports (user_id, format, file_sha256, state) SELECT id, f, '', 'done' FROM users, unnest(ARRAY['mihon_backup', 'list']) f`)
	exec(`INSERT INTO import_items (import_id, idx, ref, title, source_compat_id, series_key, work_id, result, applied_at, chapters, pending, pending_chapters, pending_until, list)
		SELECT i.id, n, CASE i.format WHEN 'list' THEN 'r' || n ELSE '' END, 'T', '', '', w.id, 'applied', now(), '[{"number": 9, "read": true}]',
			1, '[{"number": 9, "read": true}]', now(), CASE i.format WHEN 'list' THEN '{"read_through": 45}'::jsonb END
		FROM imports i, works w, generate_series(0, 2) n`)
	before := rows()

	if _, err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if got := rows(); got != before {
		t.Fatalf("changed by the migration\n%s\n%s", before, got)
	}
	var fresh int
	if err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM import_items WHERE NOT added AND NOT read_marked AND read_numbers IS NULL`).Scan(&fresh); err != nil || fresh != 6 {
		t.Fatalf("%d rows as before (%v)", fresh, err)
	}
	downTo24()
	if got := rows(); got != before {
		t.Fatalf("changed by the rollback\n%s\n%s", before, got)
	}
}
