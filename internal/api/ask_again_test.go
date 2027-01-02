// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/panelarr/server/internal/api/apigen"
	"github.com/panelarr/server/internal/downloads"
	"github.com/panelarr/server/internal/library"
	"github.com/panelarr/server/internal/plugins"
	"github.com/panelarr/server/internal/queue"
)

// Work asked for while its last task is just ending must still be done. Each
// test holds a task where it has done all it does and isn't recorded as ended
// yet, and asks again.

// holdEnd holds the end of the tasks of a kind, those whose payload has
// source_id only when one is given. held waits until one is held.
func holdEnd(t *testing.T, h *harness, kind string, sourceID ...string) (held, open func()) {
	t.Helper()
	ctx := context.Background()
	lock, err := h.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	open = sync.OnceFunc(func() { _ = lock.Rollback(ctx) })
	t.Cleanup(open)
	if _, err := lock.Exec(ctx, "SELECT pg_advisory_xact_lock(7)"); err != nil {
		t.Fatal(err)
	}
	only := ""
	if len(sourceID) > 0 {
		only = " AND OLD.payload->>'source_id' = '" + sourceID[0] + "'"
	}
	exec(t, h, `CREATE FUNCTION hold_end() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
		PERFORM set_config('lock_timeout', '0', true); PERFORM pg_advisory_xact_lock(7); RETURN NEW; END $$`)
	exec(t, h, `CREATE TRIGGER hold_end BEFORE UPDATE ON tasks FOR EACH ROW
		WHEN (OLD.kind = '`+kind+`' AND OLD.state = 'running' AND NEW.state <> 'running'`+only+`) EXECUTE FUNCTION hold_end()`)
	held = func() {
		t.Helper()
		eventually(t, func() bool { return waitsOnLock(t, h, "FinishTask") })
	}
	return held, open
}

// waitsOnLock reports whether the query of this name waits on a lock.
func waitsOnLock(t *testing.T, h *harness, query string) bool {
	t.Helper()
	var ok bool
	if err := h.st.Pool.QueryRow(context.Background(), `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
		WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '-- name: ' || $1 || ' %')`, query).Scan(&ok); err != nil {
		t.Fatal(err)
	}
	return ok
}

// askedWhileHeld sends a request while a task is held, and returns once it is
// answered or waits for the held task to end; answer then waits for it.
func askedWhileHeld(t *testing.T, c *client, method, path string, body any) (answer func() response) {
	t.Helper()
	done := make(chan response, 1)
	go func() { done <- c.do(method, path, body) }()
	var res *response
	eventually(t, func() bool {
		select {
		case r := <-done:
			res = &r
			return true
		default:
			return waitsOnLock(t, c.h, "RunTaskAgain")
		}
	})
	return func() response {
		t.Helper()
		if res == nil {
			r := <-done
			res = &r
		}
		if res.status >= 300 {
			t.Fatalf("%s %s: %d %s", method, path, res.status, res.body)
		}
		return *res
	}
}

func hasFile(t *testing.T, h *harness, chapter uuid.UUID) bool {
	t.Helper()
	_, err := h.st.GetChapterFile(context.Background(), chapter)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal(err)
	}
	return err == nil
}

// A chapter is deleted and asked for again while the task that downloaded it
// is still ending: it is downloaded again.
func TestDownloadAskedAgainAsItEnds(t *testing.T) {
	t.Parallel()
	for name, prepare := range map[string]func(*testing.T, slotFixture){
		"the task that stored it": func(*testing.T, slotFixture) {},
		// A task queued for a chapter that was stored meanwhile.
		"a task that found it stored": func(t *testing.T, f slotFixture) {
			f.download(t, 0)
			waitQuiet(t, f.h)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newSlotFixture(t, 2)
			chapter := f.chapters[0].Id
			prepare(t, f)
			stored := hasFile(t, f.h, chapter)
			held, open := holdEnd(t, f.h, downloads.KindDownload)
			if stored {
				if _, _, err := f.h.queue.Enqueue(context.Background(), queue.NewTask{
					Kind: downloads.KindDownload, Payload: map[string]any{"chapter_id": chapter}, DedupeKey: "download:" + chapter.String(),
				}); err != nil {
					t.Fatal(err)
				}
			} else {
				f.download(t, 0)
			}
			held()
			call[struct{}](f.admin, http.MethodDelete, "/api/v1/chapters/"+chapter.String()+"/file", nil, 204)
			answer := askedWhileHeld(t, f.admin, http.MethodPost, "/api/v1/works/"+f.work+"/downloads", map[string]any{"chapter_ids": []string{chapter.String()}})
			open()
			answer()
			waitQuiet(t, f.h)
			if !hasFile(t, f.h, chapter) {
				t.Fatal("asked for again and not downloaded")
			}
		})
	}
}

