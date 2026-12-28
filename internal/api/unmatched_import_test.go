// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/panelarr/server/internal/api/apigen"
	"github.com/panelarr/server/internal/importer/mihonbackup/backuptest"
)

// TestImportFindsUnmatchedWork: a backup with a series that is a work without
// an entry finds that work, adds it for a user who doesn't have it, and
// places the reading; again changes nothing.
func TestImportFindsUnmatchedWork(t *testing.T) {
	t.Parallel()
	f := newImportFixture(t, true)
	first, _ := f.h.createUser(f.admin, "first", nil)
	work := addOrbit(t, first).Work.Id
	waitChapters(t, first, work.String(), threeChapters)
	backup := func(name string) []byte { // named differently, or it is the same import
		return backuptest.Backup{
			Series: []backuptest.Series{
				{SourceID: 1001, URL: "/series/3", Title: "A Quiet Orbit", Author: "A. Author", Chapters: []backuptest.Chapter{
					{URL: "/series/3/1", Number: 1, Read: true}, {URL: "/series/3/2", Number: 2, Read: true, Bookmark: true}}},
				{SourceID: 1001, URL: "/series/1", Title: "The Lantern Keeper", Chapters: []backuptest.Chapter{{URL: "/series/1/1", Number: 1, Read: true}}},
			},
			Sources: []backuptest.Source{{ID: 1001, Name: name}},
		}.File()
	}
	for round, want := range []string{"0:ready 1:ready", "0:in_library 1:in_library"} {
		imp := waitImport(t, f.user, f.user.uploadImport(backup(fmt.Sprint("Example ", round)), 202).Id)
		items := importItems(t, f.user, imp.Id, "")
		if got := outcomes(items); got != want {
			t.Fatalf("round %d: %s, want %s", round, got, want)
		}
		if it := items[0]; it.WorkId == nil || *it.WorkId != work || it.EntryId != nil {
			t.Fatalf("round %d: %+v", round, it)
		}
		applyAndWait(t, f.user, imp.Id)
		waitQuiet(t, f.h)
		if it := importItems(t, f.user, imp.Id, "")[0]; it.WorkId == nil || *it.WorkId != work || deref(it.Added) != (round == 0) || it.Pending != 0 || it.Unplaced != 0 {
			t.Errorf("round %d applied: %+v", round, it)
		}
		p := call[apigen.WorkProgress](f.user, http.MethodGet, "/api/v1/works/"+work.String()+"/progress", nil, 200)
		if len(p.Chapters) != 2 {
			t.Errorf("round %d: progress %+v", round, p.Chapters)
		}
	}
	var works, unmatched int
	if err := f.h.st.Pool.QueryRow(context.Background(), "SELECT count(*), count(*) FILTER (WHERE meta_entry_id IS NULL) FROM works").Scan(&works, &unmatched); err != nil || works != 2 || unmatched != 1 {
		t.Errorf("%d works, %d unmatched (%v)", works, unmatched, err)
	}
	if n := len(progressOf(t, f.h, f.userID, "e1")); n != 1 {
		t.Errorf("the matched work has %d chapters read", n)
	}
}

// TestImportPassesAHiddenWork: the series is on a work the user may not see
// and on one they may. The import takes that one, as adding it does.
func TestImportPassesAHiddenWork(t *testing.T) {
	t.Parallel()
	f := newImportFixture(t, true)
	work := addOrbit(t, f.user).Work.Id
	waitChapters(t, f.user, work.String(), threeChapters)
	// e4 is rated above the reader's ceiling.
	call[apigen.LibraryEntry](f.admin, http.MethodPost, "/api/v1/library", map[string]any{
		"entry_id": "e4", "source": map[string]string{"source_id": "fake:1001", "key": "/series/3"}}, 201)
	young, _ := f.h.createUser(f.admin, "young", map[string]any{"content_rating_ceiling": "safe"})
	imp := waitImport(t, young, young.uploadImport(backuptest.Backup{
		Series:  []backuptest.Series{{SourceID: 1001, URL: "/series/3", Title: "A Quiet Orbit"}},
		Sources: []backuptest.Source{{ID: 1001, Name: "Example"}},
	}.File(), 202).Id)
	items := importItems(t, young, imp.Id, "")
	if len(items) != 1 || string(items[0].Outcome) != "ready" || items[0].WorkId == nil || *items[0].WorkId != work {
		t.Errorf("%+v", items)
	}
}
