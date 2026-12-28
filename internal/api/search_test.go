// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "github.com/panelarr/meta/gen/panelarr/meta/v1"
	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"
	sourcev1 "github.com/panelarr/source-api/gen/panelarr/source/v1"
	"github.com/panelarr/source-api/sdk/plugin"
	"github.com/panelarr/source-api/sdk/plugintest"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/panelarr/server/internal/api/apigen"
)

const searchSources = "/api/v1/search/sources"

func searchPath(source string) string { return searchSources + "/" + source }

func seriesPath(source, key string) string {
	return searchPath(source) + "/series?key=" + url.QueryEscape(key)
}

func query(q string) map[string]any { return map[string]any{"query": q} }

func searchableIDs(t *testing.T, c *client) []string {
	t.Helper()
	var ids []string
	for _, s := range call[apigen.SearchSourceList](c, http.MethodGet, searchSources, nil, 200).Sources {
		ids = append(ids, s.Id)
	}
	slices.Sort(ids)
	return ids
}

// found is what c is told about one series: by the search and by reading it.
// The two must agree.
func found(t *testing.T, c *client, source, q string) *apigen.SeriesWorkRef {
	t.Helper()
	page := call[apigen.SourceSeriesPage](c, http.MethodPost, searchPath(source), query(q), 200)
	if len(page.Series) != 1 {
		t.Fatalf("search %q: %+v", q, page.Series)
	}
	one := call[apigen.SearchSeries](c, http.MethodGet, seriesPath(source, page.Series[0].Key), nil, 200)
	a, b := page.Series[0].Work, one.Series.Work
	if (a == nil) != (b == nil) || (a != nil && *a != *b) {
		t.Fatalf("search marks %+v, the series %+v", a, b)
	}
	return a
}

func TestSearchSources(t *testing.T) {
	t.Parallel()
	f := newLibraryFixture(t)

	res := f.user.do(http.MethodGet, searchSources, nil)
	if res.status != 200 || strings.Contains(string(res.body), "enabled") || strings.Contains(string(res.body), "plugin_id") ||
		strings.Contains(string(res.body), "compat_ids") {
		t.Fatalf("list %d %s", res.status, res.body)
	}
	list := call[apigen.SearchSourceList](f.user, http.MethodGet, searchSources, nil, 200)
	i := slices.IndexFunc(list.Sources, func(s apigen.SearchSource) bool { return s.Id == "fake:1001" })
	if i < 0 || list.Sources[i].Name != "Example Comics" || list.Sources[i].Lang != "en" || list.Sources[i].Health.Status == "" {
		t.Fatalf("sources %+v", list.Sources)
	}

	page := call[apigen.SourceSeriesPage](f.user, http.MethodPost, searchPath("fake:1001"), query("orbit"), 200)
	if len(page.Series) != 1 || page.Series[0].Title != "A Quiet Orbit" || page.Series[0].Work != nil {
		t.Fatalf("search %+v", page)
	}
	one := call[apigen.SearchSeries](f.user, http.MethodGet, seriesPath("fake:1001", "/series/3"), nil, 200)
	if one.Series.Title != "A Quiet Orbit" || one.Series.Key != "/series/3" || len(one.Chapters) != 3 || one.Series.Work != nil {
		t.Fatalf("series %+v", one)
	}
	f.user.expectProblem(http.MethodGet, seriesPath("fake:1001", "/series/99"), nil, 404, CodeNotFound)
	f.user.expectProblem(http.MethodPost, searchPath("fake:1001"), query("   "), 400, CodeInvalidRequest)
	f.user.expectProblem(http.MethodPost, searchPath("fake:1001"), map[string]any{}, 400, CodeInvalidRequest)

	// Someone else's work is one the user can add; then it is in their library.
	other, _ := f.h.createUser(f.admin, "other", nil)
	entry := addOrbit(t, other)
	mark := found(t, f.user, "fake:1001", "orbit")
	if mark == nil || mark.WorkId != entry.Work.Id || mark.InLibrary {
		t.Fatalf("mark %+v", mark)
	}
	call[apigen.LibraryEntry](f.user, http.MethodPut, "/api/v1/library/"+mark.WorkId.String(), nil, 201)
	if mark = found(t, f.user, "fake:1001", "orbit"); mark == nil || !mark.InLibrary {
		t.Fatalf("mark %+v", mark)
	}
}

