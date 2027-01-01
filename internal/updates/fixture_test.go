// SPDX-License-Identifier: GPL-3.0-or-later

package updates

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/panelarr/server/internal/chapters"
	"github.com/panelarr/server/internal/events"
	"github.com/panelarr/server/internal/expression"
	"github.com/panelarr/server/internal/library"
	"github.com/panelarr/server/internal/limits"
	"github.com/panelarr/server/internal/queue"
	"github.com/panelarr/server/internal/store"
	"github.com/panelarr/server/internal/store/db"
	"github.com/panelarr/server/internal/store/storetest"
)

// fixture is a library of two users, and a queue whose chapter checks do what
// the test says.
type fixture struct {
	t     *testing.T
	st    *store.Store
	q     *queue.Queue
	s     *Service
	hub   *events.Hub
	alice uuid.UUID
	bob   uuid.UUID

	mu sync.Mutex
	// check is what checking a series does; it returns the new chapters.
	check func(ctx context.Context, t *queue.Task, series uuid.UUID) (int, error)
	ran   map[uuid.UUID]int
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t: t, st: storetest.New(t), hub: events.NewHub(), ran: map[uuid.UUID]int{}}
	f.newServer()
	f.alice, f.bob = f.user("alice"), f.user("bob")
	f.exec(`INSERT INTO plugins (id, url) VALUES ('p', 'x')`)
	f.exec(`INSERT INTO sources (id, plugin_id, source_id, name) VALUES ('p:1', 'p', '1', 'One'), ('p:2', 'p', '2', 'Two')`)
	return f
}

// newServer gives the fixture a queue and a service with nothing in memory, as
// after a restart.
func (f *fixture) newServer() {
	lim := limits.NewRegistry()
	for _, id := range []string{"source:p:1", "source:p:2"} {
		lim.Set(id, limits.Limit{Concurrency: 8})
	}
	f.q = queue.New(f.st, f.hub, lim, nil, nil)
	f.q.Poll, f.q.Backoff = 10*time.Millisecond, func(int32) time.Duration { return 0 }
	f.q.Register(chapters.KindUpdateSeries, queue.Kind{Concurrency: 6, MaxAttempts: chapters.UpdateAttempts, Handler: f.handle})
	f.q.Register("other", queue.Kind{Handler: func(context.Context, *queue.Task) (any, error) { return nil, nil }})
	f.s = NewService(f.st, f.q, f.hub, nil)
	lib := library.NewService(f.st, nil, nil, queue.New(f.st, nil, lim, nil, nil), lim, f.hub, nil)
	f.s.SetMatcher(func(ctx context.Context, asker, user uuid.UUID, e *expression.Expression) ([]expression.Work, error) {
		return lib.MatchesOf(ctx, asker, user, false, e)
	})
	f.s.Every, f.s.Idle, f.s.Delay = 10*time.Millisecond, 50*time.Millisecond, -1
}

func (f *fixture) handle(ctx context.Context, t *queue.Task) (any, error) {
	var p struct {
		SeriesID uuid.UUID `json:"series_id"`
	}
	if err := t.Decode(&p); err != nil {
		return nil, err
	}
	f.mu.Lock()
	check := f.check
	f.ran[p.SeriesID]++
	f.mu.Unlock()
	n := 0
	if check != nil {
		var err error
		if n, err = check(ctx, t, p.SeriesID); err != nil {
			return nil, err
		}
	}
	t.Answer(queue.Answered)
	return map[string]int{"new_chapters": n}, f.st.RecordUpdateResult(ctx, db.RecordUpdateResultParams{TaskID: uuid.NullUUID{UUID: t.ID, Valid: true}, NewChapters: int32(n)})
}

func (f *fixture) checks(series uuid.UUID) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ran[series]
}

// start runs the queue and the service; stop ends both.
func (f *fixture) start() (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	q, s := f.q, f.s
	wg.Add(2)
	go func() { defer wg.Done(); _ = q.Run(ctx) }()
	go func() { defer wg.Done(); s.Run(ctx) }()
	stop = sync.OnceFunc(func() { cancel(); wg.Wait() })
	f.t.Cleanup(stop)
	return stop
}

func (f *fixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.st.Pool.Exec(context.Background(), sql, args...); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
}

func one[T any](f *fixture, sql string, args ...any) T {
	f.t.Helper()
	rows, _ := f.st.Pool.Query(context.Background(), sql, args...)
	v, err := pgx.CollectExactlyOneRow(rows, pgx.RowTo[T])
	if err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
	return v
}

func (f *fixture) user(name string) uuid.UUID {
	return one[uuid.UUID](f, `INSERT INTO users (username, password_hash, role) VALUES ($1, 'x', 'user') RETURNING id`, name)
}

// work makes a work of these users with a series on source p:1.
func (f *fixture) work(title, status string, users ...uuid.UUID) (work, series uuid.UUID) {
	f.t.Helper()
	work = one[uuid.UUID](f, `INSERT INTO works (title, sort_title, status) VALUES ($1, lower($1), $2) RETURNING id`, title, status)
	for _, u := range users {
		f.exec(`INSERT INTO library_entries (user_id, work_id) VALUES ($1, $2)`, u, work)
	}
	return work, f.series(work, "p:1")
}

