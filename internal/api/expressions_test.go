// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/panelarr/server/internal/api/apigen"
	"github.com/panelarr/server/internal/updates"
)

const matchesPath = "/api/v1/library/matches"

func matches(c *client, expression string) []uuid.UUID {
	return call[apigen.LibraryMatches](c, http.MethodPost, matchesPath, map[string]string{"expression": expression}, 200).WorkIds
}

// problemAt checks where an answer about an expression points.
func problemAt(t *testing.T, p apigen.Problem, field string, position int, says string) {
	t.Helper()
	if p.Errors == nil || len(*p.Errors) != 1 {
		t.Fatalf("problem %+v", p)
	}
	if e := (*p.Errors)[0]; e.Field != field || deref(e.Position) != position || !strings.Contains(e.Message, says) {
		t.Errorf("%s at %d: %s; want %s at %d: %s", e.Field, deref(e.Position), e.Message, field, position, says)
	}
}

// messyLibrary gives two users works whose chapters are in every state the
// counts tell apart.
func messyLibrary(t *testing.T, h *harness, users ...uuid.UUID) {
	t.Helper()
	exec(t, h, `INSERT INTO plugins (id, url) VALUES ('p', 'x')`)
	exec(t, h, `INSERT INTO sources (id, plugin_id, source_id, name) VALUES ('p:1', 'p', '1', 'One'), ('p:2', 'p', '2', 'Two')`)
	exec(t, h, `INSERT INTO storages (id, name, kind) VALUES ('test', 'Test', 'local') ON CONFLICT DO NOTHING`)
	exec(t, h, `INSERT INTO works (title, sort_title, type, status, content_rating, year)
		SELECT 'Work ' || i, 'work ' || lpad(i::text, 3, '0'), (ARRAY['manga', 'manhwa', ''])[1 + i % 3], (ARRAY['releasing', 'completed', 'hiatus', ''])[1 + i % 4],
			(ARRAY['safe', 'suggestive', 'erotic', 'unknown'])[1 + i % 4], CASE WHEN i % 5 > 0 THEN 1990 + i END
		FROM generate_series(1, 60) i`)
	exec(t, h, `INSERT INTO library_entries (user_id, work_id, added_at, seen_at, auto_download)
		SELECT u, w.id, now() - random() * interval '300 days', now() - random() * interval '60 days', random() < 0.3 FROM works w, unnest($1::uuid[]) u`, users)
	exec(t, h, `INSERT INTO source_series (work_id, source_id, key, title, state, origin)
		SELECT w.id, 'p:' || n, w.id::text, 'S', CASE WHEN random() < 0.7 THEN 'attached' ELSE 'candidate' END, 'manual' FROM works w, generate_series(1, 2) n`)
	// Every sixth work has no chapters.
	exec(t, h, `INSERT INTO chapters (work_id, number, available, created_at, appeared_at)
		SELECT w.id, n, random() < 0.8, now() - random() * interval '90 days', CASE WHEN random() < 0.4 THEN now() - random() * interval '90 days' END
		FROM works w, generate_series(1, 9) n WHERE coalesce(w.year, 0) % 6 <> 0 AND random() < 0.9`)
	exec(t, h, `WITH v AS (
			INSERT INTO source_chapters (source_series_id, key, name, uploaded_at, chapter_id)
			SELECT s.id, c.id::text, 'C', CASE WHEN random() < 0.7 THEN now() - random() * interval '500 days' END, c.id
			FROM chapters c JOIN source_series s ON s.work_id = c.work_id AND s.source_id = 'p:1' WHERE random() < 0.7 RETURNING id, chapter_id
		) UPDATE chapters SET preferred_variant_id = v.id FROM v WHERE v.chapter_id = chapters.id`)
	// Every seventh work is read to the end.
	exec(t, h, `INSERT INTO progress (user_id, chapter_id, work_id, completed, updated_at)
		SELECT u, c.id, c.work_id, random() < 0.7 OR w.year % 7 = 0, CASE WHEN random() < 0.2 THEN 'epoch' ELSE now() - random() * interval '100 days' END
		FROM chapters c JOIN works w ON w.id = c.work_id, unnest($1::uuid[]) u WHERE w.year % 7 = 0 OR random() < CASE WHEN w.type = 'manga' THEN 0 WHEN w.status = 'releasing' THEN 1 ELSE 0.4 END`, users)
	exec(t, h, `INSERT INTO join_known_chapters (user_id, chapter_id, not_new, not_update) SELECT u, c.id, random() < 0.5, false FROM chapters c, unnest($1::uuid[]) u WHERE random() < 0.4`, users)
	exec(t, h, `INSERT INTO bookmarks (user_id, chapter_id, work_id) SELECT u, c.id, c.work_id FROM chapters c, unnest($1::uuid[]) u WHERE random() < 0.1`, users)
	exec(t, h, `INSERT INTO chapter_files (chapter_id, storage_id, key, pages, bytes, sha256, spare)
		SELECT c.id, 'test', c.id::text || n, 1, 1, 'x', n = 2 FROM chapters c, generate_series(1, 2) n WHERE random() < 0.4`)
}

