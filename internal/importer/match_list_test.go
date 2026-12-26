// SPDX-License-Identifier: GPL-3.0-or-later

package importer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	metav1 "github.com/panelarr/meta/gen/panelarr/meta/v1"
	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"

	"github.com/panelarr/server/internal/library"
	"github.com/panelarr/server/internal/meta/metatest"
	"github.com/panelarr/server/internal/store"
	"github.com/panelarr/server/internal/store/db"
	"github.com/panelarr/server/internal/store/storetest"
)

const (
	manga      = metadatav1.EntryType_ENTRY_TYPE_MANGA
	manhwa     = metadatav1.EntryType_ENTRY_TYPE_MANHWA
	lightNovel = metadatav1.EntryType_ENTRY_TYPE_LIGHT_NOVEL
)

// entry is a made-up catalogue entry; ids are "site:id".
func entry(id, title, author string, typ metadatav1.EntryType, year int32, ids ...string) *metav1.Entry {
	e := &metav1.Entry{
		Id: id, Title: title, Type: typ, ContentRating: metadatav1.ContentRating_CONTENT_RATING_SAFE,
		Titles: []*metadatav1.Title{{Text: title, Language: "en", IsPrimary: true}},
	}
	if author != "" {
		e.Credits = []*metadatav1.Credit{{Person: &metadatav1.Person{Name: author}, Role: metadatav1.PersonRole_PERSON_ROLE_AUTHOR}}
	}
	if year > 0 {
		e.Dates = &metadatav1.Dates{Start: &metadatav1.PartialDate{Year: year}}
	}
	for _, x := range ids {
		p, id, _ := strings.Cut(x, ":")
		e.ExternalIds = append(e.ExternalIds, &metadatav1.ExternalId{Provider: p, Id: id})
	}
	return e
}

func adult(e *metav1.Entry) *metav1.Entry {
	e.ContentRating = metadatav1.ContentRating_CONTENT_RATING_PORNOGRAPHIC
	return e
}

func titled(e *metav1.Entry, titles ...string) *metav1.Entry {
	for _, t := range titles {
		e.Titles = append(e.Titles, &metadatav1.Title{Text: t})
	}
	return e
}

func listCatalogue(t *testing.T) *metatest.Fake {
	t.Helper()
	mf := metatest.New(t)
	mf.SetProviders(map[string]int64{"books": 1})
	removed := entry("removed", "Glass Harbor", "R. Gone", manga, 2001, "anilist:90")
	removed.State = metadatav1.EntryState_ENTRY_STATE_REMOVED
	for _, e := range []*metav1.Entry{
		titled(entry("night", "Night Garden", "A. Author", manga, 2010, "anilist:1", "mal:11"), "Yoru no Niwa"),
		entry("night2", "Night Garden: Dawn", "A. Author", manga, 2014, "anilist:2", "mal:12"),
		entry("novel", "Paper Crown", "B. Writer", lightNovel, 2012, "anilist:3"),
		entry("river", "River Song", "C. Pen", manga, 2005, "anilist:4"),
		entry("twinA", "Twin Moons", "D. Ink", manga, 2000, "anilist:5"),
		entry("twinB", "Twin Moons", "D. Ink", manga, 2000, "mal:15"),
		entry("same1", "Monsoon", "E. One", manga, 1994, "anilist:6"),
		entry("same2", "Monsoon", "F. Two", manhwa, 2005, "anilist:7"),
		adult(entry("adult", "Velvet Room", "G. Red", manga, 2015, "anilist:8")),
		entry("open1", "Quiet Street", "H. Clear", manga, 2016),
		adult(entry("open2", "Quiet Street", "I. Dark", manga, 2016)),
		entry("undated", "Paper Lantern", "J. Wick", manga, 0, "anilist:20"),
		entry("whistle2", "Copper Bell", "", manga, 2018, "anilist:21"),
		entry("bare", "Tin Whistle", "", manga, 2018),
		removed,
	} {
		mf.AddEntry(e)
	}
	mf.Merge("old-night", "night")
	return mf
}

type listFixture struct {
	t    *testing.T
	st   *store.Store
	meta *metatest.Fake
	n    *node
	user uuid.UUID
}

