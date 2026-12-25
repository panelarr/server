// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"net/http"
	"testing"
	"time"

	sourcev1 "github.com/panelarr/source-api/gen/panelarr/source/v1"
	"github.com/panelarr/source-api/sdk/plugintest"

	"github.com/panelarr/server/internal/api/apigen"
)

// A source listing a chapter the work already has isn't news: neither the
// updates feed nor last_updated_at (the "Recently updated" order) moves.
func TestUpdatesIgnoreChaptersTheWorkHas(t *testing.T) {
	t.Parallel()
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
	list := func(s *plugintest.Series, key, name string, number float64) {
		c := &sourcev1.Chapter{Key: key, Name: name}
		if number > 0 {
			c.Number = &number
		}
		s.Chapters = append([]*plugintest.Chapter{{Pages: 2, Chapter: c}}, s.Chapters...)
	}
	type state struct {
		feed     []apigen.UpdateItem
		updated  time.Time
		chapters []apigen.UnifiedChapter
	}
	now := func() state {
		t.Helper()
		s := state{
			feed:     call[apigen.UpdatesPage](user, http.MethodGet, "/api/v1/me/updates", nil, 200).Items,
			chapters: call[apigen.ChapterList](user, http.MethodGet, "/api/v1/works/"+id+"/chapters", nil, 200).Chapters,
		}
		if at := call[apigen.LibraryPage](user, http.MethodGet, "/api/v1/library", nil, 200).Entries[0].LastUpdatedAt; at != nil {
			s.updated = *at
		}
		return s
	}
	unchanged := func(what string, before state) {
		t.Helper()
		after := now()
		if len(after.feed) != len(before.feed) || !after.updated.Equal(before.updated) {
			t.Fatalf("%s: feed %d -> %d, last updated %v -> %v", what, len(before.feed), len(after.feed), before.updated, after.updated)
		}
	}
	news := func(what string, before state) state {
		t.Helper()
		after := now()
		if len(after.feed) != len(before.feed)+1 || !after.updated.After(before.updated) {
			t.Fatalf("%s: feed %d -> %d, last updated %v -> %v", what, len(before.feed), len(after.feed), before.updated, after.updated)
		}
		return after
	}
	// The first checks of both series.
	refresh()

	// New chapters are news, numbered or not.
	s := now()
	list(en, "/series/1/4", "Chapter 4", 4)
	refresh()
	s = news("a new chapter", s)
	list(en, "/series/1/beach", "Vol. 1 Beach Special", 0)
	refresh()
	s = news("a new special", s)
	special := s.feed[0].ChapterId
	call[apigen.ChapterProgress](user, http.MethodPut, "/api/v1/chapters/"+special.String()+"/progress", map[string]int{"page": 2, "pages": 2}, 200)

	// The other source catches up with both.
	list(de, "/series/1/4", "Chapter 4", 4)
	list(de, "/series/1/beach", "Beach Special [Group]", 0)
	refresh()
	unchanged("the second source's copies", s)

	// A source moves its chapters to new keys: the same chapters, still read.
	s = now()
	en.Chapters[0].Chapter.Key = "/series/1/beach-moved"
	en.Chapters[1].Chapter.Key = "/series/1/4-moved"
	refresh()
	unchanged("new keys", s)
	after := now()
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
	list(en, "/series/1/beach-2", "Beach Special", 0)
	refresh()
	news("a second special of that name", after)
}
