// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	metav1 "github.com/panelarr/meta/gen/panelarr/meta/v1"
	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"

	"github.com/panelarr/server/internal/api/apigen"
	"github.com/panelarr/server/internal/auth"
	"github.com/panelarr/server/internal/mcp"
	"github.com/panelarr/server/internal/meta/metatest"
)

var mcpImportTools = []string{
	"import_add_items", "import_apply", "import_items", "import_preview", "import_resolve", "import_start", "import_status",
}

type mcpImport struct {
	ID, Name, Format, Origin, State, URL string
	Revision                             string
	Done, Total, Items                   int
	Counts                               map[string]int
	Results                              map[string]int
	Waiting                              *struct{ Series, Chapters int }
	Limits                               map[string]int
}

type mcpStatus struct{ Imports []mcpImport }

type mcpAdded struct {
	Results []struct{ Ref, Status, Field, Reason string }

	Accepted, Replaced, Invalid, Items int
}

type mcpItems struct {
	Items []struct {
		Idx, Year                                          int
		Ref, Title, Type, Outcome, Result, Message, Author string
		Added                                              *bool
		Authors                                            []string
		MoreCandidates                                     int `json:"more_candidates"`
		Candidates                                         []struct {
			EntryID   string `json:"entry_id"`
			Title     string
			Year      int
			Type      string
			Authors   []string
			InLibrary bool `json:"in_library"`
		}
	}
	NextPageToken string `json:"next_page_token"`
}

type mcpResolved struct {
	Results []struct {
		Idx                   int
		Status, Code, Message string
	}
	Resolved, Skipped, Refused int
}

type mcpImportFixture struct {
	h     *harness
	meta  *metatest.Fake
	admin *client
	user  *client
}

func newMCPImportFixture(t *testing.T, opts ...harnessOpt) mcpImportFixture {
	t.Helper()
	h := newHarness(t, append([]harnessOpt{withMCP()}, opts...)...)
	admin, _ := h.setupAdmin()
	fake := metatest.New(t)
	fake.SetProviders(map[string]int64{"books": 1})
	call[apigen.MetaConnection](admin, http.MethodPut, "/api/v1/system/meta", map[string]string{"url": fake.URL, "api_key": metatest.AdminKey}, 200)
	user, _ := h.createUser(admin, "reader", nil)
	return mcpImportFixture{h: h, meta: fake, admin: admin, user: user}
}

func (f mcpImportFixture) add(id, title, author string, year int) {
	f.meta.AddEntry(&metav1.Entry{
		Id: id, Title: title, ContentRating: metadatav1.ContentRating_CONTENT_RATING_SAFE, Type: metadatav1.EntryType_ENTRY_TYPE_MANGA,
		Titles:  []*metadatav1.Title{{Text: title, Language: "en", IsPrimary: true}},
		Credits: []*metadatav1.Credit{{Person: &metadatav1.Person{Name: author}, Role: metadatav1.PersonRole_PERSON_ROLE_AUTHOR}},
		Dates:   &metadatav1.Dates{Start: &metadatav1.PartialDate{Year: int32(year)}},
	})
}

// madeUp is a made-up word for a number, no two alike and none inside
// another.
func madeUp(n int) string {
	syllables := []string{"ba", "ko", "mi", "ru", "ze", "ta", "no", "pi", "vu", "le"}
	return "Q" + syllables[n/1000%10] + syllables[n/100%10] + syllables[n/10%10] + syllables[n%10] + "x"
}

// mcpTool calls a tool, waiting when the call rate says so.
func mcpTool[T any](t *testing.T, s *sdk.ClientSession, calls *int, name string, args any) T {
	t.Helper()
	for {
		*calls++
		out, msg := callTool[T](t, s, name, args)
		if strings.Contains(msg, "rate_limited") {
			time.Sleep(time.Second)
			continue
		}
		if msg != "" {
			t.Fatalf("%s: %s", name, msg)
		}
		return out
	}
}

func mcpWait(t *testing.T, s *sdk.ClientSession, calls *int, id, while string) mcpImport {
	t.Helper()
	deadline := time.Now().Add(5 * time.Minute)
	for {
		imp := mcpTool[mcpStatus](t, s, calls, "import_status", obj{"import_id": id}).Imports[0]
		if imp.State != while {
			return imp
		}
		if time.Now().After(deadline) {
			t.Fatalf("still %s: %+v", while, imp)
		}
		time.Sleep(2 * time.Second)
	}
}