func newListFixture(t *testing.T, mf *metatest.Fake) listFixture {
	t.Helper()
	st := storetest.New(t)
	return listFixture{t: t, st: st, meta: mf, n: newNode(t, st, mf.URL, t.TempDir()), user: newUser(t, st, "lister")}
}

// draft fills a draft and starts its preview.
func (f listFixture) draft(items ...ListItem) uuid.UUID {
	f.t.Helper()
	ctx := context.Background()
	id := startList(f.t, f.n.imp, f.user)
	for i := range items {
		items[i].Ref = fmt.Sprint(i)
	}
	for len(items) > 0 {
		n := min(len(items), MaxListBatch)
		added, err := f.n.imp.AddItems(ctx, f.user, id, items[:n])
		if err != nil {
			f.t.Fatal(err)
		}
		for _, r := range added.Results {
			if r.Err != nil {
				f.t.Fatal(r.Ref, r.Err)
			}
		}
		items = items[n:]
	}
	if _, err := f.n.imp.StartPreview(ctx, f.user, id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f listFixture) items(id uuid.UUID) []db.ListImportItemsRow {
	f.t.Helper()
	page, err := f.n.imp.Items(context.Background(), f.user, id, "", "", -1, MaxListItems)
	if err != nil {
		f.t.Fatal(err)
	}
	return page.Items
}

func ids(xs ...string) []ExternalID {
	var out []ExternalID
	for _, x := range xs {
		p, id, _ := strings.Cut(x, ":")
		out = append(out, ExternalID{Provider: p, ID: id})
	}
	return out
}

func candidateIDs(t *testing.T, it db.ListImportItemsRow) string {
	t.Helper()
	var cs []Candidate
	if err := json.Unmarshal(it.Candidates, &cs); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, c := range cs {
		out = append(out, c.EntryID)
	}
	return strings.Join(out, " ")
}

// TestMatchList goes through docs/import.md, "Matching a list". An item
// that is matched has an entry and no candidates.
func TestMatchList(t *testing.T) {
	t.Parallel()
	year := func(y int) *int { return &y }
	typ := func(s string) *string { return &s }
	f := newListFixture(t, listCatalogue(t))
	f.meta.SetProviderDown("downsite", true)
	f.meta.SetProviderDown("bareside", false)
	cases := []struct {
		name       string
		item       ListItem
		outcome    string
		entry      string
		candidates string
		message    string
	}{
		// By ID.
		{"known ID", ListItem{Title: "Night Garden", ExternalIDs: ids("anilist:1")}, OutcomeReady, "night", "", ""},
		{"known ID, another title of it", ListItem{Title: "yoru no niwa!", ExternalIDs: ids("anilist:1")}, OutcomeReady, "night", "", ""},
		{"known ID, spaces", ListItem{Title: "Nightgarden", ExternalIDs: ids("anilist:1")}, OutcomeReady, "night", "", ""},
		{"known ID, alternative title fits", ListItem{Title: "Garten der Nacht", AltTitles: []string{"Night Garden"}, ExternalIDs: ids("anilist:1")}, OutcomeReady, "night", "", ""},
		{"two IDs that agree", ListItem{Title: "Night Garden", ExternalIDs: ids("anilist:1", "mal:11", "anilist:1")}, OutcomeReady, "night", "", ""},
		{"an ID picks one of two duplicates", ListItem{Title: "Twin Moons", ExternalIDs: ids("anilist:5")}, OutcomeReady, "twinA", "", ""},
		{"an ID picks one of two of a name", ListItem{Title: "Monsoon", ExternalIDs: ids("anilist:7")}, OutcomeReady, "same2", "", ""},
		{"authors differ, year agrees", ListItem{Title: "River Song", Authors: []string{"C. Penn"}, Year: year(2006), ExternalIDs: ids("anilist:4")}, OutcomeReady, "river", "", ""},
		{"ID and manhwa for manga", ListItem{Title: "River Song", Type: typ("manhwa"), ExternalIDs: ids("anilist:4")}, OutcomeReady, "river", "", ""},
		// IDs in doubt.
		{"ID of another title", ListItem{Title: "Night Garden", Authors: []string{"A. Author"}, ExternalIDs: ids("anilist:4")}, OutcomeNeedsChoice, "", "river night night2", whyIDTitle},
		{"ID of the sequel", ListItem{Title: "Night Garden", Authors: []string{"A. Author"}, ExternalIDs: ids("anilist:2")}, OutcomeNeedsChoice, "", "night2 night", whyIDTitle},
		{"two IDs that disagree", ListItem{Title: "Night Garden", Authors: []string{"A. Author"}, ExternalIDs: ids("anilist:1", "mal:12")}, OutcomeNeedsChoice, "", "night night2", whyIDsDisagree},
		{"two duplicates by ID", ListItem{Title: "Twin Moons", ExternalIDs: ids("anilist:5", "mal:15")}, OutcomeNeedsChoice, "", "twinA twinB", whyIDsDisagree},
		{"one ID right, one unknown and not the entry's", ListItem{Title: "Night Garden", ExternalIDs: ids("anilist:1", "mal:999")}, OutcomeNeedsChoice, "", "night night2", whyIDOther},
		{"ID of the novel for a comic", ListItem{Title: "Paper Crown", Type: typ("manga"), ExternalIDs: ids("anilist:3")}, OutcomeNeedsChoice, "", "novel", whyKind},
		{"authors and year differ", ListItem{Title: "Monsoon", Authors: []string{"E. One"}, Year: year(1994), ExternalIDs: ids("anilist:7")}, OutcomeNeedsChoice, "", "same2 same1", whyIDBoth},
		{"author differs", ListItem{Title: "Monsoon", Authors: []string{"E. One"}, ExternalIDs: ids("anilist:7")}, OutcomeNeedsChoice, "", "same2 same1", whyIDPeople},
		{"year differs", ListItem{Title: "Monsoon", Year: year(1994), Type: typ("manga"), ExternalIDs: ids("anilist:7")}, OutcomeNeedsChoice, "", "same2 same1", whyIDYear},
		{"author differs, entry has no year", ListItem{Title: "Paper Lantern", Authors: []string{"Z. Else"}, Year: year(2000), ExternalIDs: ids("anilist:20")}, OutcomeNeedsChoice, "", "undated", whyIDPeople},
		{"year differs, author shared", ListItem{Title: "River Song", Authors: []string{"C. Pen"}, Year: year(1990), ExternalIDs: ids("anilist:4")}, OutcomeReady, "river", "", ""},
		{"year differs, entry has no author", ListItem{Title: "Copper Bell", Authors: []string{"Z. Else"}, Year: year(1990), ExternalIDs: ids("anilist:21")}, OutcomeNeedsChoice, "", "whistle2", whyIDYear},
		{"a placeholder author is missing", ListItem{Title: "River Song", Authors: []string{"Unknown"}, ExternalIDs: ids("anilist:4")}, OutcomeReady, "river", "", ""},
		// Without a type, never a novel.
		{"ID of a novel, no type", ListItem{Title: "Paper Crown", ExternalIDs: ids("anilist:3")}, OutcomeNeedsChoice, "", "novel", whyNoType},
		{"title and author of a novel, no type", ListItem{Title: "Paper Crown", Authors: []string{"B. Writer"}}, OutcomeNeedsChoice, "", "novel", whyNoType},
		{"novel with its type", ListItem{Title: "Paper Crown", Type: typ("light_novel"), ExternalIDs: ids("anilist:3")}, OutcomeReady, "novel", "", ""},
		// IDs that say nothing.
		{"unknown ID, then title, year and type", ListItem{Title: "Tin Whistle", Year: year(2018), Type: typ("manga"), ExternalIDs: ids("anilist:999")}, OutcomeReady, "bare", "", ""},
		{"unknown ID against the entry's own", ListItem{Title: "Night Garden", Authors: []string{"A. Author"}, ExternalIDs: ids("anilist:999")}, OutcomeNeedsChoice, "", "night night2", whyIDOther},
		{"unknown ID, nothing else", ListItem{Title: "No Such Work", ExternalIDs: ids("anilist:999")}, OutcomeNotFound, "", "", whyIDUnknown},
		{"ID of a removed entry", ListItem{Title: "Nothing Like It", ExternalIDs: ids("anilist:90")}, OutcomeNotFound, "", "", whyIDUnknown},
		{"site down, title and author", ListItem{Title: "River Song", Authors: []string{"C. Pen"}, ExternalIDs: ids("downsite:1")}, OutcomeReady, "river", "", ""},
		{"site down, title, year and type", ListItem{Title: "Tin Whistle", Year: year(2018), Type: typ("manga"), ExternalIDs: ids("bareside:1")}, OutcomeNeedsChoice, "", "bare", whyIDUnchecked},
		{"more IDs than are asked for", ListItem{Title: "Tin Whistle", Year: year(2018), Type: typ("manga"), ExternalIDs: ids("a:1", "b:1", "c:1", "d:1", "e:1", "f:1")}, OutcomeNeedsChoice, "", "bare", whyIDUnchecked},
		// By title and author.
		{"title and author", ListItem{Title: "Night Garden", Authors: []string{"Author A."}}, OutcomeReady, "night", "", ""},
		{"title and author of duplicates", ListItem{Title: "Twin Moons", Authors: []string{"D. Ink"}, Year: year(2000), Type: typ("manga")}, OutcomeNeedsChoice, "", "twinA twinB", ""},
		{"title and author, novel for a comic", ListItem{Title: "Paper Crown", Authors: []string{"B. Writer"}, Type: typ("manga")}, OutcomeNeedsChoice, "", "novel", whyKind},
		// By title, year and type.
		{"title, year and type", ListItem{Title: "River Song", Year: year(2006), Type: typ("manga")}, OutcomeReady, "river", "", ""},
		{"year two off", ListItem{Title: "River Song", Year: year(2007), Type: typ("manga")}, OutcomeNeedsChoice, "", "river", ""},
		{"another type", ListItem{Title: "River Song", Year: year(2005), Type: typ("manhwa")}, OutcomeNeedsChoice, "", "river", ""},
		{"no type", ListItem{Title: "River Song", Year: year(2005)}, OutcomeNeedsChoice, "", "river", ""},
		{"no year", ListItem{Title: "River Song", Type: typ("manga")}, OutcomeNeedsChoice, "", "river", ""},
		{"other author", ListItem{Title: "River Song", Authors: []string{"Z. Else"}, Year: year(2005), Type: typ("manga")}, OutcomeNeedsChoice, "", "river", ""},
		{"two of a name", ListItem{Title: "Monsoon", Year: year(1994), Type: typ("manga")}, OutcomeNeedsChoice, "", "same1 same2", ""},
		{"title only", ListItem{Title: "River Song"}, OutcomeNeedsChoice, "", "river", ""},
		// Chosen.
		{"chosen", ListItem{Title: "Whatever", EntryID: typ("river"), ExternalIDs: ids("anilist:1")}, OutcomeReady, "river", "", ""},
		{"chosen, merged", ListItem{Title: "Whatever", EntryID: typ("old-night")}, OutcomeReady, "night", "", ""},
		{"chosen, gone", ListItem{Title: "Night Garden", EntryID: typ("gone"), ExternalIDs: ids("anilist:1")}, OutcomeNeedsChoice, "", "night night2", whyEntryGone},
		// Above the user's limit.
		{"above the limit by ID", ListItem{Title: "Velvet Room", ExternalIDs: ids("anilist:8")}, OutcomeNotAllowed, "", "", "content rating"},
		{"above the limit by title", ListItem{Title: "Velvet Room", Authors: []string{"G. Red"}}, OutcomeNotAllowed, "", "", "content rating"},
		{"above the limit, ID in doubt", ListItem{Title: "Something Else", ExternalIDs: ids("anilist:8")}, OutcomeNotFound, "", "", whyIDUnknown},
		{"a second one above the limit", ListItem{Title: "Quiet Street", Year: year(2016), Type: typ("manga")}, OutcomeNeedsChoice, "", "open1", ""},
	}
	items := make([]ListItem, len(cases))
	for i, c := range cases {
		items[i] = c.item
	}
	id := f.draft(items...)
	waitState(t, f.n.imp, f.user, id, is(StatePreview))
	for i, it := range f.items(id) {
		c := cases[i]
		if cands := candidateIDs(t, it); it.Outcome != c.outcome || it.EntryID != c.entry || cands != c.candidates {
			t.Errorf("%s: %s %q, candidates %q; want %s %q, %q", c.name, it.Outcome, it.EntryID, cands, c.outcome, c.entry, c.candidates)
		}
		if (c.message == "") != (it.Message == "") || !strings.Contains(it.Message, c.message) {
			t.Errorf("%s: message %q, want %q", c.name, it.Message, c.message)
		}
	}
}

// TestMatchListSharedID: an ID that several entries carry is a doubt, unless
// another ID leads to just one of them.
func TestMatchListSharedID(t *testing.T) {
	t.Parallel()
	mf := listCatalogue(t)
	for _, e := range []*metav1.Entry{
		entry("tide", "Low Tide", "L. Sand", manga, 2011, "anilist:30", "mal:31"),
		entry("tide2", "Low Tide", "L. Sand", manhwa, 2019, "anilist:30", "mal:32"),
		entry("kite", "Red Kite", "M. Air", manga, 2012, "anilist:40"),
		adult(entry("kite2", "Red Kite", "M. Air", manga, 2012, "anilist:40", "mal:42")),
		adult(entry("fern", "Fern Hill", "N. Moss", manga, 2013, "anilist:50")),
		entry("fern2", "Fern Hill", "N. Moss", manga, 2013, "anilist:50", "mal:52"),
		entry("lamp", "Salt Lamp", "O. Glow", manga, 2014, "anilist:60"),
	} {
		mf.AddEntry(e)
	}
	mf.SetMoreEntries("anilist", "60")
	f := newListFixture(t, mf)
	year := 2019
	manhwaType := "manhwa"
	cases := []struct {
		name       string
		item       ListItem
		outcome    string
		entry      string
		candidates string
		message    string
	}{
		{"shared", ListItem{Title: "Low Tide", ExternalIDs: ids("anilist:30")}, OutcomeNeedsChoice, "", "tide tide2", whyIDShared},
		{"facts don't pick", ListItem{Title: "Low Tide", Authors: []string{"L. Sand"}, Year: &year, Type: &manhwaType, ExternalIDs: ids("anilist:30")}, OutcomeNeedsChoice, "", "tide tide2", whyIDShared},
		{"another ID picks", ListItem{Title: "Low Tide", ExternalIDs: ids("anilist:30", "mal:32")}, OutcomeReady, "tide2", "", ""},
		{"another ID picks, asked first", ListItem{Title: "Low Tide", ExternalIDs: ids("mal:32", "anilist:30")}, OutcomeReady, "tide2", "", ""},
		{"picked, but in doubt", ListItem{Title: "Something Else", ExternalIDs: ids("anilist:30", "mal:32")}, OutcomeNeedsChoice, "", "tide2 tide", whyIDTitle},
		{"shared and another work", ListItem{Title: "Low Tide", ExternalIDs: ids("anilist:30", "anilist:4")}, OutcomeNeedsChoice, "", "tide tide2 river", whyIDsDisagree},
		{"only said to be shared", ListItem{Title: "Salt Lamp", ExternalIDs: ids("anilist:60")}, OutcomeNeedsChoice, "", "lamp", whyIDUnknown},
		{"shared with a hidden one", ListItem{Title: "Red Kite", ExternalIDs: ids("anilist:40")}, OutcomeNeedsChoice, "", "kite", whyIDUnknown},
		{"the answer is the hidden one", ListItem{Title: "Fern Hill", ExternalIDs: ids("anilist:50")}, OutcomeNeedsChoice, "", "fern2", whyIDUnknown},
		{"picked past a hidden one", ListItem{Title: "Fern Hill", ExternalIDs: ids("anilist:50", "mal:52")}, OutcomeReady, "fern2", "", ""},
		{"picked, the hidden one", ListItem{Title: "Red Kite", ExternalIDs: ids("anilist:40", "mal:42")}, OutcomeNotAllowed, "", "", "content rating"},
	}
	items := make([]ListItem, len(cases))
	for i, c := range cases {
		items[i] = c.item
	}
	id := f.draft(items...)
	waitState(t, f.n.imp, f.user, id, is(StatePreview))
	for i, it := range f.items(id) {
		c := cases[i]
		if cands := candidateIDs(t, it); it.Outcome != c.outcome || it.EntryID != c.entry || cands != c.candidates {
			t.Errorf("%s: %s %q, candidates %q; want %s %q, %q", c.name, it.Outcome, it.EntryID, cands, c.outcome, c.entry, c.candidates)
		}
		if (c.message == "") != (it.Message == "") || !strings.Contains(it.Message, c.message) {
			t.Errorf("%s: message %q, want %q", c.name, it.Message, c.message)
		}
	}

	// Who sees everything is told that an ID is shared, also when the
	// others aren't listed.
	v := viewerFor(t, f.st, f.user)
	v.Admin = true
	lm, err := f.n.imp.newMatcher(v).matchList(context.Background(), "Salt Lamp", &ListDetails{ExternalIDs: ids("anilist:60")}, true)
	if err != nil || lm.entry != nil || lm.why != whyIDShared {
		t.Fatalf("%+v %v", lm, err)
	}
}

// TestMatchListIDUnavailable: an ID that couldn't be asked for isn't one
// nobody knows, and the item matches when it is matched again later.
func TestMatchListIDUnavailable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	mf := listCatalogue(t)
	mf.SetProviderDown("downsite", true)
	f := newListFixture(t, mf)
	id := f.draft(
		ListItem{Title: "Later Work", ExternalIDs: ids("downsite:1")},
		ListItem{Title: "Later Work", ExternalIDs: ids("anilist:999")},
	)
	waitState(t, f.n.imp, f.user, id, is(StatePreview))
	for i, want := range []string{whyIDUnchecked, whyIDUnknown} {
		if it := f.items(id)[i]; it.Outcome != OutcomeNotFound || it.Message != want {
			t.Errorf("item %d: %s %q, want %q", i, it.Outcome, it.Message, want)
		}
	}
	mf.SetProvidersUp()
	mf.AddEntry(entry("later", "Later Work", "", manga, 2020, "downsite:1"))
	if _, err := f.n.imp.Rematch(ctx, f.user, id, []string{OutcomeNotFound}); err != nil {
		t.Fatal(err)
	}
	waitState(t, f.n.imp, f.user, id, is(StatePreview))
	if it := f.items(id)[0]; it.Outcome != OutcomeReady || it.EntryID != "later" {
		t.Fatalf("%s %s %q", it.Outcome, it.EntryID, it.Message)
	}
}

