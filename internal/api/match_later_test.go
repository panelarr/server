// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/google/uuid"

	metav1 "github.com/panelarr/meta/gen/panelarr/meta/v1"
	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"

	"github.com/panelarr/server/internal/api/apigen"
	"github.com/panelarr/server/internal/chapters"
	"github.com/panelarr/server/internal/importer/mihonbackup/backuptest"
	"github.com/panelarr/server/internal/library"
)

func orbitEntry(id string, rating metadatav1.ContentRating) *metav1.Entry {
	return &metav1.Entry{
		Id: id, Title: "A Quiet Orbit", ContentRating: rating, Type: metadatav1.EntryType_ENTRY_TYPE_MANGA,
		Titles:  []*metadatav1.Title{{Text: "A Quiet Orbit", Language: "en", IsPrimary: true}, {Text: "Stille Bahn", Language: "de"}},
		Credits: []*metadatav1.Credit{{Person: &metadatav1.Person{Name: "A. Author"}, Role: metadatav1.PersonRole_PERSON_ROLE_AUTHOR}},
		Images:  []*metadatav1.Image{{Kind: metadatav1.ImageKind_IMAGE_KIND_COVER, Url: "https://example.com/orbit.png"}},
	}
}

const (
	ratedSafe  = metadatav1.ContentRating_CONTENT_RATING_SAFE
	ratedAdult = metadatav1.ContentRating_CONTENT_RATING_PORNOGRAPHIC
)

func entryPath(work uuid.UUID) string { return "/api/v1/works/" + work.String() + "/entry" }

func preview(c *client, work uuid.UUID, entry string) apigen.WorkEntryPreview {
	c.h.t.Helper()
	return call[apigen.WorkEntryPreview](c, http.MethodGet, entryPath(work)+"/preview?entry_id="+entry, nil, 200)
}

func matchTo(c *client, work uuid.UUID, entry string) apigen.WorkEntryResult {
	c.h.t.Helper()
	return call[apigen.WorkEntryResult](c, http.MethodPut, entryPath(work), map[string]any{"entry_id": entry, "revision": preview(c, work, entry).Revision}, 200)
}

// keys are the fields of an answer.
func keys(t *testing.T, res response) string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(res.body, &m); err != nil {
		t.Fatal(err)
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return strings.Join(out, " ")
}

