// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/panelarr/server/internal/api/apigen"
	"github.com/panelarr/server/internal/chapters"
	"github.com/panelarr/server/internal/events"
	"github.com/panelarr/server/internal/updates"
)

func waitRun(t *testing.T, c *client, id uuid.UUID) apigen.UpdateRun {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		r := call[apigen.UpdateRun](c, http.MethodGet, "/api/v1/updates/runs/"+id.String(), nil, 200)
		if r.State != apigen.UpdateRunStateRunning && r.Counts.Checking == 0 {
			return r
		}
		if time.Now().After(deadline) {
			t.Fatalf("still going on %+v", r)
		}
	}
}

// TestUpdateRunsOfAReader goes through a person's own updates as the web app
// does: start, look, cancel, and what others see of them.
func TestUpdateRunsOfAReader(t *testing.T) {
	t.Parallel()
	f := newLibraryFixture(t)
	user, admin := f.user, f.admin
	add := func(entry string) string {
		id := call[apigen.LibraryEntry](user, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": entry}, 201).Work.Id.String()
		waitWorkMatched(t, user, id)
		return id
	}
	read, other := add("e1"), add("e2")
	exec(t, f.h, `INSERT INTO source_series (work_id, source_id, key, title, state, origin) VALUES ($1, 'fake:1001', '/series/1', 'Salt', 'attached', 'manual') ON CONFLICT DO NOTHING`, other)
	var first string
	waitChapters(t, user, read, func(cs []apigen.UnifiedChapter) bool {
		if len(cs) < 3 {
			return false
		}
		first = cs[0].Id.String()
		return true
	})
	waitQuiet(t, f.h)
	call[apigen.ChapterProgress](user, http.MethodPut, "/api/v1/chapters/"+first+"/progress", map[string]int{"page": 0, "pages": 2}, 200)

	mine := f.h.hub.Subscribe(events.Viewer{UserID: call[apigen.Me](user, http.MethodGet, "/api/v1/me", nil, 200).User.Id})
	defer mine.Close()

	// What I'm reading: only the work I started, on both its sources.
	started := call[apigen.RefreshQueued](user, http.MethodPost, "/api/v1/me/updates/refresh", map[string]string{"kind": "reading"}, 202)
	if started.Queued != 2 || started.RunId == nil {
		t.Fatalf("started %+v", started)
	}
	r := waitRun(t, user, *started.RunId)
	if r.State != apigen.UpdateRunStateFinished || r.Kind != apigen.UpdateKindReading || r.Everyone || r.Counts.Done != 2 || r.Conditions == nil || r.FinishedAt == nil {
		t.Errorf("run %+v", r)
	}
	items := call[apigen.UpdateRunItemList](user, http.MethodGet, "/api/v1/updates/runs/"+r.Id.String()+"/items", nil, 200)
	if len(items.Items) != 2 || items.NextPageToken != "" {
		t.Fatalf("items %+v", items)
	}
	for _, it := range items.Items {
		if it.WorkId.String() != read || it.WorkTitle != "The Lantern Keeper" || it.WorkCoverUrl == nil || it.SourceId == nil || it.SourceName == nil ||
			it.State != apigen.UpdateRunItemStateDone || it.FinishedAt == nil || it.StartedAt == nil {
			t.Errorf("item %+v", it)
		}
	}
	eventually(t, func() bool {
		for len(mine.C) > 0 {
			if e, ok := (<-mine.C).Data.(updates.Event); ok && e.RunID == r.Id && e.State == updates.StateFinished {
				return true
			}
		}
		return false
	})

	// Everything, while checks are paused: it stands still and says so.
	hold(t, f.h, true, chapters.KindUpdateSeries)
	full := call[apigen.RefreshQueued](user, http.MethodPost, "/api/v1/me/updates/refresh", nil, 202)
	if full.Queued != 3 {
		t.Fatalf("full %+v", full)
	}
	p := user.expectProblem(http.MethodPost, "/api/v1/me/updates/refresh", map[string]string{"kind": "reading"}, 409, "already_running")
	if p.CurrentRunId == nil || *p.CurrentRunId != *full.RunId {
		t.Errorf("409 %+v", p)
	}
	st := call[apigen.UpdatesStatus](user, http.MethodGet, "/api/v1/me/updates/status", nil, 200)
	if st.ActiveRun == nil || st.ActiveRun.Id != *full.RunId || st.ActiveRun.Counts.Queued != 3 || !deref(st.ActiveRun.Paused) || !deref(st.Paused) ||
		st.EveryoneRun != nil || st.NextReadingAt == nil || st.NextFullAt == nil || st.Conditions == nil {
		t.Errorf("status %+v", st)
	}
	// The checks of a person's update don't name them in the queue.
	tasks := call[apigen.TaskList](admin, http.MethodGet, "/api/v1/tasks?kind=update.series&state=queued", nil, 200)
	if len(tasks.Tasks) != 3 {
		t.Fatalf("%d tasks", len(tasks.Tasks))
	}
	for _, task := range tasks.Tasks {
		if task.CreatedBy != nil {
			t.Errorf("task %+v", task)
		}
	}

	// Nobody else sees it, an admin neither.
	third, _ := f.h.createUser(admin, "third", nil)
	path := "/api/v1/updates/runs/" + full.RunId.String()
	for _, c := range []*client{third, admin} {
		c.expectProblem(http.MethodGet, path, nil, 404, "not_found")
		c.expectProblem(http.MethodGet, path+"/items", nil, 404, "not_found")
		c.expectProblem(http.MethodPost, path+"/cancel", nil, 404, "not_found")
		if l := call[apigen.UpdateRunList](c, http.MethodGet, "/api/v1/updates/runs", nil, 200); len(l.Runs) != 0 {
			t.Errorf("someone else's list %+v", l)
		}
	}

	if st := call[apigen.UpdatesStatus](admin, http.MethodGet, "/api/v1/me/updates/status", nil, 200); st.ActiveRun != nil || st.EveryoneRun != nil {
		t.Errorf("an admin's status shows a person's run %+v", st)
	}

	c := call[apigen.UpdateRun](user, http.MethodPost, path+"/cancel", nil, 200)
	if c.State != apigen.UpdateRunStateCancelled || c.Counts.Cancelled != 3 || c.Paused != nil {
		t.Errorf("cancelled %+v", c)
	}
	user.expectProblem(http.MethodPost, path+"/cancel", nil, 409, "not_running")
	hold(t, f.h, false, chapters.KindUpdateSeries)

	list := call[apigen.UpdateRunList](user, http.MethodGet, "/api/v1/updates/runs?page_size=1", nil, 200)
	if len(list.Runs) != 1 || list.Runs[0].Id != *full.RunId || list.NextPageToken == "" {
		t.Fatalf("list %+v", list)
	}
	list = call[apigen.UpdateRunList](user, http.MethodGet, "/api/v1/updates/runs?page_size=1&page_token="+list.NextPageToken, nil, 200)
	if len(list.Runs) != 1 || list.Runs[0].Id != r.Id || list.NextPageToken != "" {
		t.Fatalf("second page %+v", list)
	}

	// Works they may no longer see leave the list, and a source they may no
	// longer use isn't named.
	me := call[apigen.Me](user, http.MethodGet, "/api/v1/me", nil, 200).User
	grants := func(g map[string]any) {
		call[apigen.User](admin, http.MethodPatch, "/api/v1/users/"+me.Id.String(), map[string]any{"grants": g}, 200)
	}
	grants(map[string]any{"all_sources": false, "allowed_sources": []string{"fake:1001"}})
	items = call[apigen.UpdateRunItemList](user, http.MethodGet, "/api/v1/updates/runs/"+r.Id.String()+"/items", nil, 200)
	named := 0
	for _, it := range items.Items {
		if it.SourceId != nil {
			named++
		}
	}
	if len(items.Items) != 2 || named != 1 {
		t.Errorf("with one source %+v", items.Items)
	}
	grants(map[string]any{"all_sources": false, "allowed_sources": []string{}})
	if items = call[apigen.UpdateRunItemList](user, http.MethodGet, "/api/v1/updates/runs/"+r.Id.String()+"/items", nil, 200); len(items.Items) != 0 {
		t.Errorf("hidden works %+v", items.Items)
	}
}

// TestUpdateRunsForEveryone: only admins start, see and cancel them; others
// learn that one goes on. The admin sees which works, not why.
func TestUpdateRunsForEveryone(t *testing.T) {
	t.Parallel()
	f := newLibraryFixture(t)
	user, admin := f.user, f.admin
	exec(t, f.h, `WITH w AS (
			INSERT INTO works (meta_entry_id, title, sort_title, content_rating)
			SELECT 'many' || i, 'Many ' || i, 'many ' || lpad(i::text, 3, '0'), 'safe' FROM generate_series(1, 5) i RETURNING id, meta_entry_id
		), e AS (
			INSERT INTO library_entries (user_id, work_id) SELECT u.id, w.id FROM w, users u WHERE u.username = 'reader'
		), c AS (
			INSERT INTO chapters (work_id, number) SELECT id, 1 FROM w WHERE meta_entry_id <> 'many5' RETURNING id, work_id
		)
		INSERT INTO source_series (work_id, source_id, key, title, state, origin) SELECT id, 'fake:1001', '/series/1', 'Many', 'attached', 'manual' FROM w`)
	exec(t, f.h, `INSERT INTO progress (user_id, chapter_id, work_id) SELECT u.id, c.id, c.work_id FROM chapters c, users u WHERE u.username = 'reader'`)
	hold(t, f.h, true, chapters.KindUpdateSeries)

	user.expectProblem(http.MethodPost, "/api/v1/updates/runs", nil, 403, "forbidden")
	run := call[apigen.UpdateRun](admin, http.MethodPost, "/api/v1/updates/runs", map[string]string{"kind": "reading"}, 202)
	if !run.Everyone || run.Kind != apigen.UpdateKindReading || run.Counts.Total != 4 || deref(run.StartedBy) != "Admin" || run.Trigger != apigen.UpdateRunTriggerManual {
		t.Fatalf("run %+v", run)
	}
	path := "/api/v1/updates/runs/" + run.Id.String()
	user.expectProblem(http.MethodGet, path, nil, 404, "not_found")
	user.expectProblem(http.MethodGet, path+"/items", nil, 404, "not_found")
	user.expectProblem(http.MethodPost, path+"/cancel", nil, 404, "not_found")
	user.expectProblem(http.MethodGet, "/api/v1/updates/runs?scope=everyone", nil, 403, "forbidden")
	st := call[apigen.UpdatesStatus](user, http.MethodGet, "/api/v1/me/updates/status", nil, 200)
	if st.EveryoneRun == nil || st.EveryoneRun.Kind != apigen.UpdateKindReading || st.EveryoneRun.Id != nil || st.ActiveRun != nil {
		t.Errorf("a reader's status %+v", st)
	}
	st = call[apigen.UpdatesStatus](admin, http.MethodGet, "/api/v1/me/updates/status", nil, 200)
	if st.EveryoneRun == nil || st.EveryoneRun.Id == nil || *st.EveryoneRun.Id != run.Id {
		t.Errorf("an admin's status %+v", st.EveryoneRun)
	}
	p := admin.expectProblem(http.MethodPost, "/api/v1/updates/runs", nil, 409, "already_running")
	if p.CurrentRunId == nil || *p.CurrentRunId != run.Id {
		t.Errorf("409 %+v", p)
	}

	// Its list in pages, by title, and by state.
	var titles []string
	token := ""
	for page := 0; page == 0 || token != ""; page++ {
		res := admin.do(http.MethodGet, path+"/items?page_size=3&state=queued&page_token="+token, nil)
		for _, hint := range []string{"reader", "user", "started_by", "auto_download"} {
			if strings.Contains(string(res.body), hint) {
				t.Errorf("the list says %q: %s", hint, res.body)
			}
		}
		l := call[apigen.UpdateRunItemList](admin, http.MethodGet, path+"/items?page_size=3&state=queued&page_token="+token, nil, 200)
		for _, it := range l.Items {
			titles = append(titles, it.WorkTitle)
		}
		token = l.NextPageToken
	}
	if got := strings.Join(titles, ","); got != "Many 1,Many 2,Many 3,Many 4" {
		t.Errorf("titles %s", got)
	}
	if l := call[apigen.UpdateRunItemList](admin, http.MethodGet, path+"/items?state=failed", nil, 200); len(l.Items) != 0 {
		t.Errorf("failed %+v", l)
	}
	admin.expectProblem(http.MethodGet, path+"/items?page_token=bm9wZQ", nil, 400, "invalid_request")

	// A reader's own update beside it, and both lists.
	own := call[apigen.RefreshQueued](user, http.MethodPost, "/api/v1/me/updates/refresh", nil, 202)
	for scope, want := range map[string]int{"": 1, "?scope=mine": 0, "?scope=everyone": 1} {
		if l := call[apigen.UpdateRunList](admin, http.MethodGet, "/api/v1/updates/runs"+scope, nil, 200); len(l.Runs) != want {
			t.Errorf("admin's list %q: %+v", scope, l.Runs)
		}
	}
	if l := call[apigen.UpdateRunList](user, http.MethodGet, "/api/v1/updates/runs", nil, 200); len(l.Runs) != 1 || l.Runs[0].Id != *own.RunId {
		t.Errorf("reader's list %+v", l.Runs)
	}
	if r := call[apigen.UpdateRun](admin, http.MethodPost, path+"/cancel", nil, 200); r.State != apigen.UpdateRunStateCancelled || r.Counts.Cancelled != 4 {
		t.Errorf("cancelled %+v", r)
	}
	// The reader's goes on, with the checks they shared.
	exec(t, f.h, `UPDATE tasks SET run_after = now()`)
	hold(t, f.h, false, chapters.KindUpdateSeries)
	if r := waitRun(t, user, *own.RunId); r.Counts.Done != 5 {
		t.Errorf("the reader's run %+v", r)
	}
}

func TestUpdateSettings(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	admin, _ := h.setupAdmin()
	set := call[apigen.UpdateSettings](admin, http.MethodGet, "/api/v1/system/updates/settings", nil, 200)
	if !set.Reading.Enabled || set.Reading.IntervalHours != 6 || !set.Full.Enabled || set.Full.IntervalHours != 24 ||
		set.Conditions != (apigen.UpdateConditions{Match: "all", Started: true, NotCompleted: true, AutoDownload: true}) {
		t.Fatalf("defaults %+v", set)
	}
	set.Reading.IntervalHours, set.Full.Enabled, set.Conditions.Match = 1, false, "any"
	if got := call[apigen.UpdateSettings](admin, http.MethodPut, "/api/v1/system/updates/settings", set, 200); got != set {
		t.Errorf("saved %+v", got)
	}
	if got := call[apigen.UpdateSettings](admin, http.MethodGet, "/api/v1/system/updates/settings", nil, 200); got != set {
		t.Errorf("read %+v", got)
	}
	st := call[apigen.UpdatesStatus](admin, http.MethodGet, "/api/v1/me/updates/status", nil, 200)
	if st.NextFullAt != nil || st.NextReadingAt == nil || st.NextCheckAt == nil || st.Conditions.Match != "any" {
		t.Errorf("status %+v", st)
	}
	bad := set
	bad.Conditions = apigen.UpdateConditions{Match: "all"}
	admin.expectProblem(http.MethodPut, "/api/v1/system/updates/settings", bad, 400, "invalid_request")
	bad = set
	bad.Reading.IntervalHours = 0
	admin.expectProblem(http.MethodPut, "/api/v1/system/updates/settings", bad, 400, "invalid_request")
	if err := h.updates.SetSettings(context.Background(), uuid.Nil, updates.DefaultSettings); err != nil {
		t.Fatal(err)
	}
}