// TestMatchListMergedEntry: IDs of two entries that were merged lead to the
// same one.
func TestMatchListMergedEntry(t *testing.T) {
	t.Parallel()
	f := newListFixture(t, listCatalogue(t))
	f.meta.Merge("twinB", "twinA")
	id := f.draft(ListItem{Title: "Twin Moons", ExternalIDs: ids("anilist:5", "mal:15")})
	waitState(t, f.n.imp, f.user, id, is(StatePreview))
	if it := f.items(id)[0]; it.Outcome != OutcomeReady || it.EntryID != "twinA" {
		t.Fatalf("%s %s %s", it.Outcome, it.EntryID, it.Message)
	}
}

// TestSearchHasMore: with more entries of one title than are read, none
// counts as the only one.
func TestSearchHasMore(t *testing.T) {
	t.Parallel()
	mf := metatest.New(t)
	mf.SetProviders(map[string]int64{"books": 1})
	for i := range 9 {
		mf.AddEntry(entry(fmt.Sprintf("e%d", i), "Home", fmt.Sprintf("Author Number%d", i), manga, 2000))
		mf.AddEntry(entry(fmt.Sprintf("s%d", i), fmt.Sprintf("Sea and %d", i), "", manga, 2000))
	}
	mf.AddEntry(titled(entry("far", "Shore", "F. Far", manga, 2000), "Umibe"))
	f := newListFixture(t, mf)
	mf.Calls()
	id := f.draft(
		ListItem{Title: "Home", Authors: []string{"Author Number1"}},
		// The title finds other works; the alternative one is far down.
		ListItem{Title: "Sea", AltTitles: []string{"Umibe"}, Authors: []string{"F. Far"}},
	)
	waitState(t, f.n.imp, f.user, id, is(StatePreview))
	if it := f.items(id)[0]; it.Outcome != OutcomeNeedsChoice {
		t.Fatalf("%s %s", it.Outcome, it.EntryID)
	}
	if it := f.items(id)[1]; it.Outcome != OutcomeReady || it.EntryID != "far" {
		t.Fatalf("%s %s", it.Outcome, it.EntryID)
	}
}

