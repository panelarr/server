// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	metav1 "github.com/panelarr/meta/gen/panelarr/meta/v1"
	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"

	"github.com/panelarr/server/internal/api/apigen"
	"github.com/panelarr/server/internal/importer"
	"github.com/panelarr/server/internal/reader"
)

const listsPath = "/api/v1/me/imports/lists"

type obj = map[string]any

func (c *client) startList(name string, want int) apigen.Import {
	c.h.t.Helper()
	return call[apigen.Import](c, http.MethodPost, listsPath, obj{"name": name}, want)
}

func (c *client) addItems(id uuid.UUID, items ...obj) apigen.ImportItemsAdded {
	c.h.t.Helper()
	return call[apigen.ImportItemsAdded](c, http.MethodPost, importPath(id, "/items"), obj{"items": items}, 200)
}

// uploadList posts a file to /me/imports/lists/upload.
func (c *client) uploadList(file []byte) response {
	c.h.t.Helper()
	return c.uploadTo(listsPath+"/upload", "file", bytes.NewReader(file))
}

func statuses(a apigen.ImportItemsAdded) string {
	var out []string
	for _, r := range a.Results {
		s := r.Ref + ":" + string(r.Status)
		if r.Field != nil {
			s += "(" + *r.Field + ")"
		}
		out = append(out, s)
	}
	return strings.Join(out, " ")
}

func unused(imp apigen.Import) string {
	var out []string
	for _, f := range deref(imp.Summary.NotUsedYet) {
		out = append(out, fmt.Sprintf("%s=%d", f.Field, f.Series))
	}
	return strings.Join(out, " ")
}

