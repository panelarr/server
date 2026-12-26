// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	metav1 "github.com/panelarr/meta/gen/panelarr/meta/v1"
	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"
	sourcev1 "github.com/panelarr/source-api/gen/panelarr/source/v1"
	"github.com/panelarr/source-api/sdk/plugin"
	"github.com/panelarr/source-api/sdk/plugintest"

	"github.com/panelarr/server/internal/api/apigen"
	"github.com/panelarr/server/internal/chapters"
	"github.com/panelarr/server/internal/importer"
	"github.com/panelarr/server/internal/importer/mihonbackup/backuptest"
	"github.com/panelarr/server/internal/library"
	"github.com/panelarr/server/internal/queue"
	"github.com/panelarr/server/internal/store/db"
)

// hold keeps tasks of these kinds queued, as downloads ahead of them would.
func hold(t *testing.T, h *harness, held bool, kinds ...string) {
	t.Helper()
	for _, k := range kinds {
		if err := h.queue.SetPaused(k, held); err != nil {
			t.Fatal(err)
		}
	}
}

// appliedBackup imports these series and returns the finished import.
func appliedBackup(t *testing.T, f importFixture, series ...backuptest.Series) uuid.UUID {
	t.Helper()
	backup := backuptest.Backup{Series: series}
	imp := waitImport(t, f.user, f.user.uploadImport(backup.File(), 202).Id)
	applyAndWait(t, f.user, imp.Id)
	return imp.Id
}

// readChapter is a series with one chapter read.
func readChapter(source int64, url, title string, number float32) backuptest.Series {
	return backuptest.Series{
		SourceID: source, URL: url, Title: title, Author: "A. Author",
		Chapters: []backuptest.Chapter{{URL: url + "/c", Number: number, Read: true}},
	}
}

