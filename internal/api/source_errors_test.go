// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	sourcev1 "github.com/panelarr/source-api/gen/panelarr/source/v1"
	"github.com/panelarr/source-api/sdk/plugin"
	"github.com/panelarr/source-api/sdk/plugintest"

	"github.com/panelarr/server/internal/api/apigen"
	"github.com/panelarr/server/internal/chapters"
	"github.com/panelarr/server/internal/downloads"
	"github.com/panelarr/server/internal/library"
	"github.com/panelarr/server/internal/queue"
	"github.com/panelarr/server/internal/store/db"
)

// brokenFake fails chosen calls with an error until mended.
type brokenFake struct {
	*plugintest.Fake
	mu    sync.Mutex
	errs  map[string]error
	calls map[string]int
}

func (f *brokenFake) fail(method string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls[method]++
	return f.errs[method]
}

func (f *brokenFake) set(method string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.errs[method] = err
}

func (f *brokenFake) count(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[method]
}

func (f *brokenFake) Popular(ctx context.Context, r *sourcev1.PopularRequest) (*sourcev1.PopularResponse, error) {
	if err := f.fail("popular"); err != nil {
		return nil, err
	}
	return f.Fake.Popular(ctx, r)
}

func (f *brokenFake) Search(ctx context.Context, r *sourcev1.SearchRequest) (*sourcev1.SearchResponse, error) {
	if err := f.fail("search"); err != nil {
		return nil, err
	}
	return f.Fake.Search(ctx, r)
}

func (f *brokenFake) ListChapters(ctx context.Context, r *sourcev1.ListChaptersRequest) (*sourcev1.ListChaptersResponse, error) {
	if err := f.fail("chapters"); err != nil {
		return nil, err
	}
	return f.Fake.ListChapters(ctx, r)
}

func (f *brokenFake) FetchImage(ctx context.Context, r *sourcev1.FetchImageRequest, send plugin.ImageSendFunc) error {
	if err := f.fail("image"); err != nil {
		return err
	}
	return f.Fake.FetchImage(ctx, r, send)
}

func (f *brokenFake) GetSeries(ctx context.Context, r *sourcev1.GetSeriesRequest) (*sourcev1.GetSeriesResponse, error) {
	if err := f.fail("series"); err != nil {
		return nil, err
	}
	return f.Fake.GetSeries(ctx, r)
}

func (f *brokenFake) ListPages(ctx context.Context, r *sourcev1.ListPagesRequest) (*sourcev1.ListPagesResponse, error) {
	if err := f.fail("pages"); err != nil {
		return nil, err
	}
	return f.Fake.ListPages(ctx, r)
}

func (f *brokenFake) ResolveUrl(ctx context.Context, r *sourcev1.ResolveUrlRequest) (*sourcev1.ResolveUrlResponse, error) {
	if err := f.fail("url"); err != nil {
		return nil, err
	}
	return f.Fake.ResolveUrl(ctx, r)
}

func newBrokenFixture(t *testing.T) (libraryFixture, *brokenFake) {
	t.Helper()
	var broken *brokenFake
	f := newLibraryFixture(t, func(fk *plugintest.Fake) plugin.Plugin {
		broken = &brokenFake{Fake: fk, errs: map[string]error{}, calls: map[string]int{}}
		return broken
	})
	return f, broken
}

// settledTasks waits until n tasks of a kind have been tried and none is
// due or running, and returns them.
func settledTasks(t *testing.T, h *harness, kind string, n int) []db.Task {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		all, err := h.st.ListTasks(context.Background(), db.ListTasksParams{Lim: 200})
		if err != nil {
			t.Fatal(err)
		}
		var out []db.Task
		busy := false
		for _, tk := range all {
			if tk.Kind != kind {
				continue
			}
			out = append(out, tk)
			busy = busy || tk.State == queue.StateRunning || (tk.State == queue.StateQueued && !tk.RunAfter.After(time.Now()))
		}
		if len(out) == n && !busy {
			return out
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d %s tasks: %+v", n, kind, out)
		}
		time.Sleep(30 * time.Millisecond)
	}
}

func countStates(tasks []db.Task) map[string]int {
	out := map[string]int{}
	for _, tk := range tasks {
		out[tk.State]++
	}
	return out
}

