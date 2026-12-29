// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	sourcev1 "github.com/panelarr/source-api/gen/panelarr/source/v1"
	"github.com/panelarr/source-api/sdk/plugin"
	"github.com/panelarr/source-api/sdk/plugintest"

	"github.com/panelarr/server/internal/api/apigen"
	"github.com/panelarr/server/internal/imagecache"
	"github.com/panelarr/server/internal/importer/mihonbackup/backuptest"
	"github.com/panelarr/server/internal/library"
	"github.com/panelarr/server/internal/limits"
	"github.com/panelarr/server/internal/plugins"
)

// Who goes first at a source (docs/matching.md): people before background
// work, pages before covers.

// orderedSource is a source with limits, whose answers to searches and series
// reads take a while, and whose images can be held.
type orderedSource struct {
	*plugintest.Fake
	limits *sourcev1.Limits

	mu     sync.Mutex
	takes  time.Duration
	hold   chan struct{} // series reads and images wait for it
	reads  int
	images []string // in the order they were asked for
}

func (o *orderedSource) GetInfo(ctx context.Context, r *sourcev1.GetInfoRequest) (*sourcev1.GetInfoResponse, error) {
	res, err := o.Fake.GetInfo(ctx, r)
	if err == nil {
		res.Info.Limits = o.limits
	}
	return res, err
}

func (o *orderedSource) set(f func()) { o.mu.Lock(); defer o.mu.Unlock(); f() }

func (o *orderedSource) answer(ctx context.Context, held bool) error {
	o.mu.Lock()
	takes, hold := o.takes, o.hold
	o.mu.Unlock()
	time.Sleep(takes)
	if held && hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (o *orderedSource) Search(ctx context.Context, r *sourcev1.SearchRequest) (*sourcev1.SearchResponse, error) {
	if err := o.answer(ctx, false); err != nil {
		return nil, err
	}
	return o.Fake.Search(ctx, r)
}

func (o *orderedSource) GetSeries(ctx context.Context, r *sourcev1.GetSeriesRequest) (*sourcev1.GetSeriesResponse, error) {
	o.set(func() { o.reads++ })
	if err := o.answer(ctx, true); err != nil {
		return nil, err
	}
	return o.Fake.GetSeries(ctx, r)
}

func (o *orderedSource) FetchImage(ctx context.Context, r *sourcev1.FetchImageRequest, send plugin.ImageSendFunc) error {
	o.set(func() { o.images = append(o.images, r.GetRef()) })
	if err := o.answer(ctx, true); err != nil {
		return err
	}
	if strings.HasPrefix(r.GetRef(), "test:") {
		img := plugintest.Image(r.GetRef())
		return plugin.SendImage(send, "image/png", int64(len(img)), strings.NewReader(string(img)))
	}
	return o.Fake.FetchImage(ctx, r, send)
}

func (o *orderedSource) asked() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.images)
}

func ordered(l *sourcev1.Limits) (*orderedSource, func(*plugintest.Fake) plugin.Plugin) {
	o := &orderedSource{limits: l}
	return o, func(f *plugintest.Fake) plugin.Plugin { o.Fake = f; return o }
}

// slowBackup has n series of fake:1001, which the source is asked for.
func slowBackup(user string, n int) []byte {
	b := backuptest.Backup{Sources: []backuptest.Source{{ID: 1001, Name: "Example Comics"}}}
	for i := range n {
		b.Series = append(b.Series, backuptest.Series{SourceID: 1001, URL: fmt.Sprintf("/series/%s-%d", user, i), Title: fmt.Sprintf("Nothing %s %d", user, i)})
	}
	return b.File()
}

