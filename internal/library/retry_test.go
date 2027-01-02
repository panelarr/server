// SPDX-License-Identifier: GPL-3.0-or-later

package library_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"
	sourcev1 "github.com/panelarr/source-api/gen/panelarr/source/v1"
	"github.com/panelarr/source-api/sdk/plugin"
	"github.com/panelarr/source-api/sdk/plugintest"

	"github.com/panelarr/server/internal/events"
	"github.com/panelarr/server/internal/jobs"
	"github.com/panelarr/server/internal/library"
	"github.com/panelarr/server/internal/limits"
	"github.com/panelarr/server/internal/queue"
)

const (
	upSource   = "fake:1001"
	downSource = "fake:2001"
)

// outage fails the searches of the sources that are down, and keeps what
// every source was searched for.
type outage struct {
	*plugintest.Fake
	mu       sync.Mutex
	down     map[string]bool
	searched map[string][]string
	// during, when set, runs inside the next search.
	during func()
}

func (o *outage) Search(ctx context.Context, r *sourcev1.SearchRequest) (*sourcev1.SearchResponse, error) {
	o.mu.Lock()
	id := r.GetSourceId()
	o.searched[id] = append(o.searched[id], r.GetQuery())
	down := o.down[id]
	during := o.during
	o.during = nil
	o.mu.Unlock()
	if during != nil {
		during()
	}
	if down {
		return nil, plugin.ErrSourceDown("the source is down")
	}
	return o.Fake.Search(ctx, r)
}

func (o *outage) searches(source string) []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.searched[source]...)
}

func newOutage(t *testing.T, down ...string) (*fixture, *outage) {
	t.Helper()
	o := &outage{down: map[string]bool{}, searched: map[string][]string{}}
	for _, id := range down {
		o.down[strings.TrimPrefix(id, "fake:")] = true
	}
	f := newFixture(t, func(fk *plugintest.Fake) plugin.Plugin { o.Fake = fk; return o })
	f.q.Backoff = func(int32) time.Duration { return 50 * time.Millisecond }
	unhurried(f.lim)
	return f, o
}

// unhurried lifts the sources' rates, so that thousands of searches take
// seconds.
func unhurried(lim *limits.Registry) {
	for _, id := range []string{upSource, downSource} {
		lim.Set("source:"+id, limits.Limit{Concurrency: 4})
	}
}

// failedWorks makes n works that failed to match, taking turns through the
// sources.
func failedWorks(t *testing.T, f *fixture, n int, sources ...string) {
	t.Helper()
	for i := 1; i <= n; i++ {
		f.meta.AddEntry(entry(fmt.Sprintf("r%d", i), fmt.Sprintf("Retry Work %d", i), metadatav1.ContentRating_CONTENT_RATING_SAFE, "A. Author"))
	}
	f.exec(t, `INSERT INTO works (meta_entry_id, title, sort_title, content_rating)
		SELECT 'r' || i, 'Retry Work ' || i, 'retry work ' || i, 'safe' FROM generate_series(1, $1::int) i`, n)
	f.exec(t, `INSERT INTO work_source_matches (work_id, source_id, status, message, checked_at)
		SELECT id, ($1::text[])[1 + substr(meta_entry_id, 2)::int % cardinality($1::text[])], 'failed', 'down', now() - interval '1 day'
		FROM works WHERE meta_entry_id LIKE 'r%'`, sources)
}

func (f *fixture) numbered(t *testing.T, i int) uuid.UUID {
	t.Helper()
	return uuid.MustParse(f.one(t, `SELECT id::text FROM works WHERE meta_entry_id = $1`, fmt.Sprintf("r%d", i)))
}

