// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	metav1 "github.com/panelarr/meta/gen/panelarr/meta/v1"
	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"
	sourcev1 "github.com/panelarr/source-api/gen/panelarr/source/v1"
	"github.com/panelarr/source-api/sdk/plugintest"

	"github.com/panelarr/server/internal/api/apigen"
	"github.com/panelarr/server/internal/meta/metatest"
)

// The made-up catalogue of these tests: one entry per rating.
var limitEntries = []struct {
	id, title string
	rating    metadatav1.ContentRating
}{
	{"safe", "Quartz Meadow", metadatav1.ContentRating_CONTENT_RATING_SAFE},
	{"sugg", "Velvet Anchor", metadatav1.ContentRating_CONTENT_RATING_SUGGESTIVE},
	{"erot", "Copper Sparrow", metadatav1.ContentRating_CONTENT_RATING_EROTIC},
	{"porn", "Nimbus Orchard", metadatav1.ContentRating_CONTENT_RATING_PORNOGRAPHIC},
	{"none", "Juniper Vault", metadatav1.ContentRating_CONTENT_RATING_UNKNOWN},
	// Kept by one user each, before the limit is set.
	{"erot-mine", "Saffron Bridge", metadatav1.ContentRating_CONTENT_RATING_EROTIC},
	{"porn-theirs", "Glacier Piano", metadatav1.ContentRating_CONTENT_RATING_PORNOGRAPHIC},
}

type limitFixture struct {
	mcpImportFixture
	// Each has one work above the limit-to-be in their library.
	mine, theirs apigen.LibraryEntry
}

func newLimitFixture(t *testing.T) limitFixture {
	t.Helper()
	h := newHarness(t, withMCP())
	admin, _ := h.setupAdmin()
	user, _ := h.createUser(admin, "reader", map[string]any{"content_rating_ceiling": "pornographic", "may_add": true})
	images := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(pngBytes)
	}))
	t.Cleanup(images.Close)
	fake := metatest.New(t)
	fake.SetProviders(map[string]int64{"books": 7})
	for _, e := range limitEntries {
		fake.AddEntry(&metav1.Entry{
			Id: e.id, Title: e.title, ContentRating: e.rating, Type: metadatav1.EntryType_ENTRY_TYPE_MANGA,
			Titles:  []*metadatav1.Title{{Text: e.title, Language: "en", IsPrimary: true}},
			Credits: []*metadatav1.Credit{{Person: &metadatav1.Person{Name: "A. Author"}, Role: metadatav1.PersonRole_PERSON_ROLE_AUTHOR}},
			Images:  []*metadatav1.Image{{Kind: metadatav1.ImageKind_IMAGE_KIND_COVER, Url: images.URL + "/" + e.id + ".png"}},
		})
	}
	call[apigen.MetaConnection](admin, http.MethodPut, "/api/v1/system/meta", map[string]string{"url": fake.URL, "api_key": metatest.AdminKey}, 200)
	f := limitFixture{mcpImportFixture: mcpImportFixture{h: h, meta: fake, admin: admin, user: user}}
	f.mine = call[apigen.LibraryEntry](user, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "erot-mine"}, 201)
	f.theirs = call[apigen.LibraryEntry](admin, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "porn-theirs"}, 201)
	return f
}

func (f limitFixture) limit(t *testing.T, max string, hideUnrated bool) {
	t.Helper()
	body := map[string]any{"hide_unrated": hideUnrated}
	if max != "" {
		body["max_content_rating"] = max
	}
	call[apigen.CatalogSettings](f.admin, http.MethodPut, "/api/v1/system/catalog/settings", body, 200)
}

