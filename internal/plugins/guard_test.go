// SPDX-License-Identifier: GPL-3.0-or-later

package plugins_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sourcev1 "github.com/panelarr/source-api/gen/panelarr/source/v1"
	"github.com/panelarr/source-api/sdk/plugin"
	"github.com/panelarr/source-api/sdk/plugintest"

	"github.com/panelarr/server/internal/network"
	"github.com/panelarr/server/internal/plugins"
	"github.com/panelarr/server/internal/queue"
)

// siteRun is one run of a plugin whose calls would reach a site. It notes the
// ones that come while the source has no profile.
type siteRun struct {
	*plugintest.Fake
	w        *siteWorld
	instance string
}

// siteWorld is a plugin at one address that can restart.
type siteWorld struct {
	t       *testing.T
	fake    func() *plugintest.Fake
	run     atomic.Pointer[siteRun]
	handler atomic.Pointer[http.Handler]
	runs    atomic.Int64
	URL     string

	// old leaves out the instance ID; plain takes no profiles; jobs has jobs.
	old, plain, jobs bool
	// pushDelay is how long a push takes.
	pushDelay atomic.Int64
	// iconTo redirects the icon route.
	iconTo atomic.Value

	mu      sync.Mutex
	refuse  map[string]bool // sources whose pushes fail
	pushes  map[string]int
	direct  []string // calls without a profile
	reached int
	// versions is the X-Version header of the profile at each call.
	versions []string
}

func (w *siteWorld) restart() {
	run := &siteRun{Fake: w.fake(), w: w}
	n := w.runs.Add(1)
	if !w.old {
		run.instance = fmt.Sprintf("run-%d", n)
	}
	h := plugin.NewHandler(run, key, plugin.Route{Pattern: "GET /icon/{id}", Handler: http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		run.site("icon", r.PathValue("id"))
		if to, _ := w.iconTo.Load().(string); to != "" {
			http.Redirect(rw, r, to, http.StatusFound)
			return
		}
		rw.Header().Set("Content-Type", "image/png")
		_, _ = io.WriteString(rw, "icon")
	})})
	w.run.Store(run)
	w.handler.Store(&h)
}

func (w *siteWorld) setRefuse(ids ...string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.refuse = map[string]bool{}
	for _, id := range ids {
		w.refuse[id] = true
	}
}

// seen returns and clears what reached the site.
func (w *siteWorld) seen() (reached int, direct []string, pushes map[string]int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	reached, direct, pushes = w.reached, w.direct, w.pushes
	w.reached, w.direct, w.pushes = 0, nil, map[string]int{}
	return reached, direct, pushes
}

func (r *siteRun) site(call, source string) {
	r.w.mu.Lock()
	defer r.w.mu.Unlock()
	r.w.reached++
	r.w.versions = append(r.w.versions, r.Profile(source).GetHeaders()["X-Version"])
	if r.Profile(source) == nil {
		r.w.direct = append(r.w.direct, call+" "+source)
	}
}

func (r *siteRun) GetInfo(ctx context.Context, q *sourcev1.GetInfoRequest) (*sourcev1.GetInfoResponse, error) {
	res, err := r.Fake.GetInfo(ctx, q)
	if r.w.plain && err == nil {
		res.Info.CommonServices = nil
	}
	if r.w.jobs && err == nil {
		res.Info.Capabilities = append(res.Info.Capabilities, sourcev1.PluginCapability_PLUGIN_CAPABILITY_JOBS)
	}
	return res, err
}

func (r *siteRun) Health(context.Context, *sourcev1.HealthRequest) (*sourcev1.HealthResponse, error) {
	return &sourcev1.HealthResponse{Status: sourcev1.HealthStatus_HEALTH_STATUS_SERVING, InstanceId: r.instance}, nil
}

func (r *siteRun) ListSources(ctx context.Context, q *sourcev1.ListSourcesRequest) (*sourcev1.ListSourcesResponse, error) {
	res, err := r.Fake.ListSources(ctx, q)
	for _, s := range res.GetSources() {
		s.IconUrl = "/icon/" + s.GetId()
	}
	return res, err
}

