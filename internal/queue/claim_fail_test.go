// SPDX-License-Identifier: GPL-3.0-or-later

package queue_test

import (
	"context"
	"testing"

	"github.com/panelarr/server/internal/limits"
	"github.com/panelarr/server/internal/queue"
)

// A claim that fails gives back every slot it had taken: those of the tasks
// it had started in the same transaction, and that of the task it failed on.
func TestFailedClaimGivesSlotsBack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	f.limits.Set("source:first", limits.Limit{Concurrency: 1})
	f.limits.Set("source:second", limits.Limit{Concurrency: 1})
	// Starting the second task fails, after the first one was started. The
	// sequence counts the attempts, as it isn't rolled back with them.
	for _, sql := range []string{
		"CREATE SEQUENCE failed_claims",
		`CREATE FUNCTION fail_claim() RETURNS trigger LANGUAGE plpgsql AS
		 $$ BEGIN PERFORM nextval('failed_claims'); RAISE EXCEPTION 'not now'; END $$`,
		`CREATE TRIGGER fail_claim BEFORE UPDATE ON tasks FOR EACH ROW
		 WHEN (NEW.limit_key = 'source:second' AND NEW.state = 'running') EXECUTE FUNCTION fail_claim()`,
	} {
		if _, err := f.st.Pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	f.q.Register("demo.check", queue.Kind{Handler: func(context.Context, *queue.Task) (any, error) { return nil, nil }})
	first, _, err := f.q.Enqueue(ctx, queue.NewTask{Kind: "demo.check", LimitKey: "source:first", Priority: 1})
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := f.q.Enqueue(ctx, queue.NewTask{Kind: "demo.check", LimitKey: "source:second"})
	if err != nil {
		t.Fatal(err)
	}
	f.start(t)
	until(t, "a claim to fail", func() bool {
		var failed bool
		err := f.st.Pool.QueryRow(ctx, "SELECT is_called FROM failed_claims").Scan(&failed)
		return err == nil && failed
	})
	if _, err := f.st.Pool.Exec(ctx, "DROP TRIGGER fail_claim ON tasks"); err != nil {
		t.Fatal(err)
	}
	// With a slot lost, its task would never be claimed again.
	waitState(t, f.st, first.ID, queue.StateSucceeded)
	waitState(t, f.st, second.ID, queue.StateSucceeded)
}
