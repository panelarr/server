// SPDX-License-Identifier: GPL-3.0-or-later

package importer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/panelarr/server/internal/events"
	"github.com/panelarr/server/internal/queue"
	"github.com/panelarr/server/internal/store"
	"github.com/panelarr/server/internal/store/storetest"
)

func texts(n int, s string) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprint(s, i)
	}
	return out
}

// TestListItemLimits: each limit names its field, exactly at the limit is
// fine, and lengths count characters.
func TestListItemLimits(t *testing.T) {
	t.Parallel()
	num := func(n float64) []ListChapter { return []ListChapter{{Number: &n, Read: true}} }
	at := func(s string) *time.Time {
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return &v
	}
	one := 1.0
	chapters := func(n int) []ListChapter {
		out := make([]ListChapter, n)
		for i := range out {
			out[i].Number = &one
		}
		return out
	}
	ids := func(n int) []ExternalID {
		out := make([]ExternalID, n)
		for i := range out {
			out[i] = ExternalID{"anilist", "1"}
		}
		return out
	}
	for _, c := range []struct {
		field  string // "" when the item is fine
		change func(*ListItem)
	}{
		{"", func(*ListItem) {}},
		{"", func(it *ListItem) { it.Ref = strings.Repeat("é", 200) }},
		{"ref", func(it *ListItem) { it.Ref = strings.Repeat("é", 201) }},
		{"ref", func(it *ListItem) { it.Ref = " " }},
		{"", func(it *ListItem) { it.Title = strings.Repeat("é", 500) }},
		{"title", func(it *ListItem) { it.Title = strings.Repeat("é", 501) }},
		{"title", func(it *ListItem) { it.Title = "a\x00b" }},
		{"", func(it *ListItem) { it.AltTitles = texts(50, "t") }},
		{"alt_titles", func(it *ListItem) { it.AltTitles = texts(51, "t") }},
		{"alt_titles.1", func(it *ListItem) { it.AltTitles = []string{"t", strings.Repeat("x", 501)} }},
		{"", func(it *ListItem) { it.Authors = texts(20, "a") }},
		{"authors", func(it *ListItem) { it.Authors = texts(21, "a") }},
		{"authors.0", func(it *ListItem) { it.Authors = []string{strings.Repeat("x", 201)} }},
		{"year", func(it *ListItem) { y := 1799; it.Year = &y }},
		{"year", func(it *ListItem) { y := 2201; it.Year = &y }},
		{"type", func(it *ListItem) { s := "Light Novel"; it.Type = &s }},
		{"", func(it *ListItem) { it.ExternalIDs = ids(20) }},
		{"external_ids", func(it *ListItem) { it.ExternalIDs = ids(21) }},
		{"external_ids.0.provider", func(it *ListItem) { it.ExternalIDs = []ExternalID{{"Ani List", "1"}} }},
		{"external_ids.0.id", func(it *ListItem) { it.ExternalIDs = []ExternalID{{"anilist", ""}} }},
		{"entry_id", func(it *ListItem) { s := strings.Repeat("x", 201); it.EntryID = &s }},
		{"added_at", func(it *ListItem) { it.AddedAt = at("1970-01-01T00:00:00Z") }},
		{"last_read_at", func(it *ListItem) { it.LastReadAt = at("0001-01-01T00:00:00Z") }},
		{"read_through", func(it *ListItem) { n := -1.0; it.ReadThrough = &n }},
		{"read_through", func(it *ListItem) { n := 100_001.0; it.ReadThrough = &n }},
		{"", func(it *ListItem) { it.Categories = texts(50, "c") }},
		{"categories", func(it *ListItem) { it.Categories = texts(51, "c") }},
		{"categories.0", func(it *ListItem) { it.Categories = []string{strings.Repeat("x", 101)} }},
		{"", func(it *ListItem) { it.Chapters = chapters(5000) }},
		{"chapters", func(it *ListItem) { it.Chapters = chapters(5001) }},
		{"chapters.0.number", func(it *ListItem) { it.Chapters = []ListChapter{{Read: true}} }},
		{"", func(it *ListItem) { it.Chapters = num(1234.567) }},
		{"chapters.0.number", func(it *ListItem) { it.Chapters = num(1234.5678) }},
		{"chapters.0.number", func(it *ListItem) { it.Chapters = num(-0.5) }},
		{"chapters.0.page", func(it *ListItem) { it.Chapters = num(1); it.Chapters[0].Page = 10_001 }},
		{"chapters.0.read_at", func(it *ListItem) { it.Chapters = num(1); it.Chapters[0].ReadAt = at("1969-12-31T00:00:00Z") }},
		{"chapters.0.read", func(it *ListItem) { it.Chapters = []ListChapter{{Number: &one, ReadAt: &readAt}} }},
		{"", func(it *ListItem) { it.Chapters = []ListChapter{{Number: &one, ReadAt: &readAt, Page: 2}} }},
		{"", func(it *ListItem) { it.Chapters = []ListChapter{{Number: &one, ReadAt: &readAt, Bookmark: true}} }},
		{"chapters.1.number", func(it *ListItem) { it.Chapters = append(num(1), ListChapter{Number: &one, Page: 3}) }},
		{"", func(it *ListItem) { it.Chapters = append(num(1), ListChapter{Number: &one}) }},
		{"", func(it *ListItem) { it.Chapters = append(num(1), num(1)...) }},
		{"chapters.1.number", func(it *ListItem) {
			it.Chapters = append(num(1), ListChapter{Number: &one, Read: true, ReadAt: &readAt})
		}},
	} {
		it := ListItem{Ref: "r", Title: "T"}
		c.change(&it)
		_, ferr := rowOfItem(it)
		switch {
		case c.field == "" && ferr != nil:
			t.Errorf("refused: %v", ferr)
		case c.field != "" && (ferr == nil || ferr.Field != c.field || ferr.Message == ""):
			t.Errorf("want an error on %s, got %v", c.field, ferr)
		}
	}
}