func TestSearchSourcesAuthorization(t *testing.T) {
	t.Parallel()
	f := newLibraryFixture(t)
	f.plugin.Sources[1].Source.ContentRating = sourcev1.ContentRating_CONTENT_RATING_NSFW
	call[apigen.Plugin](f.admin, http.MethodPost, "/api/v1/plugins/fake/sync", nil, 200)

	refused := func(c *client, source string, status int, code string) {
		t.Helper()
		c.expectProblem(http.MethodPost, searchPath(source), query("a"), status, code)
		c.expectProblem(http.MethodGet, seriesPath(source, "/series/1"), nil, status, code)
	}

	// Not allowed to add series, whatever else they may do.
	no, _ := f.h.createUser(f.admin, "no", map[string]any{"may_add": false, "may_manage_matches": true})
	no.expectProblem(http.MethodGet, searchSources, nil, 403, "grant_required")
	refused(no, "fake:1001", 403, "grant_required")

	// A source that isn't among the allowed ones.
	few, _ := f.h.createUser(f.admin, "few", map[string]any{"all_sources": false, "allowed_sources": []string{"fake:3001"}})
	if ids := searchableIDs(t, few); slices.Contains(ids, "fake:1001") {
		t.Errorf("allowed: %v", ids)
	}
	refused(few, "fake:1001", 404, CodeNotFound)

	// A source rated above the user's ceiling.
	if slices.Contains(searchableIDs(t, f.user), "fake:2001") {
		t.Error("lists a source above the ceiling")
	}
	refused(f.user, "fake:2001", 404, CodeNotFound)
	if !slices.Contains(searchableIDs(t, f.admin), "fake:2001") {
		t.Error("admin")
	}

	// A source turned off, for admins too.
	call[apigen.SourceInfo](f.admin, http.MethodPatch, "/api/v1/sources/fake:1001", map[string]any{"enabled": false}, 200)
	for _, c := range []*client{f.user, f.admin} {
		if slices.Contains(searchableIDs(t, c), "fake:1001") {
			t.Error("lists a source turned off")
		}
		refused(c, "fake:1001", 404, CodeNotFound)
	}
	refused(f.user, "fake:nothing", 404, CodeNotFound)
	if n := f.plugin.Calls()["Search"]; n != 0 {
		t.Errorf("%d refused searches reached the plugin", n)
	}
}

func explicitEntry(id, title string) *metav1.Entry {
	return &metav1.Entry{
		Id: id, Title: title, ContentRating: metadatav1.ContentRating_CONTENT_RATING_PORNOGRAPHIC,
		Type:   metadatav1.EntryType_ENTRY_TYPE_MANGA,
		Titles: []*metadatav1.Title{{Text: title, Language: "en", IsPrimary: true}},
	}
}

// TestSearchSourcesMarks: a work the caller may not see leaves no mark.
func TestSearchSourcesMarks(t *testing.T) {
	t.Parallel()
	f := newLibraryFixture(t)
	f.meta.AddEntry(explicitEntry("x1", "Paper Cranes"))
	attach := map[string]any{"entry_id": "x1", "source": map[string]any{"source_id": "fake:1001", "key": "/series/4"}}
	added := call[apigen.LibraryEntry](f.admin, http.MethodPost, "/api/v1/library", attach, 201)
	high, _ := f.h.createUser(f.admin, "high", map[string]any{"content_rating_ceiling": "pornographic"})
	if m := found(t, high, "fake:1001", "cranes"); m == nil || m.WorkId != added.Work.Id {
		t.Fatalf("mark %+v", m)
	}
	if m := found(t, f.user, "fake:1001", "cranes"); m != nil {
		t.Errorf("reveals a work above the ceiling: %+v", m)
	}

	// The instance's limit holds outside the library, for admins too.
	other, _ := f.h.createUser(f.admin, "other", nil)
	orbitEntry := addOrbit(t, other)
	call[apigen.CatalogSettings](f.admin, http.MethodPut, "/api/v1/system/catalog/settings", map[string]any{"hide_unrated": true}, 200)
	if m := found(t, f.user, "fake:1001", "orbit"); m != nil {
		t.Errorf("reveals an unrated work: %+v", m)
	}
	if m := found(t, other, "fake:1001", "orbit"); m == nil || m.WorkId != orbitEntry.Work.Id || !m.InLibrary {
		t.Errorf("own unrated work: %+v", m)
	}
}

