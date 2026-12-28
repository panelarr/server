// SPDX-License-Identifier: GPL-3.0-or-later

package joins

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/panelarr/server/internal/chapters"
	"github.com/panelarr/server/internal/events"
	"github.com/panelarr/server/internal/queue"
	"github.com/panelarr/server/internal/reader"
	"github.com/panelarr/server/internal/store"
	"github.com/panelarr/server/internal/store/db"
	"github.com/panelarr/server/internal/store/storetest"
)

// fixture is a database with two users, three sources and two works of one
// entry: K stays, J is joined into it.
type fixture struct {
	t    *testing.T
	st   *store.Store
	q    *queue.Queue
	chs  *chapters.Service
	svc  *Service
	K, J uuid.UUID
	A, B uuid.UUID // users
	// downloads counts what "download new chapters" was asked for.
	downloads int
}

func day(n int) time.Time { return time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC).AddDate(0, 0, n) }

// bothSides runs a test for a joined work with an entry and for one without:
// what a join does doesn't depend on it.
func bothSides(t *testing.T, test func(t *testing.T, side string)) {
	t.Parallel()
	for _, side := range []string{"matched", "unmatched"} {
		t.Run(side, func(t *testing.T) { test(t, side) })
	}
}

func newFixtureOf(t *testing.T, side string) *fixture {
	t.Helper()
	f := newFixture(t)
	if side == "unmatched" {
		f.unmatch(f.J)
	}
	return f
}

// unmatch makes a work one that was added without an entry.
func (f *fixture) unmatch(work uuid.UUID) {
	f.t.Helper()
	f.exec(`UPDATE works SET meta_entry_id = NULL WHERE id = $1`, work)
	f.exec(`INSERT INTO work_source_details (work_id, source_id, key, title) SELECT id, 's2', 'j', title FROM works WHERE id = $1`, work)
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	st := storetest.New(t)
	hub := events.NewHub()
	q := queue.New(st, hub, nil, nil, nil)
	f := &fixture{t: t, st: st, q: q, chs: chapters.NewService(st, nil, q, nil, hub, nil)}
	f.chs.OnNewChapters(func(context.Context, uuid.UUID, []uuid.UUID) { f.downloads++ })
	f.svc = NewService(st, f.chs, hub, func(context.Context) bool { return false }, nil)
	f.exec(`INSERT INTO plugins (id, url) VALUES ('p', 'x')`)
	for _, s := range []string{"s1", "s2", "s3"} {
		f.exec(`INSERT INTO sources (id, plugin_id, source_id, name) VALUES ($1, 'p', $1, $1)`, s)
	}
	f.exec(`INSERT INTO storages (id, name, kind, is_default) VALUES ('local', 'Local', 'local', true)`)
	f.A, f.B = f.user("alice"), f.user("robert")
	f.K, f.J = f.work("ek", "Kept"), f.work("ej", "Joined")
	return f
}

func (f *fixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.st.Pool.Exec(context.Background(), sql, args...); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
}

func one[T any](f *fixture, sql string, args ...any) T {
	f.t.Helper()
	var v T
	if err := f.st.Pool.QueryRow(context.Background(), sql, args...).Scan(&v); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
	return v
}

func (f *fixture) user(name string) uuid.UUID {
	return one[uuid.UUID](f, `INSERT INTO users (username, password_hash, role, content_rating_ceiling, all_sources)
		VALUES ($1, 'x', 'user', 'pornographic', true) RETURNING id`, name)
}

func (f *fixture) work(entry, title string) uuid.UUID {
	return one[uuid.UUID](f, `INSERT INTO works (meta_entry_id, title, sort_title) VALUES ($1, $2, lower($2)) RETURNING id`, entry, title)
}

// series attaches a series with one copy per chapter number and rebuilds the
// chapters, as a check does.
func (f *fixture) series(work uuid.UUID, source, key, state, origin string, numbers ...float64) uuid.UUID {
	id := one[uuid.UUID](f, `INSERT INTO source_series (work_id, source_id, key, title, state, origin, listed_at, checked_at)
		VALUES ($1, $2, $3, $3, $4, $5, now(), now()) RETURNING id`, work, source, key, state, origin)
	for i, n := range numbers {
		f.exec(`INSERT INTO source_chapters (source_series_id, key, name, number, position) VALUES ($1, $2, $3, $4, $5)`,
			id, fmt.Sprint(n), fmt.Sprintf("Chapter %v", n), n, i)
	}
	f.unify(work)
	return id
}