func (r *siteRun) SetNetworkProfile(ctx context.Context, q *sourcev1.SetNetworkProfileRequest) (*sourcev1.SetNetworkProfileResponse, error) {
	time.Sleep(time.Duration(r.w.pushDelay.Load()))
	r.w.mu.Lock()
	r.w.pushes[q.GetSourceId()]++
	refused := r.w.refuse[q.GetSourceId()]
	r.w.mu.Unlock()
	if refused {
		return nil, plugin.Errorf(plugin.CodeInternal, "no room for a profile")
	}
	return r.Fake.SetNetworkProfile(ctx, q)
}

func (r *siteRun) Popular(ctx context.Context, q *sourcev1.PopularRequest) (*sourcev1.PopularResponse, error) {
	r.site("popular", q.GetSourceId())
	return r.Fake.Popular(ctx, q)
}

func (r *siteRun) Latest(ctx context.Context, q *sourcev1.LatestRequest) (*sourcev1.LatestResponse, error) {
	r.site("latest", q.GetSourceId())
	return r.Fake.Latest(ctx, q)
}

func (r *siteRun) Search(ctx context.Context, q *sourcev1.SearchRequest) (*sourcev1.SearchResponse, error) {
	r.site("search", q.GetSourceId())
	return r.Fake.Search(ctx, q)
}

func (r *siteRun) GetSeries(ctx context.Context, q *sourcev1.GetSeriesRequest) (*sourcev1.GetSeriesResponse, error) {
	r.site("series", q.GetSourceId())
	return r.Fake.GetSeries(ctx, q)
}

func (r *siteRun) ListChapters(ctx context.Context, q *sourcev1.ListChaptersRequest) (*sourcev1.ListChaptersResponse, error) {
	r.site("chapters", q.GetSourceId())
	return r.Fake.ListChapters(ctx, q)
}

func (r *siteRun) ListPages(ctx context.Context, q *sourcev1.ListPagesRequest) (*sourcev1.ListPagesResponse, error) {
	r.site("pages", q.GetSourceId())
	return r.Fake.ListPages(ctx, q)
}

func (r *siteRun) FetchImage(ctx context.Context, q *sourcev1.FetchImageRequest, send plugin.ImageSendFunc) error {
	r.site("image", q.GetSourceId())
	return r.Fake.FetchImage(ctx, q, send)
}

func (r *siteRun) ResolveUrl(ctx context.Context, q *sourcev1.ResolveUrlRequest) (*sourcev1.ResolveUrlResponse, error) { //nolint:revive // named after the RPC
	r.all(ctx, "resolve")
	return r.Fake.ResolveUrl(ctx, q)
}

// all is a call that goes through every source the plugin lists.
func (r *siteRun) all(ctx context.Context, call string) {
	res, err := r.Fake.ListSources(ctx, &sourcev1.ListSourcesRequest{})
	if err != nil {
		r.w.t.Error(err)
	}
	for _, s := range res.GetSources() {
		r.site(call, s.GetId())
	}
}

// RunJob is a job that goes through every source the plugin has.
func (r *siteRun) RunJob(ctx context.Context, _ *sourcev1.RunJobRequest) (*sourcev1.RunJobResponse, error) {
	r.all(ctx, "job")
	return &sourcev1.RunJobResponse{}, nil
}

