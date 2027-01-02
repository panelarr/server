// SPDX-License-Identifier: GPL-3.0-or-later

package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/panelarr/server/internal/store"
	"github.com/panelarr/server/internal/store/db"
	"github.com/panelarr/server/internal/store/storetest"
)

// TestTasksAreLockedInIDOrder: whatever locks several tasks at once takes them
// in ID order, or two of them can deadlock. Each statement gets two tasks of
// which it would meet the one with the higher ID first, by where they lie in
// the table, by their dedupe keys and by their age, while the other is held: it must wait
// for that one without having locked anything else.
func TestTasksAreLockedInIDOrder(t *testing.T) {
	t.Parallel()
	work := uuid.New()
	low := uuid.MustParse("00000000-0000-4000-8000-000000000001")
	high := uuid.MustParse("ffffffff-ffff-4fff-bfff-ffffffffffff")
	chapter := uuid.New()
	for _, c := range []struct {
		name, state string
		run         func(context.Context, *store.Store) error
	}{
		{"HurryWorkStart", "queued", func(ctx context.Context, s *store.Store) error {
			_, err := s.HurryWorkStart(ctx, work)
			return err
		}},
		{"CancelWorkMatching", "queued", func(ctx context.Context, s *store.Store) error {
			return s.CancelWorkMatching(ctx, work)
		}},
		{"RequeueExpiredTasks", "running", func(ctx context.Context, s *store.Store) error {
			_, err := s.RequeueExpiredTasks(ctx, db.RequeueExpiredTasksParams{})
			return err
		}},
		{"PruneFinishedTasks", "succeeded", func(ctx context.Context, s *store.Store) error {
			ended := time.Now()
			_, err := s.PruneFinishedTasks(ctx, &ended)
			return err
		}},
		{"LockOldDownloads", "failed", func(ctx context.Context, s *store.Store) error {
			return s.LockOldDownloads(ctx, []uuid.UUID{chapter})
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			s := storetest.New(t)
			exec := func(sql string, args ...any) {
				t.Helper()
				if _, err := s.Pool.Exec(ctx, sql, args...); err != nil {
					t.Fatal(sql, err)
				}
			}
			exec(`INSERT INTO plugins (id, url) VALUES ('p', 'http://p')`)
			exec(`INSERT INTO sources (id, plugin_id, source_id, name) VALUES ('p:1', 'p', '1', 'S'), ('p:2', 'p', '2', 'T')`)
			exec(`INSERT INTO works (id, meta_entry_id, title, sort_title) VALUES ($1, 'e', 'A', 'a')`, work)
			exec(`INSERT INTO work_source_matches (work_id, source_id, status, checked_at)
				VALUES ($1, 'p:1', 'pending', now()), ($1, 'p:2', 'pending', now())`, work)
			// Of one kind, so that an index on kinds doesn't order them either.
			for _, task := range []struct {
				id     uuid.UUID
				source string
				age    int
			}{{high, "p:1", 1}, {low, "p:2", 2}} {
				// The index on kinds gives the newest first. The state and what
				// the task is about make it one the statement takes.
				kind := "match.source"
				if c.name == "LockOldDownloads" {
					kind = "download.chapter"
				}
				exec(`INSERT INTO tasks (id, kind, dedupe_key, payload, state, finished_at, created_at)
					VALUES ($1, $2, 'match:' || $3::text || ':' || $4::text, jsonb_build_object('chapter_id', $5::text), $6,
						CASE WHEN $6 IN ('succeeded', 'failed') THEN now() - interval '1 minute' END,
						now() - make_interval(hours => $7::int))`,
					task.id, kind, work, task.source, chapter.String(), c.state, task.age)
			}

			var began time.Time
			if err := s.Pool.QueryRow(ctx, `SELECT now()`).Scan(&began); err != nil {
				t.Fatal(err)
			}
			held, err := s.Pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = held.Rollback(context.Background()) }()
			if _, err := held.Exec(ctx, `SELECT FROM tasks WHERE id = $1 FOR UPDATE`, low); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- c.run(ctx, s) }()
			for waits := false; !waits; {
				if err := s.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database()
					AND wait_event_type = 'Lock' AND query LIKE '-- name: ' || $1 || ' %')`, c.name).Scan(&waits); err != nil {
					t.Fatal(err)
				}
				time.Sleep(10 * time.Millisecond)
			}
			if _, err := held.Exec(ctx, `SELECT FROM tasks WHERE id = $1 FOR UPDATE NOWAIT`, high); err != nil {
				t.Errorf("the task with the higher ID was locked first: %v", err)
			}
			if err := held.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			// Both were the statement's to take; LockOldDownloads only locks.
			untouched := map[string]int{"LockOldDownloads": 2}[c.name]
			var left int
			if err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM tasks WHERE updated_at < $1`, began).Scan(&left); err != nil {
				t.Fatal(err)
			}
			if c.name == "PruneFinishedTasks" {
				if err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM tasks`).Scan(&left); err != nil {
					t.Fatal(err)
				}
			}
			if left != untouched {
				t.Errorf("%d tasks untouched, want %d", left, untouched)
			}
		})
	}
}