// TestImportListThroughSmallCalls imports a list as an assistant does,
// with an API key and nothing but small calls: a draft, batches, a
// preview, a choice, apply.
func TestImportListThroughSmallCalls(t *testing.T) {
	t.Parallel()
	f := newImportFixture(t, true)
	c := f.h.keyClient(f.user.newAPIKey("read", "write"))

	draft := c.startList("  My old list ", 201)
	if draft.State != apigen.ImportStateDraft || draft.Format != apigen.ImportFormatList || deref(draft.Name) != "My old list" || draft.Progress.Total != 0 {
		t.Fatalf("draft %+v", draft)
	}
	if deref(draft.Origin) != apigen.ImportOriginApi {
		t.Fatalf("origin %q", deref(draft.Origin))
	}
	// Started again under the same name: the same draft. Another name: refused.
	if again := c.startList("My old list", 200); again.Id != draft.Id {
		t.Fatal("the same name opened another draft")
	}
	if p := c.expectProblem(http.MethodPost, listsPath, obj{"name": "Other"}, 409, "import_draft_open"); !strings.Contains(deref(p.Detail), "My old list") {
		t.Fatalf("detail %q", deref(p.Detail))
	}
	c.expectProblem(http.MethodPost, importPath(draft.Id, "/preview"), nil, 409, "import_empty")
	c.expectProblem(http.MethodPost, importPath(draft.Id, "/apply"), nil, 409, "import_state")
	c.expectProblem(http.MethodPost, importPath(draft.Id, "/cancel"), nil, 409, "import_not_running")

	added := c.addItems(draft.Id,
		obj{"ref": "1", "title": "A wrong title"},
		obj{"ref": "2", "title": "Salt and Iron", "authors": []string{"A. Author"}, "year": 2001, "type": "manga"},
		obj{"ref": "3", "title": " "},
		obj{"ref": "2", "title": "Twice in a call"},
	)
	if got := statuses(added); got != "1:accepted 2:accepted 3:invalid(title) 2:invalid(ref)" || added.Items != 2 ||
		added.Accepted != 2 || added.Invalid != 2 || deref(added.Results[2].Reason) == "" {
		t.Fatalf("first batch %s %+v", got, added)
	}
	second := []obj{
		{
			"ref": "1", "title": "Lantern Keeper", "alt_titles": []string{"The Lantern Keeper"}, "authors": []string{"B. Other", "A. Author"},
			"added_at": backupAdded, "categories": []string{"Reading"}, "external_ids": []obj{{"provider": "anilist", "id": "123"}},
			"chapters": []obj{
				{"number": 1, "read": true, "read_at": readFirst}, {"number": 2, "read": true, "read_at": readSecond, "bookmark": true},
				{"number": 3, "page": 2, "read_at": fetchedAt}, {"number": 4},
			},
		},
		{"ref": "4", "title": "No title match at all", "entry_id": "e3", "last_read_at": readFirst, "read_through": 10.5},
		{"ref": "5", "title": "Nothing Like This", "authors": []string{"A. Author"}},
		{"ref": "6", "title": "Paper Cranes", "authors": []string{"A. Author"}, "entry_id": "gone"},
		{"ref": "7", "title": "Night Garden", "authors": []string{"A. Author"}},
		{"ref": "8", "title": "Night Garden", "entry_id": "e4"},
	}
	if got := statuses(c.addItems(draft.Id, second...)); got != "1:replaced 4:accepted 5:accepted 6:accepted 7:accepted 8:accepted" {
		t.Fatalf("second batch %s", got)
	}
	// Repeated after a lost answer: nothing twice.
	if again := c.addItems(draft.Id, second...); again.Replaced != 6 || again.Items != 7 {
		t.Fatalf("repeated %+v", again)
	}
	draft = call[apigen.Import](c, http.MethodGet, importPath(draft.Id, ""), nil, 200)
	if s := draft.Summary; s.Series != 7 || s.Chapters != 3 || s.ChaptersRead != 2 || s.InProgress != 1 || s.Bookmarks != 1 || s.History != 3 ||
		len(s.Categories) != 1 || s.Categories[0] != (apigen.ImportCategory{Name: "Reading", Series: 1}) {
		t.Fatalf("draft summary %+v", s)
	}
	if got := unused(draft); got != "categories=1" || deref(draft.Summary.ReadThrough) != 1 {
		t.Fatalf("not used yet: %s", got)
	}

	imp := call[apigen.Import](c, http.MethodPost, importPath(draft.Id, "/preview"), nil, 202)
	if imp.State != apigen.ImportStatePreviewing || imp.Progress.Total != 7 {
		t.Fatalf("previewing %+v", imp)
	}
	imp = waitImport(t, c, draft.Id)
	c.expectProblem(http.MethodPost, importPath(draft.Id, "/items"), obj{"items": []obj{{"ref": "9", "title": "Late"}}}, 409, "import_not_draft")
	c.expectProblem(http.MethodPost, importPath(draft.Id, "/preview"), nil, 409, "import_state")

	// A clear work is ready, never source_missing; no package is hinted at.
	items := importItems(t, c, draft.Id, "")
	want := "0:ready 1:needs_choice 2:ready 3:not_found 4:needs_choice 5:not_allowed 6:not_found"
	if got := outcomes(items); got != want {
		t.Fatalf("outcomes\n got %s\nwant %s", got, want)
	}
	if len(imp.Summary.PackageHints) != 0 || unused(imp) != unused(draft) {
		t.Fatalf("summary %+v", imp.Summary)
	}
	if it := items[0]; deref(it.EntryId) != "e1" || it.SourceId != nil || it.SourceCompatId != "" || deref(it.Ref) != "1" || it.Author != "B. Other, A. Author" ||
		it.List == nil || deref(it.List.ExternalIds)[0].Id != "123" || deref(it.List.AltTitles)[0] != "The Lantern Keeper" {
		t.Fatalf("lantern keeper %+v", it)
	}
	if it := items[2]; deref(it.EntryId) != "e3" || deref(it.List.ReadThrough) != 10.5 {
		t.Fatalf("chosen entry %+v", it)
	}
	// A chosen entry that is gone isn't replaced by a guess, though the
	// title and author are clear; one above the user's rating limit isn't
	// told apart from a missing one.
	for _, i := range []int{4, 6} {
		if it := items[i]; it.EntryId != nil || !strings.Contains(deref(it.Message), "the catalogue entry is gone") {
			t.Fatalf("entry gone %+v", it)
		}
	}

	// A choice needs no source either.
	if it := call[apigen.ImportItem](c, http.MethodPost, importPath(draft.Id, "/items/1/resolve"), obj{"entry_id": "e2"}, 200); it.Outcome != apigen.ImportOutcomeReady {
		t.Fatalf("resolved %+v", it)
	}
	done := applyAndWait(t, c, draft.Id)
	if done.State != apigen.ImportStateDone || len(done.Results) != 1 || done.Results[0].Series != 3 {
		t.Fatalf("applied %+v", done)
	}
	if at, ok := entryAddedAt(t, f.h, f.userID, "e1"); !ok || !at.Equal(backupAdded) {
		t.Fatalf("added_at %v (%v)", at, ok)
	}
	// Placed by number, now or once the work's chapters are known.
	waitPlaced(t, c, draft.Id, 0, 3)
	p := progressOf(t, f.h, f.userID, "e1")
	for n, w := range map[float64]progressRow{1: {0, true, readFirst}, 2: {0, true, readSecond}, 3: {2, false, fetchedAt}} {
		if g := p[n]; g.page != w.page || g.completed != w.completed || !g.at.Equal(w.at) {
			t.Fatalf("chapter %v: %+v, want %+v", n, g, w)
		}
	}
	if b := bookmarksOf(t, f.h, f.userID, "e1"); len(b) != 1 || !b[2].Equal(readSecond) {
		t.Fatalf("bookmarks %+v", b)
	}
	// Matching finds chapters 1 to 3; the rest of read_through 10.5 waits.
	waitQuiet(t, f.h)
	items = importItems(t, c, draft.Id, "")
	if it := items[2]; !deref(it.Added) || it.Placed != 3 || deref(it.HighestChapter) != 3 || !strings.Contains(deref(it.Message), "read up to 10.5") {
		t.Fatalf("read_through %+v", it)
	}
	if it := items[0]; !deref(it.Added) || deref(it.HighestChapter) < 3 || it.Message != nil {
		t.Fatalf("lantern keeper %+v", it)
	}
	waits := apigen.ImportWaiting{Series: 1, ReadThrough: 1}
	if imp := call[apigen.Import](c, http.MethodGet, importPath(draft.Id, ""), nil, 200); deref(imp.Waiting) != waits {
		t.Fatalf("waiting %+v", imp.Waiting)
	}
	// Summaries stored before these fields were used named them as unused.
	if _, err := f.h.st.Pool.Exec(t.Context(), `UPDATE imports SET summary = jsonb_set(summary, '{not_used_yet}',
		'[{"field": "read_through", "series": 1}, {"field": "last_read_at", "series": 1}, {"field": "year", "series": 1},
		{"field": "type", "series": 1}, {"field": "external_ids", "series": 1}]') WHERE id = $1`, draft.Id); err != nil {
		t.Fatal(err)
	}
	if imp := call[apigen.Import](c, http.MethodGet, importPath(draft.Id, ""), nil, 200); imp.Summary.NotUsedYet != nil {
		t.Fatalf("not used yet %s", unused(imp))
	}

	// The same list again adds nothing twice.
	waitQuiet(t, f.h)
	before := countRows(t, f.h, f.userID)
	second[0]["ref"] = "again"
	next := c.startList("My old list", 201)
	c.addItems(next.Id, second[0])
	call[apigen.Import](c, http.MethodPost, importPath(next.Id, "/preview"), nil, 202)
	waitImport(t, c, next.Id)
	if done := applyAndWait(t, c, next.Id); len(done.Results) != 1 || done.Results[0].Result != apigen.ImportResultAlreadyImported {
		t.Fatalf("again %+v", done.Results)
	}
	if after := countRows(t, f.h, f.userID); after != before {
		t.Fatalf("rows\nbefore %s\nafter  %s", before, after)
	}

	// Deleting says what is given up, or nothing.
	if out := call[apigen.ImportDeleted](c, http.MethodDelete, importPath(draft.Id, ""), nil, 200); out.Waiting != waits {
		t.Fatalf("deleted %+v", out)
	}
	call[any](c, http.MethodDelete, importPath(next.Id, ""), nil, 204)
}

