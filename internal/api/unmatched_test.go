// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"archive/zip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/google/uuid"

	metav1 "github.com/panelarr/meta/gen/panelarr/meta/v1"
	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"
	sourcev1 "github.com/panelarr/source-api/gen/panelarr/source/v1"
	"github.com/panelarr/source-api/sdk/plugintest"

	"github.com/panelarr/server/internal/api/apigen"
)

const fromSource = "/api/v1/library/from-source"

// orbit is a series no catalogue entry has the title of.
func orbit(without bool) map[string]any {
	return map[string]any{"source_id": "fake:1001", "key": "/series/3", "without_entry": without}
}

func addOrbit(t *testing.T, c *client) apigen.LibraryEntry {
	t.Helper()
	res := call[apigen.AddFromSourceResult](c, http.MethodPost, fromSource, orbit(true), 200)
	if !res.Added || res.Entry == nil || res.Entry.Work.EntryId != "" || !deref(res.Entry.Work.Unmatched) {
		t.Fatalf("added %+v", res)
	}
	return *res.Entry
}

func threeChapters(cs []apigen.UnifiedChapter) bool { return len(cs) == 3 && cs[0].Chosen != nil }

// release puts a new chapter on a fake series.
func release(se *plugintest.Series, n float64) {
	key := fmt.Sprintf("%s/%v", se.Series.GetKey(), n)
	se.Chapters = append([]*plugintest.Chapter{{Pages: 4, Chapter: &sourcev1.Chapter{Key: key, Name: fmt.Sprintf("Chapter %v", n), Number: &n}}}, se.Chapters...)
}

