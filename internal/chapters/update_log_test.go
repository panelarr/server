// SPDX-License-Identifier: GPL-3.0-or-later

package chapters_test

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/panelarr/server/internal/chapters"
	"github.com/panelarr/server/internal/events"
	"github.com/panelarr/server/internal/queue"
	"github.com/panelarr/server/internal/store/db"
	"github.com/panelarr/server/internal/store/storetest"
)

// lockedBuffer collects log lines written from the queue's goroutines.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// A failed chapter check names its series and source in the "task failed"
// line. A task queued before the payload had a source ID leaves it out.
func TestFailedUpdateLogsSeriesAndSource(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := storetest.New(t)
	hub := events.NewHub()
	var logs lockedBuffer
	q := queue.New(st, hub, nil, nil, slog.New(slog.NewTextHandler(&logs, nil)))
	q.Poll = 10 * time.Millisecond
	q.Backoff = func(int32) time.Duration { return time.Millisecond }
	// No plugin host: the check panics, so the task fails once its attempts run out.
	svc := chapters.NewService(st, nil, q, nil, hub, nil)

	for _, s := range []string{
		`INSERT INTO plugins (id, url) VALUES ('p', 'http://plugin.example')`,
		`INSERT INTO sources (id, plugin_id, source_id, name) VALUES ('p:1', 'p', '1', 'One')`,
		`INSERT INTO works (meta_entry_id, title, sort_title) VALUES ('e1', 'W', 'w')`,
		`INSERT INTO source_series (work_id, source_id, key, title, state, origin)
		 SELECT id, 'p:1', '/s/1', 'W', 'attached', 'manual' FROM works`,
	} {
		if _, err := st.Pool.Exec(ctx, s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	var seriesID uuid.UUID
	if err := st.Pool.QueryRow(ctx, `SELECT id FROM source_series`).Scan(&seriesID); err != nil {
		t.Fatal(err)
	}
	se, err := st.GetSourceSeries(ctx, seriesID)
	if err != nil {
		t.Fatal(err)
	}
	task, err := svc.QueueUpdate(ctx, se, uuid.Nil, 0, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	// Queued the way tasks were before the payload carried a source ID.
	legacy, _, err := q.Enqueue(ctx, queue.NewTask{Kind: "update.series", Payload: map[string]any{"series_id": seriesID}})
	if err != nil {
		t.Fatal(err)
	}

	ctx2, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = q.Run(ctx2)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	deadline := time.Now().Add(10 * time.Second)
	for _, id := range []uuid.UUID{task.ID, legacy.ID} {
		var got db.Task
		for {
			got, err = st.GetTask(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if got.State == queue.StateFailed || time.Now().After(deadline) {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if got.State != queue.StateFailed {
			t.Fatalf("task %s state %s (%s), want failed", id, got.State, got.LastError)
		}
	}

	// The lines are written after the outcomes are stored, so wait for them.
	var line, legacyLine string
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end) && (line == "" || legacyLine == ""); time.Sleep(10 * time.Millisecond) {
		line = taskFailedLine(logs.String(), task.ID)
		legacyLine = taskFailedLine(logs.String(), legacy.ID)
	}
	if line == "" || legacyLine == "" {
		t.Fatalf("missing task failed lines in:\n%s", logs.String())
	}
	for _, want := range []string{"kind=update.series", "series_id=" + seriesID.String(), "source_id=p:1"} {
		if !strings.Contains(line, want) {
			t.Fatalf("%q missing from %s", want, line)
		}
	}
	if !strings.Contains(legacyLine, "series_id="+seriesID.String()) {
		t.Fatalf("series_id missing from %s", legacyLine)
	}
	if strings.Contains(legacyLine, "source_id=") {
		t.Fatalf("empty source_id logged: %s", legacyLine)
	}
}

// taskFailedLine returns the "task failed" line for a task, or "" if none is logged yet.
func taskFailedLine(logs string, id uuid.UUID) string {
	for _, l := range strings.Split(logs, "\n") {
		if strings.Contains(l, "task failed") && strings.Contains(l, "task="+id.String()) {
			return l
		}
	}
	return ""
}