// daysSince is the smallest number of days t is within, from 1.
func daysSince(t time.Time) int { return max(1, int(math.Ceil(time.Since(t).Hours()/24))) }

// TestExpressionNumbers: every field has the value GET /library shows, for each
// work and person.
func TestExpressionNumbers(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	admin, a := h.setupAdmin()
	user, u := h.createUser(admin, "reader", map[string]any{"content_rating_ceiling": "suggestive"})
	messyLibrary(t, h, a.Id, u.Id)

	for who, c := range map[string]*client{"admin": admin, "reader": user} {
		list := call[apigen.LibraryPage](c, http.MethodGet, "/api/v1/library?page_size=100", nil, 200).Entries
		if (who == "admin") != (len(list) == 60) || len(list) == 0 {
			t.Fatalf("%s has %d works", who, len(list))
		}
		var ids []uuid.UUID
		seen := map[string]int{}
		for _, e := range list {
			ids = append(ids, e.Work.Id)
			known := func(s *string) string {
				if s == nil {
					return "unknown"
				}
				return *s
			}
			parts := []string{
				fmt.Sprintf("title == %q && type == %q && status == %q && content_rating == %q", e.Work.Title, known(e.Work.Type), known(e.Work.Status), e.Work.ContentRating),
				fmt.Sprintf("year == %d && chapters == %d && unread == %d && new_chapters == %d", deref(e.Work.Year), e.Chapters, e.Unread, e.NewChapters),
				fmt.Sprintf("bookmarks == %d && downloaded == %d && attached_sources == %d", e.Bookmarks, e.Downloaded, e.Work.AttachedSources),
				fmt.Sprintf("started == %t && auto_download == %t", e.Started, e.AutoDownload),
			}
			for name, at := range map[string]*time.Time{"read": e.LastReadAt, "updated": e.LastUpdatedAt, "released": e.LatestChapterAt, "added": &e.AddedAt} {
				if at == nil {
					parts = append(parts, fmt.Sprintf("!%s_within(3650)", name))
					seen["never "+name]++
					continue
				}
				seen[name]++
				n := daysSince(*at)
				parts = append(parts, fmt.Sprintf("%s_within(%d)", name, n))
				if n > 1 {
					parts = append(parts, fmt.Sprintf("!%s_within(%d)", name, n-1))
				}
			}
			for _, p := range parts {
				if got := matches(c, fmt.Sprintf("title == %q && %s", e.Work.Title, p)); len(got) != 1 || got[0] != e.Work.Id {
					t.Errorf("%s: %s: %v", who, p, got)
				}
			}
			for name, n := range map[string]int64{"unread": e.Unread, "new": int64(e.NewChapters), "bookmarks": int64(e.Bookmarks), "downloaded": e.Downloaded} {
				if n > 0 {
					seen[name]++
				}
			}
			if e.Started && e.Unread == 0 {
				seen["caught up"]++
			}
		}
		// The library has to have what the test is about.
		for _, what := range []string{"never read", "never updated", "never released", "read", "updated", "released", "unread", "new", "bookmarks", "downloaded"} {
			if seen[what] == 0 {
				t.Errorf("%s: nothing %s: %v", who, what, seen)
			}
		}
		if got := matches(c, "true"); !slices.Equal(got, ids) {
			t.Errorf("%s: all of them: %v, want %v", who, got, ids)
		}
		// The one this began with drops exactly the caught-up series.
		var want []uuid.UUID
		for _, e := range list {
			if !e.Started || e.Unread != 0 {
				want = append(want, e.Work.Id)
			}
		}
		if got := matches(c, "!(unread == 0 && started)"); !slices.Equal(got, want) {
			t.Errorf("%s: without the caught-up: %v, want %v", who, got, want)
		}
		if who == "admin" && seen["caught up"] == 0 {
			t.Error("nothing is caught up")
		}
	}
}

