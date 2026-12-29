// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sourcev1 "github.com/panelarr/source-api/gen/panelarr/source/v1"
	"github.com/panelarr/source-api/sdk/plugin"
	"github.com/panelarr/source-api/sdk/plugintest"

	"github.com/panelarr/server/internal/api/apigen"
	"github.com/panelarr/server/internal/chapters"
	"github.com/panelarr/server/internal/limits"
)

// unreadableLists is a source service with two sources: the chapter lists of
// one can't be read while broken, with a definite error. Everything else works.
type unreadableLists struct {
	*plugintest.Fake
	broken atomic.Bool
	asked  atomic.Int64 // the broken source's chapter lists
}

func (u *unreadableLists) ListChapters(ctx context.Context, r *sourcev1.ListChaptersRequest) (*sourcev1.ListChaptersResponse, error) {
	if r.GetSourceId() != "2001" {
		return u.Fake.ListChapters(ctx, r)
	}
	u.asked.Add(1)
	if u.broken.Load() {
		return nil, plugin.Errorf(plugin.CodeFailedPrecondition, "the chapter list couldn't be read")
	}
	return &sourcev1.ListChaptersResponse{}, nil
}

// TestUnreadableChapterListsRest: a library of 500 series at a source whose
// chapter lists fail, beside a healthy one, as an admin and a reader see it.
func TestUnreadableChapterListsRest(t *testing.T) {
	t.Parallel()
	src := &unreadableLists{}
	src.broken.Store(true)
	f := newLibraryFixture(t, func(fk *plugintest.Fake) plugin.Plugin { src.Fake = fk; return src })
	for _, id := range []string{"fake:1001", "fake:2001"} {
		f.h.limits.Set("source:"+id, limits.Limit{Concurrency: 2})
	}
	const each = 500
	exec(t, f.h, `WITH w AS (
			INSERT INTO works (meta_entry_id, title, sort_title, content_rating)
			SELECT 'many' || i, 'Many ' || i, 'many ' || i, 'safe' FROM generate_series(1, 600) i RETURNING id, substr(meta_entry_id, 5)::int AS i
		), e AS (
			INSERT INTO library_entries (user_id, work_id) SELECT u.id, w.id FROM w, users u WHERE u.username = 'reader'
		)
		INSERT INTO source_series (work_id, source_id, key, title, state, origin)
		SELECT id, CASE WHEN i > 500 THEN 'fake:1001' ELSE 'fake:2001' END, '/series/1', 'Many', 'attached', 'manual' FROM w`)
	if n, err := f.h.chs.ScheduleAll(context.Background(), 0); err != nil || n != each+100 {
		t.Fatalf("scheduled %d: %v", n, err)
	}

	status := func() apigen.UpdatesStatus {
		return call[apigen.UpdatesStatus](f.user, http.MethodGet, "/api/v1/me/updates/status", nil, 200)
	}
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(3 * time.Minute); !ok(); time.Sleep(200 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("waited too long for %s: %+v", what, status())
			}
		}
	}
	// The healthy source's checks all run, and the counts say what waits.
	waitFor("the healthy source", func() bool { return status().Checking == 0 })
	if st := status(); st.Waiting != each || st.Failing < 10 || st.Failing > 14 {
		t.Errorf("status %+v", st)
	}
	if n := src.asked.Load(); n < 10 || n > 14 {
		t.Errorf("the failing source was asked %d times", n)
	}

	q := call[apigen.QueueState](f.admin, http.MethodGet, "/api/v1/queue", nil, 200)
	if len(q.Resting) != 1 {
		t.Fatalf("resting %+v", q.Resting)
	}
	r := q.Resting[0]
	if r.Kind != chapters.KindUpdateSeries || deref(r.SourceId) != "fake:2001" || r.LimitKey != "source:fake:2001" || r.Waiting != each ||
		!strings.Contains(r.Reason, "the chapter list couldn't be read") || time.Since(r.Since) > 10*time.Minute || r.NextTryAt == nil {
		t.Errorf("rest %+v", r)
	}
	f.user.expectProblem(http.MethodGet, "/api/v1/queue", nil, 403, "forbidden")

	// Its searches go on.
	if res := f.admin.do(http.MethodPost, "/api/v1/search/sources/fake:2001", map[string]string{"query": "a"}); res.status != 200 {
		t.Errorf("search: %d %s", res.status, res.body)
	}

	// A reader asks for everything: a few more calls, and it still settles.
	before := src.asked.Load()
	call[apigen.RefreshQueued](f.user, http.MethodPost, "/api/v1/me/updates/refresh", nil, 202)
	waitFor("the refresh", func() bool { st := status(); return st.Checking == 0 && st.Waiting == each })
	if n := src.asked.Load() - before; n < 1 {
		t.Errorf("the refresh asked the failing source %d times", n)
	}

	// The source is repaired, and one person asks for one of its works.
	src.broken.Store(false)
	var work string
	if err := f.h.st.Pool.QueryRow(context.Background(), "SELECT id::text FROM works WHERE meta_entry_id = 'many1'").Scan(&work); err != nil {
		t.Fatal(err)
	}
	if res := f.user.do(http.MethodPost, "/api/v1/works/"+work+"/refresh", nil); res.status != 202 {
		t.Fatalf("refresh: %d %s", res.status, res.body)
	}
	waitFor("everything to catch up", func() bool { st := status(); return st.Checking == 0 && st.Waiting == 0 && st.Failing == 0 })
	if q := call[apigen.QueueState](f.admin, http.MethodGet, "/api/v1/queue", nil, 200); len(q.Resting) != 0 {
		t.Errorf("still resting %+v", q.Resting)
	}
}

