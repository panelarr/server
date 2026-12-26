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
	"github.com/panelarr/server/internal/store/db"
)

// onlyOld gives the old work a series the kept one has nothing like, so the
// join moves it and it keeps its ID.
func (f *pairFixture) onlyOld(t *testing.T, state string) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	// Attached in the old series' place: neither work has another attached on
	// its source.
	if _, err := f.h.st.Pool.Exec(ctx, `UPDATE source_series SET state = 'candidate'
		WHERE work_id IN ($1, $2) AND source_id = 'fake:1001' AND state = 'attached'`, f.kept, f.old); err != nil {
		t.Fatal(err)
	}
	var id uuid.UUID
	if err := f.h.st.Pool.QueryRow(ctx, `INSERT INTO source_series (work_id, source_id, key, title, state, origin)
		VALUES ($1, 'fake:1001', '/only/old', 'Only Old', $2, 'manual') RETURNING id`, f.old, state).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// TestPriorityDuringJoin: a priority set while the series moves to the other
// work is stored there.
func TestPriorityDuringJoin(t *testing.T) {
	t.Parallel()
	f := newPairFixture(t)
	se := f.onlyOld(t, "candidate")
	path := "/api/v1/works/" + f.old.String() + "/series/" + se.String()
	got := f.during(t, "DELETE ON works FOR EACH ROW", func() int {
		return f.admin.do(http.MethodPatch, path, map[string]int{"priority": 7}).status
	})
	var priority int
	if err := f.h.st.Pool.QueryRow(context.Background(), `SELECT priority FROM source_series WHERE id = $1`, se).Scan(&priority); err != nil {
		t.Fatal(err)
	}
	if got[0] != 200 || priority != 7 {
		t.Errorf("status %d, priority %d", got[0], priority)
	}
}

// TestDetachDuringJoin: the series is rejected and the source no longer
// counts as matched, both on the staying work.
func TestDetachDuringJoin(t *testing.T) {
	t.Parallel()
	f := newPairFixture(t)
	se := f.onlyOld(t, "attached")
	ctx := context.Background()
	if _, err := f.h.st.Pool.Exec(ctx, `INSERT INTO work_source_matches (work_id, source_id, status, message)
		SELECT work_id, source_id, 'matched', '' FROM source_series WHERE id = $1
		ON CONFLICT (work_id, source_id) DO UPDATE SET status = 'matched'`, se); err != nil {
		t.Fatal(err)
	}
	path := "/api/v1/works/" + f.old.String() + "/series/" + se.String() + "/detach"
	got := f.during(t, "DELETE ON works FOR EACH ROW", func() int { return f.admin.do(http.MethodPost, path, nil).status })
	var state, match string
	if err := f.h.st.Pool.QueryRow(ctx, `SELECT s.state, m.status FROM source_series s
		JOIN work_source_matches m ON m.work_id = s.work_id AND m.source_id = s.source_id WHERE s.id = $1`, se).Scan(&state, &match); err != nil {
		t.Fatal(err)
	}
	if got[0] != 200 || state != "rejected" || match != "candidates" {
		t.Errorf("status %d, series %s, match %s", got[0], state, match)
	}
}

// TestLaterPageTurnDuringJoin: a chapter that already has progress, one that
// moves to the other work and one that becomes one with its chapter.
func TestLaterPageTurnDuringJoin(t *testing.T) {
	t.Parallel()
	f := newPairFixture(t)
	ctx := context.Background()
	var fourth uuid.UUID
	if err := f.h.st.Pool.QueryRow(ctx, `INSERT INTO chapters (work_id, number) VALUES ($1, 4) RETURNING id`, f.old).Scan(&fourth); err != nil {
		t.Fatal(err)
	}
	if _, err := f.h.st.Pool.Exec(ctx, `INSERT INTO source_chapters (source_series_id, chapter_id, key, name, number, position)
		SELECT id, $2, '4', 'Chapter 4', 4, 3 FROM source_series WHERE work_id = $1 AND state = 'attached' LIMIT 1`, f.old, fourth); err != nil {
		t.Fatal(err)
	}
	turn := func(chapter uuid.UUID, page int) func() int {
		return func() int {
			return f.user.do(http.MethodPut, "/api/v1/chapters/"+chapter.String()+"/progress", map[string]int{"page": page, "pages": 9}).status
		}
	}
	combined := f.oldChs[1].Id
	for _, c := range []uuid.UUID{fourth, combined} {
		if status := turn(c, 1)(); status != 200 {
			t.Fatalf("status %d", status)
		}
	}
	got := f.during(t, "DELETE ON works FOR EACH ROW", turn(fourth, 2), turn(combined, 3))
	if got[0] != 200 || got[1] != 200 {
		t.Fatalf("statuses %v", got)
	}
	pages := map[uuid.UUID]int{}
	for _, c := range call[apigen.WorkProgress](f.user, http.MethodGet, "/api/v1/works/"+f.kept.String()+"/progress", nil, 200).Chapters {
		pages[c.ChapterId] = c.Page
	}
	if len(pages) != 2 || pages[fourth] != 2 || pages[f.keptChs[1].Id] != 3 {
		t.Errorf("progress %v", pages)
	}
}

// TestPageTurnDuringRebuild: while a work's chapters are rebuilt, turning the
// pages of a chapter already started doesn't wait.
func TestPageTurnDuringRebuild(t *testing.T) {
	t.Parallel()
	f := newPairFixture(t)
	ctx := context.Background()
	path := "/api/v1/chapters/" + f.keptChs[0].Id.String() + "/progress"
	call[apigen.ChapterProgress](f.user, http.MethodPut, path, map[string]int{"page": 1, "pages": 9}, 200)

	conn, err := pgx.ConnectConfig(ctx, f.h.st.Pool.Config().ConnConfig.Copy())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(ctx) })
	// The lock a rebuild holds until it ends.
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.New(tx).LockWork(ctx, f.kept); err != nil {
		t.Fatal(err)
	}
	answer := make(chan int, 1)
	go func() { answer <- f.user.do(http.MethodPut, path, map[string]int{"page": 2, "pages": 9}).status }()
	select {
	case status := <-answer:
		if status != 200 {
			t.Errorf("status %d", status)
		}
	case <-time.After(10 * time.Second):
		t.Error("the page turn waits for the rebuild")
		_ = tx.Rollback(ctx)
		<-answer
	}
}