// Four imports read their series at a source that takes one request at a time
// and is slow: people's searches still get their turn, and the imports get
// theirs while people go on searching.
func TestPeopleGoBeforeImports(t *testing.T) {
	t.Parallel()
	const takes = 600 * time.Millisecond
	src, wrap := ordered(oneSlot())
	var lib *library.Service
	h := newHarness(t, func(d *Deps) {
		lib = d.Library
		// Longer than a read that is going on and the search; shorter than a
		// turn of each import.
		lib.SetSearchWait(3 * takes)
	})
	f := newImportFixtureOn(t, h, true, wrap)
	src.set(func() { src.takes = takes })

	// Two previews (no more run at once), and two more that read as an apply
	// does.
	var imports []apigen.Import
	var importers []*client
	for _, name := range []string{"first", "second"} {
		c, _ := h.createUser(f.admin, name, nil)
		imports = append(imports, c.uploadImport(slowBackup(name, 8), 202))
		importers = append(importers, c)
	}
	ctx, stop := context.WithCancel(context.Background())
	var others sync.WaitGroup
	defer others.Wait()
	defer stop()
	for i := range 2 {
		others.Go(func() {
			for ctx.Err() == nil {
				_, _ = lib.QueuedSeries(ctx, plugins.Viewer{Admin: true}, library.SourceRef{SourceID: "fake:1001", Key: fmt.Sprintf("/series/%d", i+1)})
			}
		})
	}
	eventually(t, func() bool { src.mu.Lock(); defer src.mu.Unlock(); return src.reads >= 2 })
	for i := range 6 {
		if status := <-start(f.user, "fake:1001"); status != 200 {
			t.Errorf("search %d: %d", i, status)
		}
	}

	// Three people who never stop searching.
	src.set(func() { src.takes = 20 * time.Millisecond })
	third, _ := h.createUser(f.admin, "third", nil)
	for _, c := range []*client{f.user, f.admin, third} {
		others.Go(func() {
			for ctx.Err() == nil {
				c.do(http.MethodPost, searchPath("fake:1001"), query("orbit"))
			}
		})
	}
	for i, imp := range imports {
		if got := waitImport(t, importers[i], imp.Id); got.State != apigen.ImportStatePreview || got.Progress.Done != 8 {
			t.Errorf("import %d: %+v", i, got)
		}
	}
}

// A list asks no source, so its preview doesn't wait for the previews that do.
func TestListPreviewBesideBackups(t *testing.T) {
	t.Parallel()
	src, wrap := ordered(&sourcev1.Limits{MaxConcurrencyPerSource: 2})
	f := newImportFixture(t, true, wrap)
	hold := make(chan struct{})
	open := sync.OnceFunc(func() { close(hold) })
	defer open()
	src.set(func() { src.hold = hold })
	other, _ := f.h.createUser(f.admin, "other", nil)
	backups := map[*client]apigen.Import{}
	for name, c := range map[string]*client{"a": f.admin, "b": other} {
		backups[c] = c.uploadImport(slowBackup(name, 1), 202)
	}
	eventually(t, func() bool { src.mu.Lock(); defer src.mu.Unlock(); return src.reads == 2 })

	list := f.user.startList("Beside", 201)
	f.user.addItems(list.Id, obj{"ref": "a", "title": "Paper Cranes"})
	call[apigen.Import](f.user, http.MethodPost, importPath(list.Id, "/preview"), nil, 202)
	if got := waitImport(t, f.user, list.Id); got.State != apigen.ImportStatePreview {
		t.Errorf("the list: %s", got.State)
	}
	for c, imp := range backups {
		if got := call[apigen.Import](c, http.MethodGet, importPath(imp.Id, ""), nil, 200); got.State != apigen.ImportStatePreviewing {
			t.Errorf("a backup didn't wait: %s", got.State)
		}
	}
	open()
	for c, imp := range backups {
		waitImport(t, c, imp.Id)
	}
}

// coverLink is a link to an image of fake:1001 as the server signs them.
func coverLink(ref string) string {
	sig := imagecache.NewSigner([]byte("test signing key")).Sign("fake:1001", ref)
	return "/api/v1/sources/fake:1001/image?" + url.Values{"ref": {ref}, "sig": {sig}}.Encode()
}

func perSecond(n uint32) *sourcev1.RateLimit {
	return &sourcev1.RateLimit{Requests: n, Period: durationpb.New(time.Second), Burst: 1, Scope: sourcev1.RateLimitScope_RATE_LIMIT_SCOPE_SOURCE}
}