// found are the entries search, browsing, direct links, covers and /mcp
// show c, each way on its own.
func (f limitFixture) found(t *testing.T, c *client, s *sdk.ClientSession) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for _, h := range call[apigen.CatalogSearchPage](c, http.MethodGet, "/api/v1/catalog/search?q=a&page_size=50", nil, 200).Hits {
		out["search"] = append(out["search"], h.Entry.Id)
	}
	for _, e := range call[apigen.CatalogPage](c, http.MethodGet, "/api/v1/catalog/browse?sort=popularity&page_size=50", nil, 200).Entries {
		out["browse"] = append(out["browse"], e.Id)
	}
	var ids []string
	for _, e := range limitEntries {
		ids = append(ids, e.id)
		if c.do(http.MethodGet, "/api/v1/catalog/entries/"+e.id, nil).status == 200 {
			out["link"] = append(out["link"], e.id)
		}
		if c.do(http.MethodGet, "/api/v1/catalog/entries/"+e.id+"/cover", nil).status == 200 {
			out["cover"] = append(out["cover"], e.id)
		}
	}
	got, msg := callTool[struct{ Entries []struct{ ID string } }](t, s, "get_catalogue_entries", obj{"ids": ids})
	if msg != "" {
		t.Fatal(msg)
	}
	for _, e := range got.Entries {
		out["mcp entries"] = append(out["mcp entries"], e.ID)
	}
	var queries []obj
	for _, e := range limitEntries {
		queries = append(queries, obj{"text": e.title})
	}
	search, msg := callTool[mcpSearch](t, s, "search_catalogue", obj{"queries": queries})
	if msg != "" {
		t.Fatal(msg)
	}
	for _, r := range search.Results {
		for _, e := range r.Entries {
			out["mcp search"] = append(out["mcp search"], e.ID)
		}
	}
	for _, ids := range out {
		slices.Sort(ids)
	}
	return out
}

func wantFound(t *testing.T, who string, got map[string][]string, listed, byID string) {
	t.Helper()
	for way, ids := range got {
		want := listed
		if way == "link" || way == "cover" || way == "mcp entries" {
			want = byID
		}
		if s := strings.Join(ids, " "); s != want {
			t.Errorf("%s, %s: %q, want %q", who, way, s, want)
		}
	}
	if len(got) != 6 {
		t.Errorf("%s: only %d ways found anything: %v", who, len(got), got)
	}
}

const everything = "erot erot-mine none porn porn-theirs safe sugg"

func TestContentLimitCatalogue(t *testing.T) {
	t.Parallel()
	f := newLimitFixture(t)
	admin, user := f.admin, f.user
	sessions := map[*client]*sdk.ClientSession{
		admin: f.h.mcpConnect(t, mcpVersions[0], bearer(admin.newAPIKey("read"))),
		user:  f.h.mcpConnect(t, mcpVersions[0], bearer(user.newAPIKey("read"))),
	}

	// Off until an admin sets it, and only an admin may.
	if got := call[apigen.CatalogSettings](admin, http.MethodGet, "/api/v1/system/catalog/settings", nil, 200); got.MaxContentRating != nil || got.HideUnrated {
		t.Fatalf("default %+v", got)
	}
	user.expectProblem(http.MethodGet, "/api/v1/system/catalog/settings", nil, 403, "forbidden")
	user.expectProblem(http.MethodPut, "/api/v1/system/catalog/settings", map[string]any{"hide_unrated": false}, 403, "forbidden")
	admin.expectProblem(http.MethodPut, "/api/v1/system/catalog/settings", map[string]any{"hide_unrated": false, "max_content_rating": "unknown"}, 400, CodeInvalidRequest)
	for c, s := range sessions {
		wantFound(t, "no limit", f.found(t, c, s), everything, everything)
	}

	f.limit(t, "suggestive", false)
	// The library's own work stays open by ID, for its owner alone.
	wantFound(t, "admin", f.found(t, admin, sessions[admin]), "none safe sugg", "none porn-theirs safe sugg")
	wantFound(t, "user", f.found(t, user, sessions[user]), "none safe sugg", "erot-mine none safe sugg")
	for _, c := range []*client{admin, user} {
		for _, id := range []string{"erot", "porn"} {
			c.expectProblem(http.MethodPost, "/api/v1/library", map[string]string{"entry_id": id}, 404, CodeNotFound)
		}
	}

	// By work ID: one's own works stay, another's above the limit don't.
	works := map[*client]apigen.LibraryEntry{admin: f.theirs, user: f.mine}
	for c, own := range works {
		other := f.mine
		if c == user {
			other = f.theirs
		}
		for _, sub := range []string{"", "/chapters"} {
			c.expectProblem(http.MethodGet, "/api/v1/works/"+other.Work.Id.String()+sub, nil, 404, CodeNotFound)
			if res := c.do(http.MethodGet, "/api/v1/works/"+own.Work.Id.String()+sub, nil); res.status != 200 {
				t.Errorf("own work%s: %d %s", sub, res.status, res.body)
			}
		}
		list := call[apigen.LibraryPage](c, http.MethodGet, "/api/v1/library", nil, 200)
		if len(list.Entries) != 1 || list.Entries[0].Work.Id != own.Work.Id || list.Entries[0].Work.CoverUrl == nil {
			t.Errorf("library %+v", list.Entries)
		} else if res := c.do(http.MethodGet, *list.Entries[0].Work.CoverUrl, nil); res.status != 200 {
			t.Errorf("own cover: %d", res.status)
		}
	}

	// Unrated ones go too once an admin says so, for admins as well.
	f.limit(t, "suggestive", true)
	wantFound(t, "admin, unrated hidden", f.found(t, admin, sessions[admin]), "safe sugg", "porn-theirs safe sugg")
	wantFound(t, "user, unrated hidden", f.found(t, user, sessions[user]), "safe sugg", "erot-mine safe sugg")

	// Raising it shows everything again.
	f.limit(t, "", false)
	for c, s := range sessions {
		wantFound(t, "raised", f.found(t, c, s), everything, everything)
	}

	// A user's own lower ceiling still counts.
	f.limit(t, "erotic", false)
	low, _ := f.h.createUser(admin, "careful", nil) // suggestive
	wantFound(t, "low ceiling", f.found(t, low, f.h.mcpConnect(t, mcpVersions[0], bearer(low.newAPIKey("read")))), "none safe sugg", "none safe sugg")
}

