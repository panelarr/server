// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/panelarr/source-api/sdk/plugin"

	"github.com/panelarr/server/internal/api/apigen"
	"github.com/panelarr/server/internal/importer"
	"github.com/panelarr/server/internal/importer/mihonbackup/backuptest"
	"github.com/panelarr/server/internal/queue"
)

// silentlyApplied imports one series of fake:1001 while the source is silent:
// it is applied without it. Chapter 1 has a number; another has none, and one
// a number Panelarr doesn't have, so only the source's own chapters can take
// those.
func silentlyApplied(t *testing.T) (importFixture, *readSources, string) {
	t.Helper()
	f, r := readImportFixture(t, oneSlot(), func(d *Deps) { d.Library.SetQueuedCallTimeout(2 * time.Second) })
	pauseMatching(t, f.h)
	r.answer(0, true, nil)
	imp := waitImport(t, f.user, f.user.uploadImport(backuptest.Backup{
		Series: []backuptest.Series{{SourceID: 1001, URL: "/series/1", Title: "The Lantern Keeper", Author: "A. Author",
			Chapters: []backuptest.Chapter{
				{URL: "/series/1/1", Number: 1, Read: true},
				{URL: "/series/1/2", Number: -1, Read: true},
				{URL: "/series/1/3", Number: 99, Read: true},
			}}},
		Sources: []backuptest.Source{{ID: 1001, Name: "Example Comics"}},
	}.File(), 202).Id)
	path := "/api/v1/me/imports/" + imp.Id.String()
	call[apigen.Import](f.user, http.MethodPost, path+"/apply", nil, 202)
	waitDone(t, f.user, path)
	it := importItems(t, f.user, imp.Id, "")[0]
	if it.SourceId != nil || it.Unplaced != 1 || it.Pending != 2 || deref(it.Result) != apigen.ImportResultApplied {
		t.Fatalf("applied %+v %q", it, deref(it.Message))
	}
	return f, r, path
}

func waitDone(t *testing.T, c *client, path string) {
	t.Helper()
	eventually(t, func() bool {
		return call[apigen.Import](c, http.MethodGet, path, nil, 200).State == apigen.ImportStateDone
	})
}

func attachAndWait(t *testing.T, c *client, path string) apigen.ImportItem {
	t.Helper()
	call[apigen.Import](c, http.MethodPost, path+"/attach", nil, 202)
	waitDone(t, c, path)
	return importItems(t, c, uuidOf(t, path), "")[0]
}

func execSQL(t *testing.T, h *harness, sql string) {
	t.Helper()
	if _, err := h.st.Pool.Exec(context.Background(), sql); err != nil {
		t.Fatal(err)
	}
}

// Asking the source again attaches the series once it answers, places what
// only its chapters can take, and does nothing a second time.
func TestImportAttachAgain(t *testing.T) {
	t.Parallel()
	f, r, path := silentlyApplied(t)
	id := uuidOf(t, path)

	without := func() int {
		return deref(call[apigen.Import](f.user, http.MethodGet, path, nil, 200).WithoutSource)
	}
	if it := importItems(t, f.user, id, "")[0]; without() != 1 || !deref(it.WithoutSource) {
		t.Errorf("counted %d, item %v", without(), it.WithoutSource)
	}

	// Still silent: as before, and it can be asked again.
	before := importItems(t, f.user, id, "")[0]
	if it := attachAndWait(t, f.user, path); it.SourceId != nil || deref(it.Message) != deref(before.Message) || it.Pending != 2 || it.Unplaced != 1 {
		t.Errorf("still silent: pending %d, unplaced %d, %q, before %q", it.Pending, it.Unplaced, deref(it.Message), deref(before.Message))
	}
	if got := len(r.read("/series/1")); got != 3 { // the preview, apply, again
		t.Errorf("%d reads", got)
	}

	// The work gets chapters from another source, and the waiting one is
	// given up.
	work := before.WorkId.String()
	// Nothing waits while the work is still to be matched, as the paused
	// tasks say.
	execSQL(t, f.h, "DELETE FROM tasks WHERE kind IN ('match.work', 'match.source') AND state = 'queued'")
	call[apigen.SourceSeries](f.admin, http.MethodPost, "/api/v1/works/"+work+"/series",
		map[string]string{"source_id": "fake:2001", "key": "/series/2"}, 201)
	waitChapters(t, f.user, work, func(cs []apigen.UnifiedChapter) bool { return len(cs) > 0 })
	me := call[apigen.Me](f.user, http.MethodGet, "/api/v1/me", nil, 200)
	for try, deadline := 0, time.Now().Add(20*time.Second); ; try++ {
		execSQL(t, f.h, "UPDATE import_items SET pending_until = now() - interval '1 hour' WHERE pending > 0")
		if _, _, err := f.h.queue.Enqueue(context.Background(), queue.NewTask{
			Kind: importer.KindPending, Payload: map[string]any{"import_id": id},
			DedupeKey: fmt.Sprint("test.pending.", try), CreatedBy: me.User.Id,
		}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(200 * time.Millisecond)
		if importItems(t, f.user, id, "")[0].Pending == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("not given up")
		}
	}
	before = importItems(t, f.user, id, "")[0]
	// What was marked unread since stays so.
	execSQL(t, f.h, "DELETE FROM progress")

	// The look that gave up was the last: attaching makes chapters wait again,
	// and queues one with that.
	execSQL(t, f.h, "DELETE FROM tasks WHERE kind = 'import.pending'")
	execSQL(t, f.h, `CREATE FUNCTION look_rule() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
		IF NOT EXISTS (SELECT 1 FROM tasks WHERE dedupe_key = 'import.pending.' || NEW.import_id AND state IN ('queued', 'running'))
		THEN RAISE 'a series waits without a look'; END IF; RETURN NULL; END $$`)
	execSQL(t, f.h, `CREATE CONSTRAINT TRIGGER look_rule AFTER UPDATE ON import_items DEFERRABLE INITIALLY DEFERRED
		FOR EACH ROW WHEN (NEW.pending > 0) EXECUTE FUNCTION look_rule()`)

	r.answer(0, false, nil)
	it := attachAndWait(t, f.user, path)
	if deref(it.SourceId) != "fake:1001" || it.Message != nil && *it.Message != "" {
		t.Errorf("attached: %v %q", it.SourceId, deref(it.Message))
	}
	eventually(t, func() bool {
		it = importItems(t, f.user, id, "")[0]
		return it.Pending == 0 && it.Placed == before.Placed+2
	})
	if it.Unplaced != 0 {
		t.Errorf("placed: %+v %q", it, deref(it.Message))
	}
	var read string
	if err := f.h.st.Pool.QueryRow(context.Background(),
		"SELECT coalesce(string_agg(c.number::text, ',' ORDER BY c.number), '') FROM progress p JOIN chapters c ON c.id = p.chapter_id").Scan(&read); err != nil || read != "2,3" {
		t.Errorf("read after attaching: %q (%v), want the two that waited for the source", read, err)
	}
	if without() != 0 || it.WithoutSource != nil {
		t.Errorf("counted %d, item %v", without(), it.WithoutSource)
	}
	f.user.expectProblem(http.MethodPost, path+"/attach", nil, 409, "import_nothing_to_attach")
}