func (f *fixture) count(t *testing.T, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := f.st.Pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

const (
	liveSearches = `SELECT count(*) FROM tasks WHERE kind = 'match.source' AND state IN ('queued', 'running')`
	failedAt     = `SELECT count(*) FROM work_source_matches WHERE status = 'failed' AND source_id = $1`
)

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Minute)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("waited too long for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

type retryRun struct {
	out     []library.RetrySource
	waiting int
	err     error
}

func startRetry(ctx context.Context, f *fixture, source string) <-chan retryRun {
	done := make(chan retryRun, 1)
	go func() {
		out, waiting, err := f.lib.RetryFailed(ctx, source, 20*time.Millisecond, jobs.ErrCancelled, func([]library.RetrySource) {})
		done <- retryRun{out, waiting, err}
	}()
	return done
}

func bySource(t *testing.T, out []library.RetrySource, id string) library.RetrySource {
	t.Helper()
	for _, s := range out {
		if s.ID == id {
			return s
		}
	}
	t.Fatalf("no %s in %+v", id, out)
	return library.RetrySource{}
}

// restart stops the queue and starts the server's parts anew on the same
// database.
func (f *fixture) restart(t *testing.T) {
	t.Helper()
	f.stop()
	// A claim the stop cut off leaves its task "running" until the lease is
	// up: let that time pass.
	f.exec(t, `UPDATE tasks SET lease_until = now() - interval '1 second' WHERE state = 'running'`)
	lim := limits.NewRegistry()
	unhurried(lim)
	q := queue.New(f.st, events.NewHub(), lim, nil, nil)
	q.Poll, q.Backoff, q.Rest = f.q.Poll, f.q.Backoff, f.q.Rest
	f.lib, f.q = library.NewService(f.st, f.metaSvc, f.host, q, lim, events.NewHub(), nil), q
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = q.Run(ctx) }()
	f.stop = func() { cancel(); <-done }
	t.Cleanup(f.stop)
}

// TestRetryManyFailed: two thousand works that failed at two sources, one of
// them still down, asked twice with a restart in between.
func TestRetryManyFailed(t *testing.T) {
	t.Parallel()
	f, o := newOutage(t, downSource)
	ctx := context.Background()
	const each = 1000
	failedWorks(t, f, 2*each, upSource, downSource)
	if err := f.q.SetPaused(library.KindMatchSource, true); err != nil {
		t.Fatal(err)
	}
	if got, err := f.lib.FailedMatchSummary(ctx); err != nil || got != "To ask again now: 1000 at Example Comics (fake:1001), 1000 at Beispiel Comics (fake:2001)." {
		t.Fatalf("summary: %q %v", got, err)
	}

	runCtx, shutdown := context.WithCancel(ctx)
	first := startRetry(runCtx, f, "")
	eventually(t, "the searches to be queued", func() bool { return f.count(t, liveSearches) == 2*each })

	// Somebody's add goes first.
	if err := f.q.SetPaused(library.KindMatchWork, true); err != nil {
		t.Fatal(err)
	}
	added, err := f.lib.Add(ctx, f.user, "e1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := next(t, f, 1); got[0].DedupeKey != "match:"+added.Work.ID.String() {
		t.Fatalf("claimed first: %s %s", got[0].Kind, got[0].DedupeKey)
	}
	if err := f.q.SetPaused(library.KindMatchWork, false); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the add's searches", func() bool { return f.count(t, liveSearches) == 2*each+2 })

	// Works matched by hand while they wait: even ones are at the source
	// that is down.
	admin := f.admin(t)
	byHand := []int{2, 3, 1998, 1999}
	for _, i := range byHand {
		source := upSource
		if i%2 == 1 {
			source = downSource
		}
		if _, err := f.lib.AttachRef(ctx, admin, f.numbered(t, i), library.SourceRef{SourceID: source, Key: "/series/1"}, library.OriginManual); err != nil {
			t.Fatal(err)
		}
	}
	handMade := func() int {
		n := 0
		for _, i := range byHand {
			n += f.count(t, `SELECT count(*) FROM work_source_matches m WHERE m.work_id = $1 AND m.status = 'matched' AND m.message = 'attached by hand'
				AND (SELECT count(*) FROM source_series s WHERE s.work_id = m.work_id AND s.source_id = m.source_id) = 1`, f.numbered(t, i))
		}
		return n
	}

	if err := f.q.SetPaused(library.KindMatchSource, false); err != nil {
		t.Fatal(err)
	}
	eventually(t, "some searches to end", func() bool { return f.count(t, liveSearches) < 2*each-200 })
	shutdown()
	if r := <-first; !errors.Is(r.err, context.Canceled) {
		t.Fatalf("first run: %v", r.err)
	}
	f.restart(t)
	left := f.count(t, liveSearches)
	if left == 0 {
		t.Fatal("nothing was left to search after the restart")
	}
	eventually(t, "the searches left over", func() bool {
		return f.count(t, liveSearches+" AND limit_key = $1", "source:"+upSource) == 0 && f.q.AtRest(library.KindMatchSource, "source:"+downSource)
	})

	for _, s := range o.searches(strings.TrimPrefix(upSource, "fake:")) {
		for _, i := range byHand {
			if s == fmt.Sprintf("Retry Work %d", i) {
				t.Errorf("searched for %q, matched by hand", s)
			}
		}
	}
	if n := handMade(); n != len(byHand) {
		t.Errorf("%d of %d matched by hand stayed as they were", n, len(byHand))
	}
	// The source that is up answered for every work; the one that is down was
	// asked less soon.
	if n := f.count(t, failedAt, upSource); n != 0 {
		t.Errorf("%d still failed at the source that is up", n)
	}
	if n := len(o.searches("2001")); n > 40 {
		t.Errorf("the source that is down was searched %d times", n)
	}
	stillDown := f.count(t, failedAt, downSource)
	// Less the two attached by hand, and with the person's work.
	if stillDown != each-1 {
		t.Errorf("%d failed at the source that is down", stillDown)
	}

	// None of its tasks ended: they wait until it answers, so asking again adds
	// nothing, but tries it once more.
	if n := f.count(t, `SELECT count(*) FROM tasks WHERE kind = 'match.source' AND state = 'failed'`); n != 0 {
		t.Errorf("%d searches failed for good", n)
	}
	before := len(o.searches("2001"))
	taken := f.count(t, liveSearches+" AND payload ? 'retry'")
	third := <-startRetry(ctx, f, "")
	// It takes the earlier runs' searches over, and ends when they rest again.
	// The person's own stays theirs.
	if got := bySource(t, third.out, downSource); third.err != nil || len(third.out) != 1 || got.Asked != taken ||
		got.Resting+got.Skipped != taken || third.waiting != 1 {
		t.Fatalf("third run: %+v", third)
	}
	eventually(t, "one more try", func() bool {
		return len(o.searches("2001")) > before && f.q.AtRest(library.KindMatchSource, "source:"+downSource)
	})
	if n := len(o.searches("2001")) - before; n > 2 {
		t.Errorf("searched %d times in the third run", n)
	}

	// Once it answers, a person's search there is enough for the rest to go on.
	o.mu.Lock()
	o.down["2001"] = false
	o.mu.Unlock()
	if _, err := f.lib.FindOnSource(ctx, admin, downSource, "anything", 1); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the source to catch up", func() bool { return f.count(t, liveSearches) == 0 })
	if n := f.count(t, failedAt, downSource); n != 0 {
		t.Errorf("%d still failed after it answered", n)
	}
}

