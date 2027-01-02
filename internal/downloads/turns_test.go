// SPDX-License-Identifier: GPL-3.0-or-later

package downloads_test

import (
	"context"
	"testing"
	"time"

	"github.com/panelarr/server/internal/downloads"
	"github.com/panelarr/server/internal/limits"
	"github.com/panelarr/server/internal/queue"
	"github.com/panelarr/server/internal/store/storetest"
)

// Downloads take turns between sources: one with a backlog that could fill
// every place leaves one to a source whose only download was queued later.
func TestDownloadsTakeTurns(t *testing.T) {
	t.Parallel()
	ctx, stop := context.WithCancel(context.Background())
	st := storetest.New(t)
	lim := limits.NewRegistry()
	lim.Set("source:backlog", limits.Limit{Concurrency: 8})
	q := queue.New(st, nil, lim, nil, nil)
	downloads.NewService(st, nil, nil, nil, q, lim, nil, t.TempDir(), nil)
	// Without a dedupe key, they end as soon as they start.
	if _, err := st.Pool.Exec(ctx, `INSERT INTO tasks (kind, limit_key, run_after)
		SELECT $1, 'source:backlog', now() - interval '1 hour' FROM generate_series(1, 100)
		UNION ALL SELECT $1, 'source:later', now() - interval '1 minute'`, downloads.KindDownload); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- q.Run(ctx) }()
	defer func() {
		stop()
		if err := <-ended; err != nil {
			t.Error(err)
		}
	}()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		// A task's start is the time of its claim's transaction.
		var started, first bool
		if err := st.Pool.QueryRow(ctx, `SELECT started_at IS NOT NULL, started_at IS NOT DISTINCT FROM (SELECT min(started_at) FROM tasks)
			FROM tasks WHERE limit_key = 'source:later'`).Scan(&started, &first); err != nil {
			t.Fatal(err)
		}
		if started {
			if !first {
				t.Error("the later source's download had to wait for the backlog")
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the later source's download didn't start")
		}
	}
}