// TestPreviewCalls: what matching an item asks of the metadata service, at
// most, whatever the item holds.
func TestPreviewCalls(t *testing.T) {
	t.Parallel()
	f := newListFixture(t, listCatalogue(t))
	f.meta.SetProviderDown("downsite", true)
	var unknown, down []ListItem
	for i := range 10 {
		unknown = append(unknown, ListItem{Title: "Nothing", ExternalIDs: ids(fmt.Sprintf("anilist:%d", 1000+i), "mal:7")})
		down = append(down, ListItem{Title: "Nothing", ExternalIDs: ids(fmt.Sprintf("downsite:%d", i))})
	}
	many := ListItem{Title: "Night", AltTitles: texts(50, "Garden"), Authors: []string{"A. Author"}}
	for i := range maxExternalIDs {
		many.ExternalIDs = append(many.ExternalIDs, ExternalID{"anilist", fmt.Sprint(2000 + i)})
	}
	for _, c := range []struct {
		name                       string
		items                      []ListItem
		searches, entries, lookups int
	}{
		{"known IDs", []ListItem{{Title: "Night Garden", AltTitles: []string{"x", "y"}, ExternalIDs: ids("anilist:1", "mal:11")}}, 0, 0, 1},
		{"title", []ListItem{{Title: "River Song", Authors: []string{"C. Pen"}}}, 1, 1, 0},
		{"unknown IDs", unknown, 10, 0, 20},
		{"a site that is down is asked three times", down, 10, 0, maxLookupFailures},
		{"as much as an item can hold", []ListItem{many}, 3, 5 + maxExactReads, maxIDLookups},
	} {
		f.meta.Calls()
		id := f.draft(c.items...)
		waitState(t, f.n.imp, f.user, id, is(StatePreview))
		s, e, l := f.meta.Calls()
		if s > c.searches || e > c.entries || l != c.lookups {
			t.Errorf("%s: %d searches, %d entries, %d lookups; want at most %d, %d and %d", c.name, s, e, l, c.searches, c.entries, c.lookups)
		}
	}
}