// newSiteWorld registers a restartable plugin, with a VPN profile (behind a
// proxy) that isn't assigned yet. Nothing syncs or pushes by itself.
func newSiteWorld(t *testing.T, change func(*siteWorld)) (*plugins.Host, *network.Service, env, *siteWorld) {
	t.Helper()
	ctx := context.Background()
	h, e := newHost(t)
	n := withNetwork(h, e)
	w := &siteWorld{t: t, fake: plugintest.New, pushes: map[string]int{}}
	if change != nil {
		change(w)
	}
	w.serve()
	if _, err := h.Register(ctx, plugins.NewPlugin{URL: w.URL, APIKey: key}); err != nil {
		t.Fatal(err)
	}
	if _, err := n.CreateProxy(ctx, network.ProxyInput{ID: "nl", Name: "NL", URL: "http://127.0.0.1:1", Username: "u", Password: "pw-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := n.CreateProfile(ctx, network.Profile{ID: "vpn", Name: "VPN", ProxyID: "nl"}); err != nil {
		t.Fatal(err)
	}
	return h, n, e, w
}

// serve starts the plugin at an address of its own.
func (w *siteWorld) serve() {
	w.restart()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		(*w.handler.Load()).ServeHTTP(rw, r)
	}))
	srv.Config.Protocols = new(http.Protocols)
	srv.Config.Protocols.SetHTTP1(true)
	srv.Config.Protocols.SetUnencryptedHTTP2(true)
	srv.Start()
	w.t.Cleanup(srv.Close)
	w.URL = srv.URL
}

func withNetwork(h *plugins.Host, e env) *network.Service {
	h.SetRecheck()
	n := network.New(e.st, e.box, nil)
	h.SetNetwork(n, queue.New(e.st, nil, nil, nil, nil))
	return n
}

func assign(t *testing.T, n *network.Service, kind, id string) {
	t.Helper()
	if _, err := n.Assign(context.Background(), kind, id, "vpn"); err != nil {
		t.Fatal(err)
	}
}

func popular(h *plugins.Host, source string) error {
	_, err := h.Popular(context.Background(), admin(), source, 1)
	return err
}

func wantNoProfile(t *testing.T, err error) {
	t.Helper()
	var notReady *plugins.NotReadyError
	if !errors.As(err, &notReady) || notReady.Reason != "the plugin hasn't taken this source's network profile" {
		t.Fatalf("got %v", err)
	}
}

func pushState(t *testing.T, n *network.Service, source string) string {
	t.Helper()
	ps, err := n.Pushes(context.Background(), network.KindSource)
	if err != nil {
		t.Fatal(err)
	}
	p, ok := ps[source]
	switch {
	case !ok:
		return ""
	case p.Error != "":
		return "failed"
	}
	return "pushed"
}

// Whatever comes first after a restart between two syncs, the source has its
// profile before the plugin does anything for it.
func TestCallsAfterARestartKeepTheProfile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, n, _, w := newSiteWorld(t, nil)
	assign(t, n, network.KindPlugin, "fake")
	if _, err := h.Sync(ctx, "fake"); err != nil {
		t.Fatal(err)
	}
	const id = "fake:1001"
	se := w.run.Load().Sources[0].Series[0]
	chapter := se.Chapters[0].Chapter.GetKey()
	for name, f := range map[string]func() error{
		"popular": func() error { return popular(h, id) },
		"latest":  func() error { _, err := h.Latest(ctx, admin(), id, 1); return err },
		"search":  func() error { _, err := h.Search(ctx, admin(), id, "a", 1, nil); return err },
		"series":  func() error { _, err := h.Series(ctx, admin(), id, se.Series.GetKey()); return err },
		"chapters": func() error {
			_, err := h.ListChapters(ctx, admin(), id, se.Series.GetKey(), true)
			return err
		},
		"pages": func() error { _, err := h.Pages(ctx, admin(), id, chapter); return err },
		"image": func() error { _, _, err := h.Image(ctx, admin(), id, "page:"+chapter+"/0"); return err },
		"download": func() error {
			_, _, err := h.PageImage(ctx, admin(), id, "page:"+chapter+"/0", func(context.Context) error { return nil })
			return err
		},
		"icon":    func() error { _, _, err := h.SourceIcon(ctx, admin(), id, "/icon/1001"); return err },
		"resolve": func() error { _, err := h.ResolveURL(ctx, admin(), se.Series.GetUrl()); return err },
	} {
		w.restart()
		w.seen()
		if err := f(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		reached, direct, pushes := w.seen()
		if reached == 0 || len(direct) > 0 {
			t.Errorf("%s: reached %d, without a profile: %v", name, reached, direct)
		}
		// Only what the call can touch: any source for a URL, else its own.
		if want := name == "resolve"; (pushes["2001"] > 0) != want || pushes["1001"] != 1 {
			t.Errorf("%s: pushes %v", name, pushes)
		}
	}
}