// TestRetryOnlyFailed: only works that failed at a source that can be asked.
func TestRetryOnlyFailed(t *testing.T) {
	t.Parallel()
	f, o := newOutage(t)
	ctx := context.Background()
	failedWorks(t, f, 6, upSource)
	for i, status := range []string{library.MatchCandidates, library.MatchNone, library.MatchMatched} {
		f.exec(t, `UPDATE work_source_matches SET status = $1 WHERE work_id = $2`, status, f.numbered(t, i+1))
	}
	// One that failed at the other source too, which is turned off.
	f.exec(t, `INSERT INTO work_source_matches (work_id, source_id, status) VALUES ($1, $2, 'failed')`, f.numbered(t, 4), downSource)
	if _, err := f.host.SetSourceEnabled(ctx, downSource, false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.lib.RetryFailed(ctx, downSource, time.Millisecond, nil, nil); !errors.Is(err, library.ErrRetrySource) {
		t.Fatalf("a source that is off: %v", err)
	}
	r := <-startRetry(ctx, f, upSource)
	if r.err != nil {
		t.Fatal(r.err)
	}
	if got := bySource(t, r.out, upSource); got.Asked != 3 || got.NoMatch != 3 {
		t.Errorf("%+v", got)
	}
	if len(o.searches("2001")) != 0 || f.count(t, failedAt, downSource) != 1 {
		t.Error("the source that is off was asked")
	}
	if got, err := f.lib.FailedMatchSummary(ctx); err != nil || got != "Nothing to ask again now." {
		t.Errorf("summary: %q %v", got, err)
	}
}

// TestRetryMatchedMidSearch: a work matched by hand while its source is
// being searched stays as that left it, whether the search fails or not.
func TestRetryMatchedMidSearch(t *testing.T) {
	t.Parallel()
	for name, down := range map[string]bool{"the search answers": false, "the search fails": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, o := newOutage(t)
			o.down["1001"] = down
			failedWorks(t, f, 1, upSource)
			work, admin := f.numbered(t, 1), f.admin(t)
			var attached atomic.Bool
			o.during = func() {
				_, err := f.lib.AttachRef(context.Background(), admin, work, library.SourceRef{SourceID: upSource, Key: "/series/1"}, library.OriginManual)
				if err != nil {
					t.Error(err)
				}
				attached.Store(true)
			}
			r := <-startRetry(context.Background(), f, upSource)
			if got := bySource(t, r.out, upSource); r.err != nil || !attached.Load() || got.Skipped+got.Failed != 1 || got.Matched+got.NoMatch+got.Candidates != 0 {
				t.Errorf("%+v %v", got, r.err)
			}
			if n := f.count(t, `SELECT count(*) FROM work_source_matches WHERE work_id = $1 AND status = 'matched' AND message = 'attached by hand'`, work); n != 1 {
				t.Error("the match made by hand was overwritten")
			}
			if n := f.count(t, `SELECT count(*) FROM source_series WHERE work_id = $1`, work); n != 1 {
				t.Errorf("%d series", n)
			}
		})
	}
}

