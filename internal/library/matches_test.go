// SPDX-License-Identifier: GPL-3.0-or-later

package library

import (
	"context"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/panelarr/server/internal/expression"
	"github.com/panelarr/server/internal/store/storetest"
)

// TestMatchesLarge measures an expression over a library of 1,200 works with
// 100 chapters each, read by two users; with PANELARR_TEST_LARGE also over
// 10,000, which takes minutes to fill. It asks often enough for PostgreSQL to
// settle on a cached plan. The limit is far above what it takes: it is for a
// query that stops scaling, such as one that counts work by work.
func TestMatchesLarge(t *testing.T) {
	if testing.Short() {
		t.Skip("large")
	}
	sizes := []int{1200}
	if os.Getenv("PANELARR_TEST_LARGE") != "" {
		sizes = append(sizes, 10_000)
	}
	for _, n := range sizes {
		st := storetest.New(t)
		ctx := context.Background()
		exec := func(sql string, args ...any) {
			t.Helper()
			if _, err := st.Pool.Exec(ctx, sql, args...); err != nil {
				t.Fatalf("%s: %v", sql, err)
			}
		}
		users := []uuid.UUID{uuid.New(), uuid.New()}
		exec(`INSERT INTO users (id, username, password_hash, role) SELECT u, 'user' || o, 'x', 'user' FROM unnest($1::uuid[]) WITH ORDINALITY AS x (u, o)`, users)
		exec(`INSERT INTO plugins (id, url) VALUES ('p', 'x')`)
		exec(`INSERT INTO sources (id, plugin_id, source_id, name) VALUES ('p:1', 'p', '1', 'One')`)
		exec(`INSERT INTO works (title, sort_title, status) SELECT 'Work ' || i, 'work ' || lpad(i::text, 6, '0'), 'releasing' FROM generate_series(1, $1) i`, n)
		exec(`INSERT INTO library_entries (user_id, work_id) SELECT u, id FROM works, unnest($1::uuid[]) u`, users)
		exec(`INSERT INTO source_series (work_id, source_id, key, title, state, origin) SELECT id, 'p:1', id::text, 'S', 'attached', 'manual' FROM works`)
		exec(`INSERT INTO chapters (work_id, number) SELECT id, n FROM works, generate_series(1, 100) n`)
		exec(`INSERT INTO source_chapters (source_series_id, key, name, number, uploaded_at, chapter_id)
			SELECT s.id, c.number::text, 'C', c.number, now() - interval '30 days', c.id FROM chapters c JOIN source_series s ON s.work_id = c.work_id`)
		exec(`UPDATE chapters SET preferred_variant_id = v.id FROM source_chapters v WHERE v.chapter_id = chapters.id`)
		// Half of the works are read to the end, by both.
		exec(`INSERT INTO progress (user_id, chapter_id, work_id, completed) SELECT u, c.id, c.work_id, true
			FROM chapters c JOIN works w ON w.id = c.work_id, unnest($1::uuid[]) u WHERE right(w.sort_title, 1)::int < 5`, users)
		exec(`VACUUM ANALYZE`)

		s := &Service{st: st, now: time.Now, counting: make(chan struct{}, maxCounting)}
		for source, want := range map[string]int{
			"!(unread == 0 && started)":                           n / 2,
			"lower(title) contains \"work\" && started":           n / 2,
			"unread > 0 && !released_within(1)":                   n / 2,
			"downloaded == 0 && unread > 0 && !updated_within(3)": n / 2,
		} {
			e, err := expression.Compile(source)
			if err != nil {
				t.Fatal(err)
			}
			var took []time.Duration
			for range 10 {
				begin := time.Now()
				got, err := s.Matches(ctx, Viewer{UserID: users[0], Admin: true}, e)
				took = append(took, time.Since(begin).Round(time.Millisecond))
				if err != nil || len(got) != want {
					t.Fatalf("%s: %d works, %v", source, len(got), err)
				}
			}
			t.Logf("%d works with 100 chapters, %s: %v", n, source, took)
			if m := slices.Max(took); m > 20*time.Second {
				t.Errorf("%s: %d works took %v", source, n, m)
			}
		}
	}
}
