// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/panelarr/source-api/sdk/plugin"

	"github.com/panelarr/server/internal/api/apigen"
	"github.com/panelarr/server/internal/importer"
	"github.com/panelarr/server/internal/store/db"
)

// givenUpBefore leaves a silently applied series as a version without attach
// did once it gave up: nothing waits, the chapters are only counted, and the
// migration marked the row.
func givenUpBefore(t *testing.T, f importFixture) {
	t.Helper()
	execSQL(t, f.h, `UPDATE import_items SET attach = '', pending = 0, pending_chapters = NULL, pending_until = NULL,
		unplaced = unplaced + pending,
		message = message || '; ' || (unplaced + pending)::text || ' chapters couldn''t be placed: Panelarr has no such chapters'`)
	execSQL(t, f.h, `UPDATE import_items SET attach = 'wanted'
		WHERE result IN ('applied', 'already_imported') AND source_id = ''
		AND position('the source didn''t answer, so the series isn''t attached' IN message) > 0`)
}

// readPages lists what is read, by chapter number: "number:page" with a "+"
// for a read chapter.
func readPages(t *testing.T, h *harness) string {
	t.Helper()
	var read string
	if err := h.st.Pool.QueryRow(context.Background(), `SELECT coalesce(string_agg(
		c.number::text || ':' || p.page::text || CASE WHEN p.completed THEN '+' ELSE '' END, ',' ORDER BY c.number), '')
		FROM progress p JOIN chapters c ON c.id = p.chapter_id`).Scan(&read); err != nil {
		t.Fatal(err)
	}
	return read
}

// A series applied and given up on before attaching existed gets its numbered
// chapters' reading too.
func TestImportAttachGivenUpBefore(t *testing.T) {
	t.Parallel()
	f, r, path := silentlyApplied(t)
	givenUpBefore(t, f)
	if it := importItems(t, f.user, uuidOf(t, path), "")[0]; it.Unplaced != 3 || it.Pending != 0 || !deref(it.WithoutSource) {
		t.Fatalf("given up %+v %q", it, deref(it.Message))
	}
	r.answer(0, false, nil)
	it := attachAndWait(t, f.user, path)
	eventually(t, func() bool {
		it = importItems(t, f.user, uuidOf(t, path), "")[0]
		return it.Pending == 0 && it.Placed == 3
	})
	if it.Unplaced != 0 || deref(it.Message) != "" {
		t.Errorf("attached: unplaced %d, %q", it.Unplaced, deref(it.Message))
	}
	if got := readPages(t, f.h); got != "1:0+,2:0+,3:0+" {
		t.Errorf("read %q", got)
	}
}

// What the work has by now is left as the user has it.
func TestImportAttachGivenUpBeforeKeepsReading(t *testing.T) {
	t.Parallel()
	for _, marked := range []bool{false, true} {
		t.Run(map[bool]string{false: "unread since", true: "read since"}[marked], func(t *testing.T) {
			t.Parallel()
			f, r, path := silentlyApplied(t)
			givenUpBefore(t, f)
			work := importItems(t, f.user, uuidOf(t, path), "")[0].WorkId.String()
			execSQL(t, f.h, "DELETE FROM tasks WHERE kind IN ('match.work', 'match.source') AND state = 'queued'")
			call[apigen.SourceSeries](f.admin, http.MethodPost, "/api/v1/works/"+work+"/series",
				map[string]string{"source_id": "fake:2001", "key": "/series/2"}, 201)
			waitChapters(t, f.user, work, func(cs []apigen.UnifiedChapter) bool { return len(cs) > 0 })
			execSQL(t, f.h, "DELETE FROM progress")
			if marked {
				execSQL(t, f.h, `INSERT INTO progress (user_id, chapter_id, work_id, page, completed, updated_at)
					SELECT l.user_id, c.id, c.work_id, 7, false, now() FROM chapters c JOIN library_entries l USING (work_id) WHERE c.number = 1`)
			}
			before := readPages(t, f.h)
			var had int
			if err := f.h.st.Pool.QueryRow(context.Background(), "SELECT count(*) FROM chapters WHERE number = 1").Scan(&had); err != nil || had != 1 {
				t.Fatalf("chapter 1: %d (%v)", had, err)
			}
			r.answer(0, false, nil)
			attachAndWait(t, f.user, path)
			eventually(t, func() bool { return importItems(t, f.user, uuidOf(t, path), "")[0].Pending == 0 })
			got := readPages(t, f.h)
			if one := chapterOne(got); one != chapterOne(before) {
				t.Errorf("chapter 1: %q, before %q", got, before)
			}
		})
	}
}

