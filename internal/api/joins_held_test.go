// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/panelarr/server/internal/api/apigen"
)

// during joins the works and sends requests while the join is held open: at
// hold, the "AFTER ... ON ..." of a trigger, which the join reaches holding
// all its locks. Each request has arrived and is answered or waiting for the
// join before the join goes on. It returns their statuses.
func (f *pairFixture) during(t *testing.T, hold string, requests ...func() int) []int {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.ConnectConfig(ctx, f.h.st.Pool.Config().ConnConfig.Copy())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(ctx) })
	exec := func(sql string) {
		t.Helper()
		if _, err := conn.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	// waitFor polls until the number query returns reaches n.
	waitFor := func(query string, n func() int) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for {
			var got int
			if err := conn.QueryRow(ctx, query).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got >= n() {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: %d, want %d", query, got, n())
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	exec(`SELECT pg_advisory_lock(7)`)
	exec(`CREATE FUNCTION hold_join() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
		PERFORM set_config('lock_timeout', '0', true); PERFORM pg_advisory_xact_lock(7); RETURN NULL; END $$`)
	exec(`CREATE TRIGGER hold_join AFTER ` + hold + ` EXECUTE FUNCTION hold_join()`)

	kept, err := f.h.st.GetWork(ctx, f.kept)
	if err != nil {
		t.Fatal(err)
	}
	old, err := f.h.st.GetWork(ctx, f.old)
	if err != nil {
		t.Fatal(err)
	}
	pair, err := f.svc.Found(ctx, kept, old)
	if err != nil {
		t.Fatal(err)
	}
	joined := make(chan error, 1)
	go func() { joined <- f.svc.Join(ctx, pair.ID, true) }()
	waitFor(`SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted`, func() int { return 1 })

	type answer struct{ i, status int }
	answers := make(chan answer, len(requests))
	for i, r := range requests {
		go func() { answers <- answer{i, r()} }()
	}
	// The join waits for the lock too.
	waitFor(`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`,
		func() int { return 1 + len(requests) - len(answers) })
	exec(`SELECT pg_advisory_unlock(7)`)
	if err := <-joined; err != nil {
		t.Fatal(err)
	}
	out := make([]int, len(requests))
	for range requests {
		a := <-answers
		out[a.i] = a.status
	}
	return out
}

// TestPageTurnDuringJoin: the first page turn in a chapter only the joined
// work has. It keeps its ID, so no old ID leads to it.
func TestPageTurnDuringJoin(t *testing.T) {
	t.Parallel()
	f := newPairFixture(t)
	var fourth uuid.UUID
	if err := f.h.st.Pool.QueryRow(context.Background(), `INSERT INTO chapters (work_id, number) VALUES ($1, 4) RETURNING id`, f.old).Scan(&fourth); err != nil {
		t.Fatal(err)
	}
	// With a copy, as a chapter a source lists: the rebuild keeps it.
	if _, err := f.h.st.Pool.Exec(context.Background(), `INSERT INTO source_chapters (source_series_id, chapter_id, key, name, number, position)
		SELECT id, $2, '4', 'Chapter 4', 4, 3 FROM source_series WHERE work_id = $1 AND state = 'attached' LIMIT 1`, f.old, fourth); err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/chapters/" + fourth.String() + "/progress"
	got := f.during(t, "DELETE ON works FOR EACH ROW", func() int {
		return f.user.do(http.MethodPut, path, map[string]int{"page": 2, "pages": 9}).status
	})
	if got[0] != 200 {
		t.Fatalf("status %d", got[0])
	}
	wp := call[apigen.WorkProgress](f.user, http.MethodGet, "/api/v1/works/"+f.kept.String()+"/progress", nil, 200)
	if len(wp.Chapters) != 1 || wp.Chapters[0].ChapterId != fourth || wp.Chapters[0].Page != 2 {
		t.Errorf("progress %+v", wp.Chapters)
	}
}

// TestSettingsDuringJoin: a work's reader settings are named by its ID without
// a foreign key, so nothing but holding the work keeps them from being written
// or removed under an ID that nothing reads any more.
func TestSettingsDuringJoin(t *testing.T) {
	t.Parallel()
	f := newPairFixture(t)
	mine := "/api/v1/me/reader-settings/work:" + f.old.String()
	theirs := map[string]any{"mode": "strip"}
	call[struct{}](f.admin, http.MethodPut, mine, theirs, 204)
	got := f.during(t, "DELETE ON works FOR EACH ROW",
		func() int { return f.user.do(http.MethodPut, mine, map[string]any{"mode": "paged"}).status },
		func() int { return f.admin.do(http.MethodDelete, mine, nil).status })
	if got[0] != 204 || got[1] != 204 {
		t.Errorf("statuses %v", got)
	}
	at := "/api/v1/me/reader-settings?work_id=" + f.kept.String()
	if st := call[apigen.ReaderSettings](f.user, http.MethodGet, at, nil, 200); st.Effective["mode"] != "paged" {
		t.Errorf("the saved setting is lost: %+v", st)
	}
	if st := call[apigen.ReaderSettings](f.admin, http.MethodGet, at, nil, 200); st.Work != nil {
		t.Errorf("the removed setting is back: %+v", st)
	}
}

// TestHideDuringJoin: hiding a series again, between the two statements with
// which a join combines what was hidden.
func TestHideDuringJoin(t *testing.T) {
	t.Parallel()
	f := newPairFixture(t)
	hide := "/api/v1/me/history/" + f.old.String()
	call[struct{}](f.user, http.MethodDelete, hide, nil, 204)
	var again time.Time
	if err := f.h.st.Pool.QueryRow(context.Background(), `SELECT now()`).Scan(&again); err != nil {
		t.Fatal(err)
	}
	got := f.during(t, "INSERT ON history_hidden FOR EACH ROW WHEN (NEW.work_id = '"+f.kept.String()+"')",
		func() int { return f.user.do(http.MethodDelete, hide, nil).status })
	if got[0] != 204 {
		t.Fatalf("status %d", got[0])
	}
	var before time.Time
	if err := f.h.st.Pool.QueryRow(context.Background(), `SELECT before FROM history_hidden WHERE work_id = $1`, f.kept).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if !before.After(again) {
		t.Errorf("hidden up to %v, hidden again after %v", before, again)
	}
}
