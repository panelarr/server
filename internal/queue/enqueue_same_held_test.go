// SPDX-License-Identifier: GPL-3.0-or-later

package queue_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/panelarr/server/internal/queue"
	"github.com/panelarr/server/internal/store/db"
)

func eventually(t *testing.T, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
	}
}

// A request for another target that found no live task, and then meets one
// made meanwhile, is refused and leaves that task's target, also with Again.
func TestEnqueueSameAgainKeepsTheOtherTarget(t *testing.T) {
	t.Parallel()
	for name, running := range map[string]bool{"waiting": false, "running": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			ctx := context.Background()
			started, release := make(chan struct{}, 2), make(chan struct{})
			f.q.Register("demo.held", queue.Kind{Handler: func(context.Context, *queue.Task) (any, error) {
				started <- struct{}{}
				<-release
				return nil, nil
			}})
			ask := func(to string) (db.Task, error) {
				return f.q.EnqueueSame(ctx, queue.NewTask{
					Kind: "demo.held", DedupeKey: "k", Payload: targetPayload{To: to}, Again: true,
				}, sameTarget(to))
			}

			// A gate: the request for "y" stops at its insert, having seen
			// no live task.
			exec := func(sql string) {
				t.Helper()
				if _, err := f.st.Pool.Exec(ctx, sql); err != nil {
					t.Fatal(err)
				}
			}
			exec(`CREATE FUNCTION hold_insert() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
				PERFORM set_config('lock_timeout', '0', true); PERFORM pg_advisory_xact_lock(7); RETURN NEW; END $$`)
			exec(`CREATE TRIGGER hold_insert BEFORE INSERT ON tasks FOR EACH ROW
				WHEN (NEW.payload->>'to' = 'y') EXECUTE FUNCTION hold_insert()`)
			lock, err := f.st.Pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = lock.Rollback(ctx) })
			if _, err := lock.Exec(ctx, "SELECT pg_advisory_xact_lock(7)"); err != nil {
				t.Fatal(err)
			}
			second := make(chan error, 1)
			go func() {
				_, err := ask("y")
				second <- err
			}()
			eventually(t, func() bool {
				var held bool
				if err := f.st.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
					WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '-- name: InsertTask %')`).Scan(&held); err != nil {
					t.Fatal(err)
				}
				return held
			})

			first, err := ask("x")
			if err != nil {
				t.Fatal(err)
			}
			if running {
				f.start(t)
				t.Cleanup(func() { close(release) }) // before the queue stops
				<-started
			}
			if err := lock.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-second; !errors.Is(err, queue.ErrDiffers) {
				t.Fatalf("the other target: %v, want ErrDiffers", err)
			}
			live, err := f.st.GetTask(ctx, first.ID)
			if err != nil {
				t.Fatal(err)
			}
			if to := liveTo(t, live); to != "x" {
				t.Fatalf("the accepted task's target is now %q", to)
			}
		})
	}
}
