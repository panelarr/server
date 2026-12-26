// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	sourcev1 "github.com/panelarr/source-api/gen/panelarr/source/v1"
	"github.com/panelarr/source-api/sdk/plugintest"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/panelarr/server/internal/api/apigen"
)

// updatesFixture is a followed work on two fake sources, both checked once.
type updatesFixture struct {
	libraryFixture
	id      string
	en, de  *plugintest.Series
	refresh func()
}

type updatesState struct {
	feed     []apigen.UpdateItem
	updated  time.Time
	chapters []apigen.UnifiedChapter
}

func newUpdatesFixture(t *testing.T) updatesFixture {
	t.Helper()
	f := newLibraryFixture(t)
	user := f.user
	id := call[apigen.LibraryEntry](user, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "e1"}, 201).Work.Id.String()
	waitWorkMatched(t, user, id)
	waitChapters(t, user, id, func(cs []apigen.UnifiedChapter) bool {
		return len(cs) == 3 && cs[0].Variants == 2 && cs[2].Variants == 2
	})
	refresh := func() {
		t.Helper()
		before := call[apigen.UpdatesStatus](user, http.MethodGet, "/api/v1/me/updates/status", nil, 200)
		call[apigen.RefreshQueued](user, http.MethodPost, "/api/v1/me/updates/refresh", nil, 202)
		deadline := time.Now().Add(15 * time.Second)
		for {
			st := call[apigen.UpdatesStatus](user, http.MethodGet, "/api/v1/me/updates/status", nil, 200)
			if st.Checking == 0 && st.LastCheckedAt != nil && (before.LastCheckedAt == nil || st.LastCheckedAt.After(*before.LastCheckedAt)) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("still checking %+v", st)
			}
			time.Sleep(30 * time.Millisecond)
		}
	}
	en, de := f.plugin.Sources[0].Series[0], f.plugin.Sources[1].Series[0]
	// The first checks of both series.
	refresh()
	return updatesFixture{libraryFixture: f, id: id, en: en, de: de, refresh: refresh}
}

// list adds a chapter to the top of a source's list.
func (f updatesFixture) list(s *plugintest.Series, key, name string, number float64) {
	c := &sourcev1.Chapter{Key: key, Name: name}
	if number > 0 {
		c.Number = &number
	}
	s.Chapters = append([]*plugintest.Chapter{{Pages: 2, Chapter: c}}, s.Chapters...)
}

func (f updatesFixture) state(t *testing.T) updatesState {
	t.Helper()
	s := updatesState{
		feed:     call[apigen.UpdatesPage](f.user, http.MethodGet, "/api/v1/me/updates", nil, 200).Items,
		chapters: call[apigen.ChapterList](f.user, http.MethodGet, "/api/v1/works/"+f.id+"/chapters", nil, 200).Chapters,
	}
	if at := call[apigen.LibraryPage](f.user, http.MethodGet, "/api/v1/library", nil, 200).Entries[0].LastUpdatedAt; at != nil {
		s.updated = *at
	}
	return s
}

func (f updatesFixture) unchanged(t *testing.T, what string, before updatesState) {
	t.Helper()
	after := f.state(t)
	if len(after.feed) != len(before.feed) || !after.updated.Equal(before.updated) {
		t.Fatalf("%s: feed %d -> %d, last updated %v -> %v", what, len(before.feed), len(after.feed), before.updated, after.updated)
	}
}

// news checks that one unread chapter arrived since before.
func (f updatesFixture) news(t *testing.T, what string, before updatesState) updatesState {
	t.Helper()
	after := f.state(t)
	if len(after.feed) != len(before.feed)+1 || !after.updated.After(before.updated) || after.feed[0].Read {
		t.Fatalf("%s: feed %d -> %d, last updated %v -> %v", what, len(before.feed), len(after.feed), before.updated, after.updated)
	}
	return after
}

func (f updatesFixture) read(t *testing.T, chapter uuid.UUID) {
	t.Helper()
	call[apigen.ChapterProgress](f.user, http.MethodPut, "/api/v1/chapters/"+chapter.String()+"/progress", map[string]int{"page": 2, "pages": 2}, 200)
}