// TestAddWithoutEntry: a series without an entry is a work like any other:
// chapters, pages, progress, updates and downloads, whatever state the
// metadata service is in.
func TestAddWithoutEntry(t *testing.T) {
	t.Parallel()
	for name, prepare := range map[string]func(f libraryFixture){
		"unknown to the catalogue": func(libraryFixture) {},
		"no provider":              func(f libraryFixture) { f.meta.SetProviders(nil) },
		"metadata service down":    func(f libraryFixture) { f.meta.SetDown(true) },
		"no metadata service": func(f libraryFixture) {
			if _, err := f.h.st.Pool.Exec(context.Background(), "DELETE FROM settings WHERE key LIKE 'meta%'"); err != nil {
				f.h.t.Fatal(err)
			}
			f.meta.SetDown(true)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newLibraryFixture(t)
			se := f.plugin.Sources[0].Series[2]
			se.Series.AltTitles, se.Series.Artists = []string{"Stille Bahn"}, []string{"B. Artist"}
			prepare(f)
			user, _ := f.h.createUser(f.admin, "adder", map[string]any{"may_download": true})
			entry := addOrbit(t, user)
			id := entry.Work.Id.String()
			work := "/api/v1/works/" + id
			if entry.Work.Title != "A Quiet Orbit" || entry.Work.ContentRating != "unknown" || deref(entry.Work.Status) != "releasing" || entry.Work.AttachedSources != 1 {
				t.Errorf("work %+v", entry.Work)
			}

			w := call[apigen.Work](user, http.MethodGet, work, nil, 200)
			if d := w.Details; w.EntryId != "" || !deref(w.Unmatched) || d == nil || deref(d.Description) != "A made-up series for tests." ||
				fmt.Sprint(d.AltTitles, d.Authors, d.Artists, d.Genres) != "[Stille Bahn] [A. Author] [B. Artist] [Adventure]" {
				t.Errorf("details %+v %+v", w, w.Details)
			}
			if res := user.do(http.MethodGet, *w.CoverUrl, nil); res.status != 200 || res.header.Get("Content-Type") != "image/png" {
				t.Errorf("cover %d %s", res.status, res.body)
			}
			// entry_id stays in the answer, empty.
			var raw map[string]any
			if err := json.Unmarshal(user.do(http.MethodGet, work, nil).body, &raw); err != nil || raw["entry_id"] != "" {
				t.Errorf("entry_id %v (%v)", raw["entry_id"], err)
			}

			chs := waitChapters(t, user, id, threeChapters)
			chapter := "/api/v1/chapters/" + chs[0].Id.String()
			pages := call[apigen.ChapterPages](user, http.MethodGet, chapter+"/pages", nil, 200)
			if res := user.do(http.MethodGet, pages.Pages[0].Url, nil); len(pages.Pages) != 4 || res.status != 200 {
				t.Errorf("page %d of %d pages", res.status, len(pages.Pages))
			}
			call[apigen.ChapterProgress](user, http.MethodPut, chapter+"/progress", map[string]int{"page": 3, "pages": 4}, 200)

			// A new chapter comes up in the updates.
			release(se, 4)
			call[apigen.RefreshQueued](user, http.MethodPost, work+"/refresh", nil, 202)
			waitChapters(t, user, id, func(cs []apigen.UnifiedChapter) bool { return len(cs) == 4 })
			if up := call[apigen.UpdatesPage](user, http.MethodGet, "/api/v1/me/updates", nil, 200); len(up.Items) != 1 || up.Items[0].WorkId != entry.Work.Id {
				t.Errorf("updates %+v", up.Items)
			}

			// Downloads say what the source knows, and name no entry.
			call[apigen.DownloadsQueued](user, http.MethodPost, work+"/downloads", map[string]any{"chapter_ids": []string{chs[0].Id.String()}}, 202)
			waitDownloads(t, f.admin, 1)
			info := comicInfoOf(t, f.h, chs[0].Id)
			for _, want := range []string{"<Series>A Quiet Orbit</Series>", "<Writer>A. Author</Writer>", "<Penciller>B. Artist</Penciller>", "<Genre>Adventure</Genre>",
				"<Summary>A made-up series for tests.</Summary>", "<AgeRating>Unknown</AgeRating>", "panelarr:work=" + id} {
				if !strings.Contains(info, want) {
					t.Errorf("ComicInfo lacks %s:\n%s", want, info)
				}
			}
			if strings.Contains(info, "entry=") {
				t.Errorf("ComicInfo names an entry:\n%s", info)
			}

			// Out of the library and in again, with what was read.
			call[struct{}](user, http.MethodDelete, "/api/v1/library/"+id, nil, 204)
			if again := call[apigen.LibraryEntry](user, http.MethodPut, "/api/v1/library/"+id, nil, 201); again.Work.Id != entry.Work.Id || !deref(again.Work.Unmatched) {
				t.Errorf("again %+v", again)
			}
			call[apigen.LibraryEntry](user, http.MethodPut, "/api/v1/library/"+id, nil, 200)
			if p := call[apigen.WorkProgress](user, http.MethodGet, work+"/progress", nil, 200); len(p.Chapters) != 1 {
				t.Errorf("progress %+v", p)
			}
			lib := call[apigen.LibraryPage](user, http.MethodGet, "/api/v1/library?q=quiet", nil, 200)
			if len(lib.Entries) != 1 || lib.Entries[0].Work.EntryId != "" || !deref(lib.Entries[0].Work.Unmatched) {
				t.Errorf("library %+v", lib.Entries)
			}

			// Somebody else gets the same work.
			if other := addOrbit(t, f.user); other.Work.Id != entry.Work.Id {
				t.Errorf("a second work %s", other.Work.Id)
			}
		})
	}
}

// TestAddAgainAfterDetach: the only series of a work without an entry was
// detached by hand; adding it again attaches it and its chapters are back.
// Where it was rejected on another work, it stays rejected.
func TestAddAgainAfterDetach(t *testing.T) {
	t.Parallel()
	f := newLibraryFixture(t)
	ctx := context.Background()
	detach := func(work uuid.UUID) {
		t.Helper()
		var series uuid.UUID
		if err := f.h.st.Pool.QueryRow(ctx, "SELECT id FROM source_series WHERE work_id = $1 AND source_id = 'fake:1001' AND key = '/series/3'", work).Scan(&series); err != nil {
			t.Fatal(err)
		}
		call[apigen.SourceSeries](f.admin, http.MethodPost, fmt.Sprintf("/api/v1/works/%s/series/%s/detach", work, series), nil, 200)
	}
	other := call[apigen.LibraryEntry](f.user, http.MethodPost, "/api/v1/library", map[string]any{
		"entry_id": "e1", "source": map[string]string{"source_id": "fake:1001", "key": "/series/3"}}, 201).Work.Id
	detach(other)

	work := addOrbit(t, f.user).Work.Id
	waitChapters(t, f.user, work.String(), threeChapters)
	detach(work)
	waitChapters(t, f.user, work.String(), func(cs []apigen.UnifiedChapter) bool { return len(cs) == 0 })

	if again := addOrbit(t, f.user); again.Work.Id != work || again.Work.AttachedSources != 1 {
		t.Errorf("again %+v", again.Work)
	}
	waitChapters(t, f.user, work.String(), threeChapters)
	var state string
	if err := f.h.st.Pool.QueryRow(ctx, "SELECT state FROM source_series WHERE work_id = $1 AND source_id = 'fake:1001' AND key = '/series/3'", other).Scan(&state); err != nil || state != "rejected" {
		t.Errorf("on the other work %q (%v)", state, err)
	}
}