// A library page asks for 200 covers at once: they keep the source's image
// rate, and a page somebody opens meanwhile doesn't wait for them.
func TestPagesGoBeforeCovers(t *testing.T) {
	t.Parallel()
	const covers, rate = 200, 40
	limit := oneSlot()
	limit.ImageRateLimit = perSecond(rate)
	src, wrap := ordered(limit)
	f := newLibraryFixture(t, wrap)
	work := addOrbit(t, f.user).Work.Id.String()
	chs := waitChapters(t, f.user, work, threeChapters)
	pages := call[apigen.ChapterPages](f.user, http.MethodGet, "/api/v1/chapters/"+chs[0].Id.String()+"/pages", nil, 200)
	waitQuiet(t, f.h)

	begin := time.Now()
	var all sync.WaitGroup
	for i := range covers {
		all.Go(func() {
			if res := f.user.do(http.MethodGet, coverLink(fmt.Sprintf("test:%d", i)), nil); res.status != 200 {
				t.Errorf("cover %d: %d %s", i, res.status, res.body)
			}
		})
	}
	eventually(t, func() bool { return len(src.asked()) >= 10 })
	before := len(src.asked())
	if res := f.user.do(http.MethodGet, pages.Pages[0].Url, nil); res.status != 200 {
		t.Errorf("page: %d %s", res.status, res.body)
	}
	at := slices.IndexFunc(src.asked(), func(ref string) bool { return strings.HasPrefix(ref, "page:") })
	// In a second at most, on a busy machine too.
	if at < 0 || at > before+rate {
		t.Errorf("the page was image %d, asked for after %d", at, before)
	}
	all.Wait()
	if took := time.Since(begin); took < (covers-10)*time.Second/rate {
		t.Errorf("%d covers in %s: not at the source's rate", covers, took)
	}
	if n := len(src.asked()); n != covers+1 {
		t.Errorf("%d images fetched", n)
	}
}

// Covers take the source's image slots, both kinds of them. One the browser
// gave up while it waited is never fetched.
func TestCoversTakeImageSlots(t *testing.T) {
	t.Parallel()
	limit := oneSlot()
	limit.MaxImageConcurrencyPerSource = 1
	src, wrap := ordered(limit)
	f := newLibraryFixture(t, wrap)
	work := addOrbit(t, f.user).Work.Id.String()
	waitQuiet(t, f.h)
	hold := make(chan struct{})
	open := sync.OnceFunc(func() { close(hold) })
	defer open()
	src.set(func() { src.hold = hold })
	get := func(path string) <-chan int {
		done := make(chan int, 1)
		go func() { done <- f.user.do(http.MethodGet, path, nil).status }()
		return done
	}
	first := get(coverLink("test:first"))
	eventually(t, func() bool { return len(src.asked()) == 1 })

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, f.h.srv.URL+coverLink("test:left"), nil)
	req.Header.Set(APIKeyHeader, f.user.newAPIKey("read"))
	if res, err := http.DefaultClient.Do(req); err == nil {
		_ = res.Body.Close()
		t.Errorf("answered %d while the slot was taken", res.StatusCode)
	}
	ofWork := get("/api/v1/works/" + work + "/cover")
	time.Sleep(200 * time.Millisecond)
	if got := src.asked(); len(got) != 1 {
		t.Errorf("fetched past the limit: %q", got)
	}
	open()
	if a, b := <-first, <-ofWork; a != 200 || b != 200 {
		t.Errorf("covers: %d %d", a, b)
	}
	if got := src.asked(); len(got) != 2 || !strings.HasPrefix(got[1], "fake://cover/") {
		t.Errorf("fetched %q", got)
	}
}

// slotFree tells whether an image slot of fake:1001 is free now.
func slotFree(h *harness) bool {
	key := h.limits.For(plugins.ImageKey("fake:1001"))
	if !key.TryAcquire() {
		return false
	}
	key.ReleaseQueued()
	return true
}

