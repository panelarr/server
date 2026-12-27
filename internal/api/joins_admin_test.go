// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"net/http"
	"testing"
	"time"

	"github.com/panelarr/server/internal/api/apigen"
)

// TestJoinsAdmin: confirming a duplicate lists the pair at once; an admin
// joins it from the list.
func TestJoinsAdmin(t *testing.T) {
	t.Parallel()
	f := newLibraryFixture(t)
	admin, user := f.admin, f.user
	add := func(entry string) apigen.LibraryEntry {
		e := call[apigen.LibraryEntry](user, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": entry}, 201)
		waitWorkMatched(t, user, e.Work.Id.String())
		return e
	}
	kept, old := add("e1").Work.Id, add("e2").Work.Id

	list := func(query string) apigen.WorkJoinList {
		return call[apigen.WorkJoinList](admin, http.MethodGet, "/api/v1/system/joins"+query, nil, 200)
	}
	if l := list(""); len(l.Joins) != 0 {
		t.Fatalf("before any merge: %+v", l)
	}
	f.meta.AddPair(1, "e1", "e2", 0.95)
	f.meta.Merge("e2", "e1")
	call[apigen.ConfirmedDuplicate](admin, http.MethodPost, "/api/v1/system/meta/duplicates/1/confirm", nil, 200)

	l := list("")
	if len(l.Joins) != 1 || l.Joins[0].Kept.WorkId != kept || l.Joins[0].Joined.WorkId != old || l.Joins[0].State != "found" ||
		*l.Joins[0].Joined.Followers != 1 || l.Counts.Safe+l.Counts.Held != 1 || l.AsOf.IsZero() {
		t.Fatalf("listed %+v", l)
	}
	pair := l.Joins[0]
	join := "/api/v1/system/joins/" + pair.Id.String()
	if s := call[apigen.WorkJoinSettings](admin, http.MethodGet, "/api/v1/system/joins/settings", nil, 200); s.Automatic {
		t.Fatal("automatic by default")
	}

	call[struct{}](admin, http.MethodPut, join+"/apart", nil, 204)
	admin.expectProblem(http.MethodPost, join+"/join", map[string]any{"revision": *pair.Revision, "force": true}, 409, "kept_apart")
	if a := list("?state=apart"); len(a.Joins) != 1 || a.Counts.Apart != 1 {
		t.Fatalf("apart %+v", a)
	}
	call[struct{}](admin, http.MethodDelete, join+"/apart", nil, 204)
	admin.expectProblem(http.MethodPost, join+"/join", map[string]any{"revision": "stale"}, 409, "pair_changed")
	admin.expectProblem(http.MethodPost, "/api/v1/system/joins/00000000-0000-0000-0000-00000000abcd/join", map[string]any{"revision": "x"}, 404, CodeNotFound)

	// found_before before the pair was found leaves it out.
	q := call[apigen.JoinQueued](admin, http.MethodPost, "/api/v1/system/joins/join-safe", map[string]any{"found_before": pair.FoundAt.Add(-time.Second)}, 202)
	if q.Queued != 0 || q.TaskId != nil {
		t.Fatalf("queued %+v", q)
	}
	force := len(pair.Reasons) > 0
	q = call[apigen.JoinQueued](admin, http.MethodPost, join+"/join", map[string]any{"revision": *list("").Joins[0].Revision, "force": force}, 202)
	if q.Queued != 1 || q.TaskId == nil {
		t.Fatalf("queued %+v", q)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		task := call[apigen.Task](admin, http.MethodGet, "/api/v1/tasks/"+q.TaskId.String(), nil, 200)
		if task.State == "succeeded" {
			break
		}
		// In use a moment ago: the queue tries again later.
		if time.Now().After(deadline) || task.State == "failed" {
			t.Fatalf("task %+v", task)
		}
		time.Sleep(30 * time.Millisecond)
	}
	done := list("?state=joined")
	if len(done.Joins) != 1 || done.Joins[0].JoinedAt == nil || done.Joins[0].Joined.Followers != nil || done.Counts.Joined != 1 {
		t.Fatalf("joined %+v", done)
	}
	if w := call[apigen.Work](user, http.MethodGet, "/api/v1/works/"+old.String(), nil, 200); w.Id != kept {
		t.Fatalf("old ID answers %s", w.Id)
	}
	admin.expectProblem(http.MethodPut, join+"/apart", nil, 409, "already_joined")
}