// TestWithoutEntryCutsWhatASourceSays: a source can't make an add fail, or
// a work huge, by saying too much.
func TestWithoutEntryCutsWhatASourceSays(t *testing.T) {
	t.Parallel()
	f := newLibraryFixture(t)
	se := f.plugin.Sources[0].Series[2].Series
	// Random, or the index would compress it; the last character becomes
	// many when the title is normalized for sorting.
	var long strings.Builder
	for long.Len() < 40_000 {
		long.WriteString(uuid.NewString())
		long.WriteString("ﷺ")
	}
	se.Title = "  " + long.String()
	se.AltTitles = append([]string{" ", " Stille Bahn "}, slices.Repeat([]string{long.String()}, 60)...)
	se.Authors = slices.Repeat([]string{long.String()}, 60)
	se.Artists = []string{""}
	se.Genres = slices.Repeat([]string{"Adventure"}, 100_000)
	se.Description = strings.Repeat("é", 1<<20)

	w := call[apigen.Work](f.user, http.MethodGet, "/api/v1/works/"+addOrbit(t, f.user).Work.Id.String(), nil, 200)
	d := w.Details
	n := utf8.RuneCountInString
	if n(w.Title) != 500 || len(d.AltTitles) != 50 || d.AltTitles[0] != "Stille Bahn" || n(d.AltTitles[1]) != 500 ||
		len(d.Authors) != 50 || n(d.Authors[0]) != 200 || len(d.Artists) != 0 || len(d.Genres) != 100 || n(deref(d.Description)) != 20_000 {
		t.Errorf("title %d, %d titles, %d authors, %d artists, %d genres, description %d",
			n(w.Title), len(d.AltTitles), len(d.Authors), len(d.Artists), len(d.Genres), n(deref(d.Description)))
	}
	if row, err := f.h.st.GetWork(context.Background(), w.Id); err != nil || n(row.SortTitle) > 500 || n(row.SortTitle) < 499 { // a space at the cut goes
		t.Errorf("sort title of %d characters (%v)", n(row.SortTitle), err)
	}
}

// TestWithoutEntryBlankTitle: a title of spaces is no title.
func TestWithoutEntryBlankTitle(t *testing.T) {
	t.Parallel()
	f := newLibraryFixture(t)
	f.plugin.Sources[0].Series[2].Series.Title = "   "
	if e := addOrbit(t, f.user); e.Work.Title != "/series/3" {
		t.Errorf("title %q", e.Work.Title)
	}
}