func TestContentLimitDuplicates(t *testing.T) {
	t.Parallel()
	f := newLimitFixture(t)
	f.meta.AddPair(1, "safe", "sugg", 0.9)
	f.meta.AddPair(2, "safe", "erot", 0.8)
	f.meta.AddPair(3, "porn", "sugg", 0.7)
	f.meta.AddPair(4, "safe", "none", 0.6)
	list := func() (ids []int64, left int64) {
		p := call[apigen.DuplicatePage](f.admin, http.MethodGet, "/api/v1/system/meta/duplicates", nil, 200)
		for _, pair := range p.Pairs {
			ids = append(ids, pair.Id)
		}
		if int64(len(ids)) != p.TotalSize {
			t.Errorf("total %d of %v", p.TotalSize, ids)
		}
		return ids, deref(p.FilteredSize)
	}
	f.limit(t, "suggestive", false)
	if ids, left := list(); !slices.Equal(ids, []int64{1, 4}) || left != 2 {
		t.Errorf("pairs %v, %d left out", ids, left)
	}
	for _, id := range []string{"2", "3"} {
		path := "/api/v1/system/meta/duplicates/" + id
		f.admin.expectProblem(http.MethodGet, path, nil, 404, CodeNotFound)
		f.admin.expectProblem(http.MethodPost, path+"/confirm", map[string]string{"keep": "a"}, 404, CodeNotFound)
		f.admin.expectProblem(http.MethodPost, path+"/dismiss", nil, 404, CodeNotFound)
		f.admin.expectProblem(http.MethodPost, path+"/reopen", nil, 404, CodeNotFound)
	}
	f.limit(t, "suggestive", true)
	if ids, left := list(); !slices.Equal(ids, []int64{1}) || left != 3 {
		t.Errorf("unrated hidden: %v, %d", ids, left)
	}
	f.limit(t, "", false)
	if ids, left := list(); len(ids) != 4 || left != 0 {
		t.Errorf("raised: %v, %d", ids, left)
	}
	call[apigen.DuplicatePair](f.admin, http.MethodGet, "/api/v1/system/meta/duplicates/2", nil, 200)
}