func (f updatesFixture) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := f.h.st.Pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

// A source listing a chapter the work already has isn't news: neither the
// updates feed nor last_updated_at (the "Recently updated" order) moves.
func TestUpdatesIgnoreChaptersTheWorkHas(t *testing.T) {
	t.Parallel()
	f := newUpdatesFixture(t)
	en, de, refresh := f.en, f.de, f.refresh

	// New chapters are news, numbered or not.
	s := f.state(t)
	f.list(en, "/series/1/4", "Chapter 4", 4)
	refresh()
	s = f.news(t, "a new chapter", s)
	f.list(en, "/series/1/beach", "Vol. 1 Beach Special", 0)
	refresh()
	s = f.news(t, "a new special", s)
	special := s.feed[0].ChapterId
	f.read(t, special)

	// The other source catches up with both.
	f.list(de, "/series/1/4", "Chapter 4", 4)
	f.list(de, "/series/1/beach", "Beach Special [Group]", 0)
	refresh()
	f.unchanged(t, "the second source's copies", s)

	// A source moves its chapters to new keys: the same chapters, still read.
	s = f.state(t)
	en.Chapters[0].Chapter.Key = "/series/1/beach-moved"
	en.Chapters[1].Chapter.Key = "/series/1/4-moved"
	refresh()
	f.unchanged(t, "new keys", s)
	after := f.state(t)
	if len(after.chapters) != len(s.chapters) {
		t.Fatalf("new keys: %d -> %d chapters", len(s.chapters), len(after.chapters))
	}
	for _, c := range after.chapters {
		if c.Id == special && !c.Available {
			t.Fatalf("new keys: the special became unavailable %+v", c)
		}
	}
	if u := after.feed[0]; u.ChapterId != special || !u.Read {
		t.Fatalf("new keys: %+v", u)
	}

	// The same name listed next to the one already there is another chapter.
	f.list(en, "/series/1/beach-2", "Beach Special", 0)
	refresh()
	f.news(t, "a second special of that name", after)
}

// A special that went long ago, or one with another number, isn't the one a
// source lists now: the new one is news, and unread.
func TestUpdatesAnnounceOtherSpecials(t *testing.T) {
	t.Parallel()
	f := newUpdatesFixture(t)
	s := f.state(t)
	f.list(f.en, "/series/1/notice", "Notice", 0)
	f.refresh()
	s = f.news(t, "a notice", s)
	f.read(t, s.feed[0].ChapterId)
	old := s.feed[0].ChapterId

	// Removed, and another one listed more than a week later.
	f.en.Chapters = f.en.Chapters[1:]
	f.refresh()
	f.exec(t, "UPDATE source_chapters SET last_seen_at = now() - interval '8 days' WHERE key = $1", "/series/1/notice")
	s = f.state(t)
	f.list(f.en, "/series/1/notice-2", "Notice", 0)
	f.refresh()
	s = f.news(t, "a later notice", s)
	if s.feed[0].ChapterId == old {
		t.Fatal("the later notice took over the old one")
	}

	f.list(f.en, "/series/1/special-5", "Special", 5)
	f.refresh()
	s = f.news(t, "special 5", s)
	five := s.feed[0].ChapterId
	f.read(t, five)
	f.en.Chapters = f.en.Chapters[1:]
	f.list(f.en, "/series/1/special-6", "Special", 6)
	f.refresh()
	// Special 5 leaves the feed with its chapter, so the count stays.
	if u := f.state(t).feed[0]; u.ChapterId == five || u.Read {
		t.Fatalf("special 6 in place of 5: %+v", u)
	}
}

