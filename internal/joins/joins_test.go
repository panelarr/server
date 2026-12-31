// SPDX-License-Identifier: GPL-3.0-or-later

package joins

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/panelarr/server/internal/store/db"
)

// TestEveryReferenceIsHandled fails when a table starts to refer to works,
// chapters, series or copies: decide what a join does with it, write it down
// in docs/joining.md, and add it here.
func TestEveryReferenceIsHandled(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	rows, _ := f.st.Pool.Query(context.Background(), `SELECT c.conrelid::regclass || '.' || a.attname || ' > ' || c.confrelid::regclass
		FROM pg_constraint c JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = c.conkey[1]
		WHERE c.contype = 'f' AND c.confrelid::regclass::text IN ('works', 'chapters', 'source_series', 'source_chapters') ORDER BY 1`)
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"bookmarks.chapter_id > chapters", "bookmarks.work_id > works",
		"chapter_aliases.chapter_id > chapters",
		"chapter_files.chapter_id > chapters", "chapter_files.from_variant_id > source_chapters",
		"chapters.pinned_variant_id > source_chapters", "chapters.preferred_variant_id > source_chapters", "chapters.work_id > works",
		"continue_points.chapter_id > chapters", "continue_points.work_id > works",
		"copy_aliases.copy_id > source_chapters",
		"history_hidden.work_id > works", "import_items.work_id > works", "join_known_chapters.chapter_id > chapters", "library_entries.work_id > works",
		"progress.chapter_id > chapters", "progress.work_id > works",
		"source_chapters.chapter_id > chapters", "source_chapters.source_series_id > source_series",
		"source_series.work_id > works", "update_run_items.series_id > source_series", "work_aliases.work_id > works",
		"work_entry_matches.work_id > works", "work_entry_requests.work_id > works", "work_entry_suggestions.work_id > works", "work_source_details.work_id > works", "work_source_matches.work_id > works",
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("references\n got %s\nwant %s", strings.Join(got, "\n     "), strings.Join(want, "\n     "))
	}
}

// TestProgressRules has one chapter per rule: what each side has, and what is
// left. Alice read both works, Robert only the joined one.
func TestProgressRules(t *testing.T) { bothSides(t, testProgressRules) }

func testProgressRules(t *testing.T, side string) {
	t.Parallel()
	f := newFixtureOf(t, side)
	f.series(f.K, "s1", "k", "attached", "auto", 1, 2, 3, 4, 5, 6, 7, 8)
	f.series(f.J, "s2", "j", "attached", "auto", 1, 2, 3, 4, 5, 6, 7, 8, 9)
	epoch := time.Unix(0, 0).UTC()
	type r struct {
		page  int
		pages any
		done  bool
		at    time.Time
	}
	both := []struct{ k, j *r }{
		{&r{19, 20, true, day(1)}, &r{3, 20, false, day(5)}},   // 1: read stays read, the newer page and date
		{&r{3, 20, false, day(5)}, &r{19, 20, true, day(1)}},   // 2: the same the other way round
		{&r{12, 20, false, day(1)}, &r{4, 20, false, day(5)}},  // 3: unfinished on both: the further page, the later date
		{&r{12, 60, false, day(1)}, &r{10, 20, false, day(2)}}, // 4: further by share: copies have other page counts
		{&r{7, nil, false, day(3)}, &r{9, 20, false, day(2)}},  // 5: without a count the higher page
		{&r{0, nil, true, epoch}, &r{2, 20, false, day(2)}},    // 6: undated loses against a date
		{nil, &r{5, 20, false, day(4)}},                        // 7
		{&r{5, 20, false, day(4)}, nil},                        // 8
		{nil, &r{19, 20, true, day(4)}},                        // 9: only the joined work has the chapter
	}
	for i, c := range both {
		if c.k != nil {
			f.read(f.A, f.K, float64(i+1), c.k.page, c.k.pages, c.k.done, c.k.at)
		}
		if c.j != nil {
			f.read(f.A, f.J, float64(i+1), c.j.page, c.j.pages, c.j.done, c.j.at)
			f.read(f.B, f.J, float64(i+1), c.j.page, c.j.pages, c.j.done, c.j.at)
		}
	}
	bob := f.progress(f.B, f.J)
	f.join(false)
	f.want("alice", f.progress(f.A, f.K), "1:3/20 read 2026-01-06, 2:3/20 read 2026-01-06, 3:12/20 2026-01-06, 4:10/20 2026-01-03, "+
		"5:9/20 2026-01-04, 6:2/20 read 2026-01-03, 7:5/20 2026-01-05, 8:5/20 2026-01-05, 9:19/20 read 2026-01-05")
	f.want("robert keeps his as it was", f.progress(f.B, f.K), bob)
}

func TestContinueNeverMovesBack(t *testing.T) { bothSides(t, testContinueNeverMovesBack) }

