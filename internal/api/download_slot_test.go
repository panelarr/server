// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	sourcev1 "github.com/panelarr/source-api/gen/panelarr/source/v1"
	"github.com/panelarr/source-api/sdk/plugin"
	"github.com/panelarr/source-api/sdk/plugintest"

	"github.com/panelarr/server/internal/api/apigen"
	"github.com/panelarr/server/internal/downloads"
	"github.com/panelarr/server/internal/queue"
	"github.com/panelarr/server/internal/store/db"
)

// A download holds its source's slot only while it reads the chapter's list
// of pages, and still no more chapters are downloaded at once than the source
// has slots (docs/downloads.md).

// gate holds calls that arrive while it is shut, and counts them.
type gate struct {
	mu   sync.Mutex
	hold chan struct{}
	in   int
}

func (g *gate) shut() (open func()) {
	ch := make(chan struct{})
	g.mu.Lock()
	g.hold = ch
	g.mu.Unlock()
	return sync.OnceFunc(func() {
		g.mu.Lock()
		g.hold = nil
		g.mu.Unlock()
		close(ch)
	})
}

func (g *gate) pass(ctx context.Context) error {
	g.mu.Lock()
	hold := g.hold
	g.in++
	g.mu.Unlock()
	if hold == nil {
		return nil
	}
	select {
	case <-hold:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g *gate) arrived() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.in
}

// slowChapters is a plugin whose page lists and page images can be held.
type slowChapters struct {
	*limitedSources
	lists, images gate
	broken        error // every page list fails with it
}

func (s *slowChapters) ListPages(ctx context.Context, r *sourcev1.ListPagesRequest) (*sourcev1.ListPagesResponse, error) {
	if err := s.lists.pass(ctx); err != nil {
		return nil, err
	}
	s.mu.Lock()
	broken := s.broken
	s.mu.Unlock()
	if broken != nil {
		return nil, broken
	}
	return s.limitedSources.ListPages(ctx, r)
}

func (s *slowChapters) FetchImage(ctx context.Context, r *sourcev1.FetchImageRequest, send plugin.ImageSendFunc) error {
	if err := s.images.pass(ctx); err != nil {
		return err
	}
	return s.limitedSources.FetchImage(ctx, r, send)
}

type slotFixture struct {
	libraryFixture
	plug     *slowChapters
	work     string
	chapters []apigen.UnifiedChapter
}

// newSlotFixture has a work with three chapters, from a plugin whose sources
// take slots requests at a time.
func newSlotFixture(t *testing.T, slots int) slotFixture {
	t.Helper()
	limit := oneSlot()
	limit.MaxConcurrencyPerSource = uint32(slots) //nolint:gosec // small
	var s *slowChapters
	h := newHarness(t, func(d *Deps) { d.Library.SetSearchWait(2 * time.Second) })
	f := newLibraryFixtureOn(t, h, func(fk *plugintest.Fake) plugin.Plugin {
		s = &slowChapters{limitedSources: &limitedSources{Fake: fk, limit: limit}}
		return s
	})
	id := addOrbitless(t, f.admin)
	chs := waitChapters(t, f.admin, id, func(cs []apigen.UnifiedChapter) bool {
		return len(cs) == 3 && cs[0].Variants == 2 && cs[2].Variants == 2
	})
	waitQuiet(t, h)
	return slotFixture{libraryFixture: f, plug: s, work: id, chapters: chs}
}

func addOrbitless(t *testing.T, c *client) string {
	t.Helper()
	e := call[apigen.LibraryEntry](c, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "e1"}, 201)
	return e.Work.Id.String()
}

func (f slotFixture) download(t *testing.T, chapters ...int) {
	t.Helper()
	ids := make([]string, len(chapters))
	for i, n := range chapters {
		ids[i] = f.chapters[n].Id.String()
	}
	call[apigen.DownloadsQueued](f.admin, http.MethodPost, "/api/v1/works/"+f.work+"/downloads", map[string]any{"chapter_ids": ids}, 202)
}

func downloadTasks(t *testing.T, h *harness) []db.Task {
	t.Helper()
	all, err := h.st.ListTasks(context.Background(), db.ListTasksParams{Lim: 200})
	if err != nil {
		t.Fatal(err)
	}
	var out []db.Task
	for _, tk := range all {
		if tk.Kind == downloads.KindDownload {
			out = append(out, tk)
		}
	}
	return out
}

func inState(tasks []db.Task, state string) int { return countStates(tasks)[state] }

// slotSource is the source the work's chapters are downloaded from.
const slotSource = "fake:1001"

// freeSlots is how many of a key's slots can be taken now.
func freeSlots(h *harness, key string) int {
	k := h.limits.For(key)
	n := 0
	for n < 100 && k.TryAcquire() {
		n++
	}
	for range n {
		k.ReleaseQueued()
	}
	return n
}