// Covers that wait for the rate leave the slots to the pages people read.
func TestCoverWaitsForRateWithoutSlot(t *testing.T) {
	t.Parallel()
	limit := oneSlot()
	limit.MaxImageConcurrencyPerSource = 1
	limit.ImageRateLimit = perSecond(1)
	limit.ImageRateLimit.Period = durationpb.New(3 * time.Second)
	src, wrap := ordered(limit)
	f := newLibraryFixture(t, wrap)
	if res := f.user.do(http.MethodGet, coverLink("test:1"), nil); res.status != 200 {
		t.Fatalf("%d", res.status)
	}
	done := make(chan int, 1)
	go func() { done <- f.user.do(http.MethodGet, coverLink("test:2"), nil).status }()
	time.Sleep(300 * time.Millisecond) // it is in line by now
	free := slotFree(f.h)
	if len(src.asked()) == 1 && !free {
		t.Error("the cover holds the slot while it waits for the rate")
	}
	if status := <-done; status != 200 {
		t.Errorf("the cover: %d", status)
	}
}

// Of the covers that wait for an image slot one is in line for it, without
// using up the rate for the others, and a page goes before it.
func TestPageBeforeCoverAtImageSlot(t *testing.T) {
	t.Parallel()
	limit := oneSlot()
	limit.MaxImageConcurrencyPerSource = 1
	src, wrap := ordered(limit)
	f := newLibraryFixture(t, wrap)
	work := addOrbit(t, f.user).Work.Id.String()
	chs := waitChapters(t, f.user, work, threeChapters)
	pages := call[apigen.ChapterPages](f.user, http.MethodGet, "/api/v1/chapters/"+chs[0].Id.String()+"/pages", nil, 200)
	waitQuiet(t, f.h)
	hold := make(chan struct{})
	open := sync.OnceFunc(func() { close(hold) })
	defer open()
	src.set(func() { src.hold = hold })
	key := f.h.limits.For(plugins.ImageKey("fake:1001"))
	var all sync.WaitGroup
	get := func(path string) {
		all.Go(func() {
			if res := f.user.do(http.MethodGet, path, nil); res.status != 200 {
				t.Errorf("an image: %d", res.status)
			}
		})
	}
	get(coverLink("test:0"))
	eventually(t, func() bool { return len(src.asked()) == 1 })
	for i := range 3 {
		get(coverLink(fmt.Sprintf("test:%d", i+1)))
	}
	eventually(t, func() bool { return key.Waiting() > 0 })
	time.Sleep(200 * time.Millisecond)
	if n := key.Waiting(); n != 1 {
		t.Errorf("%d covers in line for the slot", n)
	}
	before := key.Waiting()
	get(pages.Pages[0].Url)
	eventually(t, func() bool { return key.Waiting() == before+1 })
	open()
	all.Wait()
	if got := src.asked(); len(got) != 5 || !strings.HasPrefix(got[1], "page:") {
		t.Errorf("fetched %q", got)
	}
}

// Who waits for a source's rate as a person, and who as background work.
func TestWhoWaitsForRate(t *testing.T) {
	t.Parallel()
	const every = 4 * time.Second
	const source, images = "source:fake:1001", "image:fake:1001"
	for name, c := range map[string]struct {
		key    string
		person bool
		ask    func(f libraryFixture, lib *library.Service, work, chapter string)
	}{
		"a chapter's pages": {source, true, func(f libraryFixture, _ *library.Service, _, chapter string) {
			f.user.do(http.MethodGet, "/api/v1/chapters/"+chapter+"/pages", nil)
		}},
		"a download's list": {source, false, func(f libraryFixture, _ *library.Service, work, chapter string) {
			f.admin.do(http.MethodPost, "/api/v1/works/"+work+"/downloads", map[string]any{"chapter_ids": []string{chapter}})
		}},
		"a download's pages": {images, false, func(f libraryFixture, _ *library.Service, work, chapter string) {
			f.admin.do(http.MethodPost, "/api/v1/works/"+work+"/downloads", map[string]any{"chapter_ids": []string{chapter}})
		}},
		"a cover": {images, false, func(f libraryFixture, _ *library.Service, _, _ string) {
			f.user.do(http.MethodGet, coverLink("test:1"), nil)
		}},
		"an import": {source, false, func(_ libraryFixture, lib *library.Service, _, _ string) {
			_, _ = lib.QueuedSeries(context.Background(), plugins.Viewer{Admin: true}, library.SourceRef{SourceID: "fake:1001", Key: "/series/1"})
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var lib *library.Service
			f := newLibraryFixtureOn(t, newHarness(t, func(d *Deps) { lib = d.Library }))
			work := addOrbit(t, f.user).Work.Id.String()
			chapter := waitChapters(t, f.user, work, threeChapters)[0].Id.String()
			waitQuiet(t, f.h)

			f.h.limits.Set(c.key, limits.Limit{Concurrency: 1, Every: every, Burst: 1})
			key := f.h.limits.For(c.key)
			if err := key.Wait(context.Background(), limits.Person); err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() { defer close(done); c.ask(f, lib, work, chapter) }()
			// A person's next request comes after those of other people, not
			// after background work.
			behind := false
			for deadline := time.Now().Add(every / 4); !behind && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
				behind = key.Delay() > every
			}
			if behind != c.person {
				t.Errorf("waits as a person: %v", behind)
			}
			<-done
		})
	}
}

