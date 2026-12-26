// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"net/http"
	"testing"
	"time"

	"github.com/panelarr/server/internal/api/apigen"
)

// A chapter a user finished keeps counting for their last_updated_at while no
// source lists it, so the work doesn't move in their "Recently updated" order
// when a source drops it and lists it again.
func TestLibraryLastUpdatedKeepsFinishedChapters(t *testing.T) {
	t.Parallel()
	f := newUpdatesFixture(t)
	// Another user of the same work, who finishes nothing.
	call[apigen.LibraryEntry](f.admin, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "e1"}, 201)
	entry := func(c *client) apigen.LibraryEntry {
		t.Helper()
		return call[apigen.LibraryPage](c, http.MethodGet, "/api/v1/library", nil, 200).Entries[0]
	}
	updated := func(what string, c *client, want time.Time) {
		t.Helper()
		if at := entry(c).LastUpdatedAt; at == nil || !at.Equal(want) {
			t.Fatalf("%s: last updated %v, want %v", what, at, want)
		}
	}

	f.list(f.en, "/series/1/4", "Chapter 4", 4)
	f.refresh()
	four := f.state(t).updated
	f.list(f.en, "/series/1/5", "Chapter 5", 5)
	f.refresh()
	s := f.state(t)
	five := s.updated
	if !five.After(four) {
		t.Fatalf("chapter 5 didn't lift the work: %v -> %v", four, five)
	}
	f.read(t, s.feed[0].ChapterId)
	read := entry(f.user)

	// The source stops listing the finished chapter.
	all := f.en.Chapters
	f.en.Chapters = all[1:]
	f.refresh()
	gone := entry(f.user)
	if gone.Chapters != read.Chapters-1 || gone.Unread != read.Unread {
		t.Fatalf("counts with the chapter gone: %d/%d -> %d/%d", read.Unread, read.Chapters, gone.Unread, gone.Chapters)
	}
	if (gone.ContinueChapterId == nil) != (read.ContinueChapterId == nil) ||
		gone.ContinueChapterId != nil && *gone.ContinueChapterId != *read.ContinueChapterId {
		t.Fatalf("continue %v -> %v", read.ContinueChapterId, gone.ContinueChapterId)
	}
	updated("dropped, finished", f.user, five)
	updated("dropped, not finished", f.admin, four)

	f.en.Chapters = all
	f.refresh()
	updated("listed again, finished", f.user, five)
	updated("listed again, not finished", f.admin, five)

	f.en.Chapters = nil
	f.refresh()
	updated("empty list, finished", f.user, five)
	f.en.Chapters = all
	f.refresh()
	updated("after the empty list", f.user, five)

	// A new chapter still lifts the work, also past a finished one that is gone.
	f.en.Chapters = all[1:]
	f.list(f.en, "/series/1/6", "Chapter 6", 6)
	f.refresh()
	if at := entry(f.user).LastUpdatedAt; at == nil || !at.After(five) {
		t.Fatalf("new chapter: last updated %v, want after %v", at, five)
	}
}

// A chapter the user started but didn't finish keeps nothing: when a source
// drops it, the work falls back to the newest chapter still listed.
func TestLibraryLastUpdatedDropsStartedChapters(t *testing.T) {
	t.Parallel()
	f := newUpdatesFixture(t)
	call[apigen.LibraryEntry](f.admin, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "e1"}, 201)
	entry := func(c *client) apigen.LibraryEntry {
		t.Helper()
		return call[apigen.LibraryPage](c, http.MethodGet, "/api/v1/library", nil, 200).Entries[0]
	}
	updated := func(what string, c *client, want time.Time) {
		t.Helper()
		if at := entry(c).LastUpdatedAt; at == nil || !at.Equal(want) {
			t.Fatalf("%s: last updated %v, want %v", what, at, want)
		}
	}

	f.list(f.en, "/series/1/4", "Chapter 4", 4)
	f.refresh()
	four := f.state(t).updated
	f.list(f.en, "/series/1/5", "Chapter 5", 5)
	f.refresh()
	s := f.state(t)
	five := s.updated
	if !five.After(four) {
		t.Fatalf("chapter 5 didn't lift the work: %v -> %v", four, five)
	}

	// Started, not finished: page 1 of 4 (the last page minus one counts as read).
	call[apigen.ChapterProgress](f.user, http.MethodPut, "/api/v1/chapters/"+s.feed[0].ChapterId.String()+"/progress", map[string]int{"page": 1, "pages": 4}, 200)
	started := entry(f.user)
	if started.LastUpdatedAt == nil || !started.LastUpdatedAt.Equal(five) {
		t.Fatalf("started: last updated %v, want %v", started.LastUpdatedAt, five)
	}

	// The source stops listing the started chapter.
	all := f.en.Chapters
	f.en.Chapters = all[1:]
	f.refresh()
	gone := entry(f.user)
	// The started chapter was unread, so it leaves both counts.
	if gone.Unread != started.Unread-1 || gone.Chapters != started.Chapters-1 {
		t.Fatalf("counts with the chapter gone: %d/%d -> %d/%d", started.Unread, started.Chapters, gone.Unread, gone.Chapters)
	}
	updated("dropped, started", f.user, four)
	updated("dropped, not started", f.admin, four)

	// Listed again: the chapter lifts the work for both users.
	f.en.Chapters = all
	f.refresh()
	updated("listed again, started", f.user, five)
	updated("listed again, not started", f.admin, five)
}