// TestMatchKeepsEverything: after a match in place, also in the middle of a
// download, every chapter, copy, file, series, pin, bookmark and everything
// read has the ID it had, for everybody.
func TestMatchKeepsEverything(t *testing.T) {
	t.Parallel()
	f := newLibraryFixture(t)
	fixer, _ := f.h.createUser(f.admin, "fixer", map[string]any{"may_manage_matches": true, "may_download": true})
	work := addOrbit(t, fixer).Work.Id
	addOrbit(t, f.user)
	base := "/api/v1/works/" + work.String()
	chs := waitChapters(t, fixer, work.String(), threeChapters)
	for i, c := range []*client{fixer, f.user} {
		call[apigen.ChapterProgress](c, http.MethodPut, "/api/v1/chapters/"+chs[i].Id.String()+"/progress", map[string]int{"page": 2, "pages": 4}, 200)
	}
	exec(t, f.h, "INSERT INTO bookmarks (user_id, chapter_id, work_id) SELECT user_id, $1, work_id FROM library_entries", chs[2].Id)
	exec(t, f.h, "UPDATE chapters SET pinned_variant_id = preferred_variant_id WHERE id = $1", chs[1].Id)
	download := func(i int) {
		call[apigen.DownloadsQueued](fixer, http.MethodPost, base+"/downloads", map[string]any{"chapter_ids": []string{chs[i].Id.String()}}, 202)
	}
	download(0)
	waitDownloads(t, f.admin, 1)
	waitQuiet(t, f.h)

	rows := func() []string {
		t.Helper()
		var out []string
		for _, sql := range []string{
			"SELECT 'work ' || id FROM works",
			"SELECT concat_ws(' ', 'chapter', id, work_id, number, pinned_variant_id) FROM chapters",
			"SELECT concat_ws(' ', 'copy', id, chapter_id, source_series_id, key) FROM source_chapters",
			"SELECT concat_ws(' ', 'series', id, work_id, source_id, key, state, origin) FROM source_series",
			"SELECT concat_ws(' ', 'file', id, chapter_id, key) FROM chapter_files",
			"SELECT 'progress ' || p::text FROM progress p",
			"SELECT 'bookmark ' || b::text FROM bookmarks b",
			"SELECT 'library ' || l::text FROM library_entries l",
		} {
			rs, err := f.h.st.Pool.Query(context.Background(), sql)
			if err != nil {
				t.Fatal(err)
			}
			for rs.Next() {
				var s string
				if err := rs.Scan(&s); err != nil {
					t.Fatal(err)
				}
				out = append(out, s)
			}
			if rs.Err() != nil {
				t.Fatal(rs.Err())
			}
		}
		return out
	}
	before := rows()
	f.meta.AddEntry(orbitEntry("orbit", ratedSafe))
	download(1)
	if res := matchTo(fixer, work, "orbit"); res.State != "matched" || res.Into != nil {
		t.Fatalf("result %+v", res)
	}
	waitDownloads(t, f.admin, 2)
	waitQuiet(t, f.h)
	after := rows()
	for _, r := range before {
		if !slices.Contains(after, r) {
			t.Errorf("gone or changed: %s", r)
		}
	}
	w := call[apigen.Work](fixer, http.MethodGet, base, nil, 200)
	if w.EntryId != "orbit" || deref(w.Unmatched) || w.Details != nil || w.ContentRating != "safe" || w.EntryMatch == nil || w.EntryMatch.Automatic || !w.EntryMatch.CanTakeBack {
		t.Errorf("work %+v %+v", w, w.EntryMatch)
	}
	// A download made after it names the entry.
	download(2)
	waitDownloads(t, f.admin, 3)
	if info := comicInfoOf(t, f.h, chs[2].Id); !strings.Contains(info, "entry=orbit") {
		t.Errorf("ComicInfo lacks the entry:\n%s", info)
	}

	// And back.
	call[struct{}](fixer, http.MethodDelete, entryPath(work), nil, 204)
	waitQuiet(t, f.h)
	after = rows()
	for _, r := range before {
		if !slices.Contains(after, r) {
			t.Errorf("gone or changed when taken back: %s", r)
		}
	}
	if w := call[apigen.Work](fixer, http.MethodGet, base, nil, 200); w.EntryId != "" || !deref(w.Unmatched) || w.Details == nil || w.EntryMatch != nil {
		t.Errorf("work %+v", w)
	}
	fixer.expectProblem(http.MethodDelete, entryPath(work), nil, 404, "no_match")
}

// TestMatchDuringImport: a work is matched after an import found it, or while
// what was read waits for its chapters. The reading is placed on it all the same.
func TestMatchDuringImport(t *testing.T) {
	t.Parallel()
	for _, applied := range []bool{false, true} {
		t.Run(fmt.Sprintf("applied %v", applied), func(t *testing.T) {
			t.Parallel()
			f := newImportFixture(t, true)
			hold(t, f.h, true, library.KindMatchWork, chapters.KindUpdateSeries)
			work := addOrbit(t, f.admin).Work.Id
			f.meta.AddEntry(orbitEntry("orbit", ratedSafe))
			backup := backuptest.Backup{Series: []backuptest.Series{readChapter(1001, "/series/3", "A Quiet Orbit", 1)}}
			// Found by its series: the catalogue is down for the preview.
			f.meta.SetDown(true)
			imp := waitImport(t, f.user, f.user.uploadImport(backup.File(), 202).Id)
			f.meta.SetDown(false)
			if it := importItems(t, f.user, imp.Id, "")[0]; it.Outcome != "ready" {
				t.Fatalf("previewed as %s", it.Outcome)
			}
			match := func() {
				if res := matchTo(f.admin, work, "orbit"); res.State != "matched" {
					t.Fatalf("result %+v", res)
				}
			}
			if !applied {
				match()
			}
			applyAndWait(t, f.user, imp.Id)
			if applied {
				if pending, _ := waitingFor(t, f.h, imp.Id); pending != 1 {
					t.Fatalf("%d chapters wait", pending)
				}
				match()
			}
			hold(t, f.h, false, library.KindMatchWork, chapters.KindUpdateSeries)
			waitFor(t, "the chapter to be placed", func() bool {
				pending, _ := waitingFor(t, f.h, imp.Id)
				return pending == 0
			})
			if it := importItems(t, f.user, imp.Id, "")[0]; it.Placed != 1 || it.Unplaced != 0 {
				t.Errorf("item %+v", it)
			}
			if w := call[apigen.Work](f.user, http.MethodGet, "/api/v1/works/"+work.String(), nil, 200); w.EntryId != "orbit" || !w.InLibrary {
				t.Errorf("work %+v", w)
			}
			var works int
			if err := f.h.st.Pool.QueryRow(context.Background(), "SELECT count(*) FROM works").Scan(&works); err != nil || works != 1 {
				t.Errorf("%d works, %v", works, err)
			}
		})
	}
}

