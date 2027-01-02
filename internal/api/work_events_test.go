// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	sourcev1 "github.com/panelarr/source-api/gen/panelarr/source/v1"
	"github.com/panelarr/source-api/sdk/plugintest"

	"github.com/panelarr/server/internal/api/apigen"
	"github.com/panelarr/server/internal/events"
)

// eventsWatch is a follower of a work and an admin, each with a stream open.
type eventsWatch struct {
	young           apigen.User
	follower, admin *events.Subscription
	keeper          *events.Subscription
}

// watchEvents makes the work suggestive, followed by a user whose limit is
// then lowered below it and by one whose limit isn't.
func watchEvents(t *testing.T, f libraryFixture, works ...uuid.UUID) eventsWatch {
	t.Helper()
	young, u := f.h.createUser(f.admin, "young", nil)
	keeper, k := f.h.createUser(f.admin, "keeper", nil)
	for _, c := range []*client{young, keeper} {
		// The first of them only: a join is told to the followers of either.
		call[apigen.LibraryEntry](c, http.MethodPut, "/api/v1/library/"+works[0].String(), nil, 201)
	}
	for _, w := range works {
		exec(t, f.h, "UPDATE works SET content_rating = 'suggestive' WHERE id = $1", w)
	}
	call[apigen.User](f.admin, http.MethodPatch, "/api/v1/users/"+u.Id.String(), map[string]any{"grants": map[string]any{"content_rating_ceiling": "safe"}}, 200)
	young.expectProblem(http.MethodGet, "/api/v1/works/"+works[0].String(), nil, 404, CodeNotFound)
	me := call[apigen.Me](f.admin, http.MethodGet, "/api/v1/me", nil, 200)
	sub := func(id uuid.UUID, admin bool) *events.Subscription {
		s := f.h.hub.Subscribe(events.Viewer{UserID: id, Admin: admin})
		t.Cleanup(s.Close)
		return s
	}
	return eventsWatch{young: u, follower: sub(u.Id, false), keeper: sub(k.Id, false), admin: sub(me.User.Id, true)}
}

// expect waits for an event at the admin and the follower who may see the
// work, and then finds that the other one didn't get it.
func (w eventsWatch) expect(t *testing.T, typ string) {
	t.Helper()
	for name, sub := range map[string]*events.Subscription{"admin": w.admin, "keeper": w.keeper} {
		deadline := time.After(15 * time.Second)
		for found := false; !found; {
			select {
			case e := <-sub.C:
				found = e.Type == typ
			case <-deadline:
				t.Fatalf("%s: no %s", name, typ)
			}
		}
	}
	// An event's audience is published in one go, so it would be here.
	var got []string
	for len(w.follower.C) > 0 {
		got = append(got, (<-w.follower.C).Type)
	}
	if slices.Contains(got, typ) || slices.Contains(got, "work.updated") {
		t.Errorf("a follower who may no longer see the work got %v", got)
	}
}

// TestFollowersWhoMayNoLongerSee: following a work doesn't bring its events
// to somebody whose rating limit hides it.
func TestFollowersWhoMayNoLongerSee(t *testing.T) {
	t.Parallel()
	setup := func(t *testing.T) (libraryFixture, uuid.UUID, []apigen.UnifiedChapter) {
		f := newLibraryFixture(t)
		id := call[apigen.LibraryEntry](f.user, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "e1"}, 201).Work.Id
		waitWorkMatched(t, f.user, id.String())
		chs := waitChapters(t, f.user, id.String(), func(cs []apigen.UnifiedChapter) bool { return len(cs) == 3 })
		waitQuiet(t, f.h)
		return f, id, chs
	}
	t.Run("chapters.new", func(t *testing.T) {
		t.Parallel()
		f, id, _ := setup(t)
		w := watchEvents(t, f, id)
		number := 4.0
		se := f.plugin.Sources[0].Series[0]
		se.Chapters = append(se.Chapters, &plugintest.Chapter{Pages: 1, Chapter: &sourcev1.Chapter{
			Key: "/series/1/4", Name: "Chapter 4", Number: &number, UploadedAt: timestamppb.Now(),
		}})
		call[apigen.RefreshQueued](f.admin, http.MethodPost, "/api/v1/works/"+id.String()+"/refresh", nil, 202)
		w.expect(t, "chapters.new")
	})
	t.Run("chapter.downloaded", func(t *testing.T) {
		t.Parallel()
		f, id, chs := setup(t)
		w := watchEvents(t, f, id)
		call[apigen.DownloadsQueued](f.admin, http.MethodPost, "/api/v1/works/"+id.String()+"/downloads", map[string]any{"chapter_ids": []string{chs[0].Id.String()}}, 202)
		w.expect(t, "chapter.downloaded")
	})
	t.Run("work.joined", func(t *testing.T) {
		t.Parallel()
		f := newPairFixture(t)
		w := watchEvents(t, f.libraryFixture, f.kept, f.old)
		f.join(t)
		if err := f.svc.Settle(t.Context()); err != nil {
			t.Fatal(err)
		}
		w.expect(t, "work.joined")
	})
}