func testContinueNeverMovesBack(t *testing.T, side string) {
	t.Parallel()
	for _, c := range []struct {
		name string
		set  func(f *fixture)
		want float64
	}{
		{"the newest reading is further", func(f *fixture) {
			f.read(f.A, f.K, 3, 9, 10, true, day(1))
			f.read(f.A, f.J, 7, 9, 10, true, day(2))
		}, 8},
		{"the newest reading is behind", func(f *fixture) {
			f.read(f.A, f.K, 7, 9, 10, true, day(1))
			f.read(f.A, f.J, 2, 4, 10, false, day(2))
		}, 8},
		{"behind, on the kept side", func(f *fixture) {
			f.read(f.A, f.K, 2, 4, 10, false, day(2))
			f.read(f.A, f.J, 7, 3, 10, false, day(1))
		}, 7},
		{"everything read on one side", func(f *fixture) {
			f.read(f.A, f.K, 10, 9, 10, true, day(1))
			f.read(f.A, f.J, 1, 9, 10, true, day(2))
		}, -1},
		{"a point of an earlier join", func(f *fixture) {
			f.read(f.A, f.J, 8, 9, 10, true, day(1))
			f.read(f.A, f.J, 2, 9, 10, true, day(2))
			f.exec(`INSERT INTO continue_points (user_id, work_id, chapter_id, set_at) VALUES ($1, $2, $3, $4)`, f.A, f.J, f.chapter(f.J, 8), day(3))
			f.read(f.A, f.K, 4, 9, 10, true, day(4))
		}, 9},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newFixtureOf(t, side)
			f.series(f.K, "s1", "k", "attached", "auto", 1, 2, 3, 4, 5, 6, 7, 8, 9, 10)
			f.series(f.J, "s2", "j", "attached", "auto", 1, 2, 3, 4, 5, 6, 7, 8, 9, 10)
			c.set(f)
			f.join(false)
			if got := f.continueAt(f.A, f.K); got != c.want {
				t.Errorf("continue at %v, want %v", got, c.want)
			}
			// Reading something afterwards decides again.
			if _, err := f.st.UpsertProgress(context.Background(), db.UpsertProgressParams{
				UserID: f.A, ChapterID: f.chapter(f.K, 5), WorkID: f.K, Page: 1}); err != nil {
				t.Fatal(err)
			}
			if got := f.continueAt(f.A, f.K); got != 5 {
				t.Errorf("after reading 5: continue at %v", got)
			}
		})
	}
}

// TestLibraryRules: the entry, its dates and switches, hidden history,
// bookmarks and reader settings of two users.
func TestLibraryRules(t *testing.T) { bothSides(t, testLibraryRules) }

func testLibraryRules(t *testing.T, side string) {
	t.Parallel()
	f := newFixtureOf(t, side)
	f.series(f.K, "s1", "k", "attached", "auto", 1, 2)
	f.series(f.J, "s2", "j", "attached", "auto", 2, 3)
	f.exec(`UPDATE chapters SET created_at = $1`, day(0))
	f.follow(f.A, f.K, day(5), day(6))
	f.follow(f.A, f.J, day(2), day(9))
	f.exec(`UPDATE library_entries SET auto_download = true WHERE work_id = $1`, f.J)
	f.follow(f.B, f.J, day(3), day(3))
	for _, h := range []struct {
		u, w uuid.UUID
		at   time.Time
	}{{f.A, f.K, day(4)}, {f.A, f.J, day(7)}, {f.B, f.J, day(1)}} {
		f.exec(`INSERT INTO history_hidden (user_id, work_id, before) VALUES ($1, $2, $3)`, h.u, h.w, h.at)
	}
	bookmark := func(u, w uuid.UUID, n float64, at time.Time) {
		f.exec(`INSERT INTO bookmarks (user_id, chapter_id, work_id, created_at) VALUES ($1, $2, $3, $4)`, u, f.chapter(w, n), w, at)
	}
	bookmark(f.A, f.K, 1, day(1))
	bookmark(f.A, f.K, 2, day(3))
	bookmark(f.A, f.J, 2, day(2))
	bookmark(f.B, f.J, 2, day(8))
	bookmark(f.B, f.J, 3, day(8))
	set := func(u, w uuid.UUID, v string, at time.Time) {
		f.exec(`INSERT INTO reader_settings (user_id, scope, settings, updated_at) VALUES ($1, 'work:' || $2::uuid, jsonb_build_object('mode', $3::text), $4)`, u, w, v, at)
	}
	set(f.A, f.K, "old", day(1))
	set(f.A, f.J, "new", day(2))
	set(f.B, f.J, "only", day(1))
	f.join(false)

	list := func(sql string) string {
		return one[string](f, `SELECT coalesce(string_agg(x, ', ' ORDER BY x), '') FROM (`+sql+`) t(x)`)
	}
	d := func(col string) string { return `to_char(` + col + ` AT TIME ZONE 'UTC', 'DD')` }
	f.want("entries", list(`SELECT username || ' ' || `+d("added_at")+` || ' ' || `+d("seen_at")+` || ' ' || auto_download FROM library_entries JOIN users ON users.id = user_id`),
		"alice 03 07 true, robert 04 04 false")
	f.want("hidden", list(`SELECT username || ' ' || `+d("before")+` FROM history_hidden JOIN users ON users.id = user_id`), "alice 08, robert 02")
	f.want("bookmarks", list(`SELECT username || ' ' || number || ' ' || `+d("b.created_at")+` FROM bookmarks b JOIN users ON users.id = user_id JOIN chapters c ON c.id = chapter_id AND c.work_id = b.work_id`),
		"alice 1 02, alice 2 03, robert 2 09, robert 3 09")
	f.want("settings", list(`SELECT username || ' ' || (settings->>'mode') || ' ' || (scope = 'work:' || '`+f.K.String()+`') FROM reader_settings JOIN users ON users.id = user_id`),
		"alice new true, robert only true")
}

// TestNothingIsNews: chapters one side had are no "new" badge and no update
// for somebody who followed the other, and those they had stay; nothing is
// downloaded.
func TestNothingIsNews(t *testing.T) { bothSides(t, testNothingIsNews) }