func TestSourceWaitsForAFailedPush(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, n, e, w := newSiteWorld(t, nil)
	assign(t, n, network.KindSource, "fake:1001")
	w.setRefuse("1001")
	w.seen()

	// Never pushed, then failing at each call and sync.
	wantNoProfile(t, popular(h, "fake:1001"))
	if st := pushState(t, n, "fake:1001"); st != "failed" {
		t.Fatalf("state %q", st)
	}
	if _, err := h.Sync(ctx, "fake"); err != nil {
		t.Fatal(err)
	}
	wantNoProfile(t, popular(h, "fake:1001"))
	_, _, err := h.SourceIcon(ctx, admin(), "fake:1001", "/icon/1001")
	wantNoProfile(t, err)
	if reached, _, _ := w.seen(); reached != 0 {
		t.Fatalf("the site was reached %d times", reached)
	}
	// A source without a profile isn't held up.
	if err := popular(h, "fake:2001"); err != nil {
		t.Fatal(err)
	}

	// Neither does a restarted server use it.
	h2 := plugins.NewHost(e.st, e.box, plugins.RemoteDialer, nil)
	withNetwork(h2, e)
	w.seen()
	if err := h2.Load(ctx); err != nil {
		t.Fatal(err)
	}
	wantNoProfile(t, popular(h2, "fake:1001"))
	if reached, _, _ := w.seen(); reached != 0 {
		t.Fatal("the site was reached after a server start")
	}

	// Once the plugin takes it, the next call works.
	w.setRefuse()
	if err := popular(h2, "fake:1001"); err != nil {
		t.Fatal(err)
	}
	if _, direct, _ := w.seen(); len(direct) > 0 || pushState(t, n, "fake:1001") != "pushed" {
		t.Fatalf("direct %v, state %q", direct, pushState(t, n, "fake:1001"))
	}
}

func TestNewSourceWaitsForItsProfile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, n, _, w := newSiteWorld(t, func(w *siteWorld) {
		w.fake = func() *plugintest.Fake {
			f := plugintest.New()
			f.Sources = f.Sources[:1]
			return f
		}
	})
	assign(t, n, network.KindPlugin, "fake")
	if err := popular(h, "fake:1001"); err != nil {
		t.Fatal(err)
	}
	w.fake = plugintest.New
	w.setRefuse("2001")
	w.restart()
	w.seen()
	if _, err := h.Sync(ctx, "fake"); err != nil {
		t.Fatal(err)
	}
	wantNoProfile(t, popular(h, "fake:2001"))
	if err := popular(h, "fake:1001"); err != nil {
		t.Fatal(err)
	}
	w.setRefuse()
	if err := popular(h, "fake:2001"); err != nil {
		t.Fatal(err)
	}
	if _, direct, _ := w.seen(); len(direct) > 0 {
		t.Fatalf("without a profile: %v", direct)
	}
}

// Without a profile, and with plugins that don't take one or don't say which
// instance they are, sources work as they did.
func TestCallsWithoutProfiles(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		change func(*siteWorld)
		assign bool
	}{
		"nothing assigned":  {nil, false},
		"takes no profiles": {func(w *siteWorld) { w.plain = true }, true},
		"no instance ID":    {func(w *siteWorld) { w.old = true }, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h, n, _, w := newSiteWorld(t, c.change)
			if c.assign {
				assign(t, n, network.KindPlugin, "fake")
			}
			for range 2 {
				if err := popular(h, "fake:1001"); err != nil {
					t.Fatal(err)
				}
				if _, _, err := h.SourceIcon(context.Background(), admin(), "fake:1001", "/icon/1001"); err != nil {
					t.Fatal(err)
				}
				w.restart()
			}
			if reached, _, pushes := w.seen(); reached != 4 || len(pushes) > 0 {
				t.Fatalf("reached %d, pushes %v", reached, pushes)
			}
		})
	}
}