// The metadata service keeps a copy of the limit for its duplicate jobs:
// what it missed while away, or lost, reaches it later.
func TestContentLimitReachesMeta(t *testing.T) {
	t.Parallel()
	f := newLimitFixture(t)
	f.meta.AddJob(&metav1.Job{Id: "duplicates", Name: "Find duplicates"})
	erotic := metadatav1.ContentRating_CONTENT_RATING_EROTIC
	f.limit(t, "erotic", false)
	if got := f.meta.DuplicateFilter(); got.GetMaxContentRating() != erotic || got.GetHideUnrated() {
		t.Fatalf("on save %v", got)
	}

	// Away while it changes: it is saved all the same, and no duplicate job
	// runs without it.
	f.meta.SetDown(true)
	f.limit(t, "safe", true)
	if res := f.admin.do(http.MethodPost, "/api/v1/system/meta/jobs/duplicates/run", nil); res.status == 202 {
		t.Error("ran while the metadata service is away")
	}
	f.meta.SetDown(false)
	if got := f.meta.DuplicateFilter(); got.GetMaxContentRating() != erotic {
		t.Fatalf("changed while away %v", got)
	}
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { f.h.meta.KeepDuplicateFilter(ctx); close(done) }()
	safe := metadatav1.ContentRating_CONTENT_RATING_SAFE
	for deadline := time.Now().Add(5 * time.Second); f.meta.DuplicateFilter().GetMaxContentRating() != safe; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("never caught up: %v", f.meta.DuplicateFilter())
		}
	}
	stop()
	<-done

	// A restored database has the old value, or none: a job brings it along.
	f.meta.ResetDuplicateFilter()
	call[apigen.JobRunSummary](f.admin, http.MethodPost, "/api/v1/system/meta/jobs/duplicates/run", nil, 202)
	if got := f.meta.DuplicateFilter(); got.GetMaxContentRating() != safe || !got.GetHideUnrated() {
		t.Fatalf("before the job %v", got)
	}
}

const (
	overLimit = "the work is above the content limit of this instance"
	unrated   = "the work has no content rating, and this instance hides those"
)

type limitedImport struct {
	State, Revision string
	Counts          map[string]int
	AboveLimit      int `json:"above_instance_limit"`
}

// draft makes an MCP import of titles, each "title" or "title=entry_id".
func (f limitFixture) draft(t *testing.T, s *sdk.ClientSession, calls *int, titles ...string) limitedImport {
	t.Helper()
	imp := mcpTool[mcpImport](t, s, calls, "import_start", obj{"name": "Mine"})
	var items []obj
	for i, title := range titles {
		title, id, _ := strings.Cut(title, "=")
		it := obj{"ref": strconv.Itoa(i), "title": title, "authors": []string{"A. Author"}}
		if id != "" {
			it["entry_id"] = id
		}
		items = append(items, it)
	}
	mcpTool[mcpAdded](t, s, calls, "import_add_items", obj{"import_id": imp.ID, "items": items})
	mcpTool[mcpImport](t, s, calls, "import_preview", obj{"import_id": imp.ID})
	mcpWait(t, s, calls, imp.ID, "previewing")
	return limitStatus(t, s, calls, imp.ID)
}

func limitStatus(t *testing.T, s *sdk.ClientSession, calls *int, id string) limitedImport {
	t.Helper()
	return mcpTool[struct{ Imports []limitedImport }](t, s, calls, "import_status", obj{"import_id": id}).Imports[0]
}

// items lists idx: outcome, message and candidates of an import.
func limitItems(c *client, id string) []string {
	var out []string
	for _, it := range call[apigen.ImportItemPage](c, http.MethodGet, "/api/v1/me/imports/"+id+"/items?page_size=100", nil, 200).Items {
		var cands []string
		for _, cand := range it.Candidates {
			cands = append(cands, cand.EntryId)
		}
		slices.Sort(cands)
		line := string(it.Outcome) + " " + deref(it.EntryId) + " [" + strings.Join(cands, " ") + "]"
		if m := deref(it.Message); m != "" && it.Outcome == apigen.ImportOutcomeNotAllowed {
			line += " " + m
		}
		out = append(out, line)
	}
	return out
}