// TestImportListReadThrough: a list that says only how far the user read,
// against sources: marks, "continue", history and the library.
func TestImportListReadThrough(t *testing.T) {
	t.Parallel()
	f := newImportFixture(t, true)
	c := f.user
	draft := c.startList("Read", 201)
	c.addItems(draft.Id, obj{"ref": "1", "title": "The Lantern Keeper", "authors": []string{"A. Author"}, "read_through": 2})
	call[apigen.Import](c, http.MethodPost, importPath(draft.Id, "/preview"), nil, 202)
	waitImport(t, c, draft.Id)
	applyAndWait(t, c, draft.Id)
	waitQuiet(t, f.h)
	p := progressOf(t, f.h, f.userID, "e1")
	for _, n := range []float64{1, 2} {
		if g := p[n]; !g.completed || !g.at.Equal(reader.Undated) {
			t.Fatalf("chapter %v: %+v", n, g)
		}
	}
	if len(p) != 2 {
		t.Fatalf("progress %+v", p)
	}
	work := workOf(t, f.h, "e1")
	wp := call[apigen.WorkProgress](c, http.MethodGet, "/api/v1/works/"+work+"/progress", nil, 200)
	chs := call[apigen.ChapterList](c, http.MethodGet, "/api/v1/works/"+work+"/chapters", nil, 200)
	for _, ch := range chs.Chapters {
		if ch.Number != nil && *ch.Number == 3 && (wp.ContinueChapterId == nil || *wp.ContinueChapterId != ch.Id) {
			t.Fatalf("continues at %v, want %v", wp.ContinueChapterId, ch.Id)
		}
	}
	if h := call[apigen.HistoryPage](c, http.MethodGet, "/api/v1/me/history", nil, 200); len(h.Items) != 0 {
		t.Fatalf("history %+v", h.Items)
	}
	lib := call[apigen.LibraryPage](c, http.MethodGet, "/api/v1/library", nil, 200)
	if len(lib.Entries) != 1 || !lib.Entries[0].Started || lib.Entries[0].LastReadAt != nil {
		t.Fatalf("library %+v", lib.Entries)
	}
}