func testNothingIsNews(t *testing.T, side string) {
	t.Parallel()
	f := newFixtureOf(t, side)
	f.series(f.K, "s1", "k", "attached", "auto", 1, 2, 3)
	f.series(f.J, "s2", "j", "attached", "auto", 1, 2, 3, 4, 5)
	set := func(w uuid.UUID, n float64, created time.Time, appeared any) {
		f.exec(`UPDATE chapters SET created_at = $2, appeared_at = $3 WHERE id = $1`, f.chapter(w, n), created, appeared)
	}
	for _, n := range []float64{1, 2, 3} {
		set(f.K, n, day(0), nil)
		set(f.J, n, day(0), nil)
	}
	set(f.K, 3, day(20), day(20)) // new to Alice
	set(f.J, 4, day(10), day(10)) // Alice never had it; Robert knows it
	set(f.J, 5, day(12), day(12)) // new to Robert
	set(f.J, 2, day(11), day(11)) // Alice had it from the start
	f.follow(f.A, f.K, day(1), day(5))
	f.follow(f.B, f.J, day(1), day(10))
	f.exec(`UPDATE library_entries SET auto_download = true`)
	news := func(u, w uuid.UUID) string {
		counts, err := f.st.NewChaptersForUser(context.Background(), db.NewChaptersForUserParams{UserID: u, WorkIds: []uuid.UUID{w}})
		if err != nil {
			t.Fatal(err)
		}
		list, err := f.chs.List(context.Background(), w, u)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, c := range list {
			if c.New {
				out = append(out, fmt.Sprint(*c.Number))
			}
		}
		if len(counts) > 0 && int(counts[0].New) != len(out) || len(counts) == 0 && len(out) > 0 {
			t.Errorf("%v counted, %v marked", counts, out)
		}
		return strings.Join(out, ",")
	}
	feed := func(u, w uuid.UUID) string {
		rows, err := f.st.Updates(context.Background(), db.UpdatesParams{UserID: u, WorkIds: []uuid.UUID{w}, Lim: 50})
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range rows {
			out = append(out, fmt.Sprint(*r.Chapter.Number))
		}
		return strings.Join(out, ",")
	}
	f.want("alice before", news(f.A, f.K)+" "+feed(f.A, f.K), "3 3")
	f.want("robert before", news(f.B, f.J)+" "+feed(f.B, f.J), "2,5 5,2,4")
	f.join(false)
	// The joined work had 3 all along, so it is no longer new; the update stays.
	f.want("alice", news(f.A, f.K)+" "+feed(f.A, f.K), " 3")
	// 2 was there from the start on the kept side and 3 was known to nobody
	// but Alice: neither may show up for Robert, so what was before 3 is seen.
	if got := feed(f.B, f.K); strings.Contains(got, "3") {
		t.Errorf("robert gets an update he didn't have: %s", got)
	}
	if got := news(f.B, f.K); strings.Contains(got, "3") {
		t.Errorf("robert gets a badge he didn't have: %s", got)
	}
	if f.downloads != 0 {
		t.Errorf("the join asked for %d downloads", f.downloads)
	}
}

// TestNewsStays: what a follower had as new, or in their feed, stays so when
// the other work has newer chapters they never had; a chapter the rebuild
// after the join makes is no news either.
func TestNewsStays(t *testing.T) { bothSides(t, testNewsStays) }

func testNewsStays(t *testing.T, side string) {
	t.Parallel()
	f := newFixtureOf(t, side)
	f.series(f.K, "s1", "k", "attached", "auto", 1, 2, 5)
	js := f.series(f.J, "s2", "j", "attached", "auto", 1, 2, 3)
	f.exec(`UPDATE chapters SET created_at = $1`, day(0))
	for _, c := range []struct {
		id  uuid.UUID
		day int
	}{{f.chapter(f.K, 5), 8}, {f.chapter(f.J, 3), 30}} {
		f.exec(`UPDATE chapters SET created_at = $2, appeared_at = $2 WHERE id = $1`, c.id, day(c.day))
	}
	// A copy no chapter was made of yet.
	f.exec(`INSERT INTO source_chapters (source_series_id, key, name, number, position) VALUES ($1, '4', 'Chapter 4', 4, 3)`, js)
	f.follow(f.A, f.K, day(1), day(5))
	f.join(false)

	list, err := f.chs.List(context.Background(), f.K, f.A)
	if err != nil {
		t.Fatal(err)
	}
	var badges []string
	for _, c := range list {
		if c.New {
			badges = append(badges, fmt.Sprint(*c.Number))
		}
	}
	f.want("badges", strings.Join(badges, ","), "5")
	f.want("counted", one[string](f, `SELECT count(*)::text FROM chapters c JOIN library_entries l ON l.work_id = c.work_id
		WHERE l.user_id = $1 AND c.created_at > l.seen_at AND NOT EXISTS (SELECT 1 FROM join_known_chapters k
		WHERE k.user_id = l.user_id AND k.chapter_id = c.id AND k.not_new)`, f.A), "1")
	rows, err := f.st.Updates(context.Background(), db.UpdatesParams{UserID: f.A, WorkIds: []uuid.UUID{f.K}, Lim: 50})
	if err != nil {
		t.Fatal(err)
	}
	var feed []string
	for _, r := range rows {
		feed = append(feed, fmt.Sprintf("%v new=%v", *r.Chapter.Number, r.New))
	}
	f.want("feed", strings.Join(feed, ","), "5 new=true")
	if n := one[int](f, `SELECT count(*) FROM chapters WHERE work_id = $1`, f.K); n != 5 {
		t.Errorf("%d chapters", n)
	}
}

// TestSourcesAndCopies: what happens with series, chapters and copies both
// have, and the choices made by hand.
func TestSourcesAndCopies(t *testing.T) { bothSides(t, testSourcesAndCopies) }