// extra adds an unnumbered chapter to a series.
func (f *fixture) extra(series uuid.UUID, key string) uuid.UUID {
	work := one[uuid.UUID](f, `INSERT INTO source_chapters (source_series_id, key, name) VALUES ($1, $2, $2)
		RETURNING (SELECT work_id FROM source_series WHERE id = $1)`, series, key)
	f.unify(work)
	return one[uuid.UUID](f, `SELECT chapter_id FROM source_chapters WHERE source_series_id = $1 AND key = $2`, series, key)
}

func (f *fixture) unify(work uuid.UUID) {
	f.t.Helper()
	if _, err := f.chs.Unify(context.Background(), work); err != nil {
		f.t.Fatal(err)
	}
	f.downloads = 0
}

func (f *fixture) chapter(work uuid.UUID, n float64) uuid.UUID {
	f.t.Helper()
	return one[uuid.UUID](f, `SELECT id FROM chapters WHERE work_id = $1 AND number = $2`, work, n)
}

func (f *fixture) follow(user, work uuid.UUID, added, seen time.Time) {
	f.exec(`INSERT INTO library_entries (user_id, work_id, added_at, seen_at) VALUES ($1, $2, $3, $4)`, user, work, added, seen)
}

func (f *fixture) read(user, work uuid.UUID, n float64, page int, pages any, done bool, at time.Time) {
	f.t.Helper()
	f.exec(`INSERT INTO progress (user_id, chapter_id, work_id, page, pages, completed, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		user, f.chapter(work, n), work, page, pages, done, at)
}

func (f *fixture) file(chapter uuid.UUID, key string) uuid.UUID {
	return one[uuid.UUID](f, `INSERT INTO chapter_files (chapter_id, storage_id, key, pages, bytes, sha256) VALUES ($1, 'local', $2, 3, 9, 'x') RETURNING id`, chapter, key)
}

func (f *fixture) work1(id uuid.UUID) db.Work {
	f.t.Helper()
	w, err := f.st.GetWork(context.Background(), id)
	if err != nil {
		f.t.Fatal(err)
	}
	return w
}

func (f *fixture) found() uuid.UUID {
	f.t.Helper()
	j, err := f.svc.Found(context.Background(), f.work1(f.K), f.work1(f.J))
	if err != nil {
		f.t.Fatal(err)
	}
	return j.ID
}

func (f *fixture) join(force bool) uuid.UUID {
	f.t.Helper()
	id := f.found()
	if err := f.svc.Join(context.Background(), id, force); err != nil {
		f.t.Fatal(err)
	}
	return id
}

// continueAt is the number of the chapter "Continue" opens, -1 for none.
func (f *fixture) continueAt(user, work uuid.UUID) float64 {
	f.t.Helper()
	ctx := context.Background()
	rd := reader.NewService(f.st, nil, nil, f.chs, nil, events.NewHub(), nil)
	st, err := rd.LibraryStats(ctx, user, []uuid.UUID{work})
	if err != nil {
		f.t.Fatal(err)
	}
	id := st[work].Continue
	if id == nil {
		return -1
	}
	return one[float64](f, `SELECT coalesce(number, 1e6) FROM chapters WHERE id = $1`, *id)
}

// progress is a user's reading of a work, for comparing.
func (f *fixture) progress(user, work uuid.UUID) string {
	return one[string](f, `SELECT coalesce(string_agg(c.number || ':' || p.page || '/' || coalesce(p.pages::text, '-') || CASE WHEN p.completed THEN ' read' ELSE '' END
		|| ' ' || to_char(p.updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD'), ', ' ORDER BY c.number), '')
		FROM progress p JOIN chapters c ON c.id = p.chapter_id AND c.work_id = p.work_id WHERE p.user_id = $1 AND p.work_id = $2`, user, work)
}

func (f *fixture) want(what, got, want string) {
	f.t.Helper()
	if got != want {
		f.t.Errorf("%s:\n got %s\nwant %s", what, got, want)
	}
}

// dump is everything in the database but the pair's own bookkeeping, to see
// that nothing changed.
func (f *fixture) dump() string {
	f.t.Helper()
	ctx := context.Background()
	rows, _ := f.st.Pool.Query(ctx, `SELECT tablename FROM pg_tables WHERE schemaname = 'public' AND tablename NOT IN ('goose_db_version', 'work_joins')`)
	tables, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		f.t.Fatal(err)
	}
	sort.Strings(tables)
	var out strings.Builder
	for _, t := range tables {
		fmt.Fprintln(&out, t, one[string](f, fmt.Sprintf(`SELECT coalesce(string_agg(x::text, E'\n' ORDER BY x::text), '') FROM %s x`, t)))
	}
	return out.String()
}
