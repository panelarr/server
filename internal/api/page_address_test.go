// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/panelarr/server/internal/api/apigen"
)

// TestPageAddresses: a page's address names what it shows, so that it changes
// when that does, and one handed out earlier still loads.
func TestPageAddresses(t *testing.T) {
	t.Parallel()
	f := newLibraryFixture(t)
	// The German copy of the first chapter has two pages, the English four:
	// page 3 tells which of them was served.
	for _, se := range f.plugin.Sources[1].Series {
		for _, c := range se.Chapters {
			c.Pages = 2
		}
	}
	user, admin := f.user, f.admin
	entry := call[apigen.LibraryEntry](user, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "e1"}, 201)
	id := entry.Work.Id.String()
	chs := waitChapters(t, user, id, func(cs []apigen.UnifiedChapter) bool {
		return len(cs) == 3 && cs[0].Variants == 2
	})
	chapter := "/api/v1/chapters/" + chs[0].Id.String()
	var english, german apigen.ChapterVariant
	for _, v := range call[apigen.ChapterDetail](user, http.MethodGet, "/api/v1/works/"+id+"/chapters/"+chs[0].Id.String(), nil, 200).Variants {
		if v.SourceId == "fake:1001" {
			english = v
		} else {
			german = v
		}
	}
	list := func() apigen.ChapterPages {
		t.Helper()
		return call[apigen.ChapterPages](user, http.MethodGet, chapter+"/pages", nil, 200)
	}
	pin := func(v apigen.ChapterVariant) {
		t.Helper()
		call[map[string]any](admin, http.MethodPut, "/api/v1/works/"+id+"/chapters/"+chs[0].Id.String()+"/pin", map[string]any{"variant_id": v.Id}, 200)
	}
	const cached, uncached = "private, max-age=86400", "no-store"
	expect := func(url string, status int, cache string) {
		t.Helper()
		res := user.do(http.MethodGet, url, nil)
		if res.status != status || (status == 200 && res.header.Get("Cache-Control") != cache) {
			t.Errorf("%s: %d %q, want %d %q", url, res.status, res.header.Get("Cache-Control"), status, cache)
		}
	}
	page := func(n string, param string, v uuid.UUID) string {
		u := chapter + "/pages/" + n
		if param != "" {
			u += "?" + param + "=" + v.String()
		}
		return u
	}

	pin(english)
	first := list()
	if first.Pages[3].Url != page("3", "copy", english.Id) {
		t.Fatalf("address %s", first.Pages[3].Url)
	}
	expect(first.Pages[3].Url, 200, cached)

	// Another copy is chosen: its pages have other addresses, and the ones
	// listed before go on showing the copy they were listed from.
	pin(german)
	second := list()
	if len(second.Pages) != 2 || second.Pages[1].Url != page("1", "copy", german.Id) {
		t.Fatalf("addresses %+v", second.Pages)
	}
	expect(first.Pages[3].Url, 200, cached)
	// The address without a name is the chosen copy's, as it always was.
	expect(page("1", "", uuid.Nil), 200, cached)
	expect(page("3", "", uuid.Nil), 404, "")

	// A copy that never was one: the chosen copy, not to be cached. Asked for
	// as variant_id, it stays an error.
	expect(page("1", "copy", uuid.New()), 200, uncached)
	expect(page("3", "copy", uuid.New()), 404, "")
	expect(page("1", "variant_id", uuid.New()), 404, "")
	expect(page("1", "file", uuid.New()), 200, uncached)

	// A downloaded file has addresses of its own.
	pin(english)
	call[apigen.DownloadsQueued](admin, http.MethodPost, "/api/v1/works/"+id+"/downloads", map[string]any{"chapter_ids": []string{chs[0].Id.String()}}, 202)
	waitDownloads(t, admin, 1)
	stored := list()
	if stored.Origin != apigen.ChapterPagesOriginFile || !strings.HasPrefix(stored.Pages[3].Url, chapter+"/pages/3?file=") {
		t.Fatalf("stored %+v", stored)
	}
	expect(stored.Pages[3].Url, 200, cached)
	// The copy the file was made from is served from it, another from its
	// source.
	expect(first.Pages[3].Url, 200, cached)
	expect(second.Pages[1].Url, 200, cached)
	expect(page("3", "copy", german.Id), 404, "")

	call[struct{}](admin, http.MethodDelete, chapter+"/file", nil, 204)
	expect(stored.Pages[3].Url, 200, uncached)

	// The copy that was being read leaves the work: its address shows the
	// chapter as it is now.
	var series string
	for _, s := range call[apigen.Work](admin, http.MethodGet, "/api/v1/works/"+id, nil, 200).Sources {
		if s.Source.Id == "fake:1001" {
			series = s.Attached.Id.String()
		}
	}
	call[apigen.MatchSeries](admin, http.MethodPost, "/api/v1/works/"+id+"/series/"+series+"/detach", nil, 200)
	waitChapters(t, user, id, func(cs []apigen.UnifiedChapter) bool { return len(cs) > 0 && cs[0].Variants == 1 })
	expect(first.Pages[1].Url, 200, uncached)
	expect(first.Pages[3].Url, 404, "")

	// Who may not see the work learns nothing from any of these addresses.
	stranger, _ := f.h.createUser(admin, "stranger", map[string]any{"all_sources": false, "allowed_sources": []string{"fake:9"}})
	for _, u := range []string{first.Pages[1].Url, stored.Pages[1].Url, page("1", "variant_id", german.Id), page("1", "", uuid.Nil)} {
		stranger.expectProblem(http.MethodGet, u, nil, 404, CodeNotFound)
	}
}

