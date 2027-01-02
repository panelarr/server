// SPDX-License-Identifier: GPL-3.0-or-later

package joins

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestJoinLocksOldDownloadsInIDOrder: a join changes the downloads of the
// joined work's chapters, and takes them in ID order first, as everything that
// locks several tasks does. Changed straight away it would meet the newer one,
// which has the higher ID, while the other is still held.
func TestJoinLocksOldDownloadsInIDOrder(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	f := newFixture(t)
	f.series(f.K, "s1", "k", "attached", "auto", 1, 2)
	f.series(f.J, "s2", "j", "attached", "auto", 1, 2)
	f.exec(`DELETE FROM tasks`)
	low := uuid.MustParse("00000000-0000-4000-8000-000000000001")
	high := uuid.MustParse("ffffffff-ffff-4fff-bfff-ffffffffffff")
	for i, id := range []uuid.UUID{low, high} {
		ch := f.chapter(f.J, float64(i+1)).String()
		f.exec(`INSERT INTO tasks (id, kind, dedupe_key, payload, state, finished_at, created_at)
			VALUES ($1, 'download.chapter', 'download:' || $2::text, jsonb_build_object('chapter_id', $2::text), 'failed',
				now(), now() - make_interval(hours => $3::int))`, id, ch, 2-i)
	}
	join := f.found()

	held, err := f.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Rollback(context.Background()) }()
	if _, err := held.Exec(ctx, `SELECT FROM tasks WHERE id = $1 FOR UPDATE`, low); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- f.svc.Join(ctx, join, false) }()
	for waits := false; !waits; {
		if err := f.st.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock')`).Scan(&waits); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			t.Fatalf("the join didn't wait for the held download: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if _, err := held.Exec(ctx, `SELECT FROM tasks WHERE id = $1 FOR UPDATE NOWAIT`, high); err != nil {
		t.Errorf("the download with the higher ID was locked first: %v", err)
	}
	if err := held.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