func comicInfoOf(t *testing.T, h *harness, chapter uuid.UUID) string {
	t.Helper()
	file, err := h.st.GetChapterFile(context.Background(), chapter)
	if err != nil {
		t.Fatal(err)
	}
	zr, err := zip.OpenReader(filepath.Join(h.dataDir, "library", filepath.FromSlash(file.Key)))
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	f, err := zr.Open("ComicInfo.xml")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestWithoutEntryRequests: nobody gets such a work without asking for it,
// or without the grant.
func TestWithoutEntryRequests(t *testing.T) {
	t.Parallel()
	f := newLibraryFixture(t)
	for _, body := range []map[string]any{orbit(false), {"source_id": "fake:1001", "key": "/series/3"}} {
		if res := call[apigen.AddFromSourceResult](f.user, http.MethodPost, fromSource, body, 200); res.Added || len(res.Candidates) != 0 {
			t.Errorf("%v: %+v", body, res)
		}
	}
	noAdd, _ := f.h.createUser(f.admin, "viewer", map[string]any{"may_add": false})
	noAdd.expectProblem(http.MethodPost, fromSource, orbit(true), 403, "grant_required")
	noSource, _ := f.h.createUser(f.admin, "sourceless", map[string]any{"all_sources": false, "allowed_sources": []string{"fake:2001"}})
	noSource.expectProblem(http.MethodPost, fromSource, orbit(true), 404, CodeNotFound)

	id := addOrbit(t, f.user).Work.Id.String()
	noAdd.expectProblem(http.MethodPut, "/api/v1/library/"+id, nil, 403, "grant_required")
	noSource.expectProblem(http.MethodPut, "/api/v1/library/"+id, nil, 404, CodeNotFound)
	f.user.expectProblem(http.MethodPut, "/api/v1/library/"+uuid.NewString(), nil, 404, CodeNotFound)

	// A matched work goes back into a library the same way.
	matched := call[apigen.LibraryEntry](f.user, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "e1"}, 201)
	if deref(matched.Work.Unmatched) {
		t.Errorf("a matched work is marked unmatched: %+v", matched.Work)
	}
	call[struct{}](f.user, http.MethodDelete, "/api/v1/library/"+matched.Work.Id.String(), nil, 204)
	if e := call[apigen.LibraryEntry](f.user, http.MethodPut, "/api/v1/library/"+matched.Work.Id.String(), nil, 201); e.Work.EntryId != "e1" {
		t.Errorf("%+v", e.Work)
	}

	// Where unrated works are hidden, nobody adds one.
	call[apigen.CatalogSettings](f.admin, http.MethodPut, "/api/v1/system/catalog/settings", map[string]any{"hide_unrated": true}, 200)
	crane := map[string]any{"source_id": "fake:1001", "key": "/series/4", "without_entry": true}
	f.user.expectProblem(http.MethodPost, fromSource, crane, 403, "series_refused")
	f.admin.expectProblem(http.MethodPost, fromSource, crane, 403, "series_refused")
}

// TestSeriesRefusedSaysNotWhy: the answer is the same for a setting, for an
// entry above the caller's ceiling and for a work they may not see, and names
// none of them.
func TestSeriesRefusedSaysNotWhy(t *testing.T) {
	t.Parallel()
	f := newLibraryFixture(t)
	f.meta.AddEntry(&metav1.Entry{
		Id: "adult", Title: "A Quiet Orbit", ContentRating: metadatav1.ContentRating_CONTENT_RATING_PORNOGRAPHIC,
		Titles:  []*metadatav1.Title{{Text: "A Quiet Orbit", Language: "en", IsPrimary: true}},
		Credits: []*metadatav1.Credit{{Person: &metadatav1.Person{Name: "A. Author"}, Role: metadatav1.PersonRole_PERSON_ROLE_AUTHOR}},
	})
	young, _ := f.h.createUser(f.admin, "young", map[string]any{"content_rating_ceiling": "safe"})
	answer := func() string {
		t.Helper()
		p := young.expectProblem(http.MethodPost, fromSource, orbit(true), 403, "series_refused")
		return fmt.Sprint(p.Title, "|", deref(p.Detail))
	}
	entry := answer()
	if res := call[apigen.AddFromSourceResult](f.admin, http.MethodPost, fromSource, orbit(true), 200); res.Entry == nil || res.Entry.Work.EntryId != "adult" {
		t.Fatalf("admin %+v", res)
	}
	f.meta.SetDown(true) // so only the hidden work speaks against it
	work := answer()
	f.meta.SetDown(false)
	call[struct{}](f.admin, http.MethodDelete, "/api/v1/library/"+workOf(t, f.h, "adult"), nil, 204)
	exec(t, f.h, "DELETE FROM works")
	f.meta.SetRating("adult", metadatav1.ContentRating_CONTENT_RATING_UNKNOWN)
	call[apigen.CatalogSettings](f.admin, http.MethodPut, "/api/v1/system/catalog/settings", map[string]any{"hide_unrated": true}, 200)
	setting := answer()
	if entry != work || entry != setting {
		t.Errorf("answers differ:\nentry   %s\nwork    %s\nsetting %s", entry, work, setting)
	}
	for _, word := range []string{"rating", "unrated", "limit", "hidden", "exist"} {
		if strings.Contains(strings.ToLower(entry), word) {
			t.Errorf("%q says %q", entry, word)
		}
	}
}