func TestListRow(t *testing.T) {
	t.Parallel()
	n1, n2, n3 := 1.1, 2.0, 3.0
	row, ferr := rowOfItem(ListItem{
		Ref: " r ", Title: " T ", Authors: []string{"Last, First", "B"}, Categories: []string{"x", " x", "y"},
		Chapters: []ListChapter{{Number: &n1, Read: true, ReadAt: &readAt}, {Number: &n2}, {Number: &n3, Page: 4, Bookmark: true}},
	})
	if ferr != nil {
		t.Fatal(ferr)
	}
	if row.ref != "r" || row.title != "T" || row.author != "Last, First, B" || fmt.Sprint(row.categories) != "[x y]" ||
		row.read != 1 || row.bookmarks != 1 || row.counts != (ListCounts{Chapters: 2, InProgress: 1, Dated: 1}) {
		t.Fatalf("row %+v", row)
	}
	var chs []Chapter
	if err := json.Unmarshal(row.chapters, &chs); err != nil {
		t.Fatal(err)
	}
	// Listed twice with the same data: once, and counted once.
	again, ferr := rowOfItem(ListItem{Ref: "r", Title: "T", Chapters: []ListChapter{
		{Number: &n1, Read: true, ReadAt: &readAt}, {Number: &n1, Read: true, ReadAt: &readAt}, {Number: &n3, Bookmark: true}, {Number: &n3, Bookmark: true},
	}})
	if ferr != nil || again.read != 1 || again.bookmarks != 1 || again.counts != (ListCounts{Chapters: 2, Dated: 1}) {
		t.Fatalf("listed twice: %+v (%v)", again, ferr)
	}
	want := []Chapter{{Number: 1.1, Read: true, ReadAt: readAt.UnixMilli()}, {Number: 3, Page: 4, Bookmark: true}}
	if fmt.Sprint(chs) != fmt.Sprint(want) {
		t.Fatalf("chapters %+v", chs)
	}
}

func TestListBudget(t *testing.T) {
	t.Parallel()
	row := func(chapters int32, cats ...string) listRow {
		return listRow{categories: cats, counts: ListCounts{Chapters: chapters}}
	}
	b := listBudget{items: MaxListItems - 1, chapters: MaxListChapters - 10, categories: map[string]bool{}}
	for i := range MaxListCategories - 1 {
		b.categories[fmt.Sprint(i)] = true
	}
	for _, c := range []struct {
		row      listRow
		replaces int32
		field    string
	}{
		{row(11), -1, "chapters"},
		{row(11), 1, ""}, // the replaced item's chapter makes room
		{row(0, "new", "newer"), -1, "categories"},
		{row(0, "1", "new"), -1, ""},
		{row(0), -1, "ref"},
		{row(0), 0, ""}, // replacing needs no room
	} {
		ferr := b.admit(c.row, c.replaces)
		if (ferr == nil) != (c.field == "") || (ferr != nil && ferr.Field != c.field) {
			t.Errorf("%+v replacing %d: %v, want %q", c.row, c.replaces, ferr, c.field)
		}
	}
	if b.items != MaxListItems || b.chapters != MaxListChapters || len(b.categories) != MaxListCategories {
		t.Fatalf("budget %d %d %d", b.items, b.chapters, len(b.categories))
	}
}