func TestContentLimitImport(t *testing.T) {
	t.Parallel()
	for _, who := range []string{"admin", "user"} {
		t.Run(who, func(t *testing.T) {
			t.Parallel()
			f := newLimitFixture(t)
			// Two entries go by one title, one of them above the limit.
			for id, rating := range map[string]metadatav1.ContentRating{
				"twin-safe": metadatav1.ContentRating_CONTENT_RATING_SAFE, "twin-erot": metadatav1.ContentRating_CONTENT_RATING_EROTIC,
			} {
				f.meta.AddEntry(&metav1.Entry{Id: id, Title: "Twin Lantern", ContentRating: rating, Type: metadatav1.EntryType_ENTRY_TYPE_MANGA,
					Titles:  []*metadatav1.Title{{Text: "Twin Lantern", Language: "en", IsPrimary: true}},
					Credits: []*metadatav1.Credit{{Person: &metadatav1.Person{Name: "A. Author"}, Role: metadatav1.PersonRole_PERSON_ROLE_AUTHOR}}})
			}
			c, kept := f.user, "Saffron Bridge"
			keptID := "erot-mine"
			if who == "admin" {
				c, kept, keptID = f.admin, "Glacier Piano", "porn-theirs"
			}
			s := f.h.mcpConnect(t, mcpVersions[0], bearer(c.newAPIKey("read", "write")))
			calls := 0
			f.limit(t, "suggestive", true)
			imp := f.draft(t, s, &calls, "Quartz Meadow", "Copper Sparrow", "Nimbus Orchard=porn", "Juniper Vault", kept, "Twin Lantern")
			id := mcpTool[mcpStatus](t, s, &calls, "import_status", obj{}).Imports[0].ID
			want := []string{
				"ready safe []",
				"not_allowed  [] " + overLimit,
				"not_allowed  [] " + overLimit,
				"not_allowed  [] " + unrated,
				"in_library " + keptID + " []",
			}
			got := limitItems(c, id)
			if len(got) != 6 || !slices.Equal(got[:5], want) || strings.Contains(got[5], "twin-erot") {
				t.Fatalf("items %q", got)
			}
			if imp.AboveLimit != 3 || imp.Counts["not_allowed"] != 3 || imp.Counts["in_library"] != 1 {
				t.Errorf("counts %+v", imp)
			}
			mcpItems := mcpPages(t, s, &calls, id, "not_allowed")
			if len(mcpItems.Items) != 3 || mcpItems.Items[0].Message != overLimit {
				t.Errorf("mcp items %+v", mcpItems)
			}

			// After raising the limit, matching again finds them.
			f.limit(t, "", false)
			mcpTool[mcpImport](t, s, &calls, "import_preview", obj{"import_id": id, "rematch": []string{"not_allowed", "needs_choice"}})
			mcpWait(t, s, &calls, id, "previewing")
			got = limitItems(c, id)
			if !slices.Equal(got[1:4], []string{"ready erot []", "ready porn []", "ready none []"}) {
				t.Errorf("raised %q", got)
			}
			// A title two entries go by is offered again with both.
			if got[5] != "needs_choice  [twin-erot twin-safe]" {
				t.Errorf("raised twin %q", got[5])
			}

			// Lowered between preview and apply: what was offered isn't any
			// more, and apply adds nothing above the limit.
			f.limit(t, "suggestive", false)
			if got := limitItems(c, id); strings.Contains(got[5], "twin-erot") {
				t.Errorf("a stored candidate above the limit: %q", got[5])
			}
			now := limitStatus(t, s, &calls, id)
			mcpTool[mcpImport](t, s, &calls, "import_apply", obj{"import_id": id, "counts": now.Counts, "revision": now.Revision})
			mcpWait(t, s, &calls, id, "applying")
			got = limitItems(c, id)
			if got[1] != "not_allowed erot [] "+overLimit || got[2] != "not_allowed porn [] "+overLimit || !strings.HasPrefix(got[3], "ready") {
				t.Errorf("applied %q", got)
			}
			var added []string
			for _, e := range call[apigen.LibraryPage](c, http.MethodGet, "/api/v1/library?page_size=100", nil, 200).Entries {
				added = append(added, e.Work.EntryId)
			}
			slices.Sort(added)
			want = []string{keptID, "none", "safe"}
			slices.Sort(want)
			if !slices.Equal(added, want) {
				t.Errorf("library %v, want %v", added, want)
			}
		})
	}
}