// TestRetryCancelKeepsRematch: a person's "match again" joins the queued
// search; cancelling the run must not take it from them.
func TestRetryCancelKeepsRematch(t *testing.T) {
	t.Parallel()
	f, _ := newOutage(t)
	ctx := context.Background()
	failedWorks(t, f, 2, upSource)
	theirs := f.numbered(t, 1)
	m := jobs.NewManager(f.st, events.NewHub(), nil, nil)
	m.Register(f.lib.RetryFailedJob(20 * time.Millisecond))
	runCtx, stop := context.WithCancel(ctx)
	if err := m.Start(runCtx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stop(); m.Wait() })
	if err := f.q.SetPaused(library.KindMatchSource, true); err != nil {
		t.Fatal(err)
	}
	run, err := m.RunNow(ctx, "works.rematch-failed", nil, "admin")
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the searches to be queued", func() bool { return f.count(t, liveSearches) == 2 })
	if _, err := f.lib.Rematch(ctx, theirs, f.admin(t).UserID, false); err != nil {
		t.Fatal(err)
	}
	// Both sources are asked for them; one task is the run's.
	eventually(t, "their searches", func() bool { return f.count(t, liveSearches) == 3 })
	if _, err := m.Cancel(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the run's other search to be dropped", func() bool { return f.count(t, liveSearches) == 2 })
	if err := f.q.SetPaused(library.KindMatchSource, false); err != nil {
		t.Fatal(err)
	}
	eventually(t, "their searches to end", func() bool { return f.count(t, liveSearches) == 0 })
	if n := f.count(t, `SELECT count(*) FROM work_source_matches WHERE work_id = $1 AND status = 'pending'`, theirs); n != 0 {
		t.Errorf("%d left pending with no task", n)
	}
}