// TestMatchListWhenTheServiceFails: nothing is decided from half an answer.
func TestMatchListWhenTheServiceFails(t *testing.T) {
	t.Parallel()
	f := newListFixture(t, listCatalogue(t))
	m := f.n.imp.newMatcher(viewerFor(t, f.st, f.user))
	f.meta.FailWith(connect.CodeInternal)
	for _, d := range []*ListDetails{{}, {ExternalIDs: ids("anilist:1")}} {
		if lm, err := m.matchList(context.Background(), "Night Garden", d, true); err == nil {
			t.Fatalf("matched %+v", lm)
		}
	}
	// A hit whose details can't be read could be a second one.
	x := []library.EntryCandidate{{Full: entry("a", "T", "", manga, 2000)}, {}}
	if c := clearByTitle(x[:1], &ListDetails{Year: 2000, Type: "manga"}, listIDs{}); c == nil {
		t.Fatal("the only one isn't clear")
	}
	if c := clearByTitle(x, &ListDetails{Year: 2000, Type: "manga"}, listIDs{}); c != nil {
		t.Fatal("took one of two")
	}
}

// TestMatchListUnreadEntry: an entry whose details can't be read may be a
// second one with the title, so nothing is decided.
func TestMatchListUnreadEntry(t *testing.T) {
	t.Parallel()
	mf := listCatalogue(t)
	// Only its details tell that "Twin-Moons" is one of its titles.
	mf.AddEntry(titled(entry("twinC", "Twin Moons Gaiden", "D. Ink", manga, 2000), "Twin-Moons"))
	mf.AddEntry(entry("lone", "Lone Pine", "K. Fir", manga, 2003))
	mf.AddEntry(titled(entry("lone2", "Lone Pine Gaiden", "K. Fir", manga, 2003), "Lone-Pine"))
	mf.FailEntry("lone2", connect.CodeInternal)
	f := newListFixture(t, mf)
	m := f.n.imp.newMatcher(viewerFor(t, f.st, f.user))
	lm, err := m.matchList(context.Background(), "Lone Pine", &ListDetails{Authors: []string{"K. Fir"}}, true)
	if err == nil {
		t.Fatalf("matched %+v", lm)
	}
}

