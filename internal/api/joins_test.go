// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/panelarr/server/internal/api/apigen"
	"github.com/panelarr/server/internal/joins"
)

// pairFixture is two works that share a series, as after their entries were
// merged. The user follows both, the admin only the second.
type pairFixture struct {
	libraryFixture
	svc       *joins.Service
	kept, old uuid.UUID
	// Their chapters 1 to 3.
	keptChs, oldChs []apigen.UnifiedChapter
}

func newPairFixture(t *testing.T) *pairFixture {
	t.Helper()
	f := &pairFixture{libraryFixture: newLibraryFixture(t)}
	f.svc = joins.NewService(f.h.st, f.h.chs, f.h.hub, func(context.Context) bool { return false }, nil)
	f.svc.SetAnnouncer(f.h.lib.Announce)
	add := func(c *client, entry string) uuid.UUID {
		return call[apigen.LibraryEntry](c, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": entry}, 201).Work.Id
	}
	f.kept, f.old = add(f.user, "e1"), add(f.user, "e2")
	add(f.admin, "e2")
	waitWorkMatched(t, f.user, f.kept.String())
	waitWorkMatched(t, f.user, f.old.String())
	call[apigen.MatchSeries](f.admin, http.MethodPost, "/api/v1/works/"+f.old.String()+"/series", map[string]string{"source_id": "fake:1001", "key": "/series/1"}, 201)
	three := func(cs []apigen.UnifiedChapter) bool {
		n := 0
		for _, c := range cs {
			if c.Available && c.Number != nil {
				n++
			}
		}
		return n == 3
	}
	f.keptChs, f.oldChs = waitChapters(t, f.user, f.kept.String(), three), waitChapters(t, f.user, f.old.String(), three)
	f.quiet(t)
	return f
}

// quiet waits until no task is left to run.
func (f *pairFixture) quiet(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		var n int
		if err := f.h.st.Pool.QueryRow(context.Background(), `SELECT count(*) FROM tasks WHERE state = 'running' OR (state = 'queued' AND run_after < now() + interval '1 minute')`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d tasks are left", n)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// join joins the old work into the kept one, trying again while it is in use.
func (f *pairFixture) join(t *testing.T) (attempts int) {
	t.Helper()
	ctx := context.Background()
	kept, err := f.h.st.GetWork(ctx, f.kept)
	if err != nil {
		t.Fatal(err)
	}
	old, err := f.h.st.GetWork(ctx, f.old)
	if err != nil {
		t.Fatal(err)
	}
	pair, err := f.svc.Found(ctx, kept, old)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		attempts++
		err := f.svc.Join(ctx, pair.ID, true)
		if err == nil {
			return attempts
		}
		if !errors.Is(err, joins.ErrBusy) || time.Now().After(deadline) {
			t.Fatalf("attempt %d: %v", attempts, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestOldIDsKeepWorking: every request that names a joined work, its chapters
// or their copies answers with what they are now, for whoever may see that.
func TestOldIDsKeepWorking(t *testing.T) {
	t.Parallel()
	f := newPairFixture(t)
	user, old := f.user, f.old.String()
	c1, c2, c3 := f.oldChs[0].Id.String(), f.oldChs[1].Id.String(), f.oldChs[2].Id.String()
	k := f.keptChs
	copyOf := f.oldChs[0].Chosen.Id.String()
	call[struct{}](user, http.MethodPut, "/api/v1/me/reader-settings/work:"+old, map[string]any{"mode": "paged"}, 204)
	pages := call[apigen.ChapterPages](user, http.MethodGet, "/api/v1/chapters/"+c1+"/pages", nil, 200)
	f.join(t)

	if w := call[apigen.Work](user, http.MethodGet, "/api/v1/works/"+old, nil, 200); w.Id != f.kept || !w.InLibrary {
		t.Errorf("work %+v", w)
	}
	if l := call[apigen.ChapterList](user, http.MethodGet, "/api/v1/works/"+old+"/chapters", nil, 200); len(l.Chapters) != 3 || l.Chapters[0].Id != k[0].Id {
		t.Errorf("chapters %+v", l)
	}
	// An open reader tab: its pages, its progress, the copy it chose.
	if res := user.do(http.MethodGet, pages.Pages[1].Url, nil); res.status != 200 {
		t.Errorf("page %d", res.status)
	}
	if p := call[apigen.ChapterPages](user, http.MethodGet, "/api/v1/chapters/"+c1+"/pages?variant_id="+copyOf, nil, 200); p.WorkId != f.kept {
		t.Errorf("pages %+v", p)
	}
	call[apigen.ChapterProgress](user, http.MethodPut, "/api/v1/chapters/"+c1+"/progress", map[string]int{"page": 3, "pages": 4}, 200)
	call[struct{}](user, http.MethodPost, "/api/v1/works/"+old+"/progress", map[string]any{"chapter_ids": []string{c2, k[2].Id.String()}, "read": true}, 204)
	call[struct{}](user, http.MethodPost, "/api/v1/works/"+old+"/progress", map[string]any{"chapter_ids": []string{c3}, "read": false}, 204)
	wp := call[apigen.WorkProgress](user, http.MethodGet, "/api/v1/works/"+old+"/progress", nil, 200)
	if len(wp.Chapters) != 2 || wp.ContinueChapterId == nil || *wp.ContinueChapterId != k[2].Id {
		t.Errorf("progress %+v", wp)
	}
	// Those that would answer with nothing instead of failing.
	if h := call[apigen.HistoryPage](user, http.MethodGet, "/api/v1/me/history?work_id="+old, nil, 200); len(h.Items) != 2 {
		t.Errorf("history %+v", h)
	}
	if st := call[apigen.ReaderSettings](user, http.MethodGet, "/api/v1/me/reader-settings?work_id="+old, nil, 200); st.Effective["mode"] != "paged" {
		t.Errorf("settings %+v", st)
	}
	call[struct{}](user, http.MethodPut, "/api/v1/me/reader-settings/work:"+old, map[string]any{"mode": "strip"}, 204)
	if st := call[apigen.ReaderSettings](user, http.MethodGet, "/api/v1/me/reader-settings?work_id="+f.kept.String(), nil, 200); st.Effective["mode"] != "strip" {
		t.Errorf("settings %+v", st)
	}
	// An ID that never was one stays unknown, and so does an old one of a
	// work the caller may not see.
	user.expectProblem(http.MethodGet, "/api/v1/works/"+uuid.NewString(), nil, 404, CodeNotFound)
	limited, _ := f.h.createUser(f.admin, "limited", map[string]any{"all_sources": false, "allowed_sources": []string{}})
	for _, path := range []string{"/works/" + old, "/works/" + old + "/chapters", "/chapters/" + c1 + "/pages"} {
		limited.expectProblem(http.MethodGet, "/api/v1"+path, nil, 404, CodeNotFound)
	}
	limited.expectProblem(http.MethodPut, "/api/v1/chapters/"+c1+"/progress", map[string]int{"page": 1}, 404, CodeNotFound)
}

// onDisk is every file below a folder with its hash.
func onDisk(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p) //nolint:gosec // the test's own folder
		out[strings.TrimPrefix(p, root)] = fmt.Sprintf("%x", sha256.Sum256(b))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestJoinKeepsFiles: chapters downloaded on both sides. No file changes, and
// the second one of a chapter is read once the first is deleted.
func TestJoinKeepsFiles(t *testing.T) {
	t.Parallel()
	f := newPairFixture(t)
	call[apigen.DownloadsQueued](f.admin, http.MethodPost, "/api/v1/works/"+f.kept.String()+"/downloads", map[string]any{"chapter_ids": []string{f.keptChs[0].Id.String()}}, 202)
	call[apigen.DownloadsQueued](f.admin, http.MethodPost, "/api/v1/works/"+f.old.String()+"/downloads", map[string]string{"scope": "all"}, 202)
	waitDownloads(t, f.admin, 4)
	f.quiet(t)
	root := filepath.Join(f.h.dataDir, "library")
	before := onDisk(t, root)
	if len(before) != 4 {
		t.Fatalf("files %v", before)
	}
	f.join(t)
	// The downloads stay listed, also those of chapters that are another's now.
	if listed := waitDownloads(t, f.admin, 4); len(listed.Items) != 4 {
		t.Fatalf("downloads listed after the join: %+v", listed.Items)
	}
	if after := onDisk(t, root); !maps.Equal(before, after) {
		t.Fatalf("files changed:\n%v\n%v", before, after)
	}
	origin := func(c apigen.UnifiedChapter) apigen.ChapterPagesOrigin {
		p := call[apigen.ChapterPages](f.user, http.MethodGet, "/api/v1/chapters/"+c.Id.String()+"/pages", nil, 200)
		if res := f.user.do(http.MethodGet, p.Pages[0].Url, nil); res.status != 200 {
			t.Errorf("page %d", res.status)
		}
		return p.Origin
	}
	for i, c := range f.keptChs {
		if origin(c) != apigen.ChapterPagesOriginFile {
			t.Errorf("chapter %d isn't read from its file", i+1)
		}
	}
	first := "/api/v1/chapters/" + f.keptChs[0].Id.String() + "/file"
	call[struct{}](f.admin, http.MethodDelete, first, nil, 204)
	if origin(f.keptChs[0]) != apigen.ChapterPagesOriginFile || len(onDisk(t, root)) != 3 {
		t.Error("the spare file didn't take over")
	}
	call[struct{}](f.admin, http.MethodDelete, first, nil, 204)
	if origin(f.keptChs[0]) != apigen.ChapterPagesOriginSource {
		t.Error("read from a file that was deleted")
	}
}

// TestJoinWhileReading: two people read both works, one of them marks and
// bookmarks, and checks and downloads run, while the works are joined. Nobody
// gets an error, and everything the server confirmed is there afterwards.
func TestJoinWhileReading(t *testing.T) {
	t.Parallel()
	f := newPairFixture(t)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	var wg sync.WaitGroup
	var mu sync.Mutex
	last := map[string]int{} // by reader and chapter number: the page confirmed last
	var slowest time.Duration
	ok := func(c *client, method, path string, body any) bool {
		began := time.Now()
		res := c.do(method, path, body)
		mu.Lock()
		slowest = max(slowest, time.Since(began))
		mu.Unlock()
		if res.status/100 != 2 {
			t.Errorf("%s %s: %d %s", method, path, res.status, res.body)
		}
		return res.status/100 == 2
	}
	// Each reader has chapters of their own for each side, so the page
	// confirmed last is known.
	for name, c := range map[string]*client{"user": f.user, "admin": f.admin} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for page := 1; ctx.Err() == nil; page++ {
				for i, ch := range []uuid.UUID{f.keptChs[0].Id, f.oldChs[1].Id, f.oldChs[2].Id} {
					if ok(c, http.MethodPut, "/api/v1/chapters/"+ch.String()+"/progress", map[string]int{"page": page, "pages": 10_000}) {
						mu.Lock()
						last[fmt.Sprint(name, i+1)] = page
						mu.Unlock()
					}
				}
				ok(c, http.MethodGet, "/api/v1/works/"+f.old.String()+"/chapters", nil)
				ok(c, http.MethodGet, "/api/v1/library", nil)
				ok(c, http.MethodPost, "/api/v1/works/"+f.old.String()+"/bookmarks", map[string]any{"chapter_ids": []uuid.UUID{f.oldChs[page%3].Id}, "bookmarked": true})
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		admin := f.h.login("admin", adminPassword)
		for range 3 {
			ok(admin, http.MethodPost, "/api/v1/works/"+f.old.String()+"/refresh", nil)
			ok(admin, http.MethodPost, "/api/v1/works/"+f.old.String()+"/downloads", map[string]string{"scope": "all"})
			time.Sleep(50 * time.Millisecond)
		}
	}()
	time.Sleep(200 * time.Millisecond)
	attempts := f.join(t)
	time.Sleep(200 * time.Millisecond)
	stop()
	wg.Wait()
	f.quiet(t)
	t.Logf("joined at attempt %d; the slowest request took %v", attempts, slowest)
	for name, c := range map[string]*client{"user": f.user, "admin": f.admin} {
		wp := call[apigen.WorkProgress](c, http.MethodGet, "/api/v1/works/"+f.kept.String()+"/progress", nil, 200)
		got := map[uuid.UUID]int{}
		for _, p := range wp.Chapters {
			got[p.ChapterId] = p.Page
		}
		for i, ch := range f.keptChs {
			if want := last[fmt.Sprint(name, i+1)]; got[ch.Id] != want || want == 0 {
				t.Errorf("%s, chapter %d: page %d, confirmed was %d", name, i+1, got[ch.Id], want)
			}
		}
	}
	var left int
	if err := f.h.st.Pool.QueryRow(context.Background(), `SELECT count(*) FROM tasks WHERE state = 'failed'`).Scan(&left); err != nil || left != 0 {
		t.Errorf("%d tasks failed %v", left, err)
	}
	if slowest > 3*time.Second {
		t.Errorf("a request took %v", slowest)
	}
}
