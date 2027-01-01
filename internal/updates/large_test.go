// SPDX-License-Identifier: GPL-3.0-or-later

package updates

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/panelarr/server/internal/queue"
)

// largeLibrary gives both users the same works with two series each, on 40
// sources.
func largeLibrary(f *fixture, works int) {
	f.t.Helper()
	f.exec(`INSERT INTO sources (id, plugin_id, source_id, name) SELECT 'p:' || i, 'p', i::text, 'S' || i FROM generate_series(3, 40) i`)
	f.exec(`WITH w AS (
			INSERT INTO works (title, sort_title, status) SELECT 'W' || i, 'w' || i, 'releasing' FROM generate_series(1, $3::int) i RETURNING id
		), e AS (
			INSERT INTO library_entries (user_id, work_id) SELECT u, id FROM w, unnest(ARRAY[$1::uuid, $2::uuid]) u
		), c AS (
			INSERT INTO chapters (work_id, number) SELECT id, n FROM w, generate_series(1, 3) n RETURNING id, work_id
		), p AS (
			INSERT INTO progress (user_id, chapter_id, work_id) SELECT $1, id, work_id FROM c
		)
		INSERT INTO source_series (work_id, source_id, key, title, state, origin)
		SELECT id, 'p:' || (1 + (row_number() OVER ()) % 20 + 20 * n), gen_random_uuid()::text, 'S', 'attached', 'manual' FROM w, generate_series(0, 1) n`, f.alice, f.bob, works)
	f.exec(`ANALYZE`)
}

// TestLargeRun makes a run of 3,000 series while single tasks are asked for,
// and a user's own run beside it: every series gets into the run, the other
// tasks get done both while it is made and while it runs, and both runs can be
// cancelled. It logs how long everything takes (go test -v) and sets no
// time limit, which a busy machine would break: TestLargeRunStatements is
// what catches a statement that stops scaling.
func TestLargeRun(t *testing.T) {
	if testing.Short() {
		t.Skip("large")
	}
	f := newFixture(t)
	ctx := context.Background()
	largeLibrary(f, 1500)
	f.check = func(context.Context, *queue.Task, uuid.UUID) (int, error) {
		time.Sleep(5 * time.Millisecond)
		return 0, nil
	}
	f.s.Every = time.Second
	f.start()

	// Somebody asks for a task now and then: how long until it is done.
	var during, after []time.Duration
	var made atomic.Bool
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
			}
			begin := time.Now()
			task, _, err := f.q.Enqueue(ctx, queue.NewTask{Kind: "other", Payload: map[string]int{}, DedupeKey: uuid.NewString(), Priority: 0})
			if err != nil {
				t.Error(err)
				return
			}
			for {
				got, err := f.q.Get(ctx, task.ID)
				if err != nil {
					t.Error(err)
					return
				}
				if got.State == queue.StateSucceeded {
					break
				}
				time.Sleep(2 * time.Millisecond)
			}
			if made.Load() {
				after = append(after, time.Since(begin))
			} else {
				during = append(during, time.Since(begin))
			}
		}
	}()
	time.Sleep(300 * time.Millisecond)
	begin := time.Now()
	r := f.everyone(KindReading)
	took := time.Since(begin)
	made.Store(true)
	if c := CountsOf(r); c.Total != 3000 {
		t.Fatalf("%+v", c)
	}
	begin = time.Now()
	own := f.own(f.bob, KindFull)
	ownTook := time.Since(begin)
	var settles []time.Duration
	for range 5 {
		time.Sleep(500 * time.Millisecond)
		begin = time.Now()
		f.settle()
		settles = append(settles, time.Since(begin))
	}
	checked := CountsOf(f.run(own.ID)).Done
	begin = time.Now()
	f.cancel(f.bob, own.ID)
	passed := time.Since(begin)
	begin = time.Now()
	f.cancel(uuid.Nil, r.ID)
	cancelTook := time.Since(begin)
	close(stop)
	<-done
	if len(during) == 0 || len(after) == 0 {
		t.Fatalf("%d and %d other tasks", len(during), len(after))
	}
	t.Logf("run of 3,000 series: made in %v; a user's own beside it, with the same checks, in %v", took, ownTook)
	t.Logf("a look at both runs: %v (%d checks done meanwhile); cancel %v and %v", slices.Max(settles), checked, passed, cancelTook)
	t.Logf("other tasks, asked for until done: at most %v while it was made (%d), %v while it ran (%d)", slices.Max(during), len(during), slices.Max(after), len(after))
}