// A backup is matched again for what was refused, and nothing else; a choice
// above the limit isn't taken.
func TestContentLimitBackupImport(t *testing.T) {
	t.Parallel()
	f := newImportFixture(t, true)
	limit := func(body map[string]any) {
		call[apigen.CatalogSettings](f.admin, http.MethodPut, "/api/v1/system/catalog/settings", body, 200)
	}
	limit(map[string]any{"hide_unrated": false, "max_content_rating": "erotic"})
	imp := waitImport(t, f.admin, f.admin.uploadImport(importBackup().File(), 202).Id)
	items := importItems(t, f.admin, imp.Id, "")
	if it := items[7]; it.Outcome != apigen.ImportOutcomeNotAllowed || deref(it.Message) != overLimit || len(it.Candidates) != 0 {
		t.Fatalf("over the limit %+v", it)
	}
	for _, c := range imp.Outcomes {
		want := 0
		if c.Outcome == apigen.ImportOutcomeNotAllowed {
			want = 1
		}
		if deref(c.AboveInstanceLimit) != want {
			t.Errorf("%s above the limit: %d", c.Outcome, deref(c.AboveInstanceLimit))
		}
	}
	path := "/api/v1/me/imports/" + imp.Id.String()
	// No link by hand either.
	res := f.admin.do(http.MethodPost, path+"/items/3/resolve", map[string]any{"entry_id": "e4"})
	if res.status == 200 {
		t.Errorf("chose an entry above the limit: %s", res.body)
	}
	f.admin.expectProblem(http.MethodPost, path+"/rematch", nil, 409, "import_state")

	limit(map[string]any{"hide_unrated": false})
	call[apigen.Import](f.admin, http.MethodPost, path+"/rematch", map[string]any{"outcomes": []string{"not_allowed"}}, 202)
	waitImport(t, f.admin, imp.Id)
	if it := importItems(t, f.admin, imp.Id, "")[7]; it.Outcome != apigen.ImportOutcomeSourceMissing || deref(it.EntryId) != "e4" {
		t.Errorf("raised %+v", it)
	}
}

// An item whose only candidates are above the limit says so, rather than "not
// found", and a backup offers them once the limit is raised.
func TestContentLimitImportSaysWhyNothingIsOffered(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		rating metadatav1.ContentRating
		why    string
	}{
		"above the limit": {metadatav1.ContentRating_CONTENT_RATING_EROTIC, "the only works it might be are above the content limit of this instance"},
		"unrated":         {metadatav1.ContentRating_CONTENT_RATING_UNKNOWN, "the only works it might be have no content rating, and this instance hides those"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newImportFixture(t, true)
			// The backup's item 1 is unsure: the title, but another author.
			f.meta.SetRating("e2", c.rating)
			limit := func(body map[string]any) {
				call[apigen.CatalogSettings](f.admin, http.MethodPut, "/api/v1/system/catalog/settings", body, 200)
			}
			limit(map[string]any{"hide_unrated": true, "max_content_rating": "suggestive"})
			imp := waitImport(t, f.admin, f.admin.uploadImport(importBackup().File(), 202).Id)
			if it := importItems(t, f.admin, imp.Id, "")[1]; it.Outcome != apigen.ImportOutcomeNotAllowed || deref(it.Message) != c.why || len(it.Candidates) != 0 {
				t.Fatalf("item %+v %q", it, deref(it.Message))
			}
			for _, o := range imp.Outcomes {
				if o.Outcome == apigen.ImportOutcomeNotAllowed && deref(o.AboveInstanceLimit) != o.Series {
					t.Errorf("counted %+v", o)
				}
			}
			limit(map[string]any{"hide_unrated": false})
			call[apigen.Import](f.admin, http.MethodPost, "/api/v1/me/imports/"+imp.Id.String()+"/rematch", map[string]any{"outcomes": []string{"not_allowed"}}, 202)
			waitImport(t, f.admin, imp.Id)
			if it := importItems(t, f.admin, imp.Id, "")[1]; it.Outcome != apigen.ImportOutcomeNeedsChoice || len(it.Candidates) != 1 || it.Candidates[0].EntryId != "e2" {
				t.Errorf("raised %+v", it)
			}
		})
	}
}