// TestMatchJoins: matched to an entry another work has, the two are joined, and
// both people have what they read.
func TestMatchJoins(t *testing.T) {
	t.Parallel()
	f := newLibraryFixture(t)
	f.meta.AddEntry(orbitEntry("orbit", ratedSafe))
	kept := call[apigen.LibraryEntry](f.user, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "orbit"}, 201).Work.Id
	keptChapters := waitChapters(t, f.user, kept.String(), threeChapters)
	call[apigen.ChapterProgress](f.user, http.MethodPut, "/api/v1/chapters/"+keptChapters[0].Id.String()+"/progress", map[string]int{"page": 2, "pages": 4}, 200)
	waitQuiet(t, f.h)
	// The fixer has a series of their own, from another place.
	fixer, _ := f.h.createUser(f.admin, "fixer", map[string]any{"may_manage_matches": true})
	old := call[apigen.AddFromSourceResult](fixer, http.MethodPost, fromSource, map[string]any{"source_id": "fake:1001", "key": "/series/4", "without_entry": true}, 200).Entry.Work.Id
	oldChapters := waitChapters(t, fixer, old.String(), func(cs []apigen.UnifiedChapter) bool { return len(cs) > 0 })
	call[apigen.ChapterProgress](fixer, http.MethodPut, "/api/v1/chapters/"+oldChapters[0].Id.String()+"/progress", map[string]int{"page": 3, "pages": 4}, 200)

	// A source has a different series on each: an admin decides, and anybody
	// else only learns that.
	if p := preview(fixer, old, "orbit"); p.Outcome != "held" || p.Into == nil || *p.Into != kept || p.Reasons != nil {
		t.Fatalf("preview %+v", p)
	}
	if p := preview(f.admin, old, "orbit"); p.Outcome != "held" || p.Reasons == nil || fmt.Sprint(*p.Reasons) != "[different_series]" {
		t.Fatalf("an admin's preview %+v", p)
	}
	exec(t, f.h, "UPDATE source_series SET state = 'candidate' WHERE work_id = $1 AND source_id = 'fake:1001'", kept)
	p := preview(fixer, old, "orbit")
	if p.Outcome != "join" || *p.Into != kept || deref(p.IntoTitle) != "A Quiet Orbit" {
		t.Fatalf("preview %+v", p)
	}
	fixer.expectProblem(http.MethodPut, entryPath(old), map[string]any{"entry_id": "orbit", "revision": "stale"}, 409, "match_changed")
	got := readEventsUntil(t, fixer, func(types []string) bool { return types[len(types)-1] == "work.joined" }, func() {
		if res := matchTo(fixer, old, "orbit"); res.State != "joining" || res.Into == nil || *res.Into != kept {
			t.Errorf("result %+v", res)
		}
	})
	if !slices.Contains(got, "work.updated") || got[len(got)-1] != "work.joined" {
		t.Errorf("events %v", got)
	}
	waitQuiet(t, f.h)
	// The old ID stands for the work, also in asking again.
	if w := call[apigen.Work](fixer, http.MethodGet, "/api/v1/works/"+old.String(), nil, 200); w.Id != kept || !w.InLibrary {
		t.Errorf("work %+v", w)
	}
	if res := call[apigen.WorkEntryResult](fixer, http.MethodPut, entryPath(old), map[string]any{"entry_id": "orbit", "revision": p.Revision}, 200); res.State != "matched" {
		t.Errorf("again %+v", res)
	}
	for who, c := range map[string]*client{"fixer": fixer, "user": f.user} {
		if p := call[apigen.WorkProgress](c, http.MethodGet, "/api/v1/works/"+kept.String()+"/progress", nil, 200); len(p.Chapters) != 1 {
			t.Errorf("%s: progress %+v", who, p)
		}
	}
}