// A source its plugin no longer offers answers for a series as for one it
// doesn't have: the series is kept to ask again.
func TestImportAttachSourceNotOffered(t *testing.T) {
	t.Parallel()
	f, r, path := silentlyApplied(t)
	before := importItems(t, f.user, uuidOf(t, path), "")[0]
	r.answer(0, false, plugin.Errorf(plugin.CodeNotFound, "gone"))
	r.offer(false)
	it := attachAndWait(t, f.user, path)
	if it.SourceId != nil || !deref(it.WithoutSource) || deref(it.Message) != deref(before.Message) {
		t.Fatalf("%+v %q", it, deref(it.Message))
	}
	r.answer(0, false, nil)
	r.offer(true)
	call[apigen.Plugin](f.admin, http.MethodPost, "/api/v1/plugins/fake/sync", nil, 200)
	if it := attachAndWait(t, f.user, path); deref(it.SourceId) != "fake:1001" {
		t.Errorf("offered again: %+v %q", it, deref(it.Message))
	}
}

// A run that hears "no such series" for several series of a source checks
// once that the plugin still offers it.
func TestImportApplyChecksTheSourceOnce(t *testing.T) {
	t.Parallel()
	f, r := readImportFixture(t, oneSlot())
	pauseMatching(t, f.h)
	imp := waitImport(t, f.user, f.user.uploadImport(unreadBackup().File(), 202).Id)
	path := "/api/v1/me/imports/" + imp.Id.String()
	// Chosen before apply, which then reads each at the source.
	manyChoices(t, f, path)
	r.answer(0, false, plugin.Errorf(plugin.CodeNotFound, "gone"))
	reads, lists := len(r.read("/none/")), r.listed()
	call[apigen.Import](f.user, http.MethodPost, path+"/apply", nil, 202)
	waitDone(t, f.user, path)
	if n := len(r.read("/none/")) - reads; n < 2 {
		t.Fatalf("%d reads: nothing to share the check between", n)
	}
	if n := r.listed() - lists; n != 1 {
		t.Errorf("the sources were listed %d times", n)
	}
}

// Where only chapters without a number were counted, none was given up on: a
// numbered one the work no longer has was placed, and isn't brought back.
func TestImportAttachNothingGivenUp(t *testing.T) {
	t.Parallel()
	f, r, path := silentlyApplied(t)
	// Both numbered chapters were placed, and the work has lost them since.
	execSQL(t, f.h, "UPDATE import_items SET placed = 2, pending = 0, pending_chapters = NULL, pending_until = NULL")
	r.answer(0, false, nil)
	attachAndWait(t, f.user, path)
	var it apigen.ImportItem
	eventually(t, func() bool {
		it = importItems(t, f.user, uuidOf(t, path), "")[0]
		return it.Pending == 0
	})
	if it.Placed != 3 || it.Unplaced != 0 {
		t.Errorf("placed %d, unplaced %d, %q", it.Placed, it.Unplaced, deref(it.Message))
	}
	if got := readPages(t, f.h); got != "2:0+" {
		t.Errorf("read %q, want the chapter without a number only", got)
	}
}