func testSourcesAndCopies(t *testing.T, side string) {
	t.Parallel()
	f := newFixtureOf(t, side)
	ctx := context.Background()
	ks := f.series(f.K, "s1", "same", "attached", "auto", 1, 2)
	js := f.series(f.J, "s1", "same", "attached", "manual", 1, 2, 3)
	f.exec(`UPDATE source_series SET priority = 7 WHERE id = $1`, js)
	only := f.series(f.J, "s2", "other", "attached", "auto", 2, 4)
	f.series(f.J, "s3", "maybe", "candidate", "auto")
	f.series(f.K, "s3", "maybe", "rejected", "manual")
	kx, jx, moved := f.extra(ks, "Special"), f.extra(js, "Special"), f.extra(js, "Omake")
	f.exec(`INSERT INTO work_source_matches (work_id, source_id, status) VALUES ($1, 's1', 'matched'), ($1, 's2', 'no_match'), ($2, 's2', 'matched'), ($2, 's3', 'candidates')`, f.K, f.J)
	// Somebody pinned the second copy of the joined work's chapter 2.
	pin := one[uuid.UUID](f, `SELECT id FROM source_chapters WHERE source_series_id = $1 AND number = 2`, only)
	f.exec(`UPDATE chapters SET pinned_variant_id = $2 WHERE id = $1`, f.chapter(f.J, 2), pin)
	oldCopy := one[uuid.UUID](f, `SELECT id FROM source_chapters WHERE source_series_id = $1 AND number = 1`, js)
	old2, id4 := f.chapter(f.J, 2), f.chapter(f.J, 4)
	f.join(false)

	f.want("series", one[string](f, `SELECT string_agg(source_id || ' ' || key || ' ' || state || ' ' || origin || ' ' || priority, ', ' ORDER BY source_id) FROM source_series WHERE work_id = $1`, f.K),
		"s1 same attached manual 7, s2 other attached auto 0, s3 maybe rejected manual 0")
	f.want("chapters", one[string](f, `SELECT string_agg(coalesce(number::text, (extra_key = 'v:' || preferred_variant_id)::text || ' ' || title), ', ' ORDER BY number, title) FROM chapters WHERE work_id = $1 AND available`, f.K),
		"1, 2, 3, 4, true Omake, true Special")
	f.want("matches", one[string](f, `SELECT string_agg(source_id || ' ' || status, ', ' ORDER BY source_id) FROM work_source_matches WHERE work_id = $1`, f.K),
		"s1 matched, s2 matched, s3 candidates")
	if got := one[uuid.UUID](f, `SELECT pinned_variant_id FROM chapters WHERE id = $1`, f.chapter(f.K, 2)); got != pin {
		t.Errorf("the pin is gone")
	}
	if f.chapter(f.K, 4) != id4 || one[uuid.UUID](f, `SELECT work_id FROM chapters WHERE id = $1`, moved) != f.K {
		t.Error("a chapter that only moved has another ID")
	}
	for old, want := range map[uuid.UUID]uuid.UUID{jx: kx, old2: f.chapter(f.K, 2)} {
		if got, err := f.st.ResolveChapter(ctx, old); err != nil || got != want {
			t.Errorf("old chapter ID: %v %v", got, err)
		}
	}
	if got, err := f.st.ResolveCopies(ctx, []uuid.UUID{oldCopy}); err != nil || len(got) != 1 {
		t.Errorf("old copy ID: %v %v", got, err)
	}
	if got, err := f.st.ResolveWork(ctx, f.J); err != nil || got != f.K {
		t.Errorf("old work ID: %v %v", got, err)
	}
	// Building the chapters again finds everything in place.
	before := one[string](f, `SELECT string_agg(id::text, ',' ORDER BY id) FROM chapters WHERE available`)
	f.unify(f.K)
	f.want("rebuilt", one[string](f, `SELECT string_agg(id::text, ',' ORDER BY id) FROM chapters WHERE available`), before)
}

// TestHeld: what a pair is left apart for, and joining it all the same.
func TestHeld(t *testing.T) { bothSides(t, testHeld) }

func testHeld(t *testing.T, side string) {
	t.Parallel()
	for _, c := range []struct {
		name, reason string
		set          func(f *fixture)
		// attached is what is attached on s1 once forced.
		attached string
	}{
		{"two series of one source", ReasonDifferentSeries, func(f *fixture) {
			f.series(f.K, "s1", "season-1", "attached", "auto", 1, 2)
			f.series(f.J, "s1", "season-2", "attached", "auto", 1, 2, 3)
		}, "season-1"},
		{"the other one by hand", ReasonDifferentSeries, func(f *fixture) {
			f.series(f.K, "s1", "season-1", "attached", "auto", 1, 2)
			f.series(f.J, "s1", "season-2", "attached", "url", 1, 2, 3)
		}, "season-2"},
		{"rejected there", ReasonRejectedSeries, func(f *fixture) {
			f.series(f.K, "s1", "x", "rejected", "manual")
			f.series(f.J, "s1", "x", "attached", "auto", 1)
		}, "x"},
		{"a source they may not use", ReasonHidesWork, func(f *fixture) {
			f.series(f.K, "s1", "x", "attached", "auto", 1)
			f.exec(`UPDATE users SET all_sources = false WHERE id = $1`, f.B)
			f.follow(f.B, f.J, day(1), day(1))
		}, "x"},
		{"a rating above what they may see", ReasonHidesWork, func(f *fixture) {
			f.series(f.K, "s1", "x", "attached", "auto", 1)
			f.exec(`UPDATE works SET content_rating = CASE WHEN id = $1 THEN 'erotic' ELSE 'safe' END`, f.K)
			f.exec(`UPDATE users SET content_rating_ceiling = 'suggestive' WHERE id = $1`, f.B)
			f.follow(f.B, f.J, day(1), day(1))
		}, "x"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newFixtureOf(t, side)
			c.set(f)
			for _, w := range []uuid.UUID{f.K, f.J} {
				if one[int](f, `SELECT count(*) FROM chapters WHERE work_id = $1`, w) > 0 {
					f.read(f.A, w, 1, 9, 10, true, day(1))
				}
			}
			id, before := f.found(), f.dump()
			if got, err := f.svc.Check(ctx, id); err != nil || !slices.Equal(got, []string{c.reason}) {
				t.Fatalf("check: %v %v", got, err)
			}
			var held *HeldError
			if err := f.svc.Join(ctx, id, false); !errors.As(err, &held) || !slices.Equal(held.Reasons, []string{c.reason}) {
				t.Fatalf("join: %v", err)
			}
			if f.dump() != before {
				t.Fatal("leaving the pair apart changed something")
			}
			if err := f.svc.Join(ctx, id, true); err != nil {
				t.Fatal(err)
			}
			f.want("attached", one[string](f, `SELECT string_agg(key, ',') FROM source_series WHERE work_id = $1 AND state = 'attached'`, f.K), c.attached)
			if !one[bool](f, `SELECT forced FROM work_joins WHERE id = $1`, id) || f.progress(f.A, f.K) != "1:9/10 read 2026-01-02" {
				t.Error("not joined")
			}
		})
	}
}