func mcpPages(t *testing.T, s *sdk.ClientSession, calls *int, id, outcome string) mcpItems {
	t.Helper()
	var all mcpItems
	args := obj{"import_id": id, "outcome": outcome, "page_size": 50}
	for {
		page := mcpTool[mcpItems](t, s, calls, "import_items", args)
		all.Items = append(all.Items, page.Items...)
		if page.NextPageToken == "" {
			return all
		}
		args["page_token"] = page.NextPageToken
	}
}

// libraryState is every row an import may change, as text.
func (f mcpImportFixture) libraryState(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, table := range []string{
		"works", "library_entries", "source_series", "chapters", "progress", "bookmarks", "history_hidden", "history_cleared", "library_views",
	} {
		var rows string
		err := f.h.st.Pool.QueryRow(context.Background(), fmt.Sprintf(
			`SELECT count(*) || E'\n' || coalesce(string_agg(to_jsonb(x)::text, E'\n' ORDER BY to_jsonb(x)::text), '') FROM %s x`, table)).Scan(&rows)
		if err != nil {
			t.Fatal(err)
		}
		out[table] = rows
	}
	return out
}

// TestMCPImportListTwice imports 250 made-up titles through the tools
// alone, twice: 130 are clear, 60 need a choice and 60 aren't in the
// catalogue. That takes several calls to add them (100 at a time) and
// several pages to read each group (50 a page). The second run changes
// nothing.
func TestMCPImportListTwice(t *testing.T) {
	t.Parallel()
	const clear, unclear, unknown = 130, 60, 60
	f := newMCPImportFixture(t)
	var items []obj
	want := map[int]string{} // idx of an unclear item: its entry
	for i := range clear + unclear + unknown {
		title, year := "The "+madeUp(i)+" Story", 2000+i%20
		item := obj{"ref": fmt.Sprint("r", i), "title": title, "year": year, "type": "manga"}
		switch {
		case i < clear:
			item["authors"] = []string{"Author " + madeUp(i)}
			f.add(fmt.Sprint("c", i), title, "Author "+madeUp(i), year)
		case i < clear+unclear:
			// Two works of one title, years apart, and no author to tell.
			f.add(fmt.Sprint("a", i), title, "First "+madeUp(i), year)
			f.add(fmt.Sprint("b", i), title, "Second "+madeUp(i), year+30)
			want[i] = fmt.Sprint("a", i)
		}
		if i%10 == 0 {
			item["read_through"] = 3
			item["chapters"] = []obj{{"number": 1, "read": true, "read_at": "2025-01-10T20:00:00Z"}}
		}
		items = append(items, item)
	}
	key := f.user.newAPIKey("read", "write")
	s := f.h.mcpConnect(t, mcpVersions[0], bearer(key))

	run := func(first bool) (time.Duration, int) {
		t.Helper()
		start, calls := time.Now(), 0
		imp := mcpTool[mcpImport](t, s, &calls, "import_start", obj{"name": "Made-up library"})
		if imp.State != "draft" || imp.Origin != "assistant" || imp.Items != 0 || imp.Limits["items_per_call"] != 100 ||
			imp.URL != mcpOrigin+"/settings/imports/"+imp.ID {
			t.Fatalf("draft %+v", imp)
		}
		for batch := range slices.Chunk(items, 100) {
			if added := mcpTool[mcpAdded](t, s, &calls, "import_add_items", obj{"import_id": imp.ID, "items": batch}); added.Accepted != len(batch) {
				t.Fatalf("added %+v", added)
			}
		}
		mcpTool[mcpImport](t, s, &calls, "import_preview", obj{"import_id": imp.ID})
		preview := mcpWait(t, s, &calls, imp.ID, "previewing")
		wantCounts := map[string]int{"ready": clear, "needs_choice": unclear, "not_found": unknown}
		if !first {
			wantCounts = map[string]int{"in_library": clear, "needs_choice": unclear, "not_found": unknown}
		}
		if preview.State != "preview" || !maps.Equal(nonZeroCounts(preview.Counts), wantCounts) {
			t.Fatalf("preview %+v", preview)
		}

		// The unclear ones, with all it takes to decide: pick by the year.
		open := mcpPages(t, s, &calls, imp.ID, "needs_choice")
		if len(open.Items) != unclear {
			t.Fatalf("%d open", len(open.Items))
		}
		var choices []obj
		for _, it := range open.Items {
			if it.Message == "" && len(it.Candidates) != 2 {
				t.Fatalf("item %+v", it)
			}
			for _, c := range it.Candidates {
				if c.Year == it.Year {
					if c.Title != it.Title || c.Type != "manga" || len(c.Authors) != 1 || !strings.HasPrefix(c.Authors[0], "First ") || c.InLibrary == first {
						t.Fatalf("candidate %+v", c)
					}
					if c.EntryID != want[it.Idx] {
						t.Fatalf("item %d: %s", it.Idx, c.EntryID)
					}
					choices = append(choices, obj{"idx": it.Idx, "entry_id": c.EntryID})
				}
			}
		}
		for batch := range slices.Chunk(choices, 100) {
			if got := mcpTool[mcpResolved](t, s, &calls, "import_resolve", obj{"import_id": imp.ID, "choices": batch}); got.Resolved != len(batch) {
				t.Fatalf("resolved %+v", got)
			}
		}
		if n := len(mcpPages(t, s, &calls, imp.ID, "not_found").Items); n != unknown {
			t.Fatalf("%d not found", n)
		}
		now := mcpTool[mcpStatus](t, s, &calls, "import_status", obj{"import_id": imp.ID}).Imports[0]
		mcpTool[mcpImport](t, s, &calls, "import_apply", obj{"import_id": imp.ID, "counts": now.Counts, "revision": now.Revision})
		done := mcpWait(t, s, &calls, imp.ID, "applying")
		// The clear and unclear works with reading, one in ten, wait for
		// chapters that no source has brought: the second list waits for
		// them too, which counts as applied.
		results := map[string]int{"applied": clear + unclear}
		if !first {
			results = map[string]int{"applied": (clear + unclear) / 10, "already_imported": (clear + unclear) * 9 / 10}
		}
		if done.State != "done" || !maps.Equal(done.Results, results) || done.Waiting == nil || done.Waiting.Series != (clear+unclear)/10 {
			t.Fatalf("done %+v", done)
		}
		took := time.Since(start)
		waitQuiet(t, f.h)
		return took, calls
	}

	f.meta.Calls()
	took, calls := run(true)
	search, entry, lookup := f.meta.Calls()
	t.Logf("first run: %s, %d tool calls; metadata calls: %d searches, %d entries, %d lookups", took, calls, search, entry, lookup)
	before := f.libraryState(t)
	if !strings.HasPrefix(before["library_entries"], fmt.Sprintf("%d\n", clear+unclear)) {
		t.Fatalf("library: %.20s", before["library_entries"])
	}

	took, calls = run(false)
	t.Logf("second run: %s, %d tool calls", took, calls)
	for table, rows := range f.libraryState(t) {
		if rows != before[table] {
			t.Errorf("the second run changed %s", table)
		}
	}
}