// TestMatchTellsNoSecrets: somebody who may fix matches doesn't learn from it
// that there is a work they may not see, that an admin keeps it apart, or that
// a follower has an age limit. All of that looks the same: an admin has to
// decide.
func TestMatchTellsNoSecrets(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		rating  metadatav1.ContentRating
		prepare func(t *testing.T, f libraryFixture, work uuid.UUID)
		reasons string
	}{
		"a work they may not see": {ratedSafe, func(*testing.T, libraryFixture, uuid.UUID) {}, "[]"},
		"and it is kept apart": {ratedSafe, func(t *testing.T, f libraryFixture, work uuid.UUID) {
			exec(t, f.h, `INSERT INTO work_joins (kept_work_id, joined_work_id, kept_entry_id, joined_entry_id, kept_title, joined_title, state)
				VALUES ($1, $2, 'orbit', '', '', '', 'apart')`, workOf(t, f.h, "orbit"), work)
		}, ""},
		"a follower's limit": {ratedAdult, func(t *testing.T, f libraryFixture, _ uuid.UUID) {
			young, _ := f.h.createUser(f.admin, "young", map[string]any{"content_rating_ceiling": "safe"})
			addOrbit(t, young)
		}, "[hides_work]"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newLibraryFixture(t)
			fixer, _ := f.h.createUser(f.admin, "fixer", map[string]any{"may_manage_matches": true, "content_rating_ceiling": "pornographic",
				"all_sources": false, "allowed_sources": []string{"fake:1001"}})
			work := addOrbit(t, fixer).Work.Id
			f.meta.AddEntry(orbitEntry("orbit", c.rating))
			secret := "no work"
			if c.rating == ratedSafe {
				// Only on a source that the fixer may not use.
				call[apigen.LibraryEntry](f.admin, http.MethodPost, "/api/v1/library", map[string]any{"entry_id": "orbit",
					"source": map[string]string{"source_id": "fake:2001", "key": "/series/3"}}, 201)
				waitQuiet(t, f.h)
				secret = workOf(t, f.h, "orbit")
				exec(t, f.h, "DELETE FROM source_series WHERE work_id = $1 AND source_id = 'fake:1001'", secret)
				fixer.expectProblem(http.MethodGet, "/api/v1/works/"+secret, nil, 404, CodeNotFound)
			}
			c.prepare(t, f, work)

			tells := func(what string, res response, want string) {
				t.Helper()
				if got := keys(t, res); res.status != 200 || got != want {
					t.Errorf("%s: %d with %q, want %q", what, res.status, got, want)
				}
				if body := string(res.body); strings.Contains(body, secret) || strings.Contains(body, "hides") {
					t.Errorf("%s tells: %s", what, body)
				}
			}
			tells("preview", fixer.do(http.MethodGet, entryPath(work)+"/preview?entry_id=orbit", nil), "entry outcome revision")
			p := preview(fixer, work, "orbit")
			if p.Outcome != "held" {
				t.Fatalf("outcome %s", p.Outcome)
			}
			body := map[string]any{"entry_id": "orbit", "revision": p.Revision}
			force := map[string]any{"entry_id": "orbit", "revision": p.Revision, "force": true}
			fixer.expectProblem(http.MethodPut, entryPath(work), force, 403, "admin_required")
			res := fixer.do(http.MethodPut, entryPath(work), body)
			tells("request", res, "state")
			if !strings.Contains(string(res.body), `"waiting"`) {
				t.Errorf("request: %s", res.body)
			}
			tells("state", fixer.do(http.MethodGet, entryPath(work), nil), "entry_id rejected suggestions waiting")
			if st := call[apigen.WorkEntryState](fixer, http.MethodGet, entryPath(work), nil, 200); st.Waiting.State != "waiting" || st.Waiting.Into != nil || st.Waiting.Entry == nil || st.Waiting.Entry.Cover == nil || st.Waiting.AskedAt.IsZero() {
				t.Errorf("waiting %+v", st.Waiting)
			}

			// An admin has it on a list, with the reason.
			ap := preview(f.admin, work, "orbit")
			pairs := call[apigen.WorkJoinList](f.admin, http.MethodGet, "/api/v1/system/joins", nil, 200)
			waiting := call[apigen.EntryMatchList](f.admin, http.MethodGet, "/api/v1/system/entry-matches", nil, 200)
			if len(pairs.Joins)+len(waiting.Matches) != 1 {
				t.Errorf("%d pairs and %d matches wait", len(pairs.Joins), len(waiting.Matches))
			}
			if c.reasons == "" {
				if ap.Outcome != "apart" || ap.Into == nil {
					t.Errorf("an admin's preview %+v", ap)
				}
				f.admin.expectProblem(http.MethodPut, entryPath(work), map[string]any{"entry_id": "orbit", "revision": ap.Revision, "force": true}, 409, "kept_apart")
			} else if fmt.Sprint(*ap.Reasons) != c.reasons {
				t.Errorf("an admin's reasons %v", *ap.Reasons)
			}
			if len(pairs.Joins) == 1 && (!deref(pairs.Joins[0].Joined.Unmatched) || deref(pairs.Joins[0].Kept.Unmatched)) {
				t.Errorf("pair %+v", pairs.Joins[0])
			}
			if c.reasons == "[hides_work]" {
				f.admin.expectProblem(http.MethodPut, entryPath(work), map[string]any{"entry_id": "orbit", "revision": ap.Revision}, 409, "match_held")
			}
			// Declining it looks the same to the fixer as well.
			call[struct{}](f.admin, http.MethodDelete, entryPath(work), nil, 204)
			tells("declined", fixer.do(http.MethodGet, entryPath(work), nil), "entry_id rejected suggestions")
			if st := call[apigen.WorkEntryState](fixer, http.MethodGet, entryPath(work), nil, 200); len(st.Rejected) != 1 || st.Rejected[0].Id != "orbit" || st.Rejected[0].Title != "A Quiet Orbit" {
				t.Errorf("rejected %+v", st.Rejected)
			}
		})
	}
}