func waitPlaced(t *testing.T, c *client, id uuid.UUID, idx, want int) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		it := importItems(t, c, id, "")[idx]
		if it.Placed == want && it.Pending == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("placed %d, pending %d, want %d placed", it.Placed, it.Pending, want)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestImportListIsolatedPerUser: another user's draft and list answer 404
// on every call, admins included, and a read-only key changes nothing.
func TestImportListIsolatedPerUser(t *testing.T) {
	t.Parallel()
	f := newImportFixture(t, false)
	other, _ := f.h.createUser(f.admin, "other", nil)
	draft := f.user.startList("Mine", 201)
	f.user.addItems(draft.Id, obj{"ref": "1", "title": "Paper Cranes", "authors": []string{"A. Author"}})
	batch := obj{"items": []obj{{"ref": "1", "title": "Changed"}}}
	for _, c := range []*client{other, f.admin} {
		for _, r := range []struct {
			method, rest string
			body         any
		}{
			{http.MethodGet, "", nil},
			{http.MethodGet, "/items", nil},
			{http.MethodPost, "/items", batch},
			{http.MethodPost, "/preview", nil},
			{http.MethodPost, "/apply", nil},
			{http.MethodPost, "/cancel", nil},
			{http.MethodPost, "/items/0/resolve", obj{"skip": true}},
			{http.MethodPost, "/items/resolve", obj{"choices": []obj{{"idx": 0, "skip": true}}}},
			{http.MethodPost, "/rematch", nil},
			{http.MethodDelete, "", nil},
		} {
			c.expectProblem(r.method, importPath(draft.Id, r.rest), r.body, 404, CodeNotFound)
		}
		if l := call[apigen.ImportList](c, http.MethodGet, "/api/v1/me/imports", nil, 200); len(l.Imports) != 0 {
			t.Fatalf("sees %+v", l)
		}
	}
	// One open draft is per user: another user's name says nothing of mine.
	if o := other.startList("Mine", 201); o.Id == draft.Id {
		t.Fatal("got another user's draft")
	}
	ro := f.h.keyClient(f.user.newAPIKey("read"))
	ro.expectProblem(http.MethodPost, listsPath, obj{"name": "x"}, 403, "insufficient_scope")
	ro.expectProblem(http.MethodPost, importPath(draft.Id, "/items"), batch, 403, "insufficient_scope")
	ro.expectProblem(http.MethodPost, importPath(draft.Id, "/preview"), nil, 403, "insufficient_scope")
	ro.expectProblem(http.MethodPost, importPath(draft.Id, "/rematch"), nil, 403, "insufficient_scope")
	ro.expectProblem(http.MethodPost, importPath(draft.Id, "/items/resolve"), obj{"choices": []obj{{"idx": 0, "skip": true}}}, 403, "insufficient_scope")
	if res := ro.uploadList([]byte("{}")); res.status != 403 {
		t.Fatalf("upload with a read key: %d", res.status)
	}
	if it := importItems(t, f.user, draft.Id, "")[0]; it.Title != "Paper Cranes" || it.Outcome != apigen.ImportOutcomePending {
		t.Fatalf("changed %+v", it)
	}
	// The draft is the owner's to delete, which makes room for another.
	call[struct{}](f.user, http.MethodDelete, importPath(draft.Id, ""), nil, 204)
	f.user.startList("Next", 201)
}