func TestReadList(t *testing.T) {
	t.Parallel()
	const item = `{"ref":"1","title":"T"}`
	many := func(n int, title string) string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf(`{"ref":"%d","title":%q}`, i, title)
		}
		return `{"items":[` + strings.Join(out, ",") + `]}`
	}
	for _, c := range []struct{ in, field string }{
		{`{"name":"N","items":[` + item + `]}`, ""},
		{"\xef\xbb\xbf" + `{"items":[` + item + `]} `, ""},
		{`{"items":[{"ref":"1","title":"T","year":null}]}`, "items.0.year"},
		{`{"items":[{"ref":"1","title":"T","entry_id":null}]}`, "items.0.entry_id"},
		{`{"items":[{"ref":"1","title":"T","authors":[null]}]}`, "items.0.authors.0"},
		{`{"items":[{"ref":"1","title":"T","chapters":[{"number":1,"read":null}]}]}`, "items.0.chapters.0.read"},
		{`{"items":[{"ref":"1","Title":"T"}]}`, "items.0"},
		{`{"items":[{"ref":"1","title":"T","chapters":[{"number":1,"Read":true}]}]}`, "items.0.chapters.0"},
		{`{"Items":[` + item + `]}`, "Items"},
		{`{"name":null,"items":[` + item + `]}`, "name"},
		{`{"items":null}`, "items"},
		{`{"items":[{"ref":"1","title":"T","added_at":"2024-03-01"}]}`, "items.0.added_at"},
		{`{"items":[{"ref":"1","title":"T","chapters":[{"number":1,"read":true,"read_at":"yesterday"}]}]}`, "items.0.chapters.0.read_at"},
		{`{"items":[{"ref":"1","title":"T","external_ids":[{"provider":"anilist","id":7}]}]}`, "items.0.external_ids.0.id"},
		{many(MaxListItems, "T"), ""},
		{many(MaxListItems+1, "T"), "items"},
		{`[` + item + `]`, "file"},
		{`{"items":[` + item, "file"},
		{`{"items":[` + item + `}`, "file"},
		{`{"items":[` + item + `]} x`, "file"},
		{`{"items":[` + item + `]}{}`, "file"},
		{`{"items":{}}`, "items"},
		{`{"items":[]}`, "items"},
		{`{}`, "items"},
		{`{"items":[` + item + `],"items":[` + item + `]}`, "items"},
		{`{"items":[` + item + `],"version":1}`, "version"},
		{`{"name":7,"items":[` + item + `]}`, "name"},
		{`{"name":"` + strings.Repeat("x", 101) + `","items":[` + item + `]}`, "name"},
		{`{"items":[` + item + `,` + item + `]}`, "items.1.ref"},
		{`{"items":[1]}`, "items.0"},
		{`{"items":[{"ref":"1","title":"T","score":9}]}`, "items.0"},
		{`{"items":[{"ref":"1","title":5}]}`, "items.0.title"},
		{`{"items":[{"ref":"1","title":"` + strings.Repeat("x", maxItemSize) + `"}]}`, "items.0"},
	} {
		_, rows, err := readList(strings.NewReader(c.in))
		if c.field == "" {
			if err != nil || len(rows) == 0 {
				t.Errorf("%.60s: %v", c.in, err)
			}
			continue
		}
		var bad *BadListError
		if !errors.As(err, &bad) || bad.Errors[0].Field != c.field || bad.Errors[0].Message == "" {
			t.Errorf("%.60s: %v, want an error on %s", c.in, err, c.field)
		}
	}
	// "Leave it out" is no advice for what every item needs.
	for in, required := range map[string]bool{
		`{"items":[{"ref":"1","title":null}]}`:                                                  true,
		`{"items":[{"ref":"1","title":"T","chapters":[{"number":null}]}]}`:                      true,
		`{"items":[{"ref":"1","title":"T","external_ids":[{"provider":"anilist","id":null}]}]}`: true,
		`{"items":[{"ref":"1","title":"T","year":null}]}`:                                       false,
	} {
		var bad *BadListError
		if _, _, err := readList(strings.NewReader(in)); !errors.As(err, &bad) || strings.Contains(bad.Errors[0].Message, "leave it out") == required {
			t.Errorf("%s: %v", in, err)
		}
	}
	// Everything wrong is named at once, up to a limit.
	var bad *BadListError
	if _, _, err := readList(strings.NewReader(many(30, ""))); !errors.As(err, &bad) || len(bad.Errors) != maxFileErrors {
		t.Fatalf("errors %v", err)
	}
}

