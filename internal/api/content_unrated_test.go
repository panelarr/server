// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"net/http"
	"testing"

	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"

	"github.com/panelarr/server/internal/api/apigen"
)

// Hiding what has no content rating takes nothing out of a user's own
// library: neither an unrated work, nor what a work is read from on sources
// without a rating.
func TestHideUnratedKeepsOwnLibrary(t *testing.T) {
	t.Parallel()
	for name, rating := range map[string]metadatav1.ContentRating{
		"unrated work": metadatav1.ContentRating_CONTENT_RATING_UNKNOWN,
		"rated work":   metadatav1.ContentRating_CONTENT_RATING_SAFE,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newLibraryFixture(t)
			user, admin := f.user, f.admin
			f.meta.SetRating("e1", rating)

			entry := call[apigen.LibraryEntry](user, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "e1"}, 201)
			id := entry.Work.Id.String()
			work := "/api/v1/works/" + id
			chs := waitChapters(t, user, id, func(cs []apigen.UnifiedChapter) bool {
				return len(cs) == 3 && cs[0].Variants == 2 && cs[1].Variants == 2 && cs[2].Variants == 2
			})
			waitWorkMatched(t, user, id)
			// No source has a rating.
			if _, err := f.h.st.Pool.Exec(context.Background(), "UPDATE sources SET content_rating = 'unknown'"); err != nil {
				t.Fatal(err)
			}
			call[apigen.CatalogSettings](admin, http.MethodPut, "/api/v1/system/catalog/settings", map[string]any{"hide_unrated": true}, 200)
			other, _ := f.h.createUser(admin, "other", nil)

			lib := call[apigen.LibraryPage](user, http.MethodGet, "/api/v1/library", nil, 200)
			if len(lib.Entries) != 1 {
				t.Fatalf("library %+v", lib.Entries)
			}
			w := call[apigen.Work](user, http.MethodGet, work, nil, 200)
			if len(w.Sources) != 2 || w.Sources[0].Attached == nil {
				t.Fatalf("work %+v", w.Sources)
			}
			ok := func(path string) {
				t.Helper()
				if res := user.do(http.MethodGet, path, nil); res.status != 200 {
					t.Errorf("%s: %d %s", path, res.status, res.body)
				}
			}
			ok(*entry.Work.CoverUrl)
			ok("/api/v1/catalog/entries/e1")
			ok("/api/v1/catalog/entries/e1/cover")

			c1 := chs[0]
			list := call[apigen.ChapterList](user, http.MethodGet, work+"/chapters", nil, 200)
			if len(list.Chapters) != 3 || list.Chapters[0].Chosen == nil {
				t.Fatalf("chapters %+v", list.Chapters)
			}
			detail := call[apigen.ChapterDetail](user, http.MethodGet, work+"/chapters/"+c1.Id.String(), nil, 200)
			if len(detail.Variants) != 2 {
				t.Errorf("copies %+v", detail.Variants)
			}
			series := w.Sources[0].Attached
			ok(work + "/series/" + series.Id.String() + "/chapters")
			ok(*series.CoverUrl)

			chapter := "/api/v1/chapters/" + c1.Id.String()
			for _, v := range detail.Variants {
				pages := call[apigen.ChapterPages](user, http.MethodGet, chapter+"/pages?variant_id="+v.Id.String(), nil, 200)
				ok(pages.Pages[0].Url)
			}
			pages := call[apigen.ChapterPages](user, http.MethodGet, chapter+"/pages", nil, 200)
			ok(pages.Pages[0].Url)
			call[apigen.ChapterProgress](user, http.MethodPut, chapter+"/progress", map[string]int{"page": 1, "pages": 4}, 200)
			call[struct{}](user, http.MethodPost, work+"/progress", map[string]any{"chapter_ids": []string{chs[1].Id.String()}, "read": true}, 204)
			if p := call[apigen.WorkProgress](user, http.MethodGet, work+"/progress", nil, 200); len(p.Chapters) != 2 {
				t.Errorf("progress %+v", p)
			}
			call[obj](user, http.MethodPost, work+"/bookmarks", map[string]any{"chapter_ids": []string{c1.Id.String()}, "bookmarked": true}, 200)
			ok(work + "/bookmarks")
			call[apigen.LibraryEntry](user, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "e1"}, 200)

			// Someone without the work gets none of it from those sources.
			if res := other.do(http.MethodGet, chapter+"/pages", nil); res.status == 200 {
				t.Errorf("other's pages: %s", res.body)
			}
			if rating == metadatav1.ContentRating_CONTENT_RATING_UNKNOWN {
				other.expectProblem(http.MethodGet, work, nil, 404, CodeNotFound)
				other.expectProblem(http.MethodGet, *entry.Work.CoverUrl, nil, 404, CodeNotFound)
				other.expectProblem(http.MethodGet, "/api/v1/catalog/entries/e1", nil, 404, CodeNotFound)
			} else if w := call[apigen.Work](other, http.MethodGet, work, nil, 200); len(w.Sources) != 0 {
				t.Errorf("other's sources %+v", w.Sources)
			}

			// Once out of the library it is hidden like any other.
			call[struct{}](user, http.MethodDelete, "/api/v1/library/"+id, nil, 204)
			if res := user.do(http.MethodGet, chapter+"/pages", nil); res.status == 200 {
				t.Errorf("pages after removing: %s", res.body)
			}
		})
	}
}

// An import adds reading to an unrated work in the library.
func TestHideUnratedImportIntoOwnWork(t *testing.T) {
	t.Parallel()
	f := newLimitFixture(t)
	call[apigen.LibraryEntry](f.user, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "none"}, 201)
	f.limit(t, "", true)
	s := f.h.mcpConnect(t, mcpVersions[0], bearer(f.user.newAPIKey("read", "write")))
	calls := 0
	imp := f.draft(t, s, &calls, "Juniper Vault")
	id := mcpTool[mcpStatus](t, s, &calls, "import_status", obj{}).Imports[0].ID
	if got := limitItems(f.user, id); len(got) != 1 || got[0] != "in_library none []" {
		t.Fatalf("items %q", got)
	}
	mcpTool[mcpImport](t, s, &calls, "import_apply", obj{"import_id": id, "counts": imp.Counts, "revision": imp.Revision})
	mcpWait(t, s, &calls, id, "applying")
	if got := limitItems(f.user, id); len(got) != 1 || got[0] != "in_library none []" {
		t.Errorf("applied %q", got)
	}
}