// TestRetryCancelKeepsAPressDuringIt: a person's "match again" that arrives
// while the run is cancelling its searches keeps theirs, or queues it anew.
func TestRetryCancelKeepsAPressDuringIt(t *testing.T) {
	t.Parallel()
	f, _ := newOutage(t)
	ctx := context.Background()
	failedWorks(t, f, 2, upSource)
	theirs := f.numbered(t, 1)
	if err := f.q.SetPaused(library.KindMatchSource, true); err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	done := startRetry(runCtx, f, upSource)
	eventually(t, "the searches to be queued", func() bool { return f.count(t, liveSearches) == 2 })

	// Holds the cancel after it has begun, and so after what it sees of the
	// works is settled.
	gate, err := f.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = gate.Rollback(ctx) })
	if _, err := gate.Exec(ctx, `SELECT pg_advisory_xact_lock(1)`); err != nil {
		t.Fatal(err)
	}
	f.exec(t, `CREATE FUNCTION hold_cancel() RETURNS trigger LANGUAGE plpgsql AS
		$$ BEGIN
			IF current_query() LIKE '-- name: CancelRetriedTasks %' THEN PERFORM pg_advisory_xact_lock(1); END IF;
			RETURN NULL;
		END $$`)
	f.exec(t, `CREATE TRIGGER hold_cancel BEFORE UPDATE ON tasks FOR EACH STATEMENT EXECUTE FUNCTION hold_cancel()`)
	waits := func(query string) bool {
		return f.count(t, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database()
			AND wait_event_type = 'Lock' AND query LIKE '-- name: ' || $1 || ' %'`, query) > 0
	}
	cancel(jobs.ErrCancelled)
	eventually(t, "the cancel to wait", func() bool { return waits("CancelRetriedTasks") })

	press, err := f.lib.Rematch(ctx, theirs, f.admin(t).UserID, false)
	if err != nil {
		t.Fatal(err)
	}
	pressed := func() bool {
		return f.count(t, `SELECT count(*) FROM tasks WHERE id = $1 AND state = 'succeeded'`, press.ID) == 1
	}
	// It has asked for the run's search: done, or waiting for the cancel.
	eventually(t, "the press to reach the run's search", func() bool { return pressed() || waits("HurryTask") })
	if err := gate.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if r := <-done; !errors.Is(r.err, context.Canceled) {
		t.Fatalf("%+v %v", r.out, r.err)
	}
	eventually(t, "the press to be done", pressed)
	if n := f.count(t, liveSearches+` AND payload->>'work_id' = $1 AND limit_key = $2`, theirs.String(), "source:"+upSource); n != 1 {
		t.Errorf("%d searches for what the person asked for", n)
	}
	if n := f.count(t, liveSearches+` AND payload->>'work_id' = $1`, f.numbered(t, 2).String()); n != 0 {
		t.Errorf("%d of the run's own searches were kept", n)
	}
}

// TestRetryTakesOver: the searches a run left behind, as at a server stop,
// are the next run's to report on and to cancel.
func TestRetryTakesOver(t *testing.T) {
	t.Parallel()
	f, _ := newOutage(t)
	ctx := context.Background()
	failedWorks(t, f, 4, upSource, downSource)
	if err := f.q.SetPaused(library.KindMatchSource, true); err != nil {
		t.Fatal(err)
	}
	first, stop := context.WithCancel(ctx)
	done := startRetry(first, f, "")
	eventually(t, "the searches to be queued", func() bool { return f.count(t, liveSearches) == 4 })
	stop()
	<-done

	// A run for one source takes that source's only.
	second, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var once sync.Once
	var waiting []library.RetrySource
	looked := make(chan struct{})
	ended := make(chan retryRun, 1)
	go func() {
		out, n, err := f.lib.RetryFailed(second, upSource, 20*time.Millisecond, jobs.ErrCancelled, func(now []library.RetrySource) {
			once.Do(func() { waiting = now; close(looked) })
		})
		ended <- retryRun{out, n, err}
	}()
	<-looked
	if got := bySource(t, waiting, upSource); len(waiting) != 1 || got.Asked != 2 || got.Waiting != 2 || f.count(t, liveSearches) != 4 {
		t.Errorf("taken over: %+v", waiting)
	}
	cancel(jobs.ErrCancelled)
	if r := <-ended; r.waiting != 0 {
		t.Errorf("%d left to others", r.waiting)
	}
	if up, down := f.count(t, liveSearches+` AND limit_key = $1`, "source:"+upSource),
		f.count(t, liveSearches+` AND limit_key = $1`, "source:"+downSource); up != 0 || down != 2 {
		t.Fatalf("after cancelling: %d and %d searches", up, down)
	}

	if err := f.q.SetPaused(library.KindMatchSource, false); err != nil {
		t.Fatal(err)
	}
	third := <-startRetry(ctx, f, "")
	if third.err != nil || third.waiting != 0 {
		t.Fatalf("%+v", third)
	}
	for _, id := range []string{upSource, downSource} {
		if got := bySource(t, third.out, id); got.Asked != 2 || got.NoMatch != 2 {
			t.Errorf("%s: %+v", id, got)
		}
	}
}

// TestRetryLeavesMatching: a search that is not from asking again, such as
// one of ordinary matching that waits for its next try, is not taken over.
func TestRetryLeavesMatching(t *testing.T) {
	t.Parallel()
	f, _ := newOutage(t)
	ctx := context.Background()
	failedWorks(t, f, 1, upSource)
	work := f.numbered(t, 1)
	if err := f.q.SetPaused(library.KindMatchSource, true); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.q.Enqueue(ctx, queue.NewTask{
		Kind: library.KindMatchSource, Payload: map[string]any{"work_id": work, "source_id": upSource},
		DedupeKey: "match:" + work.String() + ":" + upSource, LimitKey: "source:" + upSource,
	}); err != nil {
		t.Fatal(err)
	}
	// A run that took the search over would wait for it, which is paused.
	limited, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	r := <-startRetry(limited, f, "")
	if r.err != nil || len(r.out) != 0 || r.waiting != 1 {
		t.Errorf("%+v", r)
	}
	if n := f.count(t, liveSearches+` AND NOT payload ? 'retry'`); n != 1 {
		t.Errorf("%d searches left as they were", n)
	}
}

// TestRetryLeavesWhatWasRetriedByHand: a run's search that failed and that
// somebody retried from the task list is theirs: a later run leaves it.
func TestRetryLeavesWhatWasRetriedByHand(t *testing.T) {
	t.Parallel()
	f, _ := newOutage(t)
	ctx := context.Background()
	failedWorks(t, f, 1, upSource)
	if err := f.q.SetPaused(library.KindMatchSource, true); err != nil {
		t.Fatal(err)
	}
	first, stop := context.WithCancel(ctx)
	done := startRetry(first, f, "")
	eventually(t, "the search to be queued", func() bool { return f.count(t, liveSearches) == 1 })
	stop()
	<-done
	id := uuid.MustParse(f.one(t, `SELECT id::text FROM tasks WHERE kind = 'match.source'`))
	f.exec(t, `UPDATE tasks SET state = 'failed', finished_at = now() WHERE id = $1`, id)
	if _, err := f.q.Retry(ctx, id); err != nil {
		t.Fatal(err)
	}
	limited, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	r := <-startRetry(limited, f, "")
	if r.err != nil || len(r.out) != 0 || r.waiting != 1 {
		t.Errorf("%+v", r)
	}
	if n := f.count(t, liveSearches+` AND NOT payload ? 'retry'`); n != 1 {
		t.Errorf("%d searches left to whoever retried it", n)
	}
}

// TestRetryOneSource: asked about one source, a run leaves the others alone,
// also those that are on.
func TestRetryOneSource(t *testing.T) {
	t.Parallel()
	f, o := newOutage(t)
	failedWorks(t, f, 4, upSource, downSource)
	r := <-startRetry(context.Background(), f, upSource)
	if got := bySource(t, r.out, upSource); r.err != nil || len(r.out) != 1 || got.Asked != 2 {
		t.Errorf("%+v %v", r.out, r.err)
	}
	if n := f.count(t, failedAt, downSource); n != 2 || len(o.searches("2001")) != 0 {
		t.Errorf("the other source was asked: %d still failed there", n)
	}
}

// TestRetrySourceTurnedOff: searches whose source is turned off while they
// wait have asked nothing: skipped, not failed.
func TestRetrySourceTurnedOff(t *testing.T) {
	t.Parallel()
	f, o := newOutage(t)
	ctx := context.Background()
	failedWorks(t, f, 2, upSource)
	if err := f.q.SetPaused(library.KindMatchSource, true); err != nil {
		t.Fatal(err)
	}
	done := startRetry(ctx, f, upSource)
	eventually(t, "the searches to be queued", func() bool { return f.count(t, liveSearches) == 2 })
	if _, err := f.host.SetSourceEnabled(ctx, upSource, false); err != nil {
		t.Fatal(err)
	}
	if err := f.q.SetPaused(library.KindMatchSource, false); err != nil {
		t.Fatal(err)
	}
	r := <-done
	if got := bySource(t, r.out, upSource); r.err != nil || got.Skipped != 2 || got.Failed != 0 {
		t.Errorf("%+v %v", got, r.err)
	}
	if len(o.searches("1001")) != 0 {
		t.Error("a source that is off was searched")
	}
}

// TestRetryDeletedWork: a work deleted while it waits didn't fail.
func TestRetryDeletedWork(t *testing.T) {
	t.Parallel()
	f, _ := newOutage(t)
	failedWorks(t, f, 2, upSource)
	if err := f.q.SetPaused(library.KindMatchSource, true); err != nil {
		t.Fatal(err)
	}
	done := startRetry(context.Background(), f, upSource)
	eventually(t, "the searches to be queued", func() bool { return f.count(t, liveSearches) == 2 })
	f.exec(t, `DELETE FROM works WHERE id = $1`, f.numbered(t, 1))
	if err := f.q.SetPaused(library.KindMatchSource, false); err != nil {
		t.Fatal(err)
	}
	r := <-done
	if got := bySource(t, r.out, upSource); r.err != nil || got.Failed != 0 || got.Skipped != 1 {
		t.Errorf("%+v %v", got, r.err)
	}
}

// TestRetryCutOff: a run that ends while it is looking at its searches still
// says what it knew, and ends with the context's error.
func TestRetryCutOff(t *testing.T) {
	t.Parallel()
	f, _ := newOutage(t)
	failedWorks(t, f, 2, upSource)
	if err := f.q.SetPaused(library.KindMatchSource, true); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// From the first report on, the next look waits for the lock.
	locked := make(chan pgx.Tx, 1)
	var once sync.Once
	done := make(chan retryRun, 1)
	go func() {
		out, waiting, err := f.lib.RetryFailed(ctx, upSource, 20*time.Millisecond, jobs.ErrCancelled, func([]library.RetrySource) {
			once.Do(func() {
				tx, err := f.st.Pool.Begin(context.Background())
				if err == nil {
					_, err = tx.Exec(context.Background(), `LOCK TABLE tasks IN ACCESS EXCLUSIVE MODE`)
				}
				if err != nil {
					t.Error(err)
				}
				locked <- tx
			})
		})
		done <- retryRun{out, waiting, err}
	}()
	tx := <-locked
	defer func() { _ = tx.Rollback(context.Background()) }()
	eventually(t, "the look to wait", func() bool {
		return f.count(t, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database()
			AND wait_event_type = 'Lock' AND query LIKE '-- name: RetriedTasks %'`) > 0
	})
	cancel()
	r := <-done
	if got := bySource(t, r.out, upSource); !errors.Is(r.err, context.Canceled) || got.Asked != 2 {
		t.Errorf("%+v %v", got, r.err)
	}
}