// A work whose entry was merged into that of another work, and that isn't
// joined with it yet, is still the reader's own: an import adds its reading
// there while the other one is above the limit.
func TestContentLimitImportIntoAWorkWaitingToJoin(t *testing.T) {
	t.Parallel()
	f := newLibraryFixtureOn(t, newHarness(t, withMCP()))
	admin := f.admin
	user, _ := f.h.createUser(admin, "grown", map[string]any{"content_rating_ceiling": "pornographic", "may_add": true})
	for _, id := range []string{"e1", "e2"} {
		f.meta.SetRating(id, metadatav1.ContentRating_CONTENT_RATING_EROTIC)
	}
	call[apigen.LibraryEntry](admin, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "e1"}, 201)
	own := call[apigen.LibraryEntry](user, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "e2"}, 201)
	f.meta.AddPair(1, "e1", "e2", 0.95)
	f.meta.Merge("e2", "e1")
	call[apigen.ConfirmedDuplicate](admin, http.MethodPost, "/api/v1/system/meta/duplicates/1/confirm", nil, 200)
	call[apigen.CatalogSettings](admin, http.MethodPut, "/api/v1/system/catalog/settings", map[string]any{"hide_unrated": false, "max_content_rating": "suggestive"}, 200)

	s := f.h.mcpConnect(t, mcpVersions[0], bearer(user.newAPIKey("read", "write")))
	calls := 0
	imp := mcpTool[mcpImport](t, s, &calls, "import_start", obj{"name": "Mine"})
	mcpTool[mcpAdded](t, s, &calls, "import_add_items", obj{"import_id": imp.ID, "items": []obj{
		{"ref": "by title", "title": "The Lantern Keeper", "authors": []string{"A. Author"}},
		{"ref": "chosen", "title": "Salt and Iron", "authors": []string{"Somebody Else"}, "entry_id": "e2"},
	}})
	mcpTool[mcpImport](t, s, &calls, "import_preview", obj{"import_id": imp.ID})
	mcpWait(t, s, &calls, imp.ID, "previewing")
	check := func(when string) {
		t.Helper()
		for _, it := range call[apigen.ImportItemPage](user, http.MethodGet, "/api/v1/me/imports/"+imp.ID+"/items", nil, 200).Items {
			if it.Outcome != apigen.ImportOutcomeInLibrary || it.WorkId == nil || *it.WorkId != own.Work.Id {
				t.Errorf("%s: %s %v %q", when, it.Outcome, it.WorkId, deref(it.Message))
			}
		}
	}
	check("preview")
	now := limitStatus(t, s, &calls, imp.ID)
	mcpTool[mcpImport](t, s, &calls, "import_apply", obj{"import_id": imp.ID, "counts": now.Counts, "revision": now.Revision})
	mcpWait(t, s, &calls, imp.ID, "applying")
	check("applied")
	if l := call[apigen.LibraryPage](user, http.MethodGet, "/api/v1/library", nil, 200); len(l.Entries) != 1 {
		t.Errorf("library %+v", l.Entries)
	}
}

