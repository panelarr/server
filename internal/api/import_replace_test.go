// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/panelarr/server/internal/api/apigen"
	"github.com/panelarr/server/internal/importer"
	"github.com/panelarr/server/internal/importer/mihonbackup/backuptest"
)

// unmatchedRow is an import of a series that is on a work without a metadata
// entry, in the user's library: the row's path and what resolves it.
type unmatchedRow struct {
	f    importFixture
	r    *readSources
	path string // of the import
	work string
}

func newUnmatchedRow(t *testing.T, opts ...harnessOpt) unmatchedRow {
	t.Helper()
	f, r := readImportFixture(t, oneSlot(), opts...)
	// Matching the works added by a choice would take turns at the source too.
	pauseMatching(t, f.h)
	work := addOrbit(t, f.user).Work.Id.String()
	imp := waitImport(t, f.user, f.user.uploadImport(backuptest.Backup{
		Series: []backuptest.Series{{SourceID: 1001, URL: "/series/3", Title: "A Quiet Orbit",
			Chapters: []backuptest.Chapter{{URL: "/series/3/1", Number: 1, Read: true}}}},
		Sources: []backuptest.Source{{ID: 1001, Name: "Example Comics"}},
	}.File(), 202).Id)
	u := unmatchedRow{f: f, r: r, path: "/api/v1/me/imports/" + imp.Id.String(), work: work}
	if it := u.row(t); it.Outcome != apigen.ImportOutcomeInLibrary || it.EntryId != nil || it.WorkId == nil || it.WorkId.String() != work {
		t.Fatalf("preview %+v", it)
	}
	return u
}

func (u unmatchedRow) row(t *testing.T) apigen.ImportItem {
	t.Helper()
	return importItems(t, u.f.user, uuidOf(t, u.path), "")[0]
}

// state is the row, and what a choice could change besides it.
func (u unmatchedRow) state(t *testing.T) string {
	t.Helper()
	row, err := json.Marshal(u.row(t))
	if err != nil {
		t.Fatal(err)
	}
	var rest string
	if err := u.f.h.st.Pool.QueryRow(context.Background(), `SELECT
		(SELECT coalesce(string_agg(id::text, ',' ORDER BY id), '') FROM works) || ' ' ||
		(SELECT coalesce(string_agg(user_id::text || work_id::text, ',' ORDER BY user_id, work_id), '') FROM library_entries) || ' ' ||
		(SELECT coalesce(string_agg(work_id::text || source_id || key || state, ',' ORDER BY work_id, source_id, key), '') FROM source_series) || ' ' ||
		(SELECT coalesce(string_agg(added::text || coalesce(applied_at::text, ''), ','), '') FROM import_items)`).Scan(&rest); err != nil {
		t.Fatal(err)
	}
	return string(row) + " " + rest
}

// refused chooses an entry, expects the problem, and that nothing changed.
func (u unmatchedRow) refused(t *testing.T, entry string, status int, code string) {
	t.Helper()
	before := u.state(t)
	u.f.user.expectProblem(http.MethodPost, u.path+"/items/0/resolve", map[string]any{"entry_id": entry}, status, code)
	if after := u.state(t); after != before {
		t.Errorf("refused with %s, but it changed:\n%s\n%s", code, before, after)
	}
}

// replace chooses an entry for the row, in one call.
func (u unmatchedRow) replace(t *testing.T) apigen.ImportItem {
	t.Helper()
	it := call[apigen.ImportItem](u.f.user, http.MethodPost, u.path+"/items/0/resolve", map[string]any{"entry_id": "e1"}, 200)
	if deref(it.EntryId) != "e1" || it.WorkId != nil && it.WorkId.String() == u.work {
		t.Errorf("replaced %+v", it)
	}
	return it
}

// cancelApply stops an apply before it reaches the row: the import counts as
// applied, so a choice for the row is applied at once.
func (u unmatchedRow) cancelApply(t *testing.T) {
	t.Helper()
	if err := u.f.h.queue.SetPaused(importer.KindApply, true); err != nil {
		t.Fatal(err)
	}
	call[apigen.Import](u.f.user, http.MethodPost, u.path+"/apply", nil, 202)
	call[apigen.Import](u.f.user, http.MethodPost, u.path+"/cancel", nil, 200)
	if err := u.f.h.queue.SetPaused(importer.KindApply, false); err != nil {
		t.Fatal(err)
	}
}