func (f *fixture) series(work uuid.UUID, source string) uuid.UUID {
	f.t.Helper()
	return one[uuid.UUID](f, `INSERT INTO source_series (work_id, source_id, key, title, state, origin)
		VALUES ($1, $2, gen_random_uuid()::text, 'S', 'attached', 'manual') RETURNING id`, work, source)
}

// reads opens a chapter of a work.
func (f *fixture) reads(user, work uuid.UUID) {
	f.t.Helper()
	ch := one[uuid.UUID](f, `INSERT INTO chapters (work_id, number) VALUES ($1, (SELECT count(*) + 1 FROM chapters WHERE work_id = $1)) RETURNING id`, work)
	f.exec(`INSERT INTO progress (user_id, chapter_id, work_id) VALUES ($1, $2, $3)`, user, ch, work)
}

func (f *fixture) everyone(kind string) db.UpdateRun {
	f.t.Helper()
	r, err := f.s.Start(context.Background(), Start{Kind: kind})
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

// own starts a run of a user, who may see all their works.
func (f *fixture) own(user uuid.UUID, kind string) db.UpdateRun {
	f.t.Helper()
	works := one[[]uuid.UUID](f, `SELECT coalesce(array_agg(work_id), '{}') FROM library_entries WHERE user_id = $1`, user)
	r, err := f.s.Start(context.Background(), Start{Kind: kind, User: user, Works: works, By: user})
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

func (f *fixture) run(id uuid.UUID) db.UpdateRun {
	f.t.Helper()
	r, err := f.st.GetUpdateRun(context.Background(), id)
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

func (f *fixture) settle() {
	f.t.Helper()
	if err := f.s.settle(context.Background()); err != nil {
		f.t.Fatal(err)
	}
}

// item is a series' line in a run: its state, new chapters and error.
func (f *fixture) item(run, series uuid.UUID) string {
	f.t.Helper()
	return one[string](f, `SELECT state || ' ' || new_chapters || ' ' || error FROM update_run_items WHERE run_id = $1 AND series_id = $2`, run, series)
}

func (f *fixture) items(run uuid.UUID) map[uuid.UUID]bool {
	f.t.Helper()
	out := map[uuid.UUID]bool{}
	for _, id := range one[[]uuid.UUID](f, `SELECT coalesce(array_agg(series_id), '{}') FROM update_run_items WHERE run_id = $1`, run) {
		out[id] = true
	}
	return out
}

// task is a series' latest check: its state, and the run it belongs to.
func (f *fixture) task(series uuid.UUID) (state string, run uuid.NullUUID) {
	f.t.Helper()
	err := f.st.Pool.QueryRow(context.Background(), `SELECT state, run_id FROM tasks WHERE dedupe_key = 'update:' || $1::uuid ORDER BY created_at DESC, id LIMIT 1`, series).Scan(&state, &run)
	if err != nil {
		f.t.Fatal(err)
	}
	return state, run
}

// ask is a person asking for one series (a work's refresh, or a first check).
func (f *fixture) ask(series uuid.UUID, priority int32, first bool) {
	f.t.Helper()
	p := map[string]any{"series_id": series, "source_id": "p:1"}
	if first {
		p["first"] = true
	}
	if _, _, err := f.q.Enqueue(context.Background(), queue.NewTask{
		Kind: chapters.KindUpdateSeries, Payload: p, DedupeKey: "update:" + series.String(), LimitKey: "source:p:1", Priority: priority, Again: true,
	}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) eventually(what string, ok func() bool) {
	f.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			f.t.Fatal("waited too long for ", what, " ", f.dump())
		}
	}
}

func (f *fixture) dump() string {
	return one[string](f, `SELECT coalesce((SELECT string_agg(r::text, E'\n') FROM update_runs r), '') || E'\n' || coalesce((SELECT string_agg(i::text, E'\n') FROM update_run_items i), '')
		|| E'\n' || coalesce((SELECT string_agg(concat_ws(' ', t.id, t.state, t.attempts, t.run_id, t.payload, t.last_error), E'\n') FROM tasks t), '')`)
}

// gate lets checks begin and then holds them until opened.
type gate struct {
	in   chan uuid.UUID
	open chan error
}

func (f *fixture) gate() *gate {
	g := &gate{in: make(chan uuid.UUID, 100), open: make(chan error)}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.check = func(ctx context.Context, _ *queue.Task, series uuid.UUID) (int, error) {
		g.in <- series
		select {
		case err := <-g.open:
			return 2, err
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	return g
}

func (g *gate) entered(t *testing.T) uuid.UUID {
	t.Helper()
	select {
	case id := <-g.in:
		return id
	case <-time.After(20 * time.Second):
		t.Fatal("no check began")
		return uuid.Nil
	}
}

var errBroken = errors.New("broken")

func wantItem(t *testing.T, what, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("%s: %q, want %q", what, got, want)
	}
}

func title(i int) string { return fmt.Sprintf("W%05d", i) }