func TestDefiniteSourceErrorsAreNotRetried(t *testing.T) {
	t.Parallel()
	f, broken := newBrokenFixture(t)
	entry := call[apigen.LibraryEntry](f.user, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "e1"}, 201)
	id := entry.Work.Id.String()
	waitChapters(t, f.user, id, func(cs []apigen.UnifiedChapter) bool {
		return len(cs) == 3 && cs[0].Variants == 2 && cs[2].Variants == 2
	})
	settledTasks(t, f.h, chapters.KindUpdateSeries, 2)

	reader, _ := f.h.createUser(f.admin, "onlooker", nil)
	for _, c := range []*client{f.admin, reader} {
		call[apigen.LibraryEntry](c, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "e1"}, 201)
	}
	checkErrors := func(c *client) []string {
		w := call[apigen.Work](f.user, http.MethodGet, "/api/v1/works/"+id, nil, 200)
		var out []string
		for _, s := range w.Sources {
			list := call[apigen.SeriesChapterList](c, http.MethodGet, "/api/v1/works/"+id+"/series/"+s.Attached.Id.String()+"/chapters", nil, 200)
			if list.CheckError != nil {
				out = append(out, *list.CheckError)
			}
		}
		return out
	}
	schedule := func() {
		t.Helper()
		if _, err := f.h.chs.ScheduleAll(context.Background(), 0); err != nil {
			t.Fatal(err)
		}
	}

	const reason = "this source needs the browser service"
	broken.set("chapters", plugin.ErrUnsupported(reason))
	before := broken.count("chapters")
	// Each scheduled check tries each series once: the failure ends only
	// its own task, and the next schedule checks the series again.
	for round := 1; round <= 2; round++ {
		schedule()
		tasks := settledTasks(t, f.h, chapters.KindUpdateSeries, 2+2*round)
		if got := countStates(tasks); got[queue.StateFailed] != 2*round || got[queue.StateQueued] != 0 {
			t.Fatalf("round %d: %v", round, got)
		}
		for _, tk := range tasks {
			if tk.State == queue.StateFailed && (tk.Attempts != 1 || !strings.Contains(tk.LastError, "UNSUPPORTED") || !strings.Contains(tk.LastError, reason)) {
				t.Fatalf("round %d: attempts=%d %q", round, tk.Attempts, tk.LastError)
			}
		}
		if n := broken.count("chapters") - before; n != 2*round {
			t.Fatalf("round %d: %d calls", round, n)
		}
		if got := checkErrors(f.admin); len(got) != 2 || got[0] != "UNSUPPORTED: "+reason {
			t.Fatalf("admin check errors %q", got)
		}
		if got := checkErrors(reader); len(got) != 2 || got[0] != "the source doesn't support this" {
			t.Fatalf("user check errors %q", got)
		}
	}

	// The cause fixed, the series recover by themselves.
	broken.set("chapters", nil)
	schedule()
	if got := countStates(settledTasks(t, f.h, chapters.KindUpdateSeries, 8)); got[queue.StateSucceeded] != 4 {
		t.Fatalf("after the fix: %v", got)
	}
	if got := checkErrors(f.admin); len(got) != 0 {
		t.Fatalf("check errors after the fix %q", got)
	}

	// A temporary failure waits for another attempt, as before.
	broken.set("chapters", plugin.ErrSourceDown("the source answered HTTP 503"))
	schedule()
	tasks := settledTasks(t, f.h, chapters.KindUpdateSeries, 10)
	if got := countStates(tasks); got[queue.StateQueued] != 2 {
		t.Fatalf("source down: %v", got)
	}

	// A download fails at once too.
	broken.set("pages", plugin.ErrUnsupported(reason))
	chs := call[apigen.ChapterList](f.user, http.MethodGet, "/api/v1/works/"+id+"/chapters", nil, 200)
	call[apigen.DownloadsQueued](f.admin, http.MethodPost, "/api/v1/works/"+id+"/downloads", map[string]any{"chapter_ids": []string{chs.Chapters[0].Id.String()}}, 202)
	dl := settledTasks(t, f.h, downloads.KindDownload, 1)[0]
	if dl.State != queue.StateFailed || dl.Attempts != 1 || !strings.Contains(dl.LastError, reason) || broken.count("pages") != 1 {
		t.Fatalf("download %s attempts=%d %q", dl.State, dl.Attempts, dl.LastError)
	}
}

func TestDefiniteSourceErrorEndsMatching(t *testing.T) {
	t.Parallel()
	f, broken := newBrokenFixture(t)
	broken.set("search", plugin.ErrUnsupported("the source answered HTTP 451"))
	entry := call[apigen.LibraryEntry](f.user, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "e1"}, 201)
	w := waitWorkMatched(t, f.user, entry.Work.Id.String())
	tasks := settledTasks(t, f.h, library.KindMatchSource, len(w.Sources))
	for _, tk := range tasks {
		if tk.State != queue.StateFailed || tk.Attempts != 1 {
			t.Fatalf("match %s attempts=%d %q", tk.State, tk.Attempts, tk.LastError)
		}
	}
}