// TestMatchLaterNeedsTheGrant: who may see the work but not fix matches is
// refused, and who may fix them gets nothing of a work they can't see.
func TestMatchLaterNeedsTheGrant(t *testing.T) {
	t.Parallel()
	f := newLibraryFixture(t)
	f.meta.AddEntry(orbitEntry("orbit", ratedSafe))
	reader, _ := f.h.createUser(f.admin, "plain", map[string]any{"may_manage_matches": false})
	blind, _ := f.h.createUser(f.admin, "blind", map[string]any{"may_manage_matches": true, "all_sources": false, "allowed_sources": []string{"fake:2001"}})
	res := call[apigen.AddFromSourceResult](reader, http.MethodPost, fromSource, map[string]any{"source_id": "fake:1001", "key": "/series/4", "without_entry": true}, 200)
	work := res.Entry.Work.Id
	for _, r := range []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, entryPath(work), nil},
		{http.MethodGet, entryPath(work) + "/preview?entry_id=orbit", nil},
		{http.MethodPut, entryPath(work), map[string]any{"entry_id": "orbit", "revision": "x"}},
		{http.MethodDelete, entryPath(work), nil},
		{http.MethodPut, entryPath(work) + "/rejected/orbit", nil},
		{http.MethodDelete, entryPath(work) + "/rejected/orbit", nil},
	} {
		reader.expectProblem(r.method, r.path, r.body, 403, "grant_required")
		blind.expectProblem(r.method, r.path, r.body, 404, CodeNotFound)
	}
	f.user.expectProblem(http.MethodGet, "/api/v1/system/entry-matches", nil, 403, "forbidden")

	// The note about a match is for everybody, taking it back isn't.
	fixer, _ := f.h.createUser(f.admin, "fixer", map[string]any{"may_manage_matches": true})
	call[struct{}](fixer, http.MethodPut, entryPath(work)+"/rejected/orbit", nil, 204)
	if st := call[apigen.WorkEntryState](fixer, http.MethodGet, entryPath(work), nil, 200); len(st.Rejected) != 1 {
		t.Errorf("rejected %+v", st)
	}
	call[struct{}](fixer, http.MethodDelete, entryPath(work)+"/rejected/orbit", nil, 204)
	// The fixer doesn't follow the work and hears of it all the same.
	if got := readEventsUntil(t, fixer, func(types []string) bool { return types[len(types)-1] == "work.updated" }, func() { matchTo(fixer, work, "orbit") }); got[len(got)-1] != "work.updated" {
		t.Errorf("events %v", got)
	}
	note := func(c *client) apigen.WorkEntryMatch {
		t.Helper()
		m := call[apigen.Work](c, http.MethodGet, "/api/v1/works/"+work.String(), nil, 200).EntryMatch
		if m == nil {
			t.Fatal("no note")
		}
		return *m
	}
	if m := note(reader); m.CanTakeBack || m.KeptBecause != nil {
		t.Errorf("a reader's note %+v", m)
	}
	if m := note(fixer); !m.CanTakeBack {
		t.Errorf("a fixer's note %+v", m)
	}
	fixer.expectProblem(http.MethodGet, entryPath(work)+"/preview?entry_id=e1", nil, 409, "has_entry")
	call[apigen.LibraryEntry](f.user, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "orbit"}, 201)
	fixer.expectProblem(http.MethodDelete, entryPath(work), nil, 409, "match_kept")
	if m := note(fixer); m.CanTakeBack || deref(m.KeptBecause) != "added_since" {
		t.Errorf("a fixer's note %+v", m)
	}
	if m := note(reader); m.KeptBecause != nil {
		t.Errorf("a reader learns why: %+v", m)
	}
}