// TestPageAddressesOfAFile: a downloaded chapter is read from its file by the
// addresses listed for it, also as the web app builds them, which adds the
// list's copy to the file.
func TestPageAddressesOfAFile(t *testing.T) {
	t.Parallel()
	f := newLibraryFixture(t)
	// The file is made from the English copy's four pages; the German copy,
	// which is left when the English source is detached, has two.
	for _, se := range f.plugin.Sources[1].Series {
		for _, c := range se.Chapters {
			c.Pages = 2
		}
	}
	user, admin := f.user, f.admin
	id := call[apigen.LibraryEntry](user, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "e1"}, 201).Work.Id.String()
	chs := waitChapters(t, user, id, func(cs []apigen.UnifiedChapter) bool {
		return len(cs) == 3 && cs[0].Variants == 2
	})
	chapter := "/api/v1/chapters/" + chs[0].Id.String()
	var english apigen.ChapterVariant
	for _, v := range call[apigen.ChapterDetail](user, http.MethodGet, "/api/v1/works/"+id+"/chapters/"+chs[0].Id.String(), nil, 200).Variants {
		if v.SourceId == "fake:1001" {
			english = v
		}
	}
	call[map[string]any](admin, http.MethodPut, "/api/v1/works/"+id+"/chapters/"+chs[0].Id.String()+"/pin", map[string]any{"variant_id": english.Id}, 200)
	list := func() apigen.ChapterPages {
		t.Helper()
		return call[apigen.ChapterPages](user, http.MethodGet, chapter+"/pages", nil, 200)
	}
	download := func(done int) apigen.ChapterPages {
		t.Helper()
		call[apigen.DownloadsQueued](admin, http.MethodPost, "/api/v1/works/"+id+"/downloads", map[string]any{"chapter_ids": []string{chs[0].Id.String()}}, 202)
		waitDownloads(t, admin, done)
		l := list()
		if l.Origin != apigen.ChapterPagesOriginFile || len(l.Pages) != 4 {
			t.Fatalf("stored %+v", l)
		}
		return l
	}
	expect := func(c *client, url, cache string) {
		t.Helper()
		res := c.do(http.MethodGet, url, nil)
		if res.status != 200 || res.header.Get("Cache-Control") != cache {
			t.Errorf("%s: %d %q, want 200 %q", url, res.status, res.header.Get("Cache-Control"), cache)
		}
	}
	const cached, uncached = "private, max-age=86400", "no-store"

	first := download(1)
	// The copy the file was made from is served from the file, also to
	// somebody who may not use that copy's source.
	limited, _ := f.h.createUser(admin, "german", map[string]any{"all_sources": false, "allowed_sources": []string{"fake:2001"}})
	expect(limited, chapter+"/pages/3?copy="+english.Id.String(), cached)

	// The file is replaced: the old one's addresses still load, not to be
	// cached, as they now show another file.
	call[struct{}](admin, http.MethodDelete, chapter+"/file", nil, 204)
	stored := download(2)
	if stored.Pages[3].Url == first.Pages[3].Url {
		t.Fatalf("same address %s", stored.Pages[3].Url)
	}
	expect(user, first.Pages[3].Url, uncached)
	expect(user, stored.Pages[3].Url, cached)

	// The source of the file's copy is detached. The file stays, and all of
	// its pages come from it, whichever copy is named beside it.
	var series string
	for _, s := range call[apigen.Work](admin, http.MethodGet, "/api/v1/works/"+id, nil, 200).Sources {
		if s.Source.Id == "fake:1001" {
			series = s.Attached.Id.String()
		}
	}
	call[apigen.MatchSeries](admin, http.MethodPost, "/api/v1/works/"+id+"/series/"+series+"/detach", nil, 200)
	waitChapters(t, user, id, func(cs []apigen.UnifiedChapter) bool { return len(cs) > 0 && cs[0].Variants == 1 })
	now := list()
	if now.Origin != apigen.ChapterPagesOriginFile || len(now.Pages) != 4 || now.Variant.Id == english.Id {
		t.Fatalf("detached %+v", now)
	}
	for _, p := range now.Pages {
		expect(user, p.Url, cached)
		expect(user, p.Url+"&copy="+now.Variant.Id.String(), cached)
	}
}
