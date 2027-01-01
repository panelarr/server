// SPDX-License-Identifier: GPL-3.0-or-later

package store_test

import (
	"context"
	"testing"

	"github.com/panelarr/server/internal/store/storetest"
)

// TestImportListsMigrationKeepsBackups applies the import lists migration
// (00024) over a database that already holds backup imports in every
// state, as an existing install does: no value of theirs changes, up or
// down.
func TestImportListsMigrationKeepsBackups(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := storetest.Open(t)
	if _, err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	downTo := func(below int64) {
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
			if top < below {
				return
			}
			if _, err := s.MigrateDown(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
	exec := func(sql string, ok bool) {
		t.Helper()
		if _, err := s.Pool.Exec(ctx, sql); (err == nil) != ok {
			t.Fatalf("%s: %v, want ok %v", sql, err, ok)
		}
	}
	// Every row as text, without the columns this migration and later ones add.
	rows := func() string {
		t.Helper()
		var out string
		if err := s.Pool.QueryRow(ctx, `SELECT
			(SELECT string_agg((to_jsonb(i) - 'name' - 'origin')::text, E'\n' ORDER BY i.id) FROM imports i) || E'\n' ||
			(SELECT string_agg((to_jsonb(x) - 'ref' - 'list' - 'added' - 'read_numbers' - 'read_marked' - 'attach' - 'chosen_at')::text, E'\n' ORDER BY x.import_id, x.idx) FROM import_items x)`).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	downTo(24)
	exec(`INSERT INTO users (username, display_name, password_hash, role)
		SELECT 'user' || i, 'U', 'x', 'user' FROM generate_series(1, 6) i`, true)
	exec(`INSERT INTO imports (user_id, format, file_sha256, state, summary, message)
		SELECT u.id, 'mihon_backup', s, s, '{"series": 2}', 'm' FROM users u,
			unnest(ARRAY['previewing', 'preview', 'done', 'failed', 'cancelled']) s`, true)
	exec(`INSERT INTO import_items (import_id, idx, title, author, source_compat_id, series_key, added_at, categories, outcome, result, chapters,
			chapters_read, pending, pending_chapters, pending_until)
		SELECT id, n, 'T', 'A', 'mihon:1', '/s/' || n, now(), '{x}', 'ready', 'applied', '[{"key": "/c", "number": 1, "read": true}]',
			1, 1, '[{"key": "/c", "number": 1, "read": true}]', now() FROM imports, generate_series(0, 2) n`, true)
	exec(`INSERT INTO imports (user_id, format, file_sha256, state) SELECT id, 'list', '', 'done' FROM users LIMIT 1`, false)
	before := rows()

	if _, err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if got := rows(); got != before {
		t.Fatalf("changed by the migration\n%s\n%s", before, got)
	}
	var plain int
	if err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM import_items x JOIN imports i ON i.id = x.import_id
		WHERE x.ref = '' AND x.list IS NULL AND i.name = ''`).Scan(&plain); err != nil || plain != 90 {
		t.Fatalf("%d backup series (%v)", plain, err)
	}
	// Still checked, with one open draft per user and one item per ref.
	exec(`INSERT INTO imports (user_id, format, file_sha256, state) SELECT id, 'other', '', 'done' FROM users LIMIT 1`, false)
	exec(`INSERT INTO imports (user_id, format, file_sha256, state) SELECT id, 'list', '', 'other' FROM users LIMIT 1`, false)
	exec(`INSERT INTO imports (user_id, format, file_sha256, state) SELECT id, 'list', '', 'draft' FROM users`, true)
	exec(`INSERT INTO imports (user_id, format, file_sha256, state) SELECT id, 'list', '', 'draft' FROM users LIMIT 1`, false)
	exec(`INSERT INTO import_items (import_id, idx, ref, title, source_compat_id, series_key, chapters, list)
		SELECT id, 0, 'r', 'T', '', '', '[]', '{}' FROM imports WHERE state = 'draft'`, true)
	exec(`INSERT INTO import_items (import_id, idx, ref, title, source_compat_id, series_key, chapters)
		SELECT id, 1, 'r', 'T', '', '', '[]' FROM imports WHERE state = 'draft'`, false)

	// Rolling back drops the lists' records and keeps the backups.
	downTo(24)
	if got := rows(); got != before {
		t.Fatalf("changed by the rollback\n%s\n%s", before, got)
	}
}