func (f slotFixture) search(t *testing.T) {
	t.Helper()
	call[apigen.SourceSeriesPage](f.admin, http.MethodPost, searchPath(slotSource), query("orbit"), 200)
}

// A person searches while a long chapter is downloaded and more are queued.
func TestSearchDuringLongDownload(t *testing.T) {
	t.Parallel()
	f := newSlotFixture(t, 1)
	open := f.plug.images.shut()
	defer open()
	f.download(t, 0, 1)
	eventually(t, func() bool { return f.plug.images.arrived() > 0 })
	f.search(t)
	if n := inState(downloadTasks(t, f.h), queue.StateRunning); n != 1 {
		t.Errorf("%d downloads running during the search, want 1", n)
	}
	open()
	waitDownloads(t, f.admin, 2)
}

// No more chapters are downloaded at once than the source takes requests.
func TestDownloadsAtOnce(t *testing.T) {
	t.Parallel()
	for name, slots := range map[string]int{"one slot": 1, "two slots": 2} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newSlotFixture(t, slots)
			open := f.plug.images.shut()
			defer open()
			f.download(t, 0, 1, 2)
			eventually(t, func() bool { return f.plug.images.arrived() == slots })
			time.Sleep(300 * time.Millisecond) // many turns of the queue
			tasks := downloadTasks(t, f.h)
			if n := inState(tasks, queue.StateRunning); n != slots || f.plug.lists.arrived() != slots {
				t.Errorf("%d running, %d page lists read, want %d", n, f.plug.lists.arrived(), slots)
			}
			open()
			waitDownloads(t, f.admin, 3)
		})
	}
}

func TestDownloadGivesSlotsBack(t *testing.T) {
	t.Parallel()
	free := func(t *testing.T, f slotFixture) {
		t.Helper()
		eventually(t, func() bool { return freeSlots(f.h, "source:"+slotSource) == 1 })
		f.search(t)
	}
	cancel := func(t *testing.T, f slotFixture) {
		t.Helper()
		if _, err := f.h.queue.Cancel(context.Background(), downloadTasks(t, f.h)[0].ID); err != nil {
			t.Fatal(err)
		}
		eventually(t, func() bool { return inState(downloadTasks(t, f.h), queue.StateCancelled) == 1 })
	}
	t.Run("cancelled while reading the page list", func(t *testing.T) {
		t.Parallel()
		f := newSlotFixture(t, 1)
		open := f.plug.lists.shut()
		defer open()
		f.download(t, 0)
		eventually(t, func() bool { return f.plug.lists.arrived() == 1 })
		if n := freeSlots(f.h, "source:"+slotSource); n != 0 {
			t.Fatalf("the page list is read without the slot: %d free", n)
		}
		cancel(t, f)
		free(t, f)
	})
	t.Run("cancelled while downloading pages", func(t *testing.T) {
		t.Parallel()
		f := newSlotFixture(t, 1)
		open := f.plug.images.shut()
		defer open()
		f.download(t, 0)
		eventually(t, func() bool { return f.plug.images.arrived() > 0 })
		cancel(t, f)
		free(t, f)
	})
	t.Run("page list failed", func(t *testing.T) {
		t.Parallel()
		f := newSlotFixture(t, 1)
		f.plug.set(func() { f.plug.broken = plugin.ErrNotFound("chapter gone") })
		f.download(t, 0)
		settledTasks(t, f.h, downloads.KindDownload, 1)
		free(t, f)
	})
}

// A download is stored as older versions store it, so those queued before an
// upgrade finish after it, and those queued now finish on an older version.
func TestDownloadStoredAsBefore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newSlotFixture(t, 1)
	if err := f.h.queue.SetPaused(downloads.KindDownload, true); err != nil {
		t.Fatal(err)
	}
	f.download(t, 0)
	chapter := f.chapters[0].Id.String()
	got := downloadTasks(t, f.h)[0]
	if got.LimitKey != "source:"+slotSource || string(got.Payload) != `{"chapter_id": "`+chapter+`"}` ||
		got.DedupeKey != "download:"+chapter || got.MaxAttempts != 5 || got.Priority != 0 {
		t.Errorf("task %+v, payload %s", got, got.Payload)
	}
	// Queued by an older version.
	for _, ch := range f.chapters[1:] {
		if _, err := f.h.st.Pool.Exec(ctx, `INSERT INTO tasks (kind, payload, dedupe_key, limit_key, max_attempts)
			VALUES ('download.chapter', jsonb_build_object('chapter_id', $1::text), 'download:' || $1::text, 'source:fake:1001', 5)`,
			ch.Id.String()); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.h.queue.SetPaused(downloads.KindDownload, false); err != nil {
		t.Fatal(err)
	}
	waitDownloads(t, f.admin, 3)
}