func nonZeroCounts(m map[string]int) map[string]int {
	out := maps.Clone(m)
	maps.DeleteFunc(out, func(_ string, n int) bool { return n == 0 })
	return out
}

func TestMCPImportToolsContract(t *testing.T) {
	t.Parallel()
	f := newMCPImportFixture(t)
	s := f.h.mcpConnect(t, mcpVersions[0], bearer(f.user.newAPIKey("read", "write")))
	tools, err := s.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range tools.Tools {
		if !strings.HasPrefix(tool.Name, "import_") {
			continue
		}
		names = append(names, tool.Name)
		reads := tool.Name == "import_status" || tool.Name == "import_items"
		if tool.Annotations.ReadOnlyHint != reads {
			t.Errorf("%s: read only %v", tool.Name, tool.Annotations.ReadOnlyHint)
		}
		if tool.Name != "import_add_items" {
			continue
		}
		// The item an assistant is told about is the API's, field for field.
		raw, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatal(err)
		}
		var schema struct {
			Properties struct {
				Items struct {
					Items struct{ Properties map[string]any }
				}
			}
		}
		if err := json.Unmarshal(raw, &schema); err != nil {
			t.Fatal(err)
		}
		spec, err := apigen.GetSpec()
		if err != nil {
			t.Fatal(err)
		}
		got := slices.Sorted(maps.Keys(schema.Properties.Items.Items.Properties))
		if want := slices.Sorted(maps.Keys(spec.Components.Schemas["ImportListItem"].Value.Properties)); !slices.Equal(got, want) {
			t.Errorf("item fields %v, the API has %v", got, want)
		}
	}
	if !slices.Equal(names, mcpImportTools) {
		t.Fatalf("tools %v", names)
	}

	// An ID goes into a URL path: nothing else gets there.
	for _, name := range mcpImportTools {
		if name == "import_start" {
			continue
		}
		for _, id := range []string{"..", "../../users", "x/apply", ""} {
			if name == "import_status" && id == "" {
				continue
			}
			if _, msg := callTool[obj](t, s, name, obj{"import_id": id}); !strings.Contains(msg, "validating") {
				t.Errorf("%s %q: %q", name, id, msg)
			}
		}
	}
}

