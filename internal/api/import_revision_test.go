// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"maps"
	"net/http"
	"strings"
	"testing"
)

// previewedList is a previewed list of one item that two entries could be,
// with the choice between them made.
func previewedList(t *testing.T, f mcpImportFixture) (id string, choose func(choice obj)) {
	t.Helper()
	f.add("e1", "Twin Title", "First", 2001)
	f.add("e2", "Twin Title", "Second", 2002)
	s := f.h.mcpConnect(t, mcpVersions[0], bearer(f.user.newAPIKey("read", "write")))
	calls := 0
	imp := mcpTool[mcpImport](t, s, &calls, "import_start", obj{"name": "Mine"})
	mcpTool[mcpAdded](t, s, &calls, "import_add_items", obj{"import_id": imp.ID, "items": []obj{{"ref": "1", "title": "Twin Title"}}})
	mcpTool[mcpImport](t, s, &calls, "import_preview", obj{"import_id": imp.ID})
	mcpWait(t, s, &calls, imp.ID, "previewing")
	choose = func(choice obj) {
		t.Helper()
		choice["idx"] = 0
		if got := mcpTool[mcpResolved](t, s, &calls, "import_resolve", obj{"import_id": imp.ID, "choices": []obj{choice}}); got.Refused != 0 {
			t.Fatalf("choice %+v", got)
		}
	}
	choose(obj{"entry_id": "e1"})
	return imp.ID, choose
}

// Apply with the revision the person looked at applies that or nothing,
// also when a skip or another choice leaves every count as it was.
func TestImportApplyRevision(t *testing.T) {
	t.Parallel()
	f := newMCPImportFixture(t)
	id, choose := previewedList(t, f)
	path := "/api/v1/me/imports/" + id
	revision := func() string {
		t.Helper()
		got := call[obj](f.user, http.MethodGet, path, nil, 200)
		rev, _ := got["revision"].(string)
		if rev == "" {
			t.Fatalf("no revision: %v", got)
		}
		return rev
	}
	shown := revision()
	if again := revision(); again != shown {
		t.Fatalf("revision moved by itself: %s, %s", shown, again)
	}
	// Another entry: the same counts, another revision.
	choose(obj{"skip": true})
	skipped := revision()
	choose(obj{"entry_id": "e2"})
	other := revision()
	if skipped == shown || other == shown || other == skipped {
		t.Fatalf("revisions %s, skipped %s, other entry %s", shown, skipped, other)
	}
	before := f.libraryState(t)
	f.user.expectProblem(http.MethodPost, path+"/apply", obj{"revision": shown}, 409, "import_changed")
	// An empty one is a client that lost it: not the same as none.
	f.user.expectProblem(http.MethodPost, path+"/apply", obj{"revision": ""}, 400, CodeInvalidRequest)
	if got := call[obj](f.user, http.MethodGet, path, nil, 200); got["state"] != "preview" {
		t.Fatalf("after the refusal: %v", got["state"])
	}
	if !maps.Equal(before, f.libraryState(t)) {
		t.Fatal("a refused apply changed the library")
	}
	call[obj](f.user, http.MethodPost, path+"/apply", obj{"revision": other}, 202)
	waitQuiet(t, f.h)
}

// The tool applies only what was shown, and says what there is now.
func TestMCPImportApplyShown(t *testing.T) {
	t.Parallel()
	f := newMCPImportFixture(t)
	id, choose := previewedList(t, f)
	s := f.h.mcpConnect(t, mcpVersions[0], bearer(f.user.newAPIKey("read", "write")))
	calls := 0
	status := func() mcpImport {
		return mcpTool[mcpStatus](t, s, &calls, "import_status", obj{"import_id": id}).Imports[0]
	}
	apply := func(shown mcpImport) string {
		_, msg := callTool[mcpImport](t, s, "import_apply", obj{"import_id": id, "counts": shown.Counts, "revision": shown.Revision})
		return msg
	}
	shown := status()
	choose(obj{"skip": true})
	now := status()
	if now.Counts["ready"] != 0 || now.Results["skipped"] != 1 {
		t.Fatalf("a skipped item counts as ready: %+v", now)
	}
	// The counts alone, put right, don't pass for having seen it.
	old := shown
	old.Counts = now.Counts
	for _, stale := range []mcpImport{shown, old} {
		msg := apply(stale)
		if !strings.Contains(msg, "import_changed") || !strings.Contains(msg, now.Revision) || !strings.Contains(msg, `"ready":0`) {
			t.Fatalf("stale: %q", msg)
		}
	}
	choose(obj{"entry_id": "e2"})
	if msg := apply(shown); !strings.Contains(msg, "import_changed") {
		t.Fatalf("another entry: %q", msg)
	}
	if msg := apply(status()); msg != "" {
		t.Fatal(msg)
	}
	waitQuiet(t, f.h)
}