// Works an admin keeps apart don't wait to be joined, though their entries
// were merged: what was read of one isn't marked in the other.
func TestContentLimitImportKeptApart(t *testing.T) {
	t.Parallel()
	f := newLibraryFixtureOn(t, newHarness(t, withMCP()))
	admin := f.admin
	user, _ := f.h.createUser(admin, "grown", map[string]any{"content_rating_ceiling": "pornographic", "may_add": true})
	for _, id := range []string{"e1", "e2"} {
		f.meta.SetRating(id, metadatav1.ContentRating_CONTENT_RATING_EROTIC)
	}
	// The source's "Salt and Iron" is e2, so that work has chapters to mark.
	f.plugin.Sources[0].Series[1].Series.Authors = []string{"Somebody Else"}
	call[apigen.LibraryEntry](admin, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "e1"}, 201)
	own := call[apigen.LibraryEntry](user, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "e2"}, 201)
	work := "/api/v1/works/" + own.Work.Id.String()
	waitChapters(t, user, own.Work.Id.String(), func(cs []apigen.UnifiedChapter) bool { return len(cs) > 0 })
	waitWorkMatched(t, user, own.Work.Id.String())
	f.meta.AddPair(1, "e1", "e2", 0.95)
	f.meta.Merge("e2", "e1")
	call[apigen.ConfirmedDuplicate](admin, http.MethodPost, "/api/v1/system/meta/duplicates/1/confirm", nil, 200)
	pairs := call[apigen.WorkJoinList](admin, http.MethodGet, "/api/v1/system/joins", nil, 200)
	if len(pairs.Joins) != 1 {
		t.Fatalf("pairs %+v", pairs.Joins)
	}
	call[struct{}](admin, http.MethodPut, "/api/v1/system/joins/"+pairs.Joins[0].Id.String()+"/apart", nil, 204)
	call[apigen.CatalogSettings](admin, http.MethodPut, "/api/v1/system/catalog/settings", map[string]any{"hide_unrated": false, "max_content_rating": "suggestive"}, 200)

	s := f.h.mcpConnect(t, mcpVersions[0], bearer(user.newAPIKey("read", "write")))
	calls := 0
	imp := mcpTool[mcpImport](t, s, &calls, "import_start", obj{"name": "Mine"})
	mcpTool[mcpAdded](t, s, &calls, "import_add_items", obj{"import_id": imp.ID, "items": []obj{
		{"ref": "other", "title": "The Lantern Keeper", "authors": []string{"A. Author"}, "read_through": 3},
		{"ref": "own", "title": "Salt and Iron", "authors": []string{"Somebody Else"}, "entry_id": "e2"},
	}})
	mcpTool[mcpImport](t, s, &calls, "import_preview", obj{"import_id": imp.ID})
	mcpWait(t, s, &calls, imp.ID, "previewing")
	now := limitStatus(t, s, &calls, imp.ID)
	mcpTool[mcpImport](t, s, &calls, "import_apply", obj{"import_id": imp.ID, "counts": now.Counts, "revision": now.Revision})
	mcpWait(t, s, &calls, imp.ID, "applying")

	items := call[apigen.ImportItemPage](user, http.MethodGet, "/api/v1/me/imports/"+imp.ID+"/items", nil, 200).Items
	if it := items[0]; it.Outcome != apigen.ImportOutcomeNotAllowed || it.WorkId != nil {
		t.Errorf("other: %s %v %q", it.Outcome, it.WorkId, deref(it.Message))
	}
	if p := call[apigen.WorkProgress](user, http.MethodGet, work+"/progress", nil, 200); len(p.Chapters) != 0 {
		t.Errorf("marked read in the other work: %+v", p.Chapters)
	}
	// Adding from a source doesn't offer the other work either: a second
	// series of it, attached to nothing.
	f.plugin.Sources[0].Series = append(f.plugin.Sources[0].Series, &plugintest.Series{Series: &sourcev1.Series{
		Key: "/series/7", Title: "The Lantern Keeper", Authors: []string{"A. Author"},
	}})
	res := call[apigen.AddFromSourceResult](user, http.MethodPost, "/api/v1/library/from-source", map[string]string{"source_id": "fake:1001", "key": "/series/7"}, 200)
	if res.Entry != nil || slices.ContainsFunc(res.Candidates, func(c apigen.EntryCandidate) bool { return c.Entry.Id == "e1" }) {
		t.Errorf("from source %+v", res)
	}
}

// A series of a library work above the limit is still matched to it when added
// from its source.
func TestContentLimitAddFromSourceToOwnWork(t *testing.T) {
	t.Parallel()
	f := newLibraryFixture(t)
	user, admin := f.user, f.admin
	f.meta.SetRating("e1", metadatav1.ContentRating_CONTENT_RATING_UNKNOWN)
	own := call[apigen.LibraryEntry](user, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "e1"}, 201)
	other, _ := f.h.createUser(admin, "other", nil)
	call[apigen.CatalogSettings](admin, http.MethodPut, "/api/v1/system/catalog/settings", map[string]any{"hide_unrated": true}, 200)
	add := func(c *client) apigen.AddFromSourceResult {
		return call[apigen.AddFromSourceResult](c, http.MethodPost, "/api/v1/library/from-source", map[string]string{"source_id": "fake:1001", "key": "/series/1"}, 200)
	}
	if res := add(user); res.Entry == nil || res.Entry.Work.Id != own.Work.Id {
		t.Errorf("own %+v", res)
	}
	res := add(other)
	if res.Added || slices.ContainsFunc(res.Candidates, func(c apigen.EntryCandidate) bool { return c.Entry.Id == "e1" }) {
		t.Errorf("other's %+v", res)
	}
}