func TestMatchLibrary(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	admin, _ := h.setupAdmin()
	user, u := h.createUser(admin, "reader", map[string]any{"content_rating_ceiling": "pornographic"})
	other, _ := h.createUser(admin, "other", nil)
	for _, w := range []struct{ title, rating string }{{"Plain", "safe"}, {"Grown", "erotic"}} {
		exec(t, h, `WITH w AS (INSERT INTO works (title, sort_title, content_rating) VALUES ($1, lower($1), $2) RETURNING id)
			INSERT INTO library_entries (user_id, work_id) SELECT $3, id FROM w`, w.title, w.rating, u.Id)
	}
	if got := matches(other, "true"); len(got) != 0 {
		t.Errorf("another user's library: %v", got)
	}
	// A read key is enough.
	if got := matches(h.keyClient(user.newAPIKey("read")), "true"); len(got) != 2 {
		t.Errorf("with a read key: %v", got)
	}

	bad := func(expression string, position int, says string) {
		t.Helper()
		problemAt(t, user.expectProblem(http.MethodPost, matchesPath, map[string]string{"expression": expression}, 400, CodeInvalidRequest), "expression", position, says)
	}
	bad("unred == 0", 1, "did you mean unread?")
	bad("unread = 0", 8, "use == to compare")
	bad("unread == \"0\"", 8, "can't compare a number with a text")
	bad("(unread == 0", 12, "a bracket isn't closed")
	bad("unread % 2 == 0", 8, "isn't available")
	bad("unread", 0, "not true or false")
	bad(" ", 0, "write a condition")
	user.expectProblem(http.MethodPost, matchesPath, map[string]string{"expression": strings.Repeat("x", 501)}, 400, CodeInvalidRequest)
	user.expectProblem(http.MethodPost, matchesPath, map[string]any{}, 400, CodeInvalidRequest)

	// A work the user may no longer see changes nothing: the answers are those
	// of a library without it.
	call[apigen.User](admin, http.MethodPatch, "/api/v1/users/"+u.Id.String(), map[string]any{"grants": map[string]any{"content_rating_ceiling": "safe"}}, 200)
	ask := []string{"true", "title contains \"Grown\"", "content_rating == \"erotic\"", "unread == 0", "title matches \"(\""}
	answers := func() (out []string) {
		for _, e := range ask {
			r := user.do(http.MethodPost, matchesPath, map[string]string{"expression": e})
			body, _, _ := strings.Cut(string(r.body), `"request_id"`)
			out = append(out, fmt.Sprint(r.status, body))
		}
		return out
	}
	hidden := answers()
	exec(t, h, `DELETE FROM works WHERE title = 'Grown'`)
	if gone := answers(); !slices.Equal(hidden, gone) {
		t.Errorf("with a hidden work %q, without %q", hidden, gone)
	}
}

