// SPDX-License-Identifier: GPL-3.0-or-later

package library_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"

	"github.com/panelarr/server/internal/chapters"
	"github.com/panelarr/server/internal/downloads"
	"github.com/panelarr/server/internal/events"
	"github.com/panelarr/server/internal/library"
	"github.com/panelarr/server/internal/queue"
	"github.com/panelarr/server/internal/store/db"
)

func withChapters(f *fixture) *chapters.Service {
	chs := chapters.NewService(f.st, f.host, f.q, nil, events.NewHub(), nil)
	f.lib.SetChapterHooks(chs)
	return chs
}

func tasks(t *testing.T, f *fixture) []db.Task {
	t.Helper()
	ts, err := f.st.ListTasks(context.Background(), db.ListTasksParams{Lim: 5000})
	if err != nil {
		t.Fatal(err)
	}
	return ts
}

// next returns the tasks the queue would claim first.
func next(t *testing.T, f *fixture, n int32) []db.Task {
	t.Helper()
	ctx := context.Background()
	var out []db.Task
	err := f.st.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		var err error
		out, err = q.ClaimCandidates(ctx, db.ClaimCandidatesParams{
			Kinds: []string{library.KindMatchWork, library.KindMatchSource, chapters.KindUpdateSeries, downloads.KindDownload},
			Lim:   n,
		})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestBulkAddsWait: what a person does goes ahead of the matching and the
// first checks of a large import, however long those have waited.
func TestBulkAddsWait(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	chs := withChapters(f)
	ctx := context.Background()
	f.q.Register(downloads.KindDownload, queue.Kind{Handler: func(context.Context, *queue.Task) (any, error) { return nil, nil }})
	// Nothing runs: the tasks stay queued, in the order they'd be claimed.
	for _, k := range []string{library.KindMatchWork, library.KindMatchSource, chapters.KindUpdateSeries, downloads.KindDownload} {
		if err := f.q.SetPaused(k, true); err != nil {
			t.Fatal(err)
		}
	}

	const bulk = 1000
	var first uuid.UUID
	for i := range bulk {
		id := fmt.Sprintf("b%d", i)
		f.meta.AddEntry(entry(id, fmt.Sprintf("Bulk Work %d", i), metadatav1.ContentRating_CONTENT_RATING_SAFE, "A. Author"))
		added, err := f.lib.AddWith(ctx, f.user, id, nil, library.AddOptions{Bulk: true})
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = added.Work.ID
		}
	}
	if got, err := f.lib.AttachImported(ctx, f.user, first, "fake:1001", "/series/1", f.lib.QueuedSeries); err != nil || got != library.ImportAttached {
		t.Fatalf("attach: %q %v", got, err)
	}

	added, err := f.lib.Add(ctx, f.user, "e1", nil)
	if err != nil {
		t.Fatal(err)
	}
	// A download, queued as the download service does: normal priority.
	dl, _, err := f.q.Enqueue(ctx, queue.NewTask{Kind: downloads.KindDownload, DedupeKey: "download:test"})
	if err != nil {
		t.Fatal(err)
	}
	if n := len(tasks(t, f)); n != bulk+3 {
		t.Fatalf("%d tasks", n)
	}
	got := next(t, f, 3)
	if got[0].DedupeKey != "match:"+added.Work.ID.String() || got[1].ID != dl.ID || got[2].Kind != chapters.KindUpdateSeries {
		t.Fatalf("claimed first: %s %s, %s %s, %s", got[0].Kind, got[0].DedupeKey, got[1].Kind, got[1].DedupeKey, got[2].Kind)
	}

	// The scheduled check of everything followed doesn't move a waiting
	// first check up to downloads.
	check := got[2]
	if _, err := chs.ScheduleAll(ctx, time.Hour); err != nil {
		t.Fatal(err)
	}
	if after, err := f.st.GetTask(ctx, check.ID); err != nil || after.Priority != check.Priority || after.Priority >= 0 {
		t.Fatalf("after the schedule: %v, priority %d", err, after.Priority)
	}

	// Asking for one work brings it forward: its check, and matching it
	// again.
	if _, err := chs.Refresh(ctx, first, f.user.UserID); err != nil {
		t.Fatal(err)
	}
	if got := next(t, f, 1); got[0].ID != check.ID {
		t.Fatalf("after a refresh: %s %s", got[0].Kind, got[0].DedupeKey)
	}
	rematch, err := f.lib.Rematch(ctx, first, f.user.UserID, false)
	if err != nil {
		t.Fatal(err)
	}
	// It now has a person's priority and has waited longest among those, so
	// only the check just asked for is ahead of it.
	got = next(t, f, 4)
	if got[1].ID != rematch.ID || got[2].DedupeKey != "match:"+added.Work.ID.String() || got[3].ID != dl.ID {
		t.Fatalf("after a rematch: %s %s, %s %s, %s %s", got[1].Kind, got[1].DedupeKey, got[2].Kind, got[2].DedupeKey, got[3].Kind, got[3].DedupeKey)
	}
}

// TestBulkPriorityFollowsMatching: the source searches and the first check
// after a match keep to the side the work was added on.
func TestBulkPriorityFollowsMatching(t *testing.T) {
	t.Parallel()
	for name, bulk := range map[string]bool{"a person's add": false, "an import": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			withChapters(f)
			added, err := f.lib.AddWith(context.Background(), f.user, "e1", nil, library.AddOptions{Bulk: bulk})
			if err != nil {
				t.Fatal(err)
			}
			waitMatched(t, f, added.Work.ID)
			kinds := map[string]int{}
			for _, task := range tasks(t, f) {
				kinds[task.Kind]++
				if (task.Priority < 0) != bulk || task.Priority == 0 {
					t.Errorf("%s: priority %d", task.Kind, task.Priority)
				}
			}
			if kinds[library.KindMatchWork] == 0 || kinds[library.KindMatchSource] == 0 || kinds[chapters.KindUpdateSeries] == 0 {
				t.Fatalf("tasks: %v", kinds)
			}
		})
	}
}