// A plugin without an instance ID that takes profiles: its restart shows at
// the next sync only when it was seen down, as before; a source is still not
// used before its first push.
func TestOldPluginTakesProfilesFirst(t *testing.T) {
	t.Parallel()
	h, n, _, w := newSiteWorld(t, func(w *siteWorld) { w.old = true })
	assign(t, n, network.KindPlugin, "fake")
	w.setRefuse("1001")
	wantNoProfile(t, popular(h, "fake:1001"))
	w.setRefuse()
	if err := popular(h, "fake:1001"); err != nil {
		t.Fatal(err)
	}
	if _, direct, _ := w.seen(); len(direct) > 0 {
		t.Fatalf("without a profile: %v", direct)
	}
}

func TestFirstCallsShareOnePush(t *testing.T) {
	t.Parallel()
	h, n, _, w := newSiteWorld(t, nil)
	assign(t, n, network.KindPlugin, "fake")
	w.pushDelay.Store(int64(200 * time.Millisecond))
	first := func() (errs []error) {
		var wg sync.WaitGroup
		errs = make([]error, 5)
		for i := range errs {
			wg.Go(func() { errs[i] = popular(h, "fake:1001") })
		}
		wg.Wait()
		return errs
	}
	w.restart()
	w.seen()
	if err := errors.Join(first()...); err != nil {
		t.Fatal(err)
	}
	reached, direct, pushes := w.seen()
	if reached != 5 || len(direct) > 0 || pushes["1001"] != 1 || pushes["2001"] != 0 {
		t.Fatalf("reached %d, direct %v, pushes %v", reached, direct, pushes)
	}
	// They share a failure too.
	w.setRefuse("1001")
	w.restart()
	for _, err := range first() {
		wantNoProfile(t, err)
	}
	if reached, _, pushes := w.seen(); reached != 0 || pushes["1001"] != 1 {
		t.Fatalf("reached %d, pushes %v", reached, pushes)
	}
}

// A plugin that restarts under every call isn't asked forever.
func TestPluginThatKeepsRestarting(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, _, _, w := newSiteWorld(t, nil)
	if err := popular(h, "fake:1001"); err != nil {
		t.Fatal(err)
	}
	// Each Health answer is another instance's; calls are refused.
	inner := *w.handler.Load()
	var flapping http.Handler = http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/Popular") {
			r.Header.Set(plugin.ExpectInstanceHeader, "gone")
		}
		inner.ServeHTTP(rw, r)
	})
	w.handler.Store(&flapping)
	w.seen()
	var notReady *plugins.NotReadyError
	if err := popular(h, "fake:1001"); !errors.As(err, &notReady) {
		t.Fatalf("got %v", err)
	}
	if reached, _, _ := w.seen(); reached != 0 {
		t.Fatal("the site was reached")
	}
	// Not for good.
	w.handler.Store(&inner)
	if _, err := h.Popular(ctx, admin(), "fake:1001", 1); err != nil {
		t.Fatal(err)
	}
}

