// SPDX-License-Identifier: GPL-3.0-or-later

package store_test

import (
	"context"
	"testing"

	"github.com/panelarr/server/internal/store/storetest"
)

// TestMatchLaterMigration goes back from 00030 and forward again: works and
// what their source said stay, a work matched later keeps its entry, and only
// open pairs with a work without an entry go.
func TestMatchLaterMigration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := storetest.New(t)
	const w1, w2, w3 = "00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002", "00000000-0000-4000-8000-000000000003"
	for _, sql := range []string{
		`INSERT INTO works (id, meta_entry_id, title, sort_title) VALUES ('` + w1 + `', 'e1', 'A', 'a'), ('` + w2 + `', NULL, 'B', 'b'), ('` + w3 + `', 'e3', 'C', 'c')`,
		`INSERT INTO work_source_details (work_id, source_id, key, title) SELECT id, 's', 'k', title FROM works`,
		`INSERT INTO work_entry_matches (work_id, entry_id, automatic) VALUES ('` + w1 + `', 'e1', true)`,
		`INSERT INTO work_entry_suggestions (work_id, entry_id) VALUES ('` + w2 + `', 'e9')`,
		`INSERT INTO work_entry_requests (work_id, entry_id) VALUES ('` + w2 + `', 'e9')`,
		`INSERT INTO work_joins (kept_work_id, joined_work_id, kept_entry_id, joined_entry_id, kept_title, joined_title)
			VALUES ('` + w1 + `', '` + w2 + `', 'e1', '', 'A', 'B'), ('` + w1 + `', '` + w3 + `', 'e1', 'e3', 'A', 'C')`,
		`INSERT INTO work_joins (kept_work_id, joined_work_id, kept_entry_id, joined_entry_id, kept_title, joined_title, state)
			VALUES ('` + w3 + `', '` + w2 + `', 'e3', '', 'C', 'B', 'apart')`,
	} {
		if _, err := s.Pool.Exec(ctx, sql); err != nil {
			t.Fatal(sql, err)
		}
	}
	state := func() (v string) {
		t.Helper()
		if err := s.Pool.QueryRow(ctx, `SELECT (SELECT string_agg(to_jsonb(w)::text, ' ' ORDER BY id) FROM works w)
			|| (SELECT string_agg(work_id || title || source_id || key, ' ' ORDER BY work_id) FROM work_source_details)`).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	before := state()
	downTo(t, s, 29)
	if got := state(); got != before {
		t.Errorf("after the way back\n got %s\nwant %s", got, before)
	}
	var left string
	if err := s.Pool.QueryRow(ctx, `SELECT string_agg(state || joined_entry_id, ' ' ORDER BY state) FROM work_joins`).Scan(&left); err != nil || left != "apart founde3" {
		t.Errorf("pairs %q (%v)", left, err)
	}
	if _, err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if got := state(); got != before {
		t.Errorf("after the way up again\n got %s\nwant %s", got, before)
	}
}