// A file lands on a storage after the last batch of its move: asking for the
// move again moves it.
func TestMoveAskedAgainAsItEnds(t *testing.T) {
	t.Parallel()
	f := newSlotFixture(t, 2)
	call[apigen.StorageInfo](f.admin, http.MethodPost, "/api/v1/storages", map[string]any{"id": "first", "name": "Box", "kind": "local", "root": t.TempDir()}, 201)
	f.download(t, 0)
	waitQuiet(t, f.h)
	held, open := holdEnd(t, f.h, downloads.KindMove)
	const move = "/api/v1/storages/local/move"
	call[apigen.TaskRef](f.admin, http.MethodPost, move, map[string]string{"to": "first"}, 202)
	held()
	f.download(t, 1) // lands on the default storage, which the move leaves
	eventually(t, func() bool { return hasFile(t, f.h, f.chapters[1].Id) })
	answer := askedWhileHeld(t, f.admin, http.MethodPost, move, map[string]string{"to": "first"})
	open()
	answer()
	waitQuiet(t, f.h)
	left, err := f.h.st.CountFilesByStorage(context.Background(), "local")
	if err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Fatalf("%d files were left behind", left)
	}
}

// An install is asked for again, after an uninstall, while the first install's
// task is still ending: the package ends up installed.
func TestPackageAskedAgainAsItEnds(t *testing.T) {
	t.Parallel()
	f := newLibraryFixture(t)
	const base = "/api/v1/plugins/fake/packages/multi.comics"
	waitQuiet(t, f.h)
	held, open := holdEnd(t, f.h, plugins.KindPackage)
	call[apigen.TaskRef](f.admin, http.MethodPost, base+"/install", nil, 202)
	held()
	if p := call[apigen.Package](f.admin, http.MethodGet, base, nil, 200); !p.Installed {
		t.Fatalf("not installed yet: %+v", p)
	}
	call[apigen.TaskRef](f.admin, http.MethodDelete, base, nil, 202)
	answer := askedWhileHeld(t, f.admin, http.MethodPost, base+"/install", nil)
	open()
	answer()
	waitQuiet(t, f.h)
	if p := call[apigen.Package](f.admin, http.MethodGet, base, nil, 200); !p.Installed {
		t.Fatal("the last request was to install, and the package isn't installed")
	}
}

// Matching is asked for again after a source's answer was recorded and before
// its task ended: the source is searched again, and the work isn't left
// waiting for it.
func TestMatchAskedAgainAsASourceEnds(t *testing.T) {
	t.Parallel()
	f := newLibraryFixture(t)
	const source = "fake:1001"
	work := call[apigen.LibraryEntry](f.admin, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "e2"}, 201).Work.Id
	waitQuiet(t, f.h)
	held, open := holdEnd(t, f.h, library.KindMatchSource, source)
	match := "/api/v1/works/" + work.String() + "/match"
	call[apigen.TaskRef](f.admin, http.MethodPost, match, map[string]any{"force": true}, 202)
	held()
	second := call[apigen.TaskRef](f.admin, http.MethodPost, match, map[string]any{"force": true}, 202)
	// The second run reaches the held source.
	eventually(t, func() bool {
		return waitsOnLock(t, f.h, "RunTaskAgain") ||
			call[apigen.Task](f.admin, http.MethodGet, "/api/v1/tasks/"+second.TaskId.String(), nil, 200).State == apigen.TaskStateSucceeded
	})
	open()
	waitQuiet(t, f.h)
	var status string
	if err := f.h.st.Pool.QueryRow(context.Background(), "SELECT status FROM work_source_matches WHERE work_id = $1 AND source_id = $2",
		work, source).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status == library.MatchPending {
		t.Fatal("the work waits for a source that nothing searches")
	}
}

// A work gets its entry while its matching is ending: the sources are searched
// again, with the entry's titles.
func TestEntrySetAsMatchingEnds(t *testing.T) {
	t.Parallel()
	f := newLibraryFixture(t)
	work := addOrbit(t, f.admin).Work.Id
	waitQuiet(t, f.h)
	f.meta.AddEntry(orbitEntry("orbit", ratedSafe))
	searches := func() (n int) {
		t.Helper()
		if err := f.h.st.Pool.QueryRow(context.Background(), "SELECT count(*) FROM tasks WHERE kind = 'match.source'").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	held, open := holdEnd(t, f.h, library.KindMatchWork)
	call[apigen.TaskRef](f.admin, http.MethodPost, "/api/v1/works/"+work.String()+"/match", nil, 202)
	held()
	eventually(t, func() bool {
		var live int
		if err := f.h.st.Pool.QueryRow(context.Background(),
			"SELECT count(*) FROM tasks WHERE kind = 'match.source' AND state IN ('queued', 'running')").Scan(&live); err != nil {
			t.Fatal(err)
		}
		return live == 0
	})
	before := searches()
	answer := askedWhileHeld(t, f.admin, http.MethodPut, entryPath(work), map[string]any{"entry_id": "orbit", "revision": preview(f.admin, work, "orbit").Revision})
	open()
	answer()
	waitQuiet(t, f.h)
	if searches() == before {
		t.Fatal("no source was searched with the entry's titles")
	}
}