func batch(from, n int) []ListItem {
	out := make([]ListItem, n)
	for i := range out {
		out[i] = ListItem{Ref: fmt.Sprint(from + i), Title: fmt.Sprintf("Work Number %d", from+i), Authors: []string{"A. Author"}}
	}
	return out
}

// quietService is an importer whose tasks never run.
func quietService(t *testing.T, st *store.Store) *Service {
	t.Helper()
	q := queue.New(st, nil, nil, nil, nil)
	return NewService(st, nil, nil, nil, q, events.NewHub(), Options{TempDir: t.TempDir(), Gate: NewReadGate()}, nil)
}

func startList(t *testing.T, s *Service, user uuid.UUID) uuid.UUID {
	t.Helper()
	imp, created, err := s.StartList(context.Background(), user, "List", OriginAPI)
	if err != nil || !created {
		t.Fatalf("start: %v %v", created, err)
	}
	return imp.ID
}

// TestBatchesAtOnce: batches added to one draft at the same time, some
// with the same refs, neither lose an item nor share a position.
func TestBatchesAtOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := storetest.New(t)
	s := quietService(t, st)
	id := startList(t, s, newUser(t, st, "batches"))
	imp, err := st.GetImportByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 6)
	for i := range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.AddItems(ctx, imp.UserID, id, batch(50*i, 100)) // half of each is the next one's
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	var n, refs, last int
	if err := st.Pool.QueryRow(ctx, `SELECT count(*), count(DISTINCT ref), max(idx) FROM import_items WHERE import_id = $1`, id).Scan(&n, &refs, &last); err != nil {
		t.Fatal(err)
	}
	if n != 350 || refs != 350 || last != 349 {
		t.Fatalf("%d items, %d refs, last %d", n, refs, last)
	}
	var sum Summary
	if imp, err = st.GetImportByID(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(imp.Summary, &sum); err != nil || sum.Series != 350 {
		t.Fatalf("summary %+v (%v)", sum, err)
	}
}

// TestListIsFull: the 5,001st item is refused with the reason, while the
// ones the draft has can still be replaced.
func TestListIsFull(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := storetest.New(t)
	s := quietService(t, st)
	user := newUser(t, st, "full")
	id := startList(t, s, user)
	if _, err := st.Pool.Exec(ctx, `INSERT INTO import_items (import_id, idx, ref, title, source_compat_id, series_key, chapters)
		SELECT $1, i, i::text, 'T', '', '', '[]' FROM generate_series(0, $2::int - 2) i`, id, MaxListItems); err != nil {
		t.Fatal(err)
	}
	out, err := s.AddItems(ctx, user, id, append(batch(MaxListItems, 2), batch(0, 1)...))
	if err != nil {
		t.Fatal(err)
	}
	if r := out.Results; out.Items != MaxListItems || r[0].Status != ItemAccepted || r[1].Status != ItemInvalid ||
		!strings.Contains(r[1].Err.Message, "5000") || r[2].Status != ItemReplaced {
		t.Fatalf("%+v", out)
	}
}

// TestPreviewWaitsForABatch: a preview started while a batch is being
// added starts with the whole batch. A batch that waits beside the preview is
// either refused or complete before the matching starts: no item is ever added
// to a list that is being matched. PostgreSQL doesn't promise which of the two
// gets the row first.
func TestPreviewWaitsForABatch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := storetest.New(t)
	s := quietService(t, st)
	user := newUser(t, st, "meanwhile")
	id := startList(t, s, user)
	// The batch stops at its first item while the test holds the lock.
	for _, q := range []string{
		`CREATE FUNCTION hold() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM pg_advisory_xact_lock(4711); RETURN NEW; END $$`,
		`CREATE TRIGGER hold BEFORE INSERT ON import_items FOR EACH ROW EXECUTE FUNCTION hold()`,
	} {
		if _, err := st.Pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	lock, err := st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Rollback(ctx) }()
	if _, err := lock.Exec(ctx, `SELECT pg_advisory_xact_lock(4711)`); err != nil {
		t.Fatal(err)
	}
	waiting := func(what string, n int) {
		waitFor(t, what, func() bool {
			var got int
			err := st.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&got)
			return err == nil && got == n
		})
	}
	added, previewed, late := make(chan error, 1), make(chan error, 1), make(chan error, 1)
	go func() { _, err := s.AddItems(ctx, user, id, batch(0, 100)); added <- err }()
	waiting("the batch", 1)
	go func() { _, err := s.StartPreview(ctx, user, id); previewed <- err }()
	waiting("the preview", 2)
	go func() { _, err := s.AddItems(ctx, user, id, batch(100, 100)); late <- err }()
	waiting("the late batch", 3)
	if err := lock.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-added; err != nil {
		t.Fatalf("batch: %v", err)
	}
	if err := <-previewed; err != nil {
		t.Fatalf("preview: %v", err)
	}
	want := 200
	if err := <-late; errors.Is(err, ErrNotDraft) {
		want = 100
	} else if err != nil {
		t.Fatalf("late batch: %v", err)
	}
	if n := len(items(t, st, id)); n != want {
		t.Fatalf("%d items, want %d", n, want)
	}
}