func exec(t *testing.T, h *harness, sql string, args ...any) {
	t.Helper()
	if _, err := h.st.Pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

// retryPending runs the import's next look at its waiting chapters now.
func retryPending(t *testing.T, h *harness) {
	t.Helper()
	ctx := context.Background()
	var id uuid.UUID
	var attempts int32
	if err := h.st.Pool.QueryRow(ctx, `UPDATE tasks SET run_after = now() WHERE kind = $1 AND state = 'queued' RETURNING id, attempts`,
		importer.KindPending).Scan(&id, &attempts); err != nil {
		t.Fatalf("no look at waiting chapters is queued: %v", err)
	}
	waitFor(t, "waiting chapters to be looked at", func() bool {
		task, err := h.st.GetTask(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return task.Attempts > attempts && task.State != queue.StateRunning
	})
}

// waitingFor is an import's first item: its waiting chapters and deadline.
func waitingFor(t *testing.T, h *harness, imp uuid.UUID) (pending int32, until *time.Time) {
	t.Helper()
	if err := h.st.Pool.QueryRow(context.Background(), `SELECT pending, pending_until FROM import_items WHERE import_id = $1 AND idx = 0`,
		imp).Scan(&pending, &until); err != nil {
		t.Fatal(err)
	}
	return pending, until
}

// aDayLater moves every deadline more than PendingFor into the past.
func aDayLater(t *testing.T, h *harness) {
	t.Helper()
	exec(t, h, `UPDATE import_items SET pending_until = pending_until - interval '25 hours'`)
}

// TestImportReadingOutwaitsDownloads: reading of a backup isn't given up
// while the work's matching or first check still waits for its turn,
// however long that takes, and is placed once the check ran.
func TestImportReadingOutwaitsDownloads(t *testing.T) {
	t.Parallel()
	f := newImportFixture(t, true)
	hold(t, f.h, true, library.KindMatchWork, chapters.KindUpdateSeries)
	imp := appliedBackup(t, f, readChapter(1001, "/series/1", "The Lantern Keeper", 1))
	// A look leaves a series alone while its work waits its turn: it ends
	// although someone else holds the series' row.
	tx, err := f.h.st.Pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background()) //nolint:errcheck // ends the lock
	if _, err := tx.Exec(context.Background(), `SELECT FROM import_items WHERE import_id = $1 FOR UPDATE`, imp); err != nil {
		t.Fatal(err)
	}
	retryPending(t, f.h)
	if err := tx.Rollback(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Days of waiting: a deadline would be long past, and more looks were
	// taken than a task usually gets.
	for range 2 {
		aDayLater(t, f.h)
		exec(t, f.h, `UPDATE tasks SET attempts = attempts + 50 WHERE kind = $1`, importer.KindPending)
		retryPending(t, f.h)
		if pending, until := waitingFor(t, f.h, imp); pending != 1 || until != nil {
			t.Fatalf("while the check waits: %d pending until %v", pending, until)
		}
	}
	hold(t, f.h, false, library.KindMatchWork, chapters.KindUpdateSeries)
	waitFor(t, "the chapter to be placed", func() bool {
		pending, _ := waitingFor(t, f.h, imp)
		return pending == 0
	})
	if it := importItems(t, f.user, imp, "")[0]; it.Placed != 1 || it.Unplaced != 0 {
		t.Fatalf("item %+v", it)
	}
}

// TestImportReadingWaitEnds: however a work's matching and first check end,
// the reading that still waits is given up PendingFor after that.
func TestImportReadingWaitEnds(t *testing.T) {
	t.Parallel()
	const noSource = "Untitled Hollow Work"
	for name, c := range map[string]struct {
		series backuptest.Series
		end    func(*testing.T, importFixture)
	}{
		"the check ran": {series: readChapter(1001, "/series/1", "The Lantern Keeper", 500)},
		"no source":     {series: readChapter(9999, "/x/9", noSource, 1)},
		"failed for good": {series: readChapter(1001, "/series/1", "The Lantern Keeper", 500), end: func(t *testing.T, f importFixture) {
			exec(t, f.h, `UPDATE tasks SET state = 'failed', finished_at = now() WHERE kind = ANY($1)`,
				[]string{library.KindMatchWork, chapters.KindUpdateSeries})
			// A later check of the series, which was never listed, is
			// still queued: it isn't the first one.
			call[apigen.RefreshQueued](f.user, http.MethodPost, "/api/v1/works/"+workOf(t, f.h, "e1")+"/refresh", nil, 202)
		}},
		"cancelled": {series: readChapter(1001, "/series/1", "The Lantern Keeper", 500), end: func(t *testing.T, f importFixture) {
			ts, err := f.h.st.ListTasks(context.Background(), db.ListTasksParams{Lim: 100})
			if err != nil {
				t.Fatal(err)
			}
			for _, task := range ts {
				if task.Kind == library.KindMatchWork || task.Kind == chapters.KindUpdateSeries {
					if _, err := f.h.queue.Cancel(context.Background(), task.ID); err != nil {
						t.Fatal(err)
					}
				}
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newImportFixture(t, true)
			addWork(f, "e9", noSource)
			hold(t, f.h, true, library.KindMatchWork, chapters.KindUpdateSeries)
			imp := appliedBackup(t, f, c.series)
			if pending, until := waitingFor(t, f.h, imp); pending != 1 || until != nil {
				t.Fatalf("after the apply: %d pending until %v", pending, until)
			}
			if c.end != nil {
				c.end(t, f)
			} else {
				hold(t, f.h, false, library.KindMatchWork, chapters.KindUpdateSeries)
				waitFor(t, "matching and checks to end", func() bool {
					var n int
					if err := f.h.st.Pool.QueryRow(context.Background(), `SELECT count(*) FROM tasks WHERE kind = ANY($1) AND state IN ('queued', 'running')`,
						[]string{library.KindMatchWork, library.KindMatchSource, chapters.KindUpdateSeries}).Scan(&n); err != nil {
						t.Fatal(err)
					}
					return n == 0
				})
			}
			retryPending(t, f.h)
			pending, until := waitingFor(t, f.h, imp)
			if pending != 1 || until == nil || time.Until(*until) < importer.PendingFor-time.Minute || time.Until(*until) > importer.PendingFor {
				t.Fatalf("after the end: %d pending until %v", pending, until)
			}
			aDayLater(t, f.h)
			retryPending(t, f.h)
			it := importItems(t, f.user, imp, "")[0]
			if it.Pending != 0 || it.Unplaced != 1 || it.Message == nil || !strings.Contains(*it.Message, "couldn't be placed") {
				t.Fatalf("given up: %+v", it)
			}
		})
	}
}

// addWork adds a catalogue entry no source has.
func addWork(f importFixture, id, title string) {
	f.meta.AddEntry(&metav1.Entry{
		Id: id, Title: title, ContentRating: metadatav1.ContentRating_CONTENT_RATING_SAFE,
		Type:    metadatav1.EntryType_ENTRY_TYPE_MANGA,
		Titles:  []*metadatav1.Title{{Text: title, Language: "en", IsPrimary: true}},
		Credits: []*metadatav1.Credit{{Person: &metadatav1.Person{Name: "A. Author"}, Role: metadatav1.PersonRole_PERSON_ROLE_AUTHOR}},
	})
}

// priorities are the priorities of a work's queued matching and checks.
func priorities(t *testing.T, h *harness, workID string) map[string]int32 {
	t.Helper()
	rows, err := h.st.Pool.Query(context.Background(), `SELECT kind, priority FROM tasks WHERE state IN ('queued', 'running') AND (
		payload->>'work_id' = $1 OR payload->>'series_id' IN (SELECT id::text FROM source_series WHERE work_id::text = $1))`, workID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]int32{}
	for rows.Next() {
		var kind string
		var p int32
		if err := rows.Scan(&kind, &p); err != nil {
			t.Fatal(err)
		}
		out[kind] = p
	}
	return out
}

func taskCount(t *testing.T, h *harness) (n int) {
	t.Helper()
	if err := h.st.Pool.QueryRow(context.Background(), `SELECT count(*) FROM tasks WHERE kind = ANY($1)`,
		[]string{library.KindMatchWork, library.KindMatchSource, chapters.KindUpdateSeries}).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestAskingBringsImportedWorkForward: asking for a work's check, or adding
// it by hand, raises what that work still waits for, and nothing else, for
// a user who may not manage matches.
func TestAskingBringsImportedWorkForward(t *testing.T) {
	t.Parallel()
	f := newImportFixture(t, true)
	addWork(f, "e9", "Untitled Hollow Work")
	hold(t, f.h, true, library.KindMatchWork, library.KindMatchSource, chapters.KindUpdateSeries)
	appliedBackup(t, f,
		backuptest.Series{SourceID: 9999, URL: "/x/4", Title: "Paper Cranes", Author: "A. Author"},
		backuptest.Series{SourceID: 9999, URL: "/x/9", Title: "Untitled Hollow Work", Author: "A. Author"},
		backuptest.Series{SourceID: 1001, URL: "/series/1", Title: "The Lantern Keeper", Author: "A. Author"},
	)
	asked, added, other := workOf(t, f.h, "e3"), workOf(t, f.h, "e9"), workOf(t, f.h, "e1")
	before := taskCount(t, f.h)
	waiting := func(work, kind string) int32 {
		t.Helper()
		p, ok := priorities(t, f.h, work)[kind]
		if !ok {
			t.Fatalf("no %s waiting: %v", kind, priorities(t, f.h, work))
		}
		return p
	}
	if waiting(asked, library.KindMatchWork) != -6 || waiting(added, library.KindMatchWork) != -6 || waiting(other, chapters.KindUpdateSeries) != -5 {
		t.Fatal("imported works aren't waiting behind downloads")
	}

	// Matching that sits out a retry's wait starts when asked for; the other
	// work's goes on waiting.
	exec(t, f.h, `UPDATE tasks SET run_after = now() + interval '1 hour' WHERE kind = $1`, library.KindMatchWork)
	delayed := func(work string) (d bool) {
		t.Helper()
		if err := f.h.st.Pool.QueryRow(context.Background(), `SELECT run_after > now() FROM tasks
			WHERE kind = $1 AND payload->>'work_id' = $2`, library.KindMatchWork, work).Scan(&d); err != nil {
			t.Fatal(err)
		}
		return d
	}

	r := call[apigen.RefreshQueued](f.user, http.MethodPost, "/api/v1/works/"+asked+"/refresh", nil, 202)
	if delayed(asked) || !delayed(added) {
		t.Fatalf("after asking, still delayed: asked %v, another %v", delayed(asked), delayed(added))
	}
	if r.Queued != 0 || r.Matching == nil || !*r.Matching {
		t.Fatalf("answer %+v", r)
	}
	if p := waiting(asked, library.KindMatchWork); p != 10 {
		t.Fatalf("after asking: %d", p)
	}
	if p := waiting(added, library.KindMatchWork); p != -6 {
		t.Fatalf("another work after asking: %d", p)
	}

	call[apigen.Work](f.user, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "e9"}, 200)
	if p := waiting(added, library.KindMatchWork); p != 10 {
		t.Fatalf("after adding by hand: %d", p)
	}

	// Checking everything is not asking for one work.
	call[apigen.RefreshQueued](f.user, http.MethodPost, "/api/v1/me/updates/refresh", nil, 202)
	if p := waiting(other, library.KindMatchWork); p != -6 {
		t.Fatalf("matching after checking everything: %d", p)
	}

	// Someone who may not use the only source of a work doesn't see it, and
	// can't move it.
	exec(t, f.h, `UPDATE tasks SET priority = -5 WHERE kind = $1`, chapters.KindUpdateSeries)
	limited, _ := f.h.createUser(f.admin, "limited", map[string]any{"all_sources": false, "allowed_sources": []string{}})
	call[apigen.Problem](limited, http.MethodPost, "/api/v1/works/"+other+"/refresh", nil, 404)
	limited.do(http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "e1"})
	if p := waiting(other, chapters.KindUpdateSeries); p != -5 {
		t.Fatalf("check of a work the user can't see: %d", p)
	}
	call[apigen.Work](f.user, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "e1"}, 200)
	if waiting(other, chapters.KindUpdateSeries) != 15 || waiting(other, library.KindMatchWork) != 10 {
		t.Fatalf("after adding by hand: %v", priorities(t, f.h, other))
	}
	if n := taskCount(t, f.h); n != before {
		t.Fatalf("%d tasks, %d before: asking queued new matching", n, before)
	}
}

// gatedSearch blocks searches until release is closed.
type gatedSearch struct {
	*plugintest.Fake
	entered, release chan struct{}
}

func (g gatedSearch) Search(ctx context.Context, r *sourcev1.SearchRequest) (*sourcev1.SearchResponse, error) {
	select {
	case g.entered <- struct{}{}:
	default:
	}
	select {
	case <-g.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return g.Fake.Search(ctx, r)
}

// TestAskingDuringASearch: a search already running when the work is asked
// for queues the first check at a person's priority.
func TestAskingDuringASearch(t *testing.T) {
	t.Parallel()
	entered, release := make(chan struct{}, 1), make(chan struct{})
	f := newImportFixture(t, true, func(fk *plugintest.Fake) plugin.Plugin { return gatedSearch{fk, entered, release} })
	hold(t, f.h, true, chapters.KindUpdateSeries)
	appliedBackup(t, f, backuptest.Series{SourceID: 9999, URL: "/x/1", Title: "The Lantern Keeper", Author: "A. Author"})
	work := workOf(t, f.h, "e1")
	select {
	case <-entered:
	case <-time.After(20 * time.Second):
		t.Fatal("no search")
	}
	call[apigen.RefreshQueued](f.user, http.MethodPost, "/api/v1/works/"+work+"/refresh", nil, 202)
	close(release)
	waitFor(t, "the first check to be queued", func() bool {
		_, ok := priorities(t, f.h, work)[chapters.KindUpdateSeries]
		return ok
	})
	if p := priorities(t, f.h, work)[chapters.KindUpdateSeries]; p != 15 {
		t.Fatalf("first check: %d", p)
	}
}