// When one special moves to a new key as a second of its name appears,
// nothing says which of the two it is: one of them used to keep the chapter,
// and with it the other's progress and downloads where the guess was wrong.
// Now both are new, and the old chapter stays, unavailable.
func TestUpdatesMovedSpecialNextToAnother(t *testing.T) {
	t.Parallel()
	f := newUpdatesFixture(t)
	f.list(f.en, "/series/1/extra", "Extra", 0)
	f.refresh()
	old := f.chapterOf(t, "/series/1/extra")
	s := f.state(t)
	f.en.Chapters[0].Chapter.Key = "/series/1/extra-moved"
	f.list(f.en, "/series/1/extra-2", "Extra", 0)
	f.refresh()
	after := f.news(t, "a second extra", s)
	if len(after.chapters) != len(s.chapters)+2 {
		t.Fatalf("%d -> %d chapters", len(s.chapters), len(after.chapters))
	}
	for _, key := range []string{"/series/1/extra-moved", "/series/1/extra-2"} {
		if got := f.chapterOf(t, key); got == old {
			t.Fatalf("%s took the old chapter %v", key, old)
		}
	}
	i := slices.IndexFunc(after.chapters, func(c apigen.UnifiedChapter) bool { return c.Id == old })
	if i < 0 || after.chapters[i].Available {
		t.Fatalf("the old chapter: %+v", after.chapters)
	}
}

