// SPDX-License-Identifier: GPL-3.0-or-later

package updates

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/panelarr/server/internal/queue"
	"github.com/panelarr/server/internal/store"
	"github.com/panelarr/server/internal/store/db"
)

// plans measures the queries made with a watched context. Before each one
// runs, it runs the same under EXPLAIN ANALYZE, undoes that, and counts the
// rows the plan's steps handled. Unlike a time, the count doesn't depend on how
// busy the machine is. What a trigger does isn't counted, nor is a query made
// with another context, as the queue's for ending a task is.
type plans struct {
	t  *testing.T
	mu sync.Mutex
	// most is the most rows one run of each query handled, statements how many
	// ran.
	most       map[string]float64
	statements int
}

type watched struct{}

func (p *plans) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (p *plans) TraceQueryStart(ctx context.Context, c *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	name, ok := strings.CutPrefix(q.SQL, "-- name: ")
	if !ok || ctx.Value(watched{}) == nil {
		return ctx
	}
	name, _, _ = strings.Cut(name, " ")
	rows, err := explain(context.WithoutCancel(ctx), c, q.SQL, q.Args)
	if err != nil {
		p.t.Errorf("explain %s: %v", name, err)
		return ctx
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.most[name] = max(p.most[name], rows)
	p.statements++
	return ctx
}

// explain runs a query and rolls it back, and returns the rows its plan handled.
func explain(ctx context.Context, c *pgx.Conn, sql string, args []any) (rows float64, err error) {
	begin, undo := "BEGIN", "ROLLBACK"
	if c.PgConn().TxStatus() == 'T' {
		begin, undo = "SAVEPOINT explained", "ROLLBACK TO SAVEPOINT explained; RELEASE SAVEPOINT explained"
	}
	if _, err := c.Exec(ctx, begin); err != nil {
		return 0, err
	}
	defer func() {
		if _, uerr := c.Exec(ctx, undo); err == nil {
			err = uerr
		}
	}()
	var raw []byte
	if err := c.QueryRow(ctx, "EXPLAIN (ANALYZE, FORMAT JSON) "+sql, args...).Scan(&raw); err != nil {
		return 0, err
	}
	var out []struct{ Plan planStep }
	if err := json.Unmarshal(raw, &out); err != nil || len(out) != 1 {
		return 0, fmt.Errorf("read the plan: %w", err)
	}
	return out[0].Plan.handled(), nil
}

type planStep struct {
	Rows    float64    `json:"Actual Rows"`
	Loops   float64    `json:"Actual Loops"`
	Filter  float64    `json:"Rows Removed by Filter"`
	Join    float64    `json:"Rows Removed by Join Filter"`
	Recheck float64    `json:"Rows Removed by Index Recheck"`
	Plans   []planStep `json:"Plans"`
}

// handled counts what a step and those below it passed on or threw away, in all
// their loops.
func (s planStep) handled() float64 {
	n := (s.Rows + s.Filter + s.Join + s.Recheck) * s.Loops
	for _, sub := range s.Plans {
		n += sub.handled()
	}
	return n
}

// TestLargeRunStatements makes, follows and cancels runs of 10,000 series, as
// TestLargeRun does, and checks the plan of every query on the way: a
// statement that stops scaling handles many times the rows of the library, not
// a few.
//
// A plan depends on PostgreSQL's statistics, so the test sets them itself. The
// worst to plan with are those from an earlier run: they know nothing of the
// one being made or cancelled, and expect one line of it.
func TestLargeRunStatements(t *testing.T) {
	if testing.Short() {
		t.Skip("large")
	}
	const series = 10000
	f := newFixture(t)
	for _, table := range []string{"tasks", "update_runs", "update_run_items"} {
		// Or it could be analysed at any moment, by chance.
		f.exec(`ALTER TABLE ` + table + ` SET (autovacuum_enabled = off)`)
	}
	largeLibrary(f)
	// An earlier run, whose checks have all ended.
	earlier := f.everyone(KindReading)
	f.exec(`UPDATE tasks SET state = 'succeeded', finished_at = now()`)
	f.settle()
	if r := f.run(earlier.ID); r.State != "finished" {
		t.Fatalf("%+v", r)
	}
	f.exec(`ANALYZE`)
	p := &plans{t: t, most: map[string]float64{}}
	cfg := f.st.Pool.Config()
	cfg.ConnConfig.Tracer = p
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	f.st = &store.Store{Pool: pool, Queries: db.New(pool)}
	f.newServer()
	ctx := context.WithValue(context.Background(), watched{}, true)

	// few runs one call of the service, which must not grow its statements
	// with the library, such as one for every series.
	few := func(what string, call func() error) {
		t.Helper()
		before := p.statements
		if err := call(); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if n := p.statements - before; n > 30 {
			t.Errorf("%s took %d statements", what, n)
		}
	}
	// bounded stops at a statement that handled too many rows. Every step of a
	// plan counts, so a good one is some multiple of the rows it is about; one
	// that reads them once for each is thousands of times. What runs for every
	// check may not grow with the library at all.
	bounded := func() {
		t.Helper()
		p.mu.Lock()
		defer p.mu.Unlock()
		for name, n := range p.most {
			limit := float64(50 * series)
			switch name {
			case "ClaimCandidates", "StartTask", "RecordUpdateResult":
				limit = 1000
			}
			if n > limit {
				t.Errorf("%s handled %.0f rows for %d series, over %.0f", name, n, series, limit)
			}
		}
		if t.Failed() {
			t.FailNow()
		}
	}
	var all, own db.UpdateRun
	few("making a run", func() (err error) {
		all, err = f.s.Start(ctx, Start{Kind: KindReading})
		return err
	})
	// Now, as one such statement here makes the rest take many minutes.
	bounded()
	works := one[[]uuid.UUID](f, `SELECT array_agg(work_id) FROM library_entries WHERE user_id = $1`, f.bob)
	few("a user's own", func() (err error) {
		own, err = f.s.Start(ctx, Start{Kind: KindFull, User: f.bob, Works: works, By: f.bob})
		return err
	})
	if c := CountsOf(all); c.Total != series {
		t.Fatalf("%+v", c)
	}

	// Some checks are done, long enough after the runs were made for the
	// statistics to know them, and somebody asks for another task.
	f.exec(`ANALYZE`)
	qctx, stop := context.WithCancel(ctx)
	defer stop()
	ended := make(chan error, 1)
	go func() { ended <- f.q.Run(qctx) }()
	task, _, err := f.q.Enqueue(ctx, queue.NewTask{Kind: "other", Payload: map[string]int{}, DedupeKey: uuid.NewString(), Priority: ownPriority + 1})
	if err != nil {
		t.Fatal(err)
	}
	f.eventually("the other task and some checks", func() bool {
		got, err := f.q.Get(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got.State == queue.StateSucceeded && one[int](f, `SELECT count(*) FROM tasks WHERE state = 'succeeded'`) >= 20
	})
	stop()
	if err := <-ended; err != nil {
		t.Fatal(err)
	}

	few("a look", func() error { return f.s.settle(ctx) })
	few("a look with nothing new", func() error { return f.s.settle(ctx) })
	few("cancelling the user's own", func() error {
		_, err := f.s.Cancel(ctx, Viewer{UserID: f.bob}, own.ID)
		return err
	})
	few("the cancel", func() error {
		_, err := f.s.Cancel(ctx, Viewer{Admin: true}, all.ID)
		return err
	})

	// A run cancelled right after it was made, which the statistics don't know.
	few("making another run", func() (err error) {
		all, err = f.s.Start(ctx, Start{Kind: KindReading})
		return err
	})
	few("cancelling it at once", func() error {
		_, err := f.s.Cancel(ctx, Viewer{Admin: true}, all.ID)
		return err
	})

	for _, name := range []string{"SelectUpdateItems", "QueueUpdateItems", "LinkUpdateItems", "SettleUpdateItems", "CountUpdateRuns", "DropRunChecks", "ClaimCandidates", "StartTask", "RecordUpdateResult"} {
		if _, ok := p.most[name]; !ok {
			t.Errorf("%s wasn't measured", name)
		}
	}
	for name, n := range p.most {
		t.Logf("%s: %.0f rows", name, n)
	}
	bounded()
}