// TestSearchSourcesHideUnrated: results carry no rating, so only sources
// rated safe are searched where unrated works are hidden.
func TestSearchSourcesHideUnrated(t *testing.T) {
	t.Parallel()
	f := newLibraryFixture(t)
	f.plugin.Sources[0].Source.ContentRating = sourcev1.ContentRating_CONTENT_RATING_MIXED
	call[apigen.Plugin](f.admin, http.MethodPost, "/api/v1/plugins/fake/sync", nil, 200)
	if !slices.Contains(searchableIDs(t, f.user), "fake:1001") {
		t.Fatal("a mixed source within the ceiling isn't listed")
	}
	call[apigen.CatalogSettings](f.admin, http.MethodPut, "/api/v1/system/catalog/settings", map[string]any{"hide_unrated": true}, 200)
	for _, c := range []*client{f.user, f.admin} {
		ids := searchableIDs(t, c)
		if slices.Contains(ids, "fake:1001") || !slices.Contains(ids, "fake:2001") {
			t.Errorf("sources %v", ids)
		}
		c.expectProblem(http.MethodPost, searchPath("fake:1001"), query("orbit"), 404, CodeNotFound)
		c.expectProblem(http.MethodGet, seriesPath("fake:1001", "/series/3"), nil, 404, CodeNotFound)
	}
}

// limitedSources declares a limit and holds or fails searches of one source.
type limitedSources struct {
	*plugintest.Fake
	limit *sourcev1.Limits

	mu            sync.Mutex
	running, most int
	searched      int
	// hold blocks searches of fake:1001 until it is closed.
	hold chan struct{}
	err  error
}

func (l *limitedSources) GetInfo(ctx context.Context, r *sourcev1.GetInfoRequest) (*sourcev1.GetInfoResponse, error) {
	res, err := l.Fake.GetInfo(ctx, r)
	if err == nil {
		res.Info.Limits = l.limit
	}
	return res, err
}

func (l *limitedSources) Search(ctx context.Context, r *sourcev1.SearchRequest) (*sourcev1.SearchResponse, error) {
	if r.GetSourceId() != "1001" {
		return l.Fake.Search(ctx, r)
	}
	l.mu.Lock()
	l.searched++
	l.running++
	l.most = max(l.most, l.running)
	hold, fail := l.hold, l.err
	l.mu.Unlock()
	defer func() { l.mu.Lock(); l.running--; l.mu.Unlock() }()
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if fail != nil {
		return nil, fail
	}
	return l.Fake.Search(ctx, r)
}

func (l *limitedSources) set(f func()) { l.mu.Lock(); defer l.mu.Unlock(); f() }

func (l *limitedSources) count() (searched, running, most int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.searched, l.running, l.most
}

func newLimitedFixture(t *testing.T, limit *sourcev1.Limits, wait time.Duration) (libraryFixture, *limitedSources) {
	t.Helper()
	var l *limitedSources
	h := newHarness(t, func(d *Deps) { d.Library.SetSearchWait(wait) })
	f := newLibraryFixtureOn(t, h, func(fk *plugintest.Fake) plugin.Plugin {
		l = &limitedSources{Fake: fk, limit: limit}
		return l
	})
	return f, l
}

// start searches in the background; the channel gives the status.
func start(c *client, source string) <-chan int {
	done := make(chan int, 1)
	go func() { done <- c.do(http.MethodPost, searchPath(source), query("orbit")).status }()
	return done
}

func eventually(t *testing.T, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
	}
}