// Specials of one name that change keys together keep their own chapters.
func TestUpdatesMovedSpecialsKeepTheirPlaces(t *testing.T) {
	t.Parallel()
	f := newUpdatesFixture(t)
	for _, key := range []string{"a", "b", "c", "d", "e"} {
		f.list(f.en, "/series/1/extra-"+key, "Extra", 0)
	}
	f.refresh()
	// The chapter at each place of the list.
	places := func() map[int]uuid.UUID {
		t.Helper()
		rows, err := f.h.st.Pool.Query(context.Background(), "SELECT position, chapter_id FROM source_chapters WHERE present AND name = 'Extra'")
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[int]uuid.UUID{}
		for rows.Next() {
			var at int
			var id uuid.UUID
			if err := rows.Scan(&at, &id); err != nil {
				t.Fatal(err)
			}
			out[at] = id
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	before := places()
	for _, c := range f.en.Chapters[:5] {
		c.Chapter.Key += "-moved"
	}
	f.refresh()
	if after := places(); len(before) != 5 || !maps.Equal(before, after) {
		t.Fatalf("chapters changed places: %v -> %v", before, after)
	}
}

// Both sources' copies of a new special, stored before the work's chapters
// are rebuilt, make one piece of news.
func TestUpdatesSpecialOnBothSourcesAtOnce(t *testing.T) {
	t.Parallel()
	f := newUpdatesFixture(t)
	s := f.state(t)
	f.exec(t, `INSERT INTO source_chapters (source_series_id, key, name, announce)
		SELECT id, 'both', 'Beach Special', true FROM source_series WHERE work_id = $1 AND state = 'attached'`, f.id)
	if _, err := f.h.chs.Unify(context.Background(), uuid.MustParse(f.id)); err != nil {
		t.Fatal(err)
	}
	after := f.news(t, "one special on two sources", s)
	if len(after.chapters) != len(s.chapters)+2 {
		t.Fatalf("%d -> %d chapters", len(s.chapters), len(after.chapters))
	}
}

// A detached series' specials don't count as ones the work has.
func TestUpdatesDetachedSeriesSpecials(t *testing.T) {
	t.Parallel()
	f := newUpdatesFixture(t)
	s := f.state(t)
	f.list(f.en, "/series/1/beach", "Beach Special", 0)
	f.refresh()
	s = f.news(t, "a new special", s)
	old := s.feed[0].ChapterId
	// Read, so the chapter outlives its series.
	f.read(t, old)
	f.exec(t, `UPDATE source_series SET state = 'rejected' WHERE id IN
		(SELECT source_series_id FROM source_chapters WHERE key = '/series/1/beach')`)
	f.list(f.de, "/series/1/beach", "Beach Special", 0)
	f.refresh()
	after := f.state(t)
	if u := after.feed[0]; u.ChapterId == old || u.Read {
		t.Fatalf("the other source's special isn't news: %+v", u)
	}
}

// dated is list with an upload date, and no number.
func (f updatesFixture) dated(s *plugintest.Series, key, name string, day int) {
	f.list(s, key, name, 0)
	s.Chapters[0].Chapter.UploadedAt = timestamppb.New(time.Date(2026, 1, day, 0, 0, 0, 0, time.UTC))
}

// chapterOf is the work's chapter that the copy under this key stands for.
func (f updatesFixture) chapterOf(t *testing.T, key string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := f.h.st.Pool.QueryRow(context.Background(), "SELECT chapter_id FROM source_chapters WHERE key = $1", key).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// A special listed above one that changes key in the same check doesn't take
// its chapter: the upload date tells which of the two moved.
func TestUpdatesNewSpecialAboveAMovedOne(t *testing.T) {
	t.Parallel()
	f := newUpdatesFixture(t)
	f.dated(f.en, "/series/1/extra", "Extra", 1)
	f.refresh()
	old := f.chapterOf(t, "/series/1/extra")
	f.read(t, old)
	s := f.state(t)

	f.en.Chapters[0].Chapter.Key = "/series/1/extra-moved"
	f.dated(f.en, "/series/1/extra-2", "Extra", 2)
	f.refresh()
	after := f.news(t, "a second extra", s)
	if got := f.chapterOf(t, "/series/1/extra-moved"); got != old {
		t.Fatalf("the moved extra is chapter %v, was %v", got, old)
	}
	if got := f.chapterOf(t, "/series/1/extra-2"); got == old || after.feed[0].ChapterId != got {
		t.Fatalf("the new extra is chapter %v, news is %v", got, after.feed[0].ChapterId)
	}
}

// A special that changes key keeps its own chapter, not that of one of its
// name withdrawn earlier, whose place in the list is out of date.
func TestUpdatesMovedSpecialAfterAWithdrawnOne(t *testing.T) {
	t.Parallel()
	f := newUpdatesFixture(t)
	f.list(f.en, "/series/1/notice-b", "Notice", 0)
	f.list(f.en, "/series/1/notice-a", "Notice", 0)
	f.refresh()
	withdrawn := f.chapterOf(t, "/series/1/notice-a")
	f.read(t, withdrawn)
	stays := f.chapterOf(t, "/series/1/notice-b")

	f.en.Chapters = f.en.Chapters[1:]
	f.refresh()
	f.list(f.en, "/series/1/4", "Chapter 4", 4)
	f.list(f.en, "/series/1/5", "Chapter 5", 5)
	f.refresh()
	f.en.Chapters[2].Chapter.Key = "/series/1/notice-b-moved"
	f.refresh()
	if got := f.chapterOf(t, "/series/1/notice-b-moved"); got != stays {
		t.Fatalf("the moved notice is chapter %v, want %v (withdrawn: %v)", got, stays, withdrawn)
	}
}

// A special that one source removed long ago doesn't silence another
// source's of that name.
func TestUpdatesSpecialRemovedLongAgo(t *testing.T) {
	t.Parallel()
	f := newUpdatesFixture(t)
	f.list(f.en, "/series/1/notice", "Notice", 0)
	f.refresh()
	old := f.chapterOf(t, "/series/1/notice")
	f.en.Chapters = f.en.Chapters[1:]
	f.refresh()
	f.exec(t, "UPDATE source_chapters SET last_seen_at = now() - interval '60 days' WHERE key = $1", "/series/1/notice")
	s := f.state(t)

	f.list(f.de, "/series/1/notice-de", "Notice", 0)
	f.refresh()
	if after := f.news(t, "the other source's notice", s); after.feed[0].ChapterId == old {
		t.Fatal("the other source's notice took over the old one")
	}
}

// pagesOf is what the reader opens for a chapter.
func (f updatesFixture) pagesOf(t *testing.T, chapter uuid.UUID) apigen.ChapterPages {
	t.Helper()
	return call[apigen.ChapterPages](f.user, http.MethodGet, "/api/v1/chapters/"+chapter.String()+"/pages", nil, 200)
}

// download stores a chapter's file.
func (f updatesFixture) download(t *testing.T, chapter uuid.UUID) {
	t.Helper()
	call[apigen.DownloadsQueued](f.admin, http.MethodPost, "/api/v1/works/"+f.id+"/downloads", map[string]any{"chapter_ids": []string{chapter.String()}}, 202)
	waitDownloads(t, f.admin, 1)
}

// ownSpecial checks that the copy under this key stands for its own special's
// chapter, own, or for one made anew, never another special's, and that the
// reader opens its own pages: each special has a different number of them.
func (f updatesFixture) ownSpecial(t *testing.T, key string, own uuid.UUID, pages int, others ...uuid.UUID) {
	t.Helper()
	got := f.chapterOf(t, key)
	if slices.Contains(others, got) {
		t.Fatalf("%s took another special's chapter %v (own: %v)", key, got, own)
	}
	if p := f.pagesOf(t, got); len(p.Pages) != pages {
		t.Fatalf("%s opens %d pages (%s), has %d", key, len(p.Pages), p.Origin, pages)
	}
}

// specials lists two undated specials of one name, B above A, with 5 and 3
// pages, and returns their chapters, with A read and downloaded.
func (f updatesFixture) specials(t *testing.T) (a, b uuid.UUID) {
	t.Helper()
	f.list(f.en, "/series/1/extra-a", "Extra", 0)
	f.en.Chapters[0].Pages = 3
	f.list(f.en, "/series/1/extra-b", "Extra", 0)
	f.en.Chapters[0].Pages = 5
	f.refresh()
	a, b = f.chapterOf(t, "/series/1/extra-a"), f.chapterOf(t, "/series/1/extra-b")
	f.read(t, a)
	f.download(t, a)
	return a, b
}

// keepsFile checks that A's chapter still opens A's downloaded pages.
func (f updatesFixture) keepsFile(t *testing.T, a uuid.UUID) {
	t.Helper()
	if p := f.pagesOf(t, a); p.Origin != apigen.ChapterPagesOriginFile || len(p.Pages) != 3 {
		t.Fatalf("A's chapter opens %d pages (%s)", len(p.Pages), p.Origin)
	}
}

// A downloaded special withdrawn in the check in which another of its name
// changes key: the other one doesn't get its chapter, or the file with it.
func TestUpdatesSpecialWithdrawnAsAnotherMoves(t *testing.T) {
	t.Parallel()
	f := newUpdatesFixture(t)
	a, b := f.specials(t)

	f.en.Chapters[0].Chapter.Key = "/series/1/extra-b-moved"
	f.en.Chapters = slices.Delete(f.en.Chapters, 1, 2)
	f.refresh()
	f.ownSpecial(t, "/series/1/extra-b-moved", b, 5, a)
	f.keepsFile(t, a)
}

// A new special listed above ones that change key in the same check, without
// upload dates to tell them apart, takes neither one's chapter, and neither
// takes the other's.
func TestUpdatesNewSpecialAboveMovedOnesWithoutDates(t *testing.T) {
	t.Parallel()
	f := newUpdatesFixture(t)
	a, b := f.specials(t)
	s := f.state(t)

	f.en.Chapters[0].Chapter.Key = "/series/1/extra-b-moved"
	f.en.Chapters[1].Chapter.Key = "/series/1/extra-a-moved"
	f.list(f.en, "/series/1/extra-z", "Extra", 0)
	f.refresh()
	f.news(t, "a third extra", s)
	f.ownSpecial(t, "/series/1/extra-a-moved", a, 3, b)
	f.ownSpecial(t, "/series/1/extra-b-moved", b, 5, a)
	f.ownSpecial(t, "/series/1/extra-z", uuid.Nil, 2, a, b)
	f.keepsFile(t, a)
}

// Two specials don't swap chapters when a source lists only one of them for a
// check and then both under new keys.
func TestUpdatesSpecialsBackAfterAShortListing(t *testing.T) {
	t.Parallel()
	f := newUpdatesFixture(t)
	a, b := f.specials(t)

	lower := f.en.Chapters[1]
	f.en.Chapters = slices.Delete(f.en.Chapters, 1, 2)
	f.refresh()
	f.en.Chapters[0].Chapter.Key = "/series/1/extra-b-moved"
	lower.Chapter.Key = "/series/1/extra-a-moved"
	f.en.Chapters = slices.Insert(f.en.Chapters, 1, lower)
	f.refresh()
	f.ownSpecial(t, "/series/1/extra-a-moved", a, 3, b)
	f.ownSpecial(t, "/series/1/extra-b-moved", b, 5, a)
	f.keepsFile(t, a)
}