// TestMatchListSiteOff: items left unclear because a site isn't asked any
// more name it, from the lookup that gave up on it.
func TestMatchListSiteOff(t *testing.T) {
	t.Parallel()
	f := newListFixture(t, listCatalogue(t))
	f.meta.SetProviderDown("downsite", true)
	var items []ListItem
	for i := range maxLookupFailures + 1 {
		items = append(items, ListItem{Title: "Nothing", ExternalIDs: ids(fmt.Sprintf("downsite:%d", i))})
	}
	id := f.draft(items...)
	waitState(t, f.n.imp, f.user, id, is(StatePreview))
	off := fmt.Sprintf(whySitesOff, "downsite")
	for i, it := range f.items(id) {
		want := off
		if i < maxLookupFailures-1 {
			want = whyIDUnchecked
		}
		if it.Message != want {
			t.Errorf("item %d: %q, want %q", i, it.Message, want)
		}
	}
}

// TestRematch: not_found items are matched again, on request also those
// that need a choice, and nothing else changes; a list that was applied
// goes on with what is new.
func TestRematch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newListFixture(t, listCatalogue(t))
	if _, err := f.n.imp.Rematch(ctx, f.user, startList(t, f.n.imp, f.user), []string{OutcomeNotFound}); !errors.Is(err, ErrRematchState) {
		t.Fatalf("a draft: %v", err)
	}
	if _, err := f.st.Pool.Exec(ctx, "DELETE FROM imports"); err != nil {
		t.Fatal(err)
	}
	id := f.draft(
		ListItem{Title: "River Song", Authors: []string{"C. Pen"}},
		ListItem{Title: "Later Work", Authors: []string{"L. Late"}},
		ListItem{Title: "Gone Work"},
		ListItem{Title: "Twin Moons", Authors: []string{"D. Ink"}},
		ListItem{Title: "Never There"},
	)
	waitState(t, f.n.imp, f.user, id, is(StatePreview))
	if _, err := f.n.imp.Resolve(ctx, f.user, id, 2, Resolution{Skip: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.n.imp.Apply(ctx, f.user, id); err != nil {
		t.Fatal(err)
	}
	waitState(t, f.n.imp, f.user, id, is(StateDone))
	outcomes := func() string {
		var out []string
		for _, it := range f.items(id) {
			s := it.Outcome
			if it.Result != "" {
				s = it.Result
			}
			out = append(out, s)
		}
		return strings.Join(out, " ")
	}
	if got := outcomes(); got != "applied not_found skipped needs_choice not_found" {
		t.Fatal(got)
	}
	f.meta.AddEntry(entry("later", "Later Work", "L. Late", manga, 2020))
	f.meta.AddEntry(entry("gonework", "Gone Work", "L. Late", manga, 2020))
	if _, err := f.n.imp.Rematch(ctx, f.user, id, []string{OutcomeNotFound}); err != nil {
		t.Fatal(err)
	}
	waitState(t, f.n.imp, f.user, id, is(StatePreview))
	if got := outcomes(); got != "applied ready skipped needs_choice not_found" {
		t.Fatal(got)
	}
	f.meta.Merge("twinB", "twinA")
	if _, err := f.n.imp.Rematch(ctx, f.user, id, []string{OutcomeNeedsChoice}); err != nil {
		t.Fatal(err)
	}
	waitState(t, f.n.imp, f.user, id, is(StatePreview))
	if _, err := f.n.imp.Rematch(ctx, f.user, id, []string{OutcomeReady + "x"}); !errors.Is(err, ErrNothingToMatch) {
		t.Fatalf("nothing left: %v", err)
	}
	if imp, err := f.n.imp.Get(ctx, f.user, id); err != nil || imp.State != StatePreview {
		t.Fatalf("a refused call changed the state to %s (%v)", imp.State, err)
	}
	if _, err := f.n.imp.Apply(ctx, f.user, id); err != nil {
		t.Fatal(err)
	}
	waitState(t, f.n.imp, f.user, id, is(StateDone))
	if n := libraryCount(t, f.st, f.user); n < 2 || outcomes()[:23] != "applied applied skipped" {
		t.Fatalf("%d works, %s", n, outcomes())
	}
}