// TestUnmatchedIsLikeUnrated: whoever may see an unrated work with an entry
// sees one without, everywhere, and nobody else: whatever their ceiling, the
// source's own rating and the instance's settings.
func TestUnmatchedIsLikeUnrated(t *testing.T) {
	t.Parallel()
	for _, sourceRating := range []string{"unknown", "safe", "mixed", "nsfw"} {
		t.Run("source "+sourceRating, func(t *testing.T) {
			t.Parallel()
			f := newLibraryFixture(t)
			f.meta.AddEntry(&metav1.Entry{
				Id: "unrated", Title: "Paper Cranes", ContentRating: metadatav1.ContentRating_CONTENT_RATING_UNKNOWN,
				Titles: []*metadatav1.Title{{Text: "Paper Cranes", Language: "en", IsPrimary: true}},
				Images: []*metadatav1.Image{{Kind: metadatav1.ImageKind_IMAGE_KIND_COVER, Url: coverOf(t, f)}},
			})
			type subject struct {
				id                                 string
				work                               uuid.UUID
				cover, series, chapter, page, file string
				se                                 *plugintest.Series
			}
			owner, _ := f.h.createUser(f.admin, "owner", map[string]any{"may_download": true})
			prepare := func(entry apigen.LibraryEntry, se *plugintest.Series) subject {
				id := entry.Work.Id.String()
				chs := waitChapters(t, owner, id, threeChapters)
				w := call[apigen.Work](owner, http.MethodGet, "/api/v1/works/"+id, nil, 200)
				s := subject{id: id, work: entry.Work.Id, cover: *entry.Work.CoverUrl, chapter: "/api/v1/chapters/" + chs[0].Id.String(), se: se,
					file: "/api/v1/chapters/" + chs[1].Id.String() + "/pages/0"}
				for _, src := range w.Sources {
					if src.Attached != nil {
						s.series = "/api/v1/works/" + id + "/series/" + src.Attached.Id.String() + "/chapters"
					}
				}
				s.page = call[apigen.ChapterPages](owner, http.MethodGet, s.chapter+"/pages", nil, 200).Pages[0].Url
				call[apigen.DownloadsQueued](owner, http.MethodPost, "/api/v1/works/"+id+"/downloads", map[string]any{"chapter_ids": []string{chs[1].Id.String()}}, 202)
				return s
			}
			series := f.plugin.Sources[0].Series
			subjects := map[string]subject{
				"unmatched": prepare(addOrbit(t, owner), series[2]),
				"unrated": prepare(call[apigen.LibraryEntry](owner, http.MethodPost, "/api/v1/library",
					map[string]any{"entry_id": "unrated", "source": map[string]string{"source_id": "fake:1001", "key": "/series/4"}}, 201), series[3]),
			}
			waitDownloads(t, f.admin, 2)
			waitQuiet(t, f.h)
			if _, err := f.h.st.Pool.Exec(context.Background(), "UPDATE sources SET content_rating = $1", sourceRating); err != nil {
				t.Fatal(err)
			}
			settings := func(max string, hide bool) {
				call[apigen.CatalogSettings](f.admin, http.MethodPut, "/api/v1/system/catalog/settings", map[string]any{"max_content_rating": max, "hide_unrated": hide}, 200)
			}

			users := map[string]*client{}
			for _, ceiling := range []string{"safe", "suggestive", "erotic", "pornographic"} {
				users[ceiling], _ = f.h.createUser(f.admin, ceiling, map[string]any{"content_rating_ceiling": ceiling})
				follower, _ := f.h.createUser(f.admin, "follower-"+ceiling, map[string]any{"content_rating_ceiling": ceiling})
				users["follower "+ceiling] = follower
				for _, s := range subjects {
					call[apigen.LibraryEntry](follower, http.MethodPut, "/api/v1/library/"+s.id, nil, 201)
					call[apigen.ChapterProgress](follower, http.MethodPut, s.chapter+"/progress", map[string]int{"page": 1, "pages": 4}, 200)
				}
			}
			users["no source"], _ = f.h.createUser(f.admin, "sourceless", map[string]any{"all_sources": false, "allowed_sources": []string{"fake:2001"}})
			users["admin"] = f.admin
			for _, s := range subjects {
				release(s.se, 4)
				call[apigen.RefreshQueued](owner, http.MethodPost, "/api/v1/works/"+s.id+"/refresh", nil, 202)
			}
			waitQuiet(t, f.h)

			// What a user gets of a work, place by place.
			look := func(c *client, s subject) string {
				var b strings.Builder
				for _, at := range [][2]string{
					{"page", "/api/v1/works/" + s.id}, {"cover", s.cover}, {"chapters", "/api/v1/works/" + s.id + "/chapters"}, {"series", s.series},
					{"reader", s.chapter + "/pages"}, {"image", s.page}, {"file", s.file}, {"progress", "/api/v1/works/" + s.id + "/progress"},
				} {
					fmt.Fprintf(&b, "%s %d, ", at[0], c.do(http.MethodGet, at[1], nil).status)
				}
				lib, up, hist := 0, 0, 0
				for _, e := range call[apigen.LibraryPage](c, http.MethodGet, "/api/v1/library", nil, 200).Entries {
					if e.Work.Id == s.work {
						lib++
					}
				}
				for _, u := range call[apigen.UpdatesPage](c, http.MethodGet, "/api/v1/me/updates", nil, 200).Items {
					if u.WorkId == s.work {
						up++
					}
				}
				for _, i := range call[apigen.HistoryPage](c, http.MethodGet, "/api/v1/me/history", nil, 200).Items {
					if i.WorkId == s.work {
						hist++
					}
				}
				fmt.Fprintf(&b, "library %d, updates %d, history %d", lib, up, hist)
				return b.String()
			}
			const all = "page 200, cover 200, chapters 200, series 200, reader 200, image 200, file 200, progress 200, "
			// The work, but not what is read from a source above the ceiling.
			const kept = "page 200, cover 200, chapters 200, series 404, reader 404, image 404, file 200, progress 200, "
			const none = "page 404, cover 404, chapters 404, series 404, reader 404, image 404, file 404, progress 404, "
			for _, st := range []struct {
				max  string
				hide bool
			}{{"pornographic", false}, {"safe", false}, {"pornographic", true}, {"safe", true}} {
				settings(st.max, st.hide)
				for name, c := range users {
					see := all
					switch ceiling := strings.TrimPrefix(name, "follower "); {
					case sourceRating == "mixed" && ceiling == "safe",
						sourceRating == "nsfw" && (ceiling == "safe" || ceiling == "suggestive" || ceiling == "erotic"):
						see = kept
					}
					want := see + "library 0, updates 0, history 0"
					switch {
					case strings.HasPrefix(name, "follower"):
						want = see + "library 1, updates 1, history 1" // hiding takes nothing out of one's own library
					case name == "no source", st.hide:
						want = none + "library 0, updates 0, history 0"
					}
					for which, s := range subjects {
						if got := look(c, s); got != want {
							t.Errorf("limit %s, hide unrated %v, %s, %s work\n got %s\nwant %s", st.max, st.hide, name, which, got, want)
						}
					}
				}
			}
			settings("pornographic", false)

			// New chapters are told to those who follow the work, and to
			// admins; that it changed, to everyone who may see it.
			for which, s := range subjects {
				release(s.se, 5)
				trigger := func() {
					call[apigen.RefreshQueued](owner, http.MethodPost, "/api/v1/works/"+s.id+"/refresh", nil, 202)
				}
				if got := readEventsUntil(t, users["follower safe"], func(types []string) bool { return types[len(types)-1] == "chapters.new" }, trigger); got[len(got)-1] != "chapters.new" {
					t.Errorf("%s: a follower's events %v", which, got)
				}
				waitQuiet(t, f.h)
				release(s.se, 6)
				if got := readEventsUntil(t, users["safe"], func(types []string) bool { return types[len(types)-1] == "work.updated" }, trigger); !slices.Equal(got, []string{"ready", "work.updated"}) {
					t.Errorf("%s: a stranger's events %v", which, got)
				}
				waitQuiet(t, f.h)
			}
		})
	}
}

// coverOf is the address of a cover that exists.
func coverOf(t *testing.T, f libraryFixture) string {
	t.Helper()
	e := call[apigen.LibraryEntry](f.admin, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "e1"}, 201)
	w, err := f.h.st.GetWork(context.Background(), e.Work.Id)
	if err != nil {
		t.Fatal(err)
	}
	return w.CoverUrl
}