// TestRetryJob: run as a job, cancelling drops what hasn't started, and the
// run says what was done per source.
func TestRetryJob(t *testing.T) {
	t.Parallel()
	f, _ := newOutage(t, downSource)
	ctx := context.Background()
	failedWorks(t, f, 60, upSource, downSource)
	m := jobs.NewManager(f.st, events.NewHub(), nil, nil)
	m.Register(f.lib.RetryFailedJob(20 * time.Millisecond))
	runCtx, stop := context.WithCancel(ctx)
	if err := m.Start(runCtx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stop(); m.Wait() })
	const id = "works.rematch-failed"
	v, err := m.Get(ctx, id)
	if err != nil || !strings.HasSuffix(v.Description, "To ask again now: 30 at Example Comics (fake:1001), 30 at Beispiel Comics (fake:2001).") {
		t.Fatalf("%q %v", v.Description, err)
	}

	if err := f.q.SetPaused(library.KindMatchSource, true); err != nil {
		t.Fatal(err)
	}
	run, err := m.RunNow(ctx, id, nil, "admin")
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the searches to be queued", func() bool { return f.count(t, liveSearches) == 60 })
	if _, err := m.Cancel(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the searches to be dropped", func() bool { return f.count(t, liveSearches) == 0 })

	if err := f.q.SetPaused(library.KindMatchSource, false); err != nil {
		t.Fatal(err)
	}
	finished := func() bool {
		got, err := m.GetRun(ctx, run.ID)
		return err == nil && got.Status != jobs.StatusRunning
	}
	// The run is recorded a moment before the job is free again.
	eventually(t, "the job to be free", func() bool {
		next, err := m.RunNow(ctx, id, nil, "admin")
		var busy *jobs.AlreadyRunningError
		if errors.As(err, &busy) {
			return false
		}
		if err != nil {
			t.Fatal(err)
		}
		run = next
		return true
	})
	eventually(t, "the run", finished)
	got, err := m.GetRun(ctx, run.ID)
	if err != nil || got.Status != jobs.StatusSucceeded {
		t.Fatalf("%+v %v", got, err)
	}
	for _, want := range []string{"30 no match", "1 source(s) keep failing: 30 works wait until they answer."} {
		if !strings.Contains(got.Message, want) {
			t.Errorf("message %q lacks %q", got.Message, want)
		}
	}
	for _, want := range []string{"Example Comics (fake:1001): asked 30 again", "Beispiel Comics (fake:2001): keeps failing; 30 works wait and are asked when it answers again"} {
		if !strings.Contains(string(got.Notes), want) {
			t.Errorf("notes %s lack %q", got.Notes, want)
		}
	}
}