// TestImportListRequests: what a call can't send at all answers 400 (or
// 413) naming the field, and adds nothing.
func TestImportListRequests(t *testing.T) {
	t.Parallel()
	f := newImportFixture(t, false)
	f.user.expectProblem(http.MethodPost, listsPath, obj{"name": "   "}, 400, CodeInvalidRequest)
	f.user.expectProblem(http.MethodPost, listsPath, obj{"name": strings.Repeat("x", 101)}, 400, CodeInvalidRequest)
	draft := f.user.startList("Rules", 201)
	many := make([]obj, importer.MaxListBatch+1)
	for i := range many {
		many[i] = obj{"ref": fmt.Sprint(i), "title": "T"}
	}
	for _, c := range []struct {
		body  any
		field string
	}{
		{obj{"items": many}, "items"},
		{obj{"items": []obj{}}, "items"},
		{obj{"items": []obj{{"ref": "1", "title": "T"}, {"ref": "2", "title": "T", "score": 9}}}, "items.1"},
		{obj{"items": []obj{{"title": "T"}}}, "items.0.ref"},
		{obj{"items": []obj{{"ref": "1", "title": "T", "year": "2001"}}}, "items.0.year"},
		{obj{"items": []obj{{"ref": "1", "title": "T", "chapters": []obj{{"read": true}}}}}, "items.0.chapters.0.number"},
		{obj{"items": []obj{{"ref": "1", "title": "T\x00"}}}, "items.0.title"},
		{obj{"items": []obj{{"ref": "1", "title": nil}}}, "items.0.title"},
		// What the spec's types and patterns let through.
		{json.RawMessage(`{"items": [{"ref": "1", "title": "T", "year": 2001}, {"ref": "2", "title": "T", "year": 2001.0}]}`), "items.1.year"},
		{json.RawMessage(`{"items": [{"ref": "1", "title": "T", "chapters": [{"number": 1.0}, {"number": 2, "page": 3.0}]}]}`), "items.0.chapters.1.page"},
		{obj{"items": []obj{{"ref": "1", "title": "T"}, {"ref": "2", "title": "T", "added_at": "2024-02-30T10:00:00Z"}}}, "items.1.added_at"},
	} {
		p := f.user.expectProblem(http.MethodPost, importPath(draft.Id, "/items"), c.body, 400, CodeInvalidRequest)
		if p.Errors == nil || !strings.HasPrefix((*p.Errors)[0].Field, c.field) {
			t.Errorf("want an error on %s, got %+v", c.field, p.Errors)
		}
	}
	big := obj{"items": []obj{{"ref": "1", "title": strings.Repeat("x", 1<<20)}}}
	res := f.user.do(http.MethodPost, importPath(draft.Id, "/items"), big)
	if res.status != 413 || res.problem(t).Code != "too_large" {
		t.Errorf("over 1 MiB: %d %s", res.status, res.body)
	}
	if n := len(importItems(t, f.user, draft.Id, "")); n != 0 {
		t.Fatalf("%d items added", n)
	}
	// A backup's import takes no items and previews by itself.
	imp := waitImport(t, f.user, f.user.uploadImport(importBackup().File(), 202).Id)
	f.user.expectProblem(http.MethodPost, importPath(imp.Id, "/items"), obj{"items": many[:1]}, 409, "import_not_draft")
	f.user.expectProblem(http.MethodPost, importPath(imp.Id, "/preview"), nil, 409, "import_state")
}

// TestImportListUpload: the same list as a JSON file is taken whole or
// not at all, and goes on like a backup, next to an open draft.
func TestImportListUpload(t *testing.T) {
	t.Parallel()
	f := newImportFixture(t, false)
	draft := f.user.startList("Open", 201)
	bad := func(file, field string) {
		t.Helper()
		res := f.user.uploadList([]byte(file))
		p := res.problem(t)
		if res.status != 422 || p.Code != "bad_list" || p.Errors == nil || (*p.Errors)[0].Field != field {
			t.Errorf("%.60s: %d %s, want an error on %s", file, res.status, res.body, field)
		}
	}
	bad("", "file")
	bad("not json", "file")
	bad(string(importBackup().File()), "file")
	bad(`{"items":[{"ref":"1","title":"Paper Cranes"},{"ref":"2","title":""}]}`, "items.1.title")
	if l := call[apigen.ImportList](f.user, http.MethodGet, "/api/v1/me/imports", nil, 200); len(l.Imports) != 1 {
		t.Fatalf("bad files left imports: %+v", l)
	}
	if res := f.user.uploadTo(listsPath+"/upload", "other", strings.NewReader("{}")); res.status != 400 {
		t.Fatalf("no file field: %d", res.status)
	}

	file, err := json.Marshal(obj{"name": "From a file", "items": []obj{
		{"ref": "a", "title": "Paper Cranes", "authors": []string{"A. Author"}, "chapters": []obj{{"number": 1, "read": true}}},
		{"ref": "b", "title": "Nothing Like This", "read_through": 3},
	}})
	if err != nil {
		t.Fatal(err)
	}
	res := f.user.uploadList(file)
	var imp apigen.Import
	if err := json.Unmarshal(res.body, &imp); err != nil || res.status != 202 {
		t.Fatalf("upload: %d %s", res.status, res.body)
	}
	if imp.State != apigen.ImportStatePreviewing || imp.Format != apigen.ImportFormatList || deref(imp.Name) != "From a file" ||
		imp.Summary.Series != 2 || imp.Summary.ChaptersRead != 1 || unused(imp) != "" || deref(imp.Summary.ReadThrough) != 1 ||
		deref(imp.Origin) != apigen.ImportOriginFile {
		t.Fatalf("new import %+v", imp)
	}
	waitImport(t, f.user, imp.Id)
	if got := outcomes(importItems(t, f.user, imp.Id, "")); got != "0:ready 1:not_found" {
		t.Fatalf("outcomes %s", got)
	}
	// The same file again: the same import.
	res = f.user.uploadList(file)
	var again apigen.Import
	if err := json.Unmarshal(res.body, &again); err != nil || res.status != 200 || again.Id != imp.Id {
		t.Fatalf("again: %d %s", res.status, res.body)
	}
	if cur := call[apigen.Import](f.user, http.MethodGet, importPath(draft.Id, ""), nil, 200); cur.State != apigen.ImportStateDraft {
		t.Fatalf("the draft became %s", cur.State)
	}
	// One file is read at a time, backups included.
	if !f.h.gate.Acquire(context.Background(), 0) {
		t.Fatal("gate")
	}
	res = f.user.uploadList([]byte(`{"items":[{"ref":"1","title":"Another"}]}`))
	f.h.gate.Release()
	if res.status != 429 || res.header.Get("Retry-After") == "" {
		t.Fatalf("busy: %d %s", res.status, res.body)
	}
}