// A profile edited while in use reaches the plugin before the source's next
// call, not only with the push that follows the change.
func TestEditedProfileIsHandedOverBeforeUse(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, n, _, w := newSiteWorld(t, nil)
	assign(t, n, network.KindPlugin, "fake")
	if _, err := h.Sync(ctx, "fake"); err != nil {
		t.Fatal(err)
	}
	edit := func(version string) {
		t.Helper()
		// The push this queues doesn't run: the test's queue isn't started.
		if _, err := n.ReplaceProfile(ctx, "vpn", network.Profile{
			ID: "vpn", Name: "VPN", ProxyID: "nl", Headers: map[string]string{"X-Version": version},
		}); err != nil {
			t.Fatal(err)
		}
	}
	calledWith := func() []string {
		w.mu.Lock()
		defer w.mu.Unlock()
		v := w.versions
		w.versions = nil
		return v
	}
	calledWith()
	w.seen()
	edit("2")
	for range 2 {
		if err := popular(h, "fake:1001"); err != nil {
			t.Fatal(err)
		}
	}
	if v := calledWith(); !slices.Equal(v, []string{"2", "2"}) {
		t.Fatalf("called with versions %q", v)
	}
	if _, _, pushes := w.seen(); pushes["1001"] != 1 || pushes["2001"] != 0 {
		t.Fatalf("pushes %v", pushes)
	}

	// Not taking the new version is not having the profile.
	w.setRefuse("1001")
	edit("3")
	wantNoProfile(t, popular(h, "fake:1001"))
	if reached, _, _ := w.seen(); reached != 0 {
		t.Fatal("the site was reached with the old version")
	}
	w.setRefuse()
	calledWith()
	if err := popular(h, "fake:1001"); err != nil {
		t.Fatal(err)
	}
	if v := calledWith(); !slices.Equal(v, []string{"3"}) {
		t.Fatalf("called with versions %q", v)
	}
}

func TestPushTaskGoesOnAfterAPluginError(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, n, e, w := newSiteWorld(t, nil)
	other := &siteWorld{t: t, fake: plugintest.New, pushes: map[string]int{}}
	other.serve()
	if _, err := h.Register(ctx, plugins.NewPlugin{ID: "zeta", URL: other.URL, APIKey: key}); err != nil {
		t.Fatal(err)
	}
	var also atomic.Int64
	h.SetNetwork(n, queue.New(e.st, nil, nil, nil, nil), func(context.Context) error {
		also.Add(1)
		return nil
	})
	// The first plugin looks restarted at every push.
	inner := *w.handler.Load()
	var flapping http.Handler = http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/SetNetworkProfile") {
			r.Header.Set(plugin.ExpectInstanceHeader, "gone")
		}
		inner.ServeHTTP(rw, r)
	})
	w.handler.Store(&flapping)
	assign(t, n, network.KindGlobal, "")
	other.seen()
	if err := h.RunNetworkPush(ctx); err == nil || !strings.Contains(err.Error(), "plugin fake") {
		t.Fatalf("got %v", err)
	}
	if _, _, pushes := other.seen(); pushes["1001"] != 1 || pushes["2001"] != 1 {
		t.Fatalf("the second plugin got %v", pushes)
	}
	if also.Load() != 1 {
		t.Fatal("the metadata service got nothing")
	}
}

// A source the plugin got since the last sync has its profile before a job or
// a URL lookup, which can use any source, runs.
func TestSourceListedSinceTheLastSync(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, call := range map[string]func(*plugins.Host, string) error{
		"job": func(h *plugins.Host, _ string) error {
			_, err := h.RunJob(ctx, "fake", "source-health", nil, "admin")
			return err
		},
		"URL lookup": func(h *plugins.Host, url string) error {
			_, err := h.ResolveURL(ctx, admin(), url)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h, n, _, w := newSiteWorld(t, func(w *siteWorld) {
				w.jobs = true
				w.fake = func() *plugintest.Fake {
					f := plugintest.New()
					f.Sources = f.Sources[:1]
					return f
				}
			})
			assign(t, n, network.KindPlugin, "fake")
			if _, err := h.Sync(ctx, "fake"); err != nil {
				t.Fatal(err)
			}
			url := w.run.Load().Sources[0].Series[0].Series.GetUrl()
			// Installed on the plugin's side.
			w.run.Load().Sources = plugintest.New().Sources
			w.setRefuse("2001")
			w.seen()
			wantNoProfile(t, call(h, url))
			if reached, _, _ := w.seen(); reached != 0 {
				t.Fatalf("the site was reached %d times", reached)
			}
			w.setRefuse()
			if err := call(h, url); err != nil {
				t.Fatal(err)
			}
			if reached, direct, pushes := w.seen(); reached != 2 || len(direct) > 0 || pushes["2001"] != 1 {
				t.Fatalf("reached %d, without a profile %v, pushes %v", reached, direct, pushes)
			}
		})
	}
}