func TestImportAttachRefused(t *testing.T) {
	t.Parallel()
	f, r, path := silentlyApplied(t)
	r.answer(0, false, nil)

	// Somebody else's import isn't found.
	f.admin.expectProblem(http.MethodPost, path+"/attach", nil, 404, CodeNotFound)

	me := call[apigen.Me](f.user, http.MethodGet, "/api/v1/me", nil, 200)
	may := func(add, fix bool) {
		call[apigen.User](f.admin, http.MethodPatch, "/api/v1/users/"+me.User.Id.String(),
			map[string]any{"grants": map[string]any{"may_add": add, "may_manage_matches": fix}}, 200)
	}
	may(false, false)
	f.user.expectProblem(http.MethodPost, path+"/attach", nil, 422, "not_allowed")
	may(true, false)

	if err := f.h.queue.SetPaused(importer.KindApply, true); err != nil {
		t.Fatal(err)
	}
	call[apigen.Import](f.user, http.MethodPost, path+"/attach", nil, 202)
	f.user.expectProblem(http.MethodPost, path+"/attach", nil, 409, "import_running")
	if p := call[apigen.Import](f.user, http.MethodGet, path, nil, 200).Progress; p.Done != 0 || p.Total != 1 {
		t.Errorf("progress %+v", p)
	}
	// Cancelled, it can be asked again, and applying has nothing to do.
	call[apigen.Import](f.user, http.MethodPost, path+"/cancel", nil, 200)
	if err := f.h.queue.SetPaused(importer.KindApply, false); err != nil {
		t.Fatal(err)
	}
	if it := attachAndWait(t, f.user, path); deref(it.SourceId) != "fake:1001" {
		t.Errorf("after a cancel: %+v %q", it, deref(it.Message))
	}

	// An import that isn't applied yet.
	imp := waitImport(t, f.user, f.user.uploadImport(backupOf(seriesOn(2001, "/x/", 1)).File(), 202).Id)
	f.user.expectProblem(http.MethodPost, "/api/v1/me/imports/"+imp.Id.String()+"/attach", nil, 409, "import_state")
}

// A series whose work was taken out of the library is left alone.
func TestImportAttachLeavesRemovedWorks(t *testing.T) {
	t.Parallel()
	f, r, path := silentlyApplied(t)
	r.answer(0, false, nil)
	execSQL(t, f.h, "DELETE FROM library_entries")
	reads := len(r.read("/series/1"))
	if it := attachAndWait(t, f.user, path); it.SourceId != nil {
		t.Errorf("%+v", it)
	}
	if got := len(r.read("/series/1")); got != reads {
		t.Errorf("the source was asked for a work that isn't theirs")
	}
	f.user.expectProblem(http.MethodPost, path+"/attach", nil, 409, "import_nothing_to_attach")
}

// A source that answers it has no such series isn't asked again.
func TestImportAttachNoSuchSeries(t *testing.T) {
	t.Parallel()
	f, r, path := silentlyApplied(t)
	r.answer(0, false, plugin.Errorf(plugin.CodeNotFound, "gone"))
	it := attachAndWait(t, f.user, path)
	if it.SourceId != nil || !strings.Contains(deref(it.Message), "has no such series") {
		t.Errorf("%+v %q", it, deref(it.Message))
	}
	f.user.expectProblem(http.MethodPost, path+"/attach", nil, 409, "import_nothing_to_attach")
}