// TestImportListStartedTwiceAtOnce: calls that race to open the same
// draft all get the same one.
func TestImportListStartedTwiceAtOnce(t *testing.T) {
	t.Parallel()
	f := newImportFixture(t, false)
	const n = 8
	res := make([]response, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res[i] = f.user.do(http.MethodPost, listsPath, obj{"name": "Same"})
		}()
	}
	wg.Wait()
	created := 0
	ids := map[uuid.UUID]bool{}
	for _, r := range res {
		var imp apigen.Import
		if err := json.Unmarshal(r.body, &imp); err != nil || (r.status != 200 && r.status != 201) {
			t.Fatalf("%d %s", r.status, r.body)
		}
		if ids[imp.Id] = true; r.status == 201 {
			created++
		}
	}
	if created != 1 || len(ids) != 1 {
		t.Fatalf("%d created, %d drafts", created, len(ids))
	}
}

// TestImportLongTitle: a title may have 500 characters, more bytes than the
// metadata service takes in a search. The preview cuts the search text, of a
// list and of a backup.
func TestImportLongTitle(t *testing.T) {
	t.Parallel()
	f := newImportFixture(t, false)
	long := strings.Repeat("紙の鶴", 166) + "紙の" // 500 characters, 1500 bytes
	imp := f.user.startList("Long", 201)
	f.user.addItems(imp.Id,
		obj{"ref": "a", "title": long, "alt_titles": []string{"x" + strings.TrimSuffix(long, "の")}},
		obj{"ref": "b", "title": "Paper Cranes", "authors": []string{"A. Author"}})
	call[apigen.Import](f.user, http.MethodPost, importPath(imp.Id, "/preview"), nil, 202)
	if got := waitImport(t, f.user, imp.Id); got.State != apigen.ImportStatePreview {
		t.Fatalf("list %s %s", got.State, deref(got.Message))
	}
	if got := outcomes(importItems(t, f.user, imp.Id, "")); got != "0:not_found 1:ready" {
		t.Fatalf("outcomes %s", got)
	}

	backup := importBackup()
	backup.Series = backup.Series[:2]
	backup.Series[0].Title = long
	got := waitImport(t, f.user, f.user.uploadImport(backup.File(), 202).Id)
	if got.State != apigen.ImportStatePreview {
		t.Fatalf("backup %s %s", got.State, deref(got.Message))
	}
}