// A choice that fails on a finished import leaves any row as it was, so that
// it can be chosen again.
func TestImportFailedChoiceOnUnchosen(t *testing.T) {
	t.Parallel()
	f, _ := readImportFixture(t, oneSlot())
	path := appliedImport(t, f)
	execSQL(t, f.h, `CREATE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'no'; END $$;
		CREATE TRIGGER refuse BEFORE INSERT ON library_entries FOR EACH ROW EXECUTE FUNCTION refuse()`)
	call[apigen.ImportItem](f.user, http.MethodPost, path+"/items/5/resolve", map[string]any{"skip": true}, 200)
	for _, idx := range []int{0, 5} { // not found, and skipped
		before := importItems(t, f.user, uuidOf(t, path), "")[idx]
		item := path + "/items/" + string(rune('0'+idx)) + "/resolve"
		f.user.expectProblem(http.MethodPost, item, map[string]any{"entry_id": "e1"}, 500, CodeInternal)
		after := importItems(t, f.user, uuidOf(t, path), "")[idx]
		if after.Outcome != before.Outcome || deref(after.Result) != deref(before.Result) || after.EntryId != nil {
			t.Errorf("item %d after a failure %+v, before %+v", idx, after, before)
		}
	}
}

// A work deleted while its source is asked doesn't fail the run.
func TestImportAttachWorkDeletedMeanwhile(t *testing.T) {
	t.Parallel()
	f, r, path := silentlyApplied(t)
	r.answer(time.Second, false, nil)
	reads := len(r.read("/series/1"))
	call[apigen.Import](f.user, http.MethodPost, path+"/attach", nil, 202)
	eventually(t, func() bool { return len(r.read("/series/1")) > reads })
	execSQL(t, f.h, "DELETE FROM works")
	waitDone(t, f.user, path)
	if it := importItems(t, f.user, uuidOf(t, path), "")[0]; it.WithoutSource != nil {
		t.Errorf("%+v", it)
	}
	if n := deref(call[apigen.Import](f.user, http.MethodGet, path, nil, 200).WithoutSource); n != 0 {
		t.Errorf("counted %d", n)
	}
}

// A queued series is asked for only with the rights the user has when the run
// gets to it.
func TestImportAttachRightsAtTheRun(t *testing.T) {
	t.Parallel()
	f, r, path := silentlyApplied(t)
	r.answer(0, false, nil)
	reads := len(r.read("/series/1"))
	if err := f.h.queue.SetPaused(importer.KindApply, true); err != nil {
		t.Fatal(err)
	}
	call[apigen.Import](f.user, http.MethodPost, path+"/attach", nil, 202)
	me := call[apigen.Me](f.user, http.MethodGet, "/api/v1/me", nil, 200)
	call[apigen.User](f.admin, http.MethodPatch, "/api/v1/users/"+me.User.Id.String(),
		map[string]any{"grants": map[string]any{"may_add": false, "may_manage_matches": false}}, 200)
	if err := f.h.queue.SetPaused(importer.KindApply, false); err != nil {
		t.Fatal(err)
	}
	waitDone(t, f.user, path)
	it := importItems(t, f.user, uuidOf(t, path), "")[0]
	if it.SourceId != nil || !deref(it.WithoutSource) || len(r.read("/series/1")) != reads {
		t.Errorf("%+v, %d reads", it, len(r.read("/series/1"))-reads)
	}
}

// An import with series left to apply isn't asked to try its sources again.
func TestImportAttachWithSeriesLeft(t *testing.T) {
	t.Parallel()
	f, _, path := silentlyApplied(t)
	execSQL(t, f.h, `UPDATE imports SET state = 'cancelled';
		INSERT INTO import_items (import_id, idx, title, source_compat_id, series_key, outcome, chapters)
		SELECT import_id, 1, 'Left', source_compat_id, '/series/2', 'ready', '[]' FROM import_items`)
	f.user.expectProblem(http.MethodPost, path+"/attach", nil, 409, "import_state")
}