// TestMCPImportRules: the tools keep the API's rules, and only the user's
// own imports are reachable.
func TestMCPImportRules(t *testing.T) {
	t.Parallel()
	var logs lockedBuffer
	f := newMCPImportFixture(t, withLog(slog.New(slog.NewJSONHandler(&logs, nil))))
	// A direction override and line breaks in what comes from outside.
	dirty := "Odd Title" + string(rune(0x202E))
	f.add("e1", dirty, "First\n\t"+dirty, 2001)
	f.add("e2", dirty, "Second", 2002)
	key := f.user.newAPIKey("read", "write")
	s := f.h.mcpConnect(t, mcpVersions[1], bearer(key))
	calls := 0

	imp := mcpTool[mcpImport](t, s, &calls, "import_start", obj{"name": "Mine"})
	// The same name is the same draft.
	if again := mcpTool[mcpImport](t, s, &calls, "import_start", obj{"name": "Mine"}); again.ID != imp.ID {
		t.Fatalf("another draft %+v", again)
	}
	if _, msg := callTool[mcpImport](t, s, "import_start", obj{"name": "Other"}); !strings.Contains(msg, "import_draft_open") {
		t.Errorf("second draft: %q", msg)
	}
	added := mcpTool[mcpAdded](t, s, &calls, "import_add_items", obj{"import_id": imp.ID, "items": []obj{
		{"ref": "1", "title": "Odd Title"}, {"ref": "2", "title": " "},
	}})
	if added.Accepted != 1 || added.Invalid != 1 || added.Results[1].Field != "title" || added.Results[1].Reason == "" {
		t.Fatalf("added %+v", added)
	}
	zero := map[string]int{"pending": 0, "ready": 0, "in_library": 0, "source_missing": 0, "needs_choice": 0, "not_found": 0, "not_allowed": 0}
	if _, msg := callTool[mcpImport](t, s, "import_apply", obj{"import_id": imp.ID, "counts": zero, "revision": "000000000000"}); msg == "" {
		t.Error("a draft was applied")
	}
	mcpTool[mcpImport](t, s, &calls, "import_preview", obj{"import_id": imp.ID})
	preview := mcpWait(t, s, &calls, imp.ID, "previewing")

	open := mcpPages(t, s, &calls, imp.ID, "needs_choice")
	if len(open.Items) != 1 || len(open.Items[0].Candidates) != 2 {
		t.Fatalf("open %+v", open)
	}
	for _, c := range open.Items[0].Candidates {
		if c.Title != "Odd Title" || (c.EntryID == "e1" && c.Authors[0] != "First Odd Title") {
			t.Fatalf("not cleaned: %+v", c)
		}
	}

	// Counts that aren't the import's: nothing starts.
	wrong := maps.Clone(preview.Counts)
	wrong["ready"]++
	if _, msg := callTool[mcpImport](t, s, "import_apply", obj{"import_id": imp.ID, "counts": wrong, "revision": preview.Revision}); !strings.Contains(msg, "import_changed") {
		t.Errorf("wrong counts: %q", msg)
	}
	// Counts that were right before a choice aren't any more.
	if got := mcpTool[mcpResolved](t, s, &calls, "import_resolve", obj{"import_id": imp.ID, "choices": []obj{
		{"idx": 0, "entry_id": "e1", "skip": true}, {"idx": 0, "entry_id": "nope"}, {"idx": 9, "skip": true},
	}}); got.Refused != 3 {
		t.Fatalf("refusals %+v", got)
	}
	mcpTool[mcpResolved](t, s, &calls, "import_resolve", obj{"import_id": imp.ID, "choices": []obj{{"idx": 0, "entry_id": "e1"}}})
	if _, msg := callTool[mcpImport](t, s, "import_apply", obj{"import_id": imp.ID, "counts": preview.Counts, "revision": preview.Revision}); !strings.Contains(msg, "import_changed") {
		t.Errorf("stale counts: %q", msg)
	}
	if got := mcpTool[mcpStatus](t, s, &calls, "import_status", obj{}); len(got.Imports) != 1 || got.Imports[0].State != "preview" {
		t.Fatalf("status %+v", got)
	}

	// Matching again goes through import_preview.
	if _, msg := callTool[mcpImport](t, s, "import_preview", obj{"import_id": imp.ID, "rematch": []string{"not_found"}}); !strings.Contains(msg, "import_nothing_to_match") {
		t.Errorf("rematch: %q", msg)
	}

	// Another user, the admin too, reaches none of it.
	other := f.h.mcpConnect(t, mcpVersions[0], bearer(f.admin.newAPIKey("read", "write")))
	for name, args := range map[string]obj{
		"import_add_items": {"import_id": imp.ID, "items": []obj{{"ref": "3", "title": "T"}}},
		"import_preview":   {"import_id": imp.ID},
		"import_status":    {"import_id": imp.ID},
		"import_items":     {"import_id": imp.ID},
		"import_resolve":   {"import_id": imp.ID, "choices": []obj{{"idx": 0, "skip": true}}},
		"import_apply":     {"import_id": imp.ID, "counts": preview.Counts, "revision": preview.Revision},
	} {
		if _, msg := callTool[obj](t, other, name, args); !strings.Contains(msg, "no such import") {
			t.Errorf("%s of another user: %q", name, msg)
		}
	}
	if got := mcpTool[mcpStatus](t, other, &calls, "import_status", obj{}); len(got.Imports) != 0 {
		t.Fatalf("another's imports %+v", got)
	}

	// A read key reads and changes nothing.
	read := f.h.mcpConnect(t, mcpVersions[0], bearer(f.user.newAPIKey("read")))
	if got := mcpTool[mcpStatus](t, read, &calls, "import_status", obj{}); len(got.Imports) != 1 {
		t.Fatalf("read key %+v", got)
	}
	if _, msg := callTool[obj](t, read, "import_apply", obj{"import_id": imp.ID, "counts": preview.Counts, "revision": preview.Revision}); !strings.Contains(msg, "insufficient_scope") {
		t.Errorf("apply with a read key: %q", msg)
	}

	out := logs.String()
	for _, w := range []string{`"tool":"import_start"`, `"import":"` + imp.ID + `"`} {
		if !strings.Contains(out, w) {
			t.Errorf("no %s in the log", w)
		}
	}
	if strings.Contains(out, key) || strings.Contains(out, "Odd") {
		t.Error("the key or a title is logged")
	}
}

// A tool that doesn't say how many calls it makes is charged for each one
// it makes, not for one.
func TestMCPCountsEveryAPICall(t *testing.T) {
	t.Parallel()
	made := 0
	h := newHarness(t, withMCP(), func(d *Deps) {
		d.mcpTools = []func(*mcp.Server){func(s *mcp.Server) {
			mcp.Add(s, mcp.Tool[struct{}, struct{}]{
				Name: "many_calls", Description: "calls", Scope: auth.ScopeRead,
				Run: func(ctx context.Context, api *mcp.API, _ struct{}) (struct{}, error) {
					for range 200 {
						if err := api.Get(ctx, "/me/imports", nil, nil); err != nil {
							return struct{}{}, err
						}
						made++
					}
					return struct{}{}, nil
				},
			})
		}}
	})
	admin, _ := h.setupAdmin()
	s := h.mcpConnect(t, mcpVersions[0], bearer(admin.newAPIKey("read")))
	_, msg := callTool[obj](t, s, "many_calls", obj{})
	if !strings.Contains(msg, "rate_limited") || made < 50 || made > 150 {
		t.Fatalf("%d calls: %q", made, msg)
	}
}