// TestTooManyMatches: a few of a person's requests wait for their turn, and one
// too many is told when to come back. Saving a view goes on meanwhile.
func TestTooManyMatches(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	admin, _ := h.setupAdmin()
	user, _ := h.createUser(admin, "reader", nil)
	// Counting waits for as long as the test wants.
	tx, err := h.st.Pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background()) //nolint:errcheck // after the end
	if _, err := tx.Exec(context.Background(), "LOCK TABLE library_entries IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	const sent, allowed = 20, 8
	answers := make(chan response, sent)
	for range sent {
		go func() { answers <- user.do(http.MethodPost, matchesPath, map[string]string{"expression": "started"}) }()
	}
	for range sent - allowed {
		select {
		case r := <-answers:
			if r.status != 429 || r.problem(t).Code != "busy" || r.header.Get("Retry-After") != "2" {
				t.Errorf("one too many: %d, Retry-After %q: %s", r.status, r.header.Get("Retry-After"), r.body)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("nothing is refused")
		}
	}
	createView(user, "Meanwhile", map[string]any{"expression": "!(unread == 0 && started)"})
	if err := tx.Rollback(context.Background()); err != nil {
		t.Fatal(err)
	}
	for range allowed {
		if r := <-answers; r.status != 200 {
			t.Errorf("one that waited: %d %s", r.status, r.body)
		}
	}
}

func TestLibraryViewExpression(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	admin, _ := h.setupAdmin()
	user, _ := h.createUser(admin, "reader", nil)
	const caughtUp = "!(unread == 0 && started)"
	patch := func(v apigen.LibraryView, definition map[string]any) apigen.LibraryView {
		t.Helper()
		return call[apigen.LibraryView](user, http.MethodPatch, viewPath(v.Id), map[string]any{"definition": definition}, 200)
	}
	want := func(what string, v apigen.LibraryView, expression string) {
		t.Helper()
		got := call[apigen.LibraryView](user, http.MethodGet, viewPath(v.Id), nil, 200)
		if deref(v.Definition.Expression) != expression || deref(got.Definition.Expression) != expression || (expression == "") != (got.Definition.Expression == nil) {
			t.Errorf("%s: answered %q, stored %q; want %q", what, deref(v.Definition.Expression), deref(got.Definition.Expression), expression)
		}
	}
	v := createView(user, "Updated", map[string]any{"sort": "updated", "expression": caughtUp})
	want("create", v, caughtUp)
	// An app from before saves what it knows.
	v = patch(v, map[string]any{"sort": "title", "types": []string{"manga"}})
	want("a change that doesn't name it", v, caughtUp)
	if v.Definition.Sort == nil || *v.Definition.Sort != "title" {
		t.Errorf("sort %+v", v.Definition)
	}
	want("a rename", call[apigen.LibraryView](user, http.MethodPatch, viewPath(v.Id), map[string]any{"name": "Mine"}, 200), caughtUp)
	want("another", patch(v, map[string]any{"expression": "started"}), "started")
	want("removed", patch(v, map[string]any{"expression": ""}), "")
	want("and stays so", patch(v, map[string]any{"sort": "title"}), "")
	want("blank", createView(user, "Blank", map[string]any{"expression": " \n"}), "")

	bad := map[string]any{"definition": map[string]any{"expression": "started && unred == 0"}}
	problemAt(t, user.expectProblem(http.MethodPatch, viewPath(v.Id), bad, 400, CodeInvalidRequest), "definition.expression", 12, "did you mean unread?")
	bad["name"] = "Broken"
	problemAt(t, user.expectProblem(http.MethodPost, viewsPath, bad, 400, CodeInvalidRequest), "definition.expression", 12, "did you mean unread?")
	user.expectProblem(http.MethodPatch, viewPath(v.Id), map[string]any{"definition": map[string]any{"expression": nil}}, 400, CodeInvalidRequest)
	user.expectProblem(http.MethodPatch, viewPath(v.Id), map[string]any{"definition": map[string]any{"expression": strings.Repeat("(", 501)}}, 400, CodeInvalidRequest)

	// One that has stopped working is still there to correct, and not in the
	// way of other changes.
	exec(t, h, `UPDATE library_views SET definition = '{"expression": "gone > 1"}' WHERE id = $1`, v.Id)
	want("broken", patch(v, map[string]any{"sort": "title"}), "gone > 1")
	problemAt(t, user.expectProblem(http.MethodPost, matchesPath, map[string]string{"expression": "gone > 1"}, 400, CodeInvalidRequest), "expression", 1, "unknown name")

	// The longest expression fits beside the largest definition an app from
	// before may save.
	long := "title != \"" + strings.Repeat("<", 489) + "\""
	v = createView(user, "Long", map[string]any{"expression": long})
	many := make([]string, 20)
	for i := range many {
		many[i] = strings.Repeat("é", 38) + fmt.Sprintf("%02d", i)
	}
	want("long", patch(v, map[string]any{"types": many, "statuses": many}), long)
}

func TestUpdateConditionsExpression(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	admin, a := h.setupAdmin()
	user, u := h.createUser(admin, "reader", nil)
	messyLibrary(t, h, a.Id, u.Id)
	const settings = "/api/v1/system/updates/settings"
	put := func(conditions map[string]any) apigen.UpdateSettings {
		t.Helper()
		c := map[string]any{"match": "all", "started": true, "not_completed": true, "auto_download": false}
		for k, v := range conditions {
			c[k] = v
		}
		schedule := map[string]any{"enabled": true, "interval_hours": 6}
		return call[apigen.UpdateSettings](admin, http.MethodPut, settings, map[string]any{"reading": schedule, "full": schedule, "conditions": c}, 200)
	}
	want := func(what string, s apigen.UpdateSettings, expression string) {
		t.Helper()
		got := call[apigen.UpdateSettings](admin, http.MethodGet, settings, nil, 200)
		if deref(s.Conditions.Expression) != expression || deref(got.Conditions.Expression) != expression {
			t.Errorf("%s: answered %q, stored %q; want %q", what, deref(s.Conditions.Expression), deref(got.Conditions.Expression), expression)
		}
	}
	want("set", put(map[string]any{"expression": "title contains \"Work\""}), "title contains \"Work\"")
	want("an app from before", put(nil), "title contains \"Work\"")
	want("alone", put(map[string]any{"expression": "bookmarks > 0", "started": false, "not_completed": false}), "bookmarks > 0")

	// What an admin wrote is for admins.
	if st := call[apigen.UpdatesStatus](admin, http.MethodGet, "/api/v1/me/updates/status", nil, 200); deref(st.Conditions.Expression) != "bookmarks > 0" {
		t.Errorf("an admin's status %+v", st.Conditions)
	}
	r := user.do(http.MethodGet, "/api/v1/me/updates/status", nil)
	if r.status != 200 || strings.Contains(string(r.body), "expression") {
		t.Errorf("a reader's status %d %s", r.status, r.body)
	}
	own := call[apigen.RefreshQueued](user, http.MethodPost, "/api/v1/me/updates/refresh", map[string]string{"kind": "reading"}, 202)
	r = user.do(http.MethodGet, "/api/v1/updates/runs/"+own.RunId.String(), nil)
	if r.status != 200 || strings.Contains(string(r.body), "expression") {
		t.Errorf("a reader's run %d %s", r.status, r.body)
	}

	// It can't be removed when nothing else is on, and mistakes are placed.
	bad := map[string]any{
		"reading": map[string]any{"enabled": true, "interval_hours": 6}, "full": map[string]any{"enabled": true, "interval_hours": 6},
		"conditions": map[string]any{"match": "all", "started": false, "not_completed": false, "auto_download": false, "expression": ""},
	}
	admin.expectProblem(http.MethodPut, settings, bad, 400, CodeInvalidRequest)
	bad["conditions"].(map[string]any)["expression"] = "unread = 1"
	problemAt(t, admin.expectProblem(http.MethodPut, settings, bad, 400, CodeInvalidRequest), "conditions.expression", 8, "use ==")
	want("after refusals", call[apigen.UpdateSettings](admin, http.MethodGet, settings, nil, 200), "bookmarks > 0")

	// One that has stopped working starts nothing, and only admins learn why.
	exec(t, h, `UPDATE settings SET value = jsonb_set(value, '{conditions,expression}', '"secret_title > 1"')`)
	exec(t, h, `UPDATE update_runs SET state = 'finished', finished_at = now() WHERE state = 'running'`)
	got := call[apigen.UpdateSettings](admin, http.MethodGet, settings, nil, 200)
	if got.ExpressionError == nil || deref(got.ExpressionError.Position) != 1 || !strings.Contains(got.ExpressionError.Message, "unknown name") {
		t.Errorf("settings %+v", got.ExpressionError)
	}
	problemAt(t, admin.expectProblem(http.MethodPost, "/api/v1/updates/runs", map[string]string{"kind": "reading"}, 409, "conditions_invalid"), "conditions.expression", 1, "unknown name")
	if p := user.expectProblem(http.MethodPost, "/api/v1/me/updates/refresh", map[string]string{"kind": "reading"}, 409, "conditions_invalid"); p.Errors != nil || strings.Contains(deref(p.Detail), "secret") {
		t.Errorf("a reader learns %+v", p)
	}
	want("an app from before keeps it", put(nil), "secret_title > 1")
	call[apigen.RefreshQueued](user, http.MethodPost, "/api/v1/me/updates/refresh", map[string]string{"kind": "full"}, 202)
	call[apigen.UpdateRun](admin, http.MethodPost, "/api/v1/updates/runs", map[string]string{"kind": "full"}, 202)
	if err := h.updates.SetSettings(context.Background(), uuid.Nil, updates.DefaultSettings); err != nil {
		t.Fatal(err)
	}
	want("removed", call[apigen.UpdateSettings](admin, http.MethodGet, settings, nil, 200), "")
}
