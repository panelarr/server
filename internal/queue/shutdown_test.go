// SPDX-License-Identifier: GPL-3.0-or-later

package queue_test

import (
	"context"
	"testing"
	"time"

	"github.com/panelarr/server/internal/queue"
)

// A shutdown while a claim commits leaves no task running that nobody works on:
// it goes back to the queue at once.
func TestShutdownDuringClaim(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	f.q.Register("demo.check", queue.Kind{Handler: func(ctx context.Context, _ *queue.Task) (any, error) {
		return nil, ctx.Err()
	}})
	// The commit of a claim takes a second, which the sequence tells from
	// outside. Cancelling its statement doesn't stop it, so it ends as a commit
	// does whose answer got lost.
	for _, sql := range []string{
		`CREATE SEQUENCE committing`,
		`CREATE FUNCTION slow() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
				PERFORM nextval('committing');
				PERFORM pg_sleep(1);
				RETURN NULL;
			EXCEPTION WHEN query_canceled THEN RETURN NULL;
			END $$`,
		`CREATE CONSTRAINT TRIGGER slow AFTER UPDATE ON tasks DEFERRABLE INITIALLY DEFERRED
			FOR EACH ROW WHEN (NEW.state = 'running') EXECUTE FUNCTION slow()`,
	} {
		if _, err := f.st.Pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	task, _, err := f.q.Enqueue(ctx, queue.NewTask{Kind: "demo.check"})
	if err != nil {
		t.Fatal(err)
	}
	f.start(t)
	until(t, "the commit of the claim", func() bool {
		var committing bool
		if err := f.st.Pool.QueryRow(ctx, `SELECT is_called FROM committing`).Scan(&committing); err != nil {
			t.Error(err)
			return true
		}
		return committing
	})
	f.stop()
	// Should the commit still go on, it has ended after this.
	time.Sleep(2 * time.Second)
	got, err := f.st.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != queue.StateQueued || got.Attempts != 0 {
		t.Fatalf("after the shutdown: %s, %d attempts", got.State, got.Attempts)
	}
}