// Applying again after a cancelled attach run asks no source.
func TestImportApplyAfterCancelledAttach(t *testing.T) {
	t.Parallel()
	f, r, path := silentlyApplied(t)
	r.answer(0, false, nil)
	reads := len(r.read("/series/1"))
	if err := f.h.queue.SetPaused(importer.KindApply, true); err != nil {
		t.Fatal(err)
	}
	call[apigen.Import](f.user, http.MethodPost, path+"/attach", nil, 202)
	call[apigen.Import](f.user, http.MethodPost, path+"/cancel", nil, 200)
	if err := f.h.queue.SetPaused(importer.KindApply, false); err != nil {
		t.Fatal(err)
	}
	call[apigen.Import](f.user, http.MethodPost, path+"/apply", nil, 202)
	waitDone(t, f.user, path)
	it := importItems(t, f.user, uuidOf(t, path), "")[0]
	if it.SourceId != nil || !deref(it.WithoutSource) || len(r.read("/series/1")) != reads {
		t.Errorf("%+v, %d reads", it, len(r.read("/series/1"))-reads)
	}
}

// An attach run asks a source the run before had stopped asking.
func TestImportAttachStartsCountingAnew(t *testing.T) {
	t.Parallel()
	f, r, path := silentlyApplied(t)
	execSQL(t, f.h, `UPDATE imports SET summary = summary || '{"source_streaks": {"fake:1001": {"given_up": true}}}'`)
	r.answer(0, false, nil)
	if it := attachAndWait(t, f.user, path); deref(it.SourceId) != "fake:1001" {
		t.Errorf("%+v %q", it, deref(it.Message))
	}
}

// A choice isn't taken back once another was made for the series.
func TestImportRestoreLeavesALaterChoice(t *testing.T) {
	t.Parallel()
	f, _ := readImportFixture(t, oneSlot())
	id := uuidOf(t, appliedImport(t, f))
	execSQL(t, f.h, "UPDATE import_items SET outcome = 'ready', entry_id = 'e2' WHERE idx = 0")
	if err := f.h.st.RestoreImportItem(context.Background(), db.RestoreImportItemParams{
		ImportID: id, Idx: 0, Chosen: "e1", Outcome: "not_found",
	}); err != nil {
		t.Fatal(err)
	}
	if it := importItems(t, f.user, id, "")[0]; deref(it.EntryId) != "e2" {
		t.Errorf("%+v", it)
	}
}

// A choice refused after it was recorded is answered as refused, and the row
// is as before.
func TestImportChoiceRefusedAfterRecording(t *testing.T) {
	t.Parallel()
	f, r := readImportFixture(t, oneSlot())
	path := appliedImport(t, f)
	before := importItems(t, f.user, uuidOf(t, path), "")[0]
	// The entry goes away while the source is read, after the checks of the
	// choice, so the work can't be added.
	r.answer(time.Second, false, nil)
	reads := len(r.read("/none/0"))
	go func() {
		for len(r.read("/none/0")) == reads {
			time.Sleep(10 * time.Millisecond)
		}
		f.meta.FailEntry("e1", connect.CodeNotFound)
	}()
	f.user.expectProblem(http.MethodPost, path+"/items/0/resolve", map[string]any{"entry_id": "e1"}, 422, "not_allowed")
	after := importItems(t, f.user, uuidOf(t, path), "")[0]
	if after.Outcome != before.Outcome || after.EntryId != nil || after.Result != nil || deref(after.Message) != deref(before.Message) {
		t.Errorf("after %+v, before %+v", after, before)
	}
}

// A work that is gone is neither counted nor shown as without its source.
func TestImportWithoutSourceOfGoneWork(t *testing.T) {
	t.Parallel()
	f, _, path := silentlyApplied(t)
	execSQL(t, f.h, "DELETE FROM works")
	if n := deref(call[apigen.Import](f.user, http.MethodGet, path, nil, 200).WithoutSource); n != 0 {
		t.Errorf("counted %d", n)
	}
	if it := importItems(t, f.user, uuidOf(t, path), "")[0]; it.WithoutSource != nil {
		t.Errorf("%+v", it)
	}
}

func chapterOne(read string) string {
	for _, c := range strings.Split(read, ",") {
		if strings.HasPrefix(c, "1:") {
			return c
		}
	}
	return ""
}