// TestListPreviewGoesOn: a list whose preview was cancelled can't be
// uploaded again like a backup, so its preview goes on with the items not
// matched yet.
func TestListPreviewGoesOn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := storetest.New(t)
	n := newNode(t, st, catalogue(t).URL, t.TempDir())
	user := newUser(t, st, "again")
	if err := n.q.SetPaused(KindPreviewList, true); err != nil {
		t.Fatal(err)
	}
	id := startList(t, n.imp, user)
	if _, err := n.imp.AddItems(ctx, user, id, batch(0, 5)); err != nil {
		t.Fatal(err)
	}
	if _, err := n.imp.StartPreview(ctx, user, id); err != nil {
		t.Fatal(err)
	}
	// Only one import runs at a time; the second draft stays as it is.
	other := startList(t, n.imp, user)
	if _, err := n.imp.AddItems(ctx, user, other, batch(0, 1)); err != nil {
		t.Fatal(err)
	}
	if _, err := n.imp.StartPreview(ctx, user, other); !errors.Is(err, ErrRunning) {
		t.Fatalf("second preview: %v", err)
	}
	if imp, err := n.imp.Get(ctx, user, other); err != nil || imp.State != StateDraft {
		t.Fatalf("second draft %s %v", imp.State, err)
	}
	// Two items were matched when it was cancelled.
	if _, err := st.Pool.Exec(ctx, `UPDATE import_items SET outcome = 'not_found' WHERE import_id = $1 AND idx < 2`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := n.imp.Cancel(ctx, user, id); err != nil {
		t.Fatal(err)
	}
	if _, err := n.imp.Apply(ctx, user, id, ""); !errors.Is(err, ErrState) {
		t.Fatalf("apply: %v", err)
	}
	if err := n.q.SetPaused(KindPreviewList, false); err != nil {
		t.Fatal(err)
	}
	if _, err := n.imp.StartPreview(ctx, user, id); err != nil {
		t.Fatal(err)
	}
	waitState(t, n.imp, user, id, is(StatePreview))
	var got []string
	for _, it := range items(t, st, id) {
		got = append(got, it.Outcome)
	}
	if fmt.Sprint(got) != "[not_found not_found ready ready ready]" {
		t.Fatalf("outcomes %v", got)
	}
	// All matched: cancelled during apply, it is applied again, not previewed.
	if _, err := st.Pool.Exec(ctx, `UPDATE imports SET state = 'cancelled' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := n.imp.StartPreview(ctx, user, id); !errors.Is(err, ErrPreviewState) {
		t.Fatalf("preview of a matched list: %v", err)
	}
}

// TestListKeepsWithinMaxImports: drafts count as imports.
func TestListKeepsWithinMaxImports(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := storetest.New(t)
	s := quietService(t, st)
	user := newUser(t, st, "many")
	if _, err := st.Pool.Exec(ctx, `INSERT INTO imports (user_id, format, file_sha256, state)
		SELECT $1, 'mihon_backup', i::text, 'done' FROM generate_series(1, $2::int) i`, user, MaxImports); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.StartList(ctx, user, "One more", OriginAPI); !errors.Is(err, ErrTooMany) {
		t.Fatalf("draft: %v", err)
	}
	if _, _, err := s.UploadList(ctx, viewerOf(user), strings.NewReader(`{"items":[{"ref":"1","title":"T"}]}`)); !errors.Is(err, ErrTooMany) {
		t.Fatalf("upload: %v", err)
	}
}