// TestFilesStay: records move, a second file of a chapter becomes a spare.
func TestFilesStay(t *testing.T) { bothSides(t, testFilesStay) }

func testFilesStay(t *testing.T, side string) {
	t.Parallel()
	f := newFixtureOf(t, side)
	f.series(f.K, "s1", "k", "attached", "auto", 1, 2)
	f.series(f.J, "s2", "j", "attached", "auto", 1, 2, 3)
	f.file(f.chapter(f.K, 1), "Kept [k]/1.cbz")
	f.file(f.chapter(f.J, 1), "Joined [j]/1.cbz")
	f.file(f.chapter(f.J, 2), "Joined [j]/2.cbz")
	f.file(f.chapter(f.J, 3), "Joined [j]/3.cbz")
	f.join(false)
	files := func() string {
		return one[string](f, `SELECT string_agg(c.number || ' ' || key || CASE WHEN spare THEN ' spare' ELSE '' END, ', ' ORDER BY number, key DESC) FROM chapter_files JOIN chapters c ON c.id = chapter_id AND c.work_id = $1`, f.K)
	}
	f.want("files", files(), "1 Kept [k]/1.cbz, 1 Joined [j]/1.cbz spare, 2 Joined [j]/2.cbz, 3 Joined [j]/3.cbz")
	ch := f.chapter(f.K, 1)
	cur, err := f.st.GetChapterFile(context.Background(), ch)
	if err != nil || cur.Key != "Kept [k]/1.cbz" {
		t.Fatalf("%+v %v", cur, err)
	}
	if n, err := f.st.PromoteSpareFile(context.Background(), ch); err != nil || n != 0 {
		t.Fatalf("a spare took over while the file is there: %d %v", n, err)
	}
	f.exec(`DELETE FROM chapter_files WHERE id = $1`, cur.ID)
	if n, err := f.st.PromoteSpareFile(context.Background(), ch); err != nil || n != 1 {
		t.Fatalf("%d %v", n, err)
	}
	f.want("after deleting it", files(), "1 Joined [j]/1.cbz, 2 Joined [j]/2.cbz, 3 Joined [j]/3.cbz")
}

func (f *fixture) task(kind, key, state, payload string) uuid.UUID {
	return one[uuid.UUID](f, `INSERT INTO tasks (kind, dedupe_key, state, payload, created_by, lease_until) VALUES ($1, $2, $3, $4::jsonb, $5, now() + interval '1 hour') RETURNING id`, kind, key, state, payload, f.B)
}

// TestTasksFollow: waiting tasks work on what stays, once each.
func TestTasksFollow(t *testing.T) { bothSides(t, testTasksFollow) }

func testTasksFollow(t *testing.T, side string) {
	t.Parallel()
	f := newFixtureOf(t, side)
	ks := f.series(f.K, "s1", "same", "attached", "auto", 1, 2)
	js := f.series(f.J, "s1", "same", "attached", "auto", 1, 2, 3)
	f.exec(`DELETE FROM tasks`)
	c := func(w uuid.UUID, n float64) string { return f.chapter(w, n).String() }
	k1, k2, j1, j2, j3 := c(f.K, 1), c(f.K, 2), c(f.J, 1), c(f.J, 2), c(f.J, 3)
	dl := func(ch, state string) { f.task("download.chapter", "download:"+ch, state, `{"chapter_id":"`+ch+`"}`) }
	dl(k1, "queued")
	dl(j1, "queued") // the same chapter is queued there already
	dl(j2, "queued")
	dl(j3, "queued")
	dl(j2, "failed") // of an earlier attempt: still listed, still retryable
	f.task("match.work", "match:"+f.J.String(), "queued", `{"work_id":"`+f.J.String()+`","force":true}`)
	f.task("match.source", "match:"+f.J.String()+":s2", "queued", `{"work_id":"`+f.J.String()+`","source_id":"s2"}`)
	f.task("update.series", "update:"+js.String(), "queued", `{"series_id":"`+js.String()+`","source_id":"s1","first":true}`)
	f.task("import.place", "import.place."+f.J.String(), "queued", `{"work_id":"`+f.J.String()+`"}`)
	f.join(false)
	got := one[string](f, `SELECT string_agg(kind || ' ' || state || ' ' || dedupe_key || ' ' || coalesce(payload->>'chapter_id', payload->>'series_id', payload->>'work_id'), E'\n' ORDER BY kind, state, dedupe_key) FROM tasks`)
	names := strings.NewReplacer(k1, "k1", k2, "k2", j1, "j1", j3, "j3", f.K.String(), "K", f.J.String(), "J", ks.String(), "ks")
	want := []string{
		"download.chapter cancelled download:j1 j1", "download.chapter failed download:k2 k2",
		"download.chapter queued download:k1 k1", "download.chapter queued download:k2 k2", "download.chapter queued download:j3 j3",
		"import.place cancelled import.place.J J", "match.source queued match:K:s2 K", "match.work queued match:K K", "update.series queued update:ks ks",
	}
	lines := strings.Split(names.Replace(got), "\n")
	slices.Sort(lines)
	slices.Sort(want)
	f.want("tasks", strings.Join(lines, "\n"), strings.Join(want, "\n"))
}

