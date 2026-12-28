// SPDX-License-Identifier: GPL-3.0-or-later

package store_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/panelarr/server/internal/store"
	"github.com/panelarr/server/internal/store/storetest"
)

// downTo rolls migrations back until version is the newest.
func downTo(t *testing.T, s *store.Store, version int64) {
	t.Helper()
	ctx := context.Background()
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
		if top <= version {
			return
		}
		if _, err := s.MigrateDown(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

// TestWorksWithoutEntryMigration goes back from 00029 and forward again: a
// matched work stays as it was; one without an entry gets a stand-in the older
// version can read, and loses it on the way up.
func TestWorksWithoutEntryMigration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := storetest.New(t)
	one := func(sql string, args ...any) string {
		t.Helper()
		var v string
		if err := s.Pool.QueryRow(ctx, sql, args...).Scan(&v); err != nil {
			t.Fatal(sql, err)
		}
		return v
	}
	matched := one(`INSERT INTO works (meta_entry_id, title, sort_title, cover_url) VALUES ('e1', 'A', 'a', 'https://example.com/a.png') RETURNING id::text`)
	unmatched := one(`INSERT INTO works (title, sort_title, status, cover_url) VALUES ('B', 'b', 'releasing', 'ref-b') RETURNING id::text`)
	if _, err := s.Pool.Exec(ctx, `WITH p AS (INSERT INTO plugins (id, url) VALUES ('p', 'x') RETURNING id)
		INSERT INTO sources (id, plugin_id, source_id, name) SELECT 'p:1', id, '1', 'One' FROM p`); err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{
		`INSERT INTO work_source_details (work_id, source_id, key, title, cover_ref) VALUES ($1, 'p:1', '/b', 'B', 'ref-b')`,
		`INSERT INTO source_series (work_id, source_id, key, title, cover_ref, state, origin) VALUES ($1, 'p:1', '/b', 'B', 'ref-b', 'attached', 'manual')`,
	} {
		if _, err := s.Pool.Exec(ctx, sql, unmatched); err != nil {
			t.Fatal(err)
		}
	}
	row := func(id string) string {
		return one(`SELECT to_jsonb(w)::text FROM works w WHERE id = $1`, uuid.MustParse(id))
	}
	before := [2]string{row(matched), row(unmatched)}

	downTo(t, s, 28)
	if row(matched) != before[0] {
		t.Errorf("the matched work changed: %s", row(matched))
	}
	if got := one(`SELECT meta_entry_id || '|' || cover_url FROM works WHERE id = $1`, uuid.MustParse(unmatched)); got != "unmatched:"+unmatched+"|" {
		t.Errorf("stand-in %q", got)
	}
	if _, err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if after := [2]string{row(matched), row(unmatched)}; after != before {
		t.Errorf("after the way back up\n got %s\nwant %s", after, before)
	}
	if got := one(`SELECT source_id || key || cover_ref FROM work_source_details WHERE work_id = $1`, uuid.MustParse(unmatched)); got != "p:1/bref-b" {
		t.Errorf("details %q", got)
	}
	var entry pgtype.Text
	if err := s.Pool.QueryRow(ctx, `SELECT meta_entry_id FROM works WHERE id = $1`, uuid.MustParse(unmatched)).Scan(&entry); err != nil || entry.Valid {
		t.Errorf("entry %v %v", entry, err)
	}
	// The entry stays unique among works that have one.
	if _, err := s.Pool.Exec(ctx, `INSERT INTO works (meta_entry_id, title, sort_title) VALUES ('e1', 'C', 'c')`); err == nil {
		t.Error("two works of one entry")
	}
}
