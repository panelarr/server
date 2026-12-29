// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"net/http"
	"strings"
	"testing"

	"github.com/panelarr/server/internal/api/apigen"
)

func pauseKind(admin *client, kind string, paused bool) {
	call[apigen.QueueState](admin, http.MethodPatch, "/api/v1/queue/kinds/"+kind, map[string]bool{"paused": paused}, 200)
}

// A storage's files move to one place at a time: asking for another target
// used to answer with the first move, and nothing went to the second.
func TestMoveToAnotherStorageWhileMoving(t *testing.T) {
	h := newHarness(t)
	admin, _ := h.setupAdmin()
	for _, id := range []string{"first", "second"} {
		call[apigen.StorageInfo](admin, http.MethodPost, "/api/v1/storages", map[string]any{"id": id, "name": "Box " + id, "kind": "local", "root": t.TempDir()}, 201)
	}
	move := "/api/v1/storages/local/move"
	pauseKind(admin, "storage.move", true)
	ref := call[apigen.TaskRef](admin, http.MethodPost, move, map[string]string{"to": "first"}, 202)

	p := admin.expectProblem(http.MethodPost, move, map[string]string{"to": "second"}, 409, "move_pending")
	if p.Detail == nil || !strings.Contains(*p.Detail, `"Box first"`) {
		t.Fatalf("the reason doesn't say where the files are going: %+v", p)
	}
	if again := call[apigen.TaskRef](admin, http.MethodPost, move, map[string]string{"to": "first"}, 202); again.TaskId != ref.TaskId {
		t.Fatal("the same move was queued twice")
	}

	// Once it has ended, the other target is taken.
	pauseKind(admin, "storage.move", false)
	waitTask(t, admin, ref.TaskId.String(), apigen.TaskStateSucceeded)
	next := call[apigen.TaskRef](admin, http.MethodPost, move, map[string]string{"to": "second"}, 202)
	if next.TaskId == ref.TaskId {
		t.Fatal("the ended move was answered")
	}
}