// A cover that others wait before, whose turns at the rate fill its wait, says
// at once that the source is busy.
func TestCoverBehindCoversTooLate(t *testing.T) {
	t.Parallel()
	limit := oneSlot()
	limit.MaxImageConcurrencyPerSource = 1
	limit.ImageRateLimit = perSecond(1)
	limit.ImageRateLimit.Period = durationpb.New(11 * time.Second)
	_, wrap := ordered(limit)
	f := newLibraryFixture(t, wrap)
	if res := f.user.do(http.MethodGet, coverLink("test:1"), nil); res.status != 200 {
		t.Fatalf("%d", res.status)
	}
	// The next turns come in 11, 22 and 33 seconds. A cover waits 30, so two
	// can still be had.
	var others []chan int
	for _, ref := range []string{"test:2", "test:3"} {
		status := make(chan int, 1)
		go func() { status <- f.user.do(http.MethodGet, coverLink(ref), nil).status }()
		others = append(others, status)
		time.Sleep(300 * time.Millisecond) // it is in line by now
	}
	begin := time.Now()
	res := f.user.do(http.MethodGet, coverLink("test:4"), nil)
	if res.status != 429 || res.problem(t).Code != "source_busy" || res.header.Get("Retry-After") == "" {
		t.Errorf("%d %q", res.status, res.header)
	}
	if took := time.Since(begin); took > 5*time.Second {
		t.Errorf("told after %s", took)
	}
	for i, status := range others {
		if s := <-status; s != 200 {
			t.Errorf("cover %d in line: %d", i+1, s)
		}
	}
}

// A cover whose turn can't come in time says that the source is busy.
func TestCoverTooLate(t *testing.T) {
	t.Parallel()
	limit := oneSlot()
	limit.MaxImageConcurrencyPerSource = 1
	limit.ImageRateLimit = perSecond(1)
	limit.ImageRateLimit.Period = durationpb.New(time.Hour)
	_, wrap := ordered(limit)
	f := newLibraryFixture(t, wrap)
	if res := f.user.do(http.MethodGet, coverLink("test:1"), nil); res.status != 200 {
		t.Fatalf("%d", res.status)
	}
	begin := time.Now()
	for _, ref := range []string{"test:2", "test:3"} {
		res := f.user.do(http.MethodGet, coverLink(ref), nil)
		if res.status != 429 || res.problem(t).Code != "source_busy" || res.header.Get("Retry-After") == "" {
			t.Errorf("%s: %d %q", ref, res.status, res.header)
		}
	}
	// It leaves nothing taken: the next one is told at once, too, and the
	// slot is free.
	if took := time.Since(begin); took > 20*time.Second {
		t.Errorf("told after %s", took)
	}
	if !slotFree(f.h) {
		t.Error("the image slot is still taken")
	}
	// One that is there already needs no turn.
	if res := f.user.do(http.MethodGet, coverLink("test:1"), nil); res.status != 200 {
		t.Errorf("cached: %d", res.status)
	}
}