func TestSearchSourceConcurrencyLimit(t *testing.T) {
	t.Parallel()
	f, l := newLimitedFixture(t, &sourcev1.Limits{MaxConcurrencyPerSource: 1}, time.Second)
	other, _ := f.h.createUser(f.admin, "other", nil)
	hold := make(chan struct{})
	l.set(func() { l.hold = hold })

	first := start(f.user, "fake:1001")
	eventually(t, func() bool { _, running, _ := l.count(); return running == 1 })
	res := other.do(http.MethodPost, searchPath("fake:1001"), query("orbit"))
	if res.status != 429 || res.problem(t).Code != "source_busy" || res.header.Get("Retry-After") == "" {
		t.Errorf("busy: %d %s", res.status, res.body)
	}
	// Another source isn't affected.
	call[apigen.SourceSeriesPage](other, http.MethodPost, searchPath("fake:2001"), query("bahn"), 200)
	close(hold)
	if status := <-first; status != 200 {
		t.Errorf("first search: %d", status)
	}
	call[apigen.SourceSeriesPage](other, http.MethodPost, searchPath("fake:1001"), query("orbit"), 200)
	if searched, _, most := l.count(); searched != 2 || most != 1 {
		t.Errorf("%d searches, %d at once", searched, most)
	}
}

// TestSearchSourceOneUser: one user's searches take one of a source's slots,
// so that somebody else still gets through.
func TestSearchSourceOneUser(t *testing.T) {
	t.Parallel()
	f, l := newLimitedFixture(t, &sourcev1.Limits{MaxConcurrencyPerSource: 2}, 500*time.Millisecond)
	other, _ := f.h.createUser(f.admin, "other", nil)
	hold := make(chan struct{})
	l.set(func() { l.hold = hold })

	first := start(f.user, "fake:1001")
	eventually(t, func() bool { _, running, _ := l.count(); return running == 1 })
	// Their second one waits for the first, not for the free slot.
	f.user.expectProblem(http.MethodPost, searchPath("fake:1001"), query("orbit"), 429, "source_busy")
	theirs := start(other, "fake:1001")
	eventually(t, func() bool { _, running, _ := l.count(); return running == 2 })
	close(hold)
	if a, b := <-first, <-theirs; a != 200 || b != 200 {
		t.Errorf("statuses %d %d", a, b)
	}
}

func TestSearchSourceRateLimit(t *testing.T) {
	t.Parallel()
	rate := &sourcev1.RateLimit{Requests: 1, Period: durationpb.New(time.Hour), Burst: 2, Scope: sourcev1.RateLimitScope_RATE_LIMIT_SCOPE_SOURCE}
	f, l := newLimitedFixture(t, &sourcev1.Limits{DefaultRateLimit: rate}, time.Second)
	call[apigen.SourceSeriesPage](f.user, http.MethodPost, searchPath("fake:1001"), query("orbit"), 200)
	call[apigen.SourceSeriesPage](f.user, http.MethodPost, searchPath("fake:1001"), query("orbit"), 200)
	f.user.expectProblem(http.MethodPost, searchPath("fake:1001"), query("orbit"), 429, "source_busy")
	f.user.expectProblem(http.MethodGet, seriesPath("fake:1001", "/series/3"), nil, 429, "source_busy")
	if searched, _, _ := l.count(); searched != 2 {
		t.Errorf("%d searches reached the source", searched)
	}
	if n := f.plugin.Calls()["GetSeries"]; n != 0 {
		t.Errorf("%d series reads reached the source", n)
	}
}

func TestSearchSourceFailing(t *testing.T) {
	t.Parallel()
	f, l := newLimitedFixture(t, &sourcev1.Limits{MaxConcurrencyPerSource: 1}, time.Second)
	l.set(func() { l.err = plugin.ErrSourceDown("site is down") })
	for range 2 { // a failure gives the turn back
		p := f.user.expectProblem(http.MethodPost, searchPath("fake:1001"), query("orbit"), 502, "source_failed")
		if deref(p.Detail) != "the source is unreachable or failing" {
			t.Errorf("detail %q", deref(p.Detail))
		}
	}
	call[apigen.SourceSeriesPage](f.user, http.MethodPost, searchPath("fake:2001"), query("bahn"), 200)
}