// A lookup that couldn't ask a plugin says why, not that nothing knows the URL.
func TestLookupDuringAFailedPush(t *testing.T) {
	t.Parallel()
	h, n, _, w := newSiteWorld(t, nil)
	assign(t, n, network.KindPlugin, "fake")
	w.setRefuse("1001")
	_, err := h.ResolveURL(context.Background(), admin(), w.run.Load().Sources[0].Series[0].Series.GetUrl())
	wantNoProfile(t, err)
}

// Icons on other addresses follow the source's profile.
func TestIconsElsewhere(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, n, _, w := newSiteWorld(t, nil)
	var direct, proxied atomic.Int64
	var proxyAuth atomic.Value
	elsewhere := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		direct.Add(1)
		if r.Header.Get("Authorization") != "" {
			t.Error("the plugin's key went elsewhere")
		}
		_, _ = io.WriteString(rw, "direct")
	}))
	t.Cleanup(elsewhere.Close)
	proxy := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		proxied.Add(1)
		proxyAuth.Store(r.Header.Get("Proxy-Authorization"))
		if r.URL.Path == "/moved.png" {
			http.Redirect(rw, r, "http://icons.example/there.png", http.StatusFound)
			return
		}
		_, _ = io.WriteString(rw, "proxied")
	}))
	t.Cleanup(proxy.Close)
	icon := func(ref string) (string, error) {
		_, r, err := h.SourceIcon(ctx, admin(), "fake:1001", ref)
		if err != nil {
			return "", err
		}
		b, err := io.ReadAll(r)
		return string(b), err
	}
	want := func(what, ref, body string, d, p int64) {
		t.Helper()
		direct.Store(0)
		proxied.Store(0)
		got, err := icon(ref)
		if body == "" && !errors.Is(err, plugins.ErrNotFound) || body != "" && err != nil || got != body {
			t.Errorf("%s: %q, %v", what, got, err)
		}
		if direct.Load() != d || proxied.Load() != p {
			t.Errorf("%s: %d direct, %d proxied requests", what, direct.Load(), proxied.Load())
		}
	}

	want("no profile", elsewhere.URL+"/a.png", "direct", 1, 0)
	w.iconTo.Store(elsewhere.URL + "/a.png")
	want("no profile, redirected", "/icon/1001", "direct", 1, 0)

	// A profile without a proxy: not fetched, also not by a redirect.
	if _, err := n.CreateProfile(ctx, network.Profile{ID: "slow", Name: "Slow", Concurrency: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Assign(ctx, network.KindSource, "fake:1001", "slow"); err != nil {
		t.Fatal(err)
	}
	want("no proxy", elsewhere.URL+"/a.png", "", 0, 0)
	want("no proxy, redirected", "/icon/1001", "", 0, 0)

	pu, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.CreateProxy(ctx, network.ProxyInput{ID: "here", Name: "Here", URL: pu.String(), Username: "u", Password: "pw-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := n.CreateProfile(ctx, network.Profile{ID: "via", Name: "Via", ProxyID: "here"}); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Assign(ctx, network.KindSource, "fake:1001", "via"); err != nil {
		t.Fatal(err)
	}
	want("proxy", "http://icons.example/a.png", "proxied", 0, 1)
	if a, _ := proxyAuth.Load().(string); a == "" {
		t.Error("the proxy got no credentials")
	}
	want("proxy, redirected", "http://icons.example/moved.png", "proxied", 0, 2)
	w.iconTo.Store("http://icons.example/a.png")
	want("proxy, redirected by the plugin", "/icon/1001", "proxied", 0, 1)

	// A proxy that is down is no reason to go without, nor quoted.
	proxy.Close()
	if _, err := icon(elsewhere.URL + "/a.png"); err == nil || strings.Contains(err.Error(), "pw-1") {
		t.Errorf("proxy down: %v", err)
	}
	if direct.Load() != 0 {
		t.Error("fetched without the proxy")
	}
}