// due makes a task waiting for its next attempt run now.
func due(t *testing.T, h *harness, id uuid.UUID) {
	t.Helper()
	if _, err := h.st.Pool.Exec(context.Background(), "UPDATE tasks SET run_after = now() WHERE id = $1", id); err != nil {
		t.Fatal(err)
	}
}

// A source's "not found" is its answer: the request isn't run again, as one
// is for a "not found" of the server's own that a join may have caused
// (aliases.go).
func TestSourceNotFoundIsAskedOnce(t *testing.T) {
	t.Parallel()
	f, broken := newBrokenFixture(t)
	entry := call[apigen.LibraryEntry](f.user, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "e1"}, 201)
	id := entry.Work.Id.String()
	chs := waitChapters(t, f.user, id, func(cs []apigen.UnifiedChapter) bool { return len(cs) == 3 })
	settledTasks(t, f.h, chapters.KindUpdateSeries, 2)
	gone := plugin.ErrNotFound("gone")
	asked := func(method string, want int, request func()) {
		t.Helper()
		broken.set(method, gone)
		defer broken.set(method, nil)
		before := broken.count(method)
		request()
		if n := broken.count(method) - before; n != want {
			t.Errorf("%s: asked %d times, want %d", method, n, want)
		}
	}
	pages := "/api/v1/chapters/" + chs[0].Id.String() + "/pages"
	asked("pages", 1, func() { f.user.expectProblem(http.MethodGet, pages, nil, 404, CodeNotFound) })
	asked("image", 1, func() { f.user.expectProblem(http.MethodGet, pages+"/0", nil, 404, CodeNotFound) })
	series := "/api/v1/works/" + id + "/series"
	asked("series", 1, func() {
		f.admin.expectProblem(http.MethodPost, series, map[string]string{"source_id": "fake:1001", "key": "/series/9"}, 404, CodeNotFound)
	})
	asked("url", 1, func() {
		f.admin.expectProblem(http.MethodPost, series, map[string]string{"url": "https://example.com/nothing"}, 404, "url_unknown")
	})
}

// A source may refuse a request for a moment only, so a download tries again.
func TestRefusedDownloadIsRetried(t *testing.T) {
	t.Parallel()
	f, broken := newBrokenFixture(t)
	entry := call[apigen.LibraryEntry](f.user, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "e1"}, 201)
	id := entry.Work.Id.String()
	waitChapters(t, f.user, id, func(cs []apigen.UnifiedChapter) bool { return len(cs) == 3 })

	refused := plugin.ErrLoginRequired("the source refused the request (HTTP 403)")
	refused.Code = plugin.CodePermissionDenied
	broken.set("pages", refused)
	chs := call[apigen.ChapterList](f.user, http.MethodGet, "/api/v1/works/"+id+"/chapters", nil, 200)
	call[apigen.DownloadsQueued](f.admin, http.MethodPost, "/api/v1/works/"+id+"/downloads", map[string]any{"chapter_ids": []string{chs.Chapters[0].Id.String()}}, 202)
	dl := settledTasks(t, f.h, downloads.KindDownload, 1)[0]
	if dl.State != queue.StateQueued || dl.Attempts != 1 || !strings.Contains(dl.LastError, "HTTP 403") {
		t.Fatalf("refused: %s attempts=%d %q", dl.State, dl.Attempts, dl.LastError)
	}

	broken.set("pages", nil)
	due(t, f.h, dl.ID)
	dl = settledTasks(t, f.h, downloads.KindDownload, 1)[0]
	if dl.State != queue.StateSucceeded || dl.Attempts != 2 || broken.count("pages") != 2 {
		t.Fatalf("second attempt: %s attempts=%d %q", dl.State, dl.Attempts, dl.LastError)
	}
}