// TestTurnedOffSourceDoesNotRest: turning a source off ends its rest, as its
// tasks have nothing to ask any more.
func TestTurnedOffSourceDoesNotRest(t *testing.T) {
	t.Parallel()
	src := &unreadableLists{}
	src.broken.Store(true)
	f := newLibraryFixture(t, func(fk *plugintest.Fake) plugin.Plugin { src.Fake = fk; return src })
	f.h.limits.Set("source:fake:2001", limits.Limit{Concurrency: 2})
	exec(t, f.h, `WITH w AS (
			INSERT INTO works (meta_entry_id, title, sort_title, content_rating)
			SELECT 'many' || i, 'Many ' || i, 'many ' || i, 'safe' FROM generate_series(1, 20) i RETURNING id
		), e AS (
			INSERT INTO library_entries (user_id, work_id) SELECT u.id, w.id FROM w, users u WHERE u.username = 'reader'
		)
		INSERT INTO source_series (work_id, source_id, key, title, state, origin)
		SELECT id, 'fake:2001', '/series/1', 'Many', 'attached', 'manual' FROM w`)
	if _, err := f.h.chs.ScheduleAll(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	until := func(what string, ok func(q apigen.QueueState, live int) bool) {
		t.Helper()
		for deadline := time.Now().Add(time.Minute); ; time.Sleep(50 * time.Millisecond) {
			q := call[apigen.QueueState](f.admin, http.MethodGet, "/api/v1/queue", nil, 200)
			var live int
			if err := f.h.st.Pool.QueryRow(context.Background(), "SELECT count(*) FROM tasks WHERE kind = 'update.series' AND state IN ('queued', 'running')").Scan(&live); err != nil {
				t.Fatal(err)
			}
			if ok(q, live) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("waited too long for %s: %d live, %+v", what, live, q.Resting)
			}
		}
	}
	until("the rest", func(q apigen.QueueState, _ int) bool { return len(q.Resting) == 1 && q.Resting[0].Waiting == 20 })
	asked := src.asked.Load()
	call[apigen.SourceInfo](f.admin, http.MethodPatch, "/api/v1/sources/fake:2001", map[string]bool{"enabled": false}, 200)
	until("the tasks to end", func(q apigen.QueueState, live int) bool { return len(q.Resting) == 0 && live == 0 })
	if n := src.asked.Load() - asked; n != 0 {
		t.Errorf("a source that is off was asked %d times", n)
	}
}
