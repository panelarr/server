// SPDX-License-Identifier: GPL-3.0-or-later

package store_test

import (
	"context"
	"testing"

	"github.com/panelarr/server/internal/store/storetest"
)

// TestImportAttachMigrationMarksUnanswered applies the migration for asking a
// source again (00031) over applied imports: the series whose source didn't
// answer are marked, others aren't.
func TestImportAttachMigrationMarksUnanswered(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := storetest.Open(t)
	if _, err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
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
		if top <= 30 {
			break
		}
		if _, err := s.MigrateDown(ctx); err != nil {
			t.Fatal(err)
		}
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := s.Pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec(`INSERT INTO users (username, display_name, password_hash, role) VALUES ('user1', 'U', 'x', 'user')`)
	exec(`INSERT INTO imports (user_id, format, file_sha256, state) SELECT id, 'mihon_backup', '', 'done' FROM users`)
	const unanswered = "the source didn't answer, so the series isn't attached; chapters are placed by number"
	const notTried = "the source had stopped answering, so it wasn't asked and the series isn't attached; chapters are placed by number"
	for idx, row := range []struct{ result, source, message string }{
		{"applied", "", unanswered},
		{"already_imported", "", notTried + "; 2 chapters couldn't be placed: Panelarr has no such chapters"},
		{"applied", "", "the series was detached from this work before, so it isn't attached again; chapters are placed by number"},
		{"applied", "fake:1", ""},
		{"", "", unanswered},
	} {
		exec(`INSERT INTO import_items (import_id, idx, title, source_compat_id, series_key, chapters, result, source_id, message)
			SELECT id, $1, 'T', '', '', '[]', $2, $3, $4 FROM imports`, idx, row.result, row.source, row.message)
	}
	if _, err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := s.Pool.QueryRow(ctx, `SELECT string_agg(idx::text, ',' ORDER BY idx) FROM import_items WHERE attach = 'wanted'`).Scan(&got); err != nil || got != "0,1" {
		t.Errorf("marked %s (%v)", got, err)
	}
}