// An invalid argument without a reason may be a site sending a page in place
// of data: searches and chapter checks try again, downloads don't.
func TestInvalidArgumentRetries(t *testing.T) {
	t.Parallel()
	bad := plugin.ErrInvalidArgument("the source sent HTML")

	t.Run("match search", func(t *testing.T) {
		t.Parallel()
		f, broken := newBrokenFixture(t)
		broken.set("search", bad)
		entry := call[apigen.LibraryEntry](f.user, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "e1"}, 201)
		w := waitWorkMatched(t, f.user, entry.Work.Id.String())
		for _, tk := range settledTasks(t, f.h, library.KindMatchSource, len(w.Sources)) {
			if tk.State != queue.StateQueued || tk.Attempts != 1 {
				t.Fatalf("match %s attempts=%d %q", tk.State, tk.Attempts, tk.LastError)
			}
		}
	})

	t.Run("chapter check and download", func(t *testing.T) {
		t.Parallel()
		f, broken := newBrokenFixture(t)
		entry := call[apigen.LibraryEntry](f.user, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "e1"}, 201)
		id := entry.Work.Id.String()
		waitChapters(t, f.user, id, func(cs []apigen.UnifiedChapter) bool {
			return len(cs) == 3 && cs[0].Variants == 2 && cs[2].Variants == 2
		})
		settledTasks(t, f.h, chapters.KindUpdateSeries, 2)

		broken.set("chapters", bad)
		if _, err := f.h.chs.ScheduleAll(context.Background(), 0); err != nil {
			t.Fatal(err)
		}
		if got := countStates(settledTasks(t, f.h, chapters.KindUpdateSeries, 4)); got[queue.StateQueued] != 2 {
			t.Fatalf("chapter checks: %v", got)
		}

		broken.set("pages", bad)
		chs := call[apigen.ChapterList](f.user, http.MethodGet, "/api/v1/works/"+id+"/chapters", nil, 200)
		call[apigen.DownloadsQueued](f.admin, http.MethodPost, "/api/v1/works/"+id+"/downloads", map[string]any{"chapter_ids": []string{chs.Chapters[0].Id.String()}}, 202)
		dl := settledTasks(t, f.h, downloads.KindDownload, 1)[0]
		if dl.State != queue.StateFailed || dl.Attempts != 1 {
			t.Fatalf("download %s attempts=%d %q", dl.State, dl.Attempts, dl.LastError)
		}
	})

	t.Run("page image", func(t *testing.T) {
		t.Parallel()
		f, broken := newBrokenFixture(t)
		entry := call[apigen.LibraryEntry](f.user, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "e1"}, 201)
		id := entry.Work.Id.String()
		waitChapters(t, f.user, id, func(cs []apigen.UnifiedChapter) bool { return len(cs) == 3 })

		broken.set("image", bad)
		chs := call[apigen.ChapterList](f.user, http.MethodGet, "/api/v1/works/"+id+"/chapters", nil, 200)
		call[apigen.DownloadsQueued](f.admin, http.MethodPost, "/api/v1/works/"+id+"/downloads", map[string]any{"chapter_ids": []string{chs.Chapters[0].Id.String()}}, 202)
		dl := settledTasks(t, f.h, downloads.KindDownload, 1)[0]
		if dl.State != queue.StateFailed || dl.Attempts != 1 || !strings.HasPrefix(dl.LastError, "page 1: ") || broken.count("image") != 1 {
			t.Fatalf("download %s attempts=%d %q", dl.State, dl.Attempts, dl.LastError)
		}
	})
}

func TestUnsupportedKeepsThePluginMessageForAdmins(t *testing.T) {
	t.Parallel()
	f, broken := newBrokenFixture(t)
	entry := call[apigen.LibraryEntry](f.user, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "e1"}, 201)
	id := entry.Work.Id.String()
	w := waitWorkMatched(t, f.user, id)
	source := w.Sources[0].Source.Id
	matcher, _ := f.h.createUser(f.admin, "matcher", map[string]any{"may_manage_matches": true})
	call[apigen.LibraryEntry](matcher, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "e1"}, 201)

	broken.set("popular", plugin.ErrUnsupported("%s", "the source answered HTTP 451\nfor https://site.example/list?key=secret "+strings.Repeat("x", 400)))
	broken.set("search", plugin.ErrUnsupported("the source answered HTTP 451"))
	admin := f.admin.expectProblem(http.MethodGet, "/api/v1/sources/"+source+"/popular", nil, 422, "unsupported")
	detail := *admin.Detail
	if !strings.HasPrefix(detail, "the plugin doesn't support this: the source answered HTTP 451 for (URL) x") ||
		strings.Contains(detail, "secret") || len([]rune(detail)) > 340 {
		t.Fatalf("admin detail %q", detail)
	}
	other := matcher.expectProblem(http.MethodPost, "/api/v1/works/"+id+"/sources/"+source+"/search", map[string]string{"query": "lantern"}, 422, "unsupported")
	if *other.Detail != "the plugin doesn't support this" {
		t.Fatalf("user detail %q", *other.Detail)
	}
}