func (u unmatchedRow) mayAdd(t *testing.T, may bool) {
	t.Helper()
	me := call[apigen.Me](u.f.user, http.MethodGet, "/api/v1/me", nil, 200)
	call[apigen.User](u.f.admin, http.MethodPatch, "/api/v1/users/"+me.User.Id.String(), map[string]any{"grants": map[string]any{"may_add": may}}, 200)
}

// A series on a work without a metadata entry takes an entry in one step, and
// a refused choice leaves it on that work.
func TestImportReplaceUnmatched(t *testing.T) {
	t.Parallel()
	u := newUnmatchedRow(t)
	u.refused(t, "nope", 400, CodeInvalidRequest)
	u.refused(t, "e4", 400, CodeInvalidRequest) // above the user's ceiling
	u.mayAdd(t, false)
	u.refused(t, "e1", 422, "not_allowed")
	u.mayAdd(t, true)
	if it := u.replace(t); it.Outcome != apigen.ImportOutcomeReady || it.Result != nil {
		t.Errorf("before apply %+v", it)
	}
}

// The same on an import that was applied, where the choice is applied at once.
func TestImportReplaceUnmatchedApplied(t *testing.T) {
	t.Parallel()
	t.Run("refused", func(t *testing.T) {
		t.Parallel()
		u := newUnmatchedRow(t)
		u.cancelApply(t)
		u.refused(t, "nope", 400, CodeInvalidRequest)
		u.refused(t, "e4", 400, CodeInvalidRequest)
		u.mayAdd(t, false)
		u.refused(t, "e1", 422, "not_allowed")
		u.mayAdd(t, true)
		// The import runs.
		if err := u.f.h.queue.SetPaused(importer.KindApply, true); err != nil {
			t.Fatal(err)
		}
		call[apigen.Import](u.f.user, http.MethodPost, u.path+"/apply", nil, 202)
		u.refused(t, "e1", 409, "import_running")
		call[apigen.Import](u.f.user, http.MethodPost, u.path+"/cancel", nil, 200)
		if err := u.f.h.queue.SetPaused(importer.KindApply, false); err != nil {
			t.Fatal(err)
		}
		// Applying the choice fails, after it was recorded.
		exec := func(sql string) {
			if _, err := u.f.h.st.Pool.Exec(context.Background(), sql); err != nil {
				t.Fatal(err)
			}
		}
		exec(`CREATE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'no'; END $$;
			CREATE TRIGGER refuse BEFORE INSERT ON library_entries FOR EACH ROW EXECUTE FUNCTION refuse()`)
		before := u.row(t)
		u.f.user.expectProblem(http.MethodPost, u.path+"/items/0/resolve", map[string]any{"entry_id": "e1"}, 500, CodeInternal)
		if after := u.row(t); deref(after.EntryId) != "" || after.WorkId == nil || after.WorkId.String() != u.work ||
			after.Outcome != before.Outcome || after.Result != nil || deref(after.Added) != deref(before.Added) {
			t.Errorf("after a failure %+v", after)
		}
		exec("DROP TRIGGER refuse ON library_entries")
		if it := u.replace(t); deref(it.Result) != apigen.ImportResultApplied || !deref(it.Added) {
			t.Errorf("replaced %+v", it)
		}
	})
	t.Run("busy source", func(t *testing.T) {
		t.Parallel()
		u := newUnmatchedRow(t, func(d *Deps) { d.Library.SetSearchWait(300 * time.Millisecond) })
		u.cancelApply(t)
		release := holdSlot(t, u.f.admin, u.r.limitedSources)
		u.refused(t, "e1", 429, "source_busy")
		release()
		u.replace(t)
	})
	t.Run("silent source", func(t *testing.T) {
		t.Parallel()
		u := newUnmatchedRow(t, func(d *Deps) { d.Library.SetSearchCallTimeout(time.Second) })
		u.cancelApply(t)
		u.r.answer(0, true, nil)
		u.refused(t, "e1", 502, "source_failed")
	})
	t.Run("many choices", func(t *testing.T) {
		t.Parallel()
		u := newUnmatchedRow(t)
		u.cancelApply(t)
		body := map[string]any{"choices": []map[string]any{{"idx": 0, "entry_id": "e1"}}}
		for range 2 { // sent again, it is as made
			got := call[apigen.ImportItemsResolved](u.f.user, http.MethodPost, u.path+"/items/resolve", body, 200)
			if got.Resolved != 1 || deref(u.row(t).EntryId) != "e1" {
				t.Errorf("%+v", got)
			}
		}
	})
}