// TestBusy: a join waits for whatever uses one of the works, and changes
// nothing until then.
func TestBusy(t *testing.T) { bothSides(t, testBusy) }

func testBusy(t *testing.T, side string) {
	t.Parallel()
	f := newFixtureOf(t, side)
	ctx := context.Background()
	js := f.series(f.J, "s1", "j", "attached", "auto", 1)
	f.series(f.K, "s2", "k", "attached", "auto", 1)
	ch := f.chapter(f.J, 1).String()
	f.file(f.chapter(f.J, 1), "x.cbz")
	f.exec(`DELETE FROM tasks`)
	id := f.found()
	busy := func(name string) {
		t.Helper()
		before := f.dump()
		if err := f.svc.Join(ctx, id, true); !errors.Is(err, ErrBusy) {
			t.Fatalf("%s: %v", name, err)
		}
		if f.dump() != before {
			t.Fatalf("%s: something changed", name)
		}
	}
	for _, c := range [][3]string{
		{"download.chapter", "download:" + ch, `{"chapter_id":"` + ch + `"}`},
		{"update.series", "update:" + js.String(), `{"series_id":"` + js.String() + `"}`},
		{"match.source", "match:" + f.K.String() + ":s3", `{"work_id":"` + f.K.String() + `"}`},
		{"import.place", "import.place." + f.J.String(), `{"work_id":"` + f.J.String() + `"}`},
		{"storage.move", "move:local", `{"from":"local"}`},
	} {
		task := f.task(c[0], c[1], "running", c[2])
		busy(c[0])
		f.exec(`DELETE FROM tasks WHERE id = $1`, task)
	}
	imp := one[uuid.UUID](f, `INSERT INTO imports (user_id, format, file_sha256, state) VALUES ($1, 'mihon_backup', 'x', 'applying') RETURNING id`, f.A)
	f.exec(`INSERT INTO import_items (import_id, idx, title, source_compat_id, series_key, chapters, entry_id) VALUES ($1, 0, 'x', 's', 'k', '[]', 'ek')`, imp)
	busy("an import that is about to add it")
	f.exec(`UPDATE imports SET state = 'done'`)
	// Somebody holds a lock on a chapter for longer than a join waits.
	tx, err := f.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM chapters WHERE id = $1 FOR KEY SHARE`, f.chapter(f.J, 1)); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	if err := f.svc.Join(ctx, id, true); !errors.Is(err, ErrBusy) || time.Since(began) > 2*time.Second {
		t.Fatalf("held chapter: %v after %v", err, time.Since(began))
	}
	_ = tx.Rollback(ctx)
	if err := f.svc.Join(ctx, id, false); err != nil {
		t.Fatal(err)
	}
	// Again: it is done.
	if err := f.svc.Join(ctx, id, false); err != nil {
		t.Fatal(err)
	}
}

// full gives both works something in every table.
func (f *fixture) full() {
	ks, js := f.series(f.K, "s1", "same", "attached", "auto", 1, 2, 3), f.series(f.J, "s1", "same", "attached", "import", 1, 2, 3, 4)
	f.series(f.J, "s2", "other", "attached", "auto", 2, 5)
	f.extra(ks, "Special")
	f.extra(js, "Special")
	for i, u := range []uuid.UUID{f.A, f.B} {
		f.follow(u, f.J, day(1), day(i))
		f.exec(`INSERT INTO history_hidden (user_id, work_id, before) VALUES ($1, $2, $3)`, u, f.J, day(1))
		f.exec(`INSERT INTO reader_settings (user_id, scope, settings) VALUES ($1, 'work:' || $2::uuid, '{}')`, u, f.J)
		for n := 1; n <= 5; n++ {
			f.read(u, f.J, float64(n), n, 20, n < 4, day(n))
			f.exec(`INSERT INTO bookmarks (user_id, chapter_id, work_id) VALUES ($1, $2, $3)`, u, f.chapter(f.J, float64(n)), f.J)
		}
		f.exec(`INSERT INTO continue_points (user_id, work_id, chapter_id, set_at) VALUES ($1, $2, $3, now())`, u, f.J, f.chapter(f.J, 5))
	}
	f.follow(f.A, f.K, day(3), day(3))
	f.read(f.A, f.K, 2, 19, 20, true, day(9))
	f.exec(`INSERT INTO work_source_matches (work_id, source_id, status) VALUES ($1, 's1', 'matched'), ($2, 's1', 'matched')`, f.K, f.J)
	for _, w := range []uuid.UUID{f.K, f.J} {
		for n := 1; n <= 3; n++ {
			f.file(f.chapter(w, float64(n)), fmt.Sprintf("%s/%d.cbz", w, n))
		}
	}
	imp := one[uuid.UUID](f, `INSERT INTO imports (user_id, format, file_sha256, state) VALUES ($1, 'mihon_backup', 'x', 'done') RETURNING id`, f.B)
	f.exec(`INSERT INTO import_items (import_id, idx, title, source_compat_id, series_key, chapters, work_id, entry_id, result, pending, pending_chapters)
		VALUES ($1, 0, 'x', 's', 'k', '[]', $2, 'ej', 'applied', 1, '[{"key":"9","number":9,"read":true}]')`, imp, f.J)
	f.exec(`DELETE FROM tasks`)
	f.task("match.work", "match:"+f.J.String(), "queued", `{"work_id":"`+f.J.String()+`"}`)
}

// TestInterrupted ends a join before each of its steps, and before the commit:
// nothing has changed, and the next attempt joins the works.
func TestInterrupted(t *testing.T) { bothSides(t, testInterrupted) }

func testInterrupted(t *testing.T, side string) {
	t.Parallel()
	f := newFixtureOf(t, side)
	ctx := context.Background()
	f.full()
	id, before := f.found(), f.dump()
	stopped := errors.New("stopped")
	for _, at := range []string{"record", "series", "chapters", "library", "settings", "tasks", "continue", "finish", "commit"} {
		reached := false
		f.svc.step = func(name string) error {
			if name == at {
				reached = true
				return stopped
			}
			return nil
		}
		if err := f.svc.Join(ctx, id, false); !errors.Is(err, stopped) || !reached {
			t.Fatalf("%s: %v (reached: %v)", at, err, reached)
		}
		if f.dump() != before {
			t.Fatalf("%s: something changed", at)
		}
	}
	f.svc.step = nil
	// The process ends right after the commit: the rest is done at the next
	// start.
	works := f.svc.chapters
	f.svc.chapters = failing{}
	if err := f.svc.Join(ctx, id, false); err != nil {
		t.Fatal(err)
	}
	if n := one[int](f, `SELECT count(*) FROM work_joins WHERE settled_at IS NULL`); n != 1 {
		t.Fatalf("%d joins to settle", n)
	}
	f.svc.chapters = works
	for range 2 {
		if err := f.svc.Settle(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if n := one[int](f, `SELECT count(*) FROM work_joins WHERE settled_at IS NULL`); n != 0 {
		t.Fatalf("%d joins to settle", n)
	}
	if n := one[int](f, `SELECT count(*) FROM import_items WHERE work_id = $1 AND entry_id = 'ek' AND pending = 1`, f.K); n != 1 {
		t.Error("the imported reading that waits is gone")
	}
	if n := one[int](f, `SELECT count(*) FROM chapter_files`); n != 6 {
		t.Errorf("%d files", n)
	}
	// The record has every kind of row the joined work had, and goes with
	// its user.
	details := ""
	if side == "unmatched" {
		details = "work_source_details "
	}
	f.want("recorded", one[string](f, `SELECT string_agg(DISTINCT table_name COLLATE "C", ' ' ORDER BY table_name COLLATE "C") FROM work_join_rows WHERE side = 'joined'`),
		"bookmarks chapter_files chapters chapters_moved continue_points history_hidden import_items library_entries progress reader_settings source_chapters source_series "+details+"work_source_matches works")
	f.exec(`DELETE FROM users WHERE id = $1`, f.B)
	if n := one[int](f, `SELECT count(*) FROM work_join_rows WHERE data::text LIKE '%' || $1::uuid || '%'`, f.B); n != 0 {
		t.Errorf("%d rows of a deleted user are left", n)
	}
}

type failing struct{}

func (failing) Rebuild(context.Context, uuid.UUID) error { return errors.New("stopped") }

// TestThreeWorks: joined one after the other, every old ID leads to the last.
func TestThreeWorks(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	third := f.work("e3", "Third")
	for i, w := range []uuid.UUID{f.K, f.J, third} {
		f.series(w, fmt.Sprintf("s%d", i+1), "x", "attached", "auto", 1, float64(i+2))
		f.read(f.A, w, 1, i, 20, i == 1, day(i))
	}
	olds := []uuid.UUID{f.chapter(f.J, 1), f.chapter(third, 1)}
	// third into J, then J into K.
	waiting, err := f.svc.Found(ctx, f.work1(f.J), f.work1(third))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.svc.Join(ctx, waiting.ID, false); err != nil {
		t.Fatal(err)
	}
	f.join(false)
	for _, w := range []uuid.UUID{f.J, third} {
		if got, err := f.st.ResolveWork(ctx, w); err != nil || got != f.K {
			t.Errorf("%v %v", got, err)
		}
	}
	for _, c := range olds {
		if got, err := f.st.ResolveChapter(ctx, c); err != nil || got != f.chapter(f.K, 1) {
			t.Errorf("%v %v", got, err)
		}
	}
	f.want("progress", f.progress(f.A, f.K), "1:2/20 read 2026-01-03")
	if n := one[int](f, `SELECT count(*) FROM chapters WHERE work_id = $1`, f.K); n != 4 {
		t.Errorf("%d chapters", n)
	}
	// A pair that waits follows its work when that is joined.
	more, last := f.work("e4", "Fourth"), f.work("e5", "Fifth")
	pair, err := f.svc.Found(ctx, f.work1(more), f.work1(last))
	if err != nil {
		t.Fatal(err)
	}
	other, err := f.svc.Found(ctx, f.work1(f.K), f.work1(more))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.svc.Join(ctx, other.ID, false); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.Join(ctx, pair.ID, false); err != nil {
		t.Fatal(err)
	}
	if got, err := f.st.ResolveWork(ctx, last); err != nil || got != f.K {
		t.Errorf("%v %v", got, err)
	}
}

// TestRandomLibraries joins made-up pairs and checks what must hold for each:
// nothing read becomes unread, no date is lost, "Continue" doesn't move back,
// every bookmark, file and chapter number is there.
func TestRandomLibraries(t *testing.T) { bothSides(t, testRandomLibraries) }

func testRandomLibraries(t *testing.T, side string) {
	t.Parallel()
	f := newFixtureOf(t, side)
	users := []uuid.UUID{f.A, f.B}
	for seed := range uint64(60) {
		r := rand.New(rand.NewPCG(seed, 1)) //nolint:gosec // a test's data
		f.K, f.J = f.work(fmt.Sprint("k", seed), "K"), f.work(fmt.Sprint("j", seed), "J")
		numbers := func() (out []float64) {
			for n := 1; n <= 12; n++ {
				if r.IntN(4) > 0 {
					out = append(out, float64(n))
				}
			}
			return append(out, 12.5)
		}
		key := []string{"same", "other"}[r.IntN(2)]
		for _, w := range []uuid.UUID{f.K, f.J} {
			source, k := "s1", "same"
			if w == f.J && key == "other" {
				source, k = "s2", key
			}
			s := f.series(w, source, k+fmt.Sprint(seed), "attached", "auto", numbers()...)
			for i := range r.IntN(3) {
				f.extra(s, fmt.Sprint("Extra ", i))
			}
			// Some chapters are no longer listed.
			f.exec(`UPDATE source_chapters SET present = false WHERE source_series_id = $1 AND position % 5 = $2`, s, r.IntN(8))
			f.unify(w)
			for _, u := range users {
				if r.IntN(3) == 0 {
					continue
				}
				f.follow(u, w, day(r.IntN(30)), day(r.IntN(30)))
				f.exec(`INSERT INTO progress (user_id, chapter_id, work_id, page, pages, completed, updated_at)
					SELECT $1, id, $2, (random() * 19)::int, 20, random() < 0.7, CASE WHEN random() < 0.1 THEN 'epoch' ELSE timestamptz '2026-01-01' + random() * interval '60 days' END
					FROM chapters WHERE work_id = $2 AND random() < $3`, u, w, r.Float64())
				f.exec(`INSERT INTO bookmarks (user_id, chapter_id, work_id) SELECT $1, id, $2 FROM chapters WHERE work_id = $2 AND random() < 0.3`, u, w)
			}
			f.exec(`INSERT INTO chapter_files (chapter_id, storage_id, key, pages, bytes, sha256) SELECT id, 'local', id::text, 1, 1, 'x' FROM chapters WHERE work_id = $1 AND random() < 0.5`, w)
		}
		f.exec(`DELETE FROM tasks`)
		type state struct{ read, dates, bookmarks string }
		look := func(works ...uuid.UUID) (out map[uuid.UUID]state) {
			out = map[uuid.UUID]state{}
			name := `coalesce(c.number::text, c.title)`
			for _, u := range users {
				out[u] = state{
					one[string](f, `SELECT coalesce(string_agg(DISTINCT `+name+`, ',' ORDER BY `+name+`), '') FROM progress p JOIN chapters c ON c.id = p.chapter_id WHERE p.completed AND p.user_id = $1 AND p.work_id = ANY($2)`, u, works),
					one[string](f, `SELECT coalesce(string_agg(x, ',' ORDER BY x), '') FROM (SELECT `+name+` || max(p.updated_at) FROM progress p JOIN chapters c ON c.id = p.chapter_id WHERE p.user_id = $1 AND p.work_id = ANY($2) GROUP BY `+name+`) t(x)`, u, works),
					one[string](f, `SELECT coalesce(string_agg(DISTINCT `+name+`, ',' ORDER BY `+name+`), '') FROM bookmarks b JOIN chapters c ON c.id = b.chapter_id WHERE b.user_id = $1 AND b.work_id = ANY($2)`, u, works),
				}
			}
			return out
		}
		// Extras with the same name are the same chapter only when the series
		// is; otherwise names repeat and the comparison is by name anyway.
		before := look(f.K, f.J)
		files := one[int](f, `SELECT count(*) FROM chapter_files`)
		nums := one[string](f, `SELECT string_agg(DISTINCT number::text, ',' ORDER BY number::text) FROM chapters WHERE work_id = ANY($1)`, []uuid.UUID{f.K, f.J})
		// Where each side would go on, by chapter number (extras come last).
		at := map[uuid.UUID]float64{}
		for _, u := range users {
			for _, w := range []uuid.UUID{f.K, f.J} {
				if one[int](f, `SELECT count(*) FROM progress WHERE user_id = $1 AND work_id = $2`, u, w) == 0 {
					continue
				}
				at[u] = max(at[u], lastRead(f, u, w))
			}
		}
		f.join(false)
		after := look(f.K)
		for _, u := range users {
			if before[u] != after[u] {
				t.Errorf("seed %d:\nbefore %+v\nafter  %+v", seed, before[u], after[u])
			}
			if got := f.continueAt(u, f.K); got >= 0 && got < at[u] {
				t.Errorf("seed %d: continue moved back from after %v to %v", seed, at[u], got)
			}
		}
		if n := one[int](f, `SELECT count(*) FROM chapter_files`); n != files {
			t.Errorf("seed %d: %d files of %d", seed, n, files)
		}
		f.want(fmt.Sprint("numbers of seed ", seed), one[string](f, `SELECT string_agg(number::text, ',' ORDER BY number::text) FROM chapters WHERE work_id = $1 AND number IS NOT NULL`, f.K), nums)
	}
}

// lastRead is the number of the chapter a user goes on from in a work.
func lastRead(f *fixture, user, work uuid.UUID) float64 {
	return one[float64](f, `SELECT coalesce(c.number, 1000) FROM progress p JOIN chapters c ON c.id = p.chapter_id
		WHERE p.user_id = $1 AND p.work_id = $2 ORDER BY p.updated_at DESC, c.number DESC NULLS FIRST LIMIT 1`, user, work)
}

// TestImportWithoutEntryIsNotBusy: a work without an entry has none an import
// could be adding, so items that have no entry yet don't hold its join.
func TestImportWithoutEntryIsNotBusy(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	u := one[uuid.UUID](f, `INSERT INTO works (title, sort_title) VALUES ('u', 'u') RETURNING id`)
	f.exec(`WITH i AS (INSERT INTO imports (user_id, format, file_sha256, state) VALUES ($1, 'mihon_backup', 'x', 'previewing') RETURNING id)
		INSERT INTO import_items (import_id, idx, title, source_compat_id, series_key, chapters) SELECT id, 0, 't', 'c', 'k', '[]' FROM i`, f.A)
	err := f.st.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		_, err := load(ctx, q, db.WorkJoin{KeptWorkID: f.K, JoinedWorkID: u, KeptEntryID: "ek", State: StateFound}, true)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}