// TestImportListResolveWhilePreviewStopped: the preview of a list can go on
// after a cancel, so choosing an entry then must not change the library.
func TestImportListResolveWhilePreviewStopped(t *testing.T) {
	t.Parallel()
	f := newImportFixture(t, false)
	imp := f.user.startList("Stopped", 201)
	f.user.addItems(imp.Id, obj{"ref": "a", "title": "Paper Cranes"}, obj{"ref": "b", "title": "Nothing Like This"})
	if err := f.h.queue.SetPaused(importer.KindPreviewList, true); err != nil {
		t.Fatal(err)
	}
	call[apigen.Import](f.user, http.MethodPost, importPath(imp.Id, "/preview"), nil, 202)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := f.h.st.Pool.Exec(context.Background(), sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	// The first item was matched when it was cancelled.
	exec(`UPDATE import_items SET outcome = 'needs_choice' WHERE import_id = $1 AND idx = 0`, imp.Id)
	call[apigen.Import](f.user, http.MethodPost, importPath(imp.Id, "/cancel"), nil, 200)
	path := importPath(imp.Id, "/items/0/resolve")
	for _, state := range []string{"cancelled", "failed"} {
		exec(`UPDATE imports SET state = $2 WHERE id = $1`, imp.Id, state)
		f.user.expectProblem(http.MethodPost, path, obj{"entry_id": "e1"}, 409, "import_preview_unfinished")
	}
	if it := importItems(t, f.user, imp.Id, "")[0]; it.Result != nil || it.AppliedAt != nil || it.Outcome != apigen.ImportOutcomeNeedsChoice {
		t.Fatalf("item %+v", it)
	}
	if _, ok := entryAddedAt(t, f.h, f.userID, "e1"); ok {
		t.Fatal("the work is in the library")
	}
	// One that isn't matched yet can't be resolved in any way.
	for _, body := range []obj{{"skip": true}, {"entry_id": "e1"}} {
		f.user.expectProblem(http.MethodPost, importPath(imp.Id, "/items/1/resolve"), body, 409, "import_preview_unfinished")
	}
	// Skipping changes nothing in the library, so it works.
	call[apigen.ImportItem](f.user, http.MethodPost, path, obj{"skip": true}, 200)
}

func choiceStatuses(r apigen.ImportItemsResolved) string {
	var out []string
	for _, c := range r.Results {
		s := fmt.Sprintf("%d:%s", c.Idx, c.Status)
		if c.Code != nil {
			s += "(" + *c.Code + ")"
		}
		if c.Result != nil {
			s += "=" + string(*c.Result)
		}
		out = append(out, s)
	}
	return strings.Join(out, " ")
}

// TestImportListManyChoices: a call makes many choices and answers for
// each; a bad one doesn't stop the rest, and sending it again changes
// nothing. After apply, choices are applied at once.
func TestImportListManyChoices(t *testing.T) {
	t.Parallel()
	f := newImportFixture(t, false)
	c := f.h.keyClient(f.user.newAPIKey("read", "write"))
	imp := c.startList("Choices", 201)
	c.addItems(imp.Id,
		obj{"ref": "0", "title": "Paper Cranes"},
		obj{"ref": "1", "title": "The Lantern Keeper", "authors": []string{"A. Author"}},
		obj{"ref": "2", "title": "Salt and Iron"},
		obj{"ref": "3", "title": "Nothing Like This"},
		obj{"ref": "4", "title": "Nor This"},
		obj{"ref": "5", "title": "Nor That"},
	)
	choose := func(want int, choices ...obj) apigen.ImportItemsResolved {
		t.Helper()
		return call[apigen.ImportItemsResolved](c, http.MethodPost, importPath(imp.Id, "/items/resolve"), obj{"choices": choices}, want)
	}
	if got := choiceStatuses(choose(200, obj{"idx": 0, "skip": true})); got != "0:refused(import_preview_unfinished)" {
		t.Fatalf("in a draft: %s", got)
	}
	c.expectProblem(http.MethodPost, importPath(imp.Id, "/rematch"), nil, 409, "import_state")
	call[apigen.Import](c, http.MethodPost, importPath(imp.Id, "/preview"), nil, 202)
	waitImport(t, c, imp.Id)

	f.meta.Merge("old-e2", "e2")
	choices := []obj{
		{"idx": 0, "entry_id": "e3"},
		{"idx": 99, "skip": true},                  // no such series
		{"idx": 2, "entry_id": "old-e2"},           // merged into e2
		{"idx": 3, "entry_id": "gone"},             // no such entry
		{"idx": 3, "entry_id": "e1"},               // twice in a call
		{"idx": 1, "entry_id": "e3"},               // clear already, as something else
		{"idx": 4, "entry_id": "e4"},               // above the user's limit
		{"idx": 5},                                 // neither
		{"idx": 5, "entry_id": "e1", "skip": true}, // both
		{"idx": 5, "skip": true},
	}
	want := "0:resolved 99:refused(not_found) 2:resolved 3:refused(invalid_request) 3:refused(duplicate_choice) 1:refused(import_item_state) " +
		"4:refused(invalid_request) 5:refused(invalid_request) 5:refused(invalid_request) 5:skipped=skipped"
	for _, round := range []string{"first", "again"} {
		out := choose(200, choices...)
		if got := choiceStatuses(out); got != want || out.Resolved != 2 || out.Skipped != 1 || out.Refused != 7 {
			t.Fatalf("%s\n got %s\nwant %s\n%+v", round, got, want, out)
		}
		for _, r := range out.Results {
			if (r.Status == apigen.ImportChoiceResultStatusRefused) != (deref(r.Message) != "") {
				t.Fatalf("%s: %+v", round, r)
			}
		}
	}
	items := importItems(t, c, imp.Id, "")
	if got := outcomes(items); got != "0:ready 1:ready 2:ready 3:not_found 4:not_found 5:skipped" || deref(items[2].EntryId) != "e2" {
		t.Fatalf("outcomes %s, entry %s", got, deref(items[2].EntryId))
	}

	applyAndWait(t, c, imp.Id)
	if got := choiceStatuses(choose(200, obj{"idx": 3, "entry_id": "e2"}, obj{"idx": 0, "entry_id": "e1"}, obj{"idx": 5, "entry_id": "e1"})); got != "3:resolved=already_imported 0:refused(import_item_state) 5:resolved=already_imported" {
		t.Fatalf("after apply: %s", got)
	}

	many := make([]obj, importer.MaxChoices+1)
	for i := range many {
		many[i] = obj{"idx": i, "skip": true}
	}
	c.expectProblem(http.MethodPost, importPath(imp.Id, "/items/resolve"), obj{"choices": many}, 400, CodeInvalidRequest)
	if out := choose(200, many[:importer.MaxChoices]...); len(out.Results) != importer.MaxChoices {
		t.Fatalf("%d results", len(out.Results))
	}
	if err := f.h.queue.SetPaused(importer.KindPreviewList, true); err != nil {
		t.Fatal(err)
	}
	c.expectProblem(http.MethodPost, importPath(imp.Id, "/rematch"), obj{"outcomes": []string{"ready"}}, 400, CodeInvalidRequest)
	c.expectProblem(http.MethodPost, importPath(imp.Id, "/rematch"), nil, 409, "import_nothing_to_match")
}

// TestImportListRematch: IDs at other sites match an item, a candidate says
// what it is and whether it is in the library, and items are matched again
// over the API. Choices wait while the import runs.
func TestImportListRematch(t *testing.T) {
	t.Parallel()
	f := newImportFixture(t, false)
	f.meta.AddEntry(&metav1.Entry{
		Id: "e5", Title: "Far Shore", ContentRating: metadatav1.ContentRating_CONTENT_RATING_SAFE, Type: metadatav1.EntryType_ENTRY_TYPE_MANHWA,
		ExternalIds: []*metadatav1.ExternalId{{Provider: "anilist", Id: "55"}},
	})
	call[any](f.user, http.MethodPost, "/api/v1/library", obj{"entry_id": "e3"}, 201)
	imp := f.user.startList("Again", 201)
	f.user.addItems(imp.Id,
		obj{"ref": "0", "title": "Far Shore", "external_ids": []obj{{"provider": "anilist", "id": "55"}}},
		obj{"ref": "1", "title": "Paper Cranes", "external_ids": []obj{{"provider": "anilist", "id": "55"}}},
		obj{"ref": "2", "title": "Not There Yet", "external_ids": []obj{{"provider": "anilist", "id": "77"}}},
	)
	call[apigen.Import](f.user, http.MethodPost, importPath(imp.Id, "/preview"), nil, 202)
	waitImport(t, f.user, imp.Id)
	items := importItems(t, f.user, imp.Id, "")
	if got := outcomes(items); got != "0:ready 1:needs_choice 2:not_found" {
		t.Fatal(got)
	}
	cands := items[1].Candidates
	if len(cands) != 2 || cands[0].EntryId != "e5" || deref(cands[0].Type) != "manhwa" || deref(cands[0].InLibrary) ||
		cands[1].EntryId != "e3" || deref(cands[1].Type) != "manga" || !deref(cands[1].InLibrary) || deref(items[1].Message) == "" {
		t.Fatalf("%+v", items[1])
	}
	f.meta.AddEntry(&metav1.Entry{
		Id: "e6", Title: "Not There Yet", ContentRating: metadatav1.ContentRating_CONTENT_RATING_SAFE,
		ExternalIds: []*metadatav1.ExternalId{{Provider: "anilist", Id: "77"}},
	})
	if err := f.h.queue.SetPaused(importer.KindPreviewList, true); err != nil {
		t.Fatal(err)
	}
	if again := call[apigen.Import](f.user, http.MethodPost, importPath(imp.Id, "/rematch"), nil, 202); again.State != apigen.ImportStatePreviewing || again.Progress.Done != 2 {
		t.Fatalf("%+v", again)
	}
	f.user.expectProblem(http.MethodPost, importPath(imp.Id, "/rematch"), nil, 409, "import_running")
	f.user.expectProblem(http.MethodPost, importPath(imp.Id, "/items/resolve"), obj{"choices": []obj{{"idx": 1, "entry_id": "e3"}}}, 409, "import_running")
	if err := f.h.queue.SetPaused(importer.KindPreviewList, false); err != nil {
		t.Fatal(err)
	}
	waitImport(t, f.user, imp.Id)
	if got := outcomes(importItems(t, f.user, imp.Id, "")); got != "0:ready 1:needs_choice 2:ready" {
		t.Fatal(got)
	}
	backup := waitImport(t, f.user, f.user.uploadImport(importBackup().File(), 202).Id)
	f.user.expectProblem(http.MethodPost, importPath(backup.Id, "/rematch"), nil, 409, "import_state")
}
