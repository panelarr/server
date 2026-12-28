// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	metav1 "github.com/panelarr/meta/gen/panelarr/meta/v1"
	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"

	sourcev1 "github.com/panelarr/source-api/gen/panelarr/source/v1"
	"github.com/panelarr/source-api/sdk/plugin"
	"github.com/panelarr/source-api/sdk/plugintest"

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

// TestSearchSourcesMarksMatchedLater: the mark follows a work without an entry
// that is matched later: while it waits for an admin, once it has the entry
// and its rating, taken back, and joined into the entry's own work.
func TestSearchSourcesMarksMatchedLater(t *testing.T) {
	t.Parallel()
	f := newLibraryFixture(t)
	fixer, _ := f.h.createUser(f.admin, "fixer", map[string]any{"may_manage_matches": true, "content_rating_ceiling": "pornographic"})
	other, _ := f.h.createUser(f.admin, "other", nil)
	work := addOrbit(t, f.user).Work.Id
	waitQuiet(t, f.h)
	want := func(when string, c *client, work uuid.UUID, inLibrary bool) {
		t.Helper()
		if m := found(t, c, "fake:1001", "orbit"); m == nil || m.WorkId != work || m.InLibrary != inLibrary {
			t.Errorf("%s: mark %+v, want %s, in the library %v", when, m, work, inLibrary)
		}
	}

	// Its follower would lose sight of it: an admin has to decide.
	f.meta.AddEntry(orbitEntry("adult", ratedAdult))
	if res := matchTo(fixer, work, "adult"); res.State != "waiting" {
		t.Fatalf("result %+v", res)
	}
	want("waiting", f.user, work, true)
	want("waiting", other, work, false)

	// The admin does it: the work has a rating now.
	call[apigen.WorkEntryResult](f.admin, http.MethodPut, entryPath(work),
		map[string]any{"entry_id": "adult", "revision": preview(f.admin, work, "adult").Revision, "force": true}, 200)
	want("matched", fixer, work, false)
	for _, c := range []*client{f.user, other} {
		if m := found(t, c, "fake:1001", "orbit"); m != nil {
			t.Errorf("reveals a work above the ceiling: %+v", m)
		}
	}

	call[struct{}](f.admin, http.MethodDelete, entryPath(work), nil, 204)
	want("taken back", f.user, work, true)
	want("taken back", other, work, false)

	// Joined into the work that has the entry.
	f.meta.AddEntry(orbitEntry("safe", ratedSafe))
	into := call[apigen.LibraryEntry](other, http.MethodPost, "/api/v1/library", map[string]any{"entry_id": "safe"}, 201).Work.Id
	waitQuiet(t, f.h) // a join waits for the matching of either work
	if res := matchTo(fixer, work, "safe"); res.State != "joining" {
		t.Fatalf("result %+v", res)
	}
	waitQuiet(t, f.h)
	want("joined", f.user, into, true)
	want("joined", other, into, true)
	want("joined", fixer, into, false)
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
	// latency is how long a search of fake:1001 takes.
	latency time.Duration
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
	hold, fail, latency := l.hold, l.err, l.latency
	l.mu.Unlock()
	defer func() { l.mu.Lock(); l.running--; l.mu.Unlock() }()
	time.Sleep(latency)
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
	if res.status != 429 || res.problem(t).Code != "source_busy" || res.header.Get("Retry-After") != "5" {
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
	// The wait named is the one until the source's rate allows a request.
	res := f.user.do(http.MethodPost, searchPath("fake:1001"), query("orbit"))
	if after, err := strconv.Atoi(res.header.Get("Retry-After")); err != nil || after < 3000 || after > 3600 {
		t.Errorf("Retry-After %q", res.header.Get("Retry-After"))
	}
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

// A series read is two requests to the source, and both keep its rate.
func TestSearchSourceSeriesKeepsTheRate(t *testing.T) {
	t.Parallel()
	rate := &sourcev1.RateLimit{Requests: 1, Period: durationpb.New(time.Hour), Burst: 1, Scope: sourcev1.RateLimitScope_RATE_LIMIT_SCOPE_SOURCE}
	f, _ := newLimitedFixture(t, &sourcev1.Limits{DefaultRateLimit: rate}, time.Second)
	f.user.expectProblem(http.MethodGet, seriesPath("fake:1001", "/series/3"), nil, 429, "source_busy")
	if calls := f.plugin.Calls(); calls["GetSeries"] != 1 || calls["ListChapters"] != 0 {
		t.Errorf("calls %v", calls)
	}
}

// A source that doesn't answer is given up on, and its slot comes back.
func TestSearchSourceNoAnswer(t *testing.T) {
	t.Parallel()
	var l *limitedSources
	h := newHarness(t, func(d *Deps) { d.Library.SetSearchCallTimeout(500 * time.Millisecond) })
	f := newLibraryFixtureOn(t, h, func(fk *plugintest.Fake) plugin.Plugin {
		l = &limitedSources{Fake: fk, limit: &sourcev1.Limits{MaxConcurrencyPerSource: 1}}
		return l
	})
	l.set(func() { l.hold = make(chan struct{}) })
	f.user.expectProblem(http.MethodPost, searchPath("fake:1001"), query("orbit"), 502, "source_failed")
	l.set(func() { l.hold = nil })
	call[apigen.SourceSeriesPage](f.user, http.MethodPost, searchPath("fake:1001"), query("orbit"), 200)
}

// People who search one source without a pause don't keep its update checks
// from running.
func TestSearchSourceLeavesRoomForChecks(t *testing.T) {
	t.Parallel()
	for name, slots := range map[string]uint32{"one slot": 1, "two slots": 2} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// A rate that doesn't get in the way: the slots are at stake.
			rate := &sourcev1.RateLimit{Requests: 1000, Period: durationpb.New(time.Second), Burst: 1000, Scope: sourcev1.RateLimitScope_RATE_LIMIT_SCOPE_SOURCE}
			f, l := newLimitedFixture(t, &sourcev1.Limits{MaxConcurrencyPerSource: slots, DefaultRateLimit: rate}, 5*time.Second)
			work := addOrbit(t, f.user).Work.Id.String()
			waitQuiet(t, f.h)
			users := []*client{f.user}
			for i := range 2 * slots {
				c, _ := f.h.createUser(f.admin, fmt.Sprintf("searcher%d", i), nil)
				users = append(users, c)
			}
			// A source that takes a moment to answer: somebody is always waiting.
			l.set(func() { l.latency = 100 * time.Millisecond })
			var (
				stop atomic.Bool
				wg   sync.WaitGroup
			)
			for _, c := range users {
				wg.Go(func() {
					for !stop.Load() {
						c.do(http.MethodPost, searchPath("fake:1001"), query("orbit"))
					}
				})
			}
			defer wg.Wait()
			defer stop.Store(true)
			eventually(t, func() bool { searched, _, _ := l.count(); return searched > len(users) })
			before := f.plugin.Calls()["ListChapters"]
			call[apigen.RefreshQueued](f.user, http.MethodPost, "/api/v1/works/"+work+"/refresh", nil, 202)
			eventually(t, func() bool { return f.plugin.Calls()["ListChapters"] > before })
		})
	}
}

// TestSearchSourcesMarksOutsideTheLibrary: the instance's limit holds for
// marks, and where several works are one series, the one the caller may see
// is named.
func TestSearchSourcesMarksOutsideTheLibrary(t *testing.T) {
	t.Parallel()
	f := newLibraryFixture(t)
	f.meta.AddEntry(explicitEntry("x1", "Paper Cranes"))
	attach := func(entry string) apigen.LibraryEntry {
		return call[apigen.LibraryEntry](f.admin, http.MethodPost, "/api/v1/library",
			map[string]any{"entry_id": entry, "source": map[string]any{"source_id": "fake:1001", "key": "/series/4"}}, 201)
	}
	hidden := attach("x1")
	high, _ := f.h.createUser(f.admin, "high", map[string]any{"content_rating_ceiling": "pornographic"})
	if m := found(t, high, "fake:1001", "cranes"); m == nil || m.WorkId != hidden.Work.Id {
		t.Fatalf("mark %+v", m)
	}

	second := attach("e2")
	if m := found(t, f.user, "fake:1001", "cranes"); m == nil || m.WorkId != second.Work.Id {
		t.Errorf("the work they may see: %+v", m)
	}

	call[apigen.CatalogSettings](f.admin, http.MethodPut, "/api/v1/system/catalog/settings",
		map[string]any{"hide_unrated": false, "max_content_rating": "suggestive"}, 200)
	if m := found(t, high, "fake:1001", "cranes"); m == nil || m.WorkId != second.Work.Id {
		t.Errorf("above the instance's limit: %+v", m)
	}
}

// What a source says is cut, and results that can't be read are left out.
func TestSearchSourceAnswerIsCut(t *testing.T) {
	t.Parallel()
	f := newLibraryFixture(t)
	fake := f.plugin.Sources[0]
	f.plugin.PageSize = 1000
	long := strings.Repeat("x", 1000)
	add := func(key string, chapters ...*plugintest.Chapter) {
		fake.Series = append(fake.Series, &plugintest.Series{
			Series: &sourcev1.Series{Key: key, Title: "Flood " + long}, Chapters: chapters,
		})
	}
	add("")
	add("/" + strings.Repeat("k", 2000))
	chapters := make([]*plugintest.Chapter, 10_001)
	for i := range chapters {
		chapters[i] = &plugintest.Chapter{Chapter: &sourcev1.Chapter{Key: strconv.Itoa(i), Name: "Chapter"}}
	}
	chapters[0].Chapter.Name, chapters[0].Chapter.Scanlator = long, long
	add("/many", chapters...)
	add("/many")
	for i := range 250 {
		add(fmt.Sprintf("/flood/%d", i))
	}

	page := call[apigen.SourceSeriesPage](f.user, http.MethodPost, searchPath("fake:1001"), query("flood"), 200)
	if len(page.Series) != 200 || page.Series[0].Key != "/many" || page.Series[1].Key != "/flood/0" || len(page.Series[0].Title) != 500 {
		t.Fatalf("%d results, first %q", len(page.Series), page.Series[0].Key)
	}
	one := call[apigen.SearchSeries](f.user, http.MethodGet, seriesPath("fake:1001", "/many"), nil, 200)
	if len(one.Chapters) != 10_000 || len(one.Chapters[0].Name) != 500 || len(deref(one.Chapters[0].Scanlator)) != 200 {
		t.Fatalf("%d chapters", len(one.Chapters))
	}
}

// A source that can't search isn't one to search; what admins are told about a
// source's health isn't in this list, for them either.
func TestSearchSourceListLeavesOut(t *testing.T) {
	t.Parallel()
	f := newLibraryFixture(t)
	exec(t, f.h, "UPDATE sources SET health = 'failing', health_message = 'detail for admins' WHERE id = 'fake:2001'")
	res := f.admin.do(http.MethodGet, searchSources, nil)
	if res.status != 200 || !strings.Contains(string(res.body), "failing") || strings.Contains(string(res.body), "detail for admins") {
		t.Fatalf("%d %s", res.status, res.body)
	}

	f.plugin.Sources[0].Source.Capabilities = []sourcev1.SourceCapability{sourcev1.SourceCapability_SOURCE_CAPABILITY_LATEST}
	call[apigen.Plugin](f.admin, http.MethodPost, "/api/v1/plugins/fake/sync", nil, 200)
	if ids := searchableIDs(t, f.user); slices.Contains(ids, "fake:1001") || !slices.Contains(ids, "fake:2001") {
		t.Errorf("sources %v", ids)
	}
	f.user.expectProblem(http.MethodPost, searchPath("fake:1001"), query("orbit"), 404, CodeNotFound)
	f.user.expectProblem(http.MethodGet, seriesPath("fake:1001", "/series/3"), nil, 404, CodeNotFound)
}

// A number or a date that can't be written as JSON is left out; the chapter
// stays, for users and in the admin's list.
func TestSourceChaptersWithImpossibleValues(t *testing.T) {
	t.Parallel()
	f := newLibraryFixture(t)
	nan, inf, huge, fine := math.NaN(), math.Inf(1), 1e300, 7.5
	late := &timestamppb.Timestamp{Seconds: 1_700_000_000_000} // milliseconds taken for seconds
	early := &timestamppb.Timestamp{Seconds: -100_000_000_000}
	var chapters []*plugintest.Chapter
	for i, c := range []*sourcev1.Chapter{
		{Number: &nan}, {Number: &inf}, {Number: &huge}, {UploadedAt: late}, {UploadedAt: early},
		{Number: &fine, UploadedAt: timestamppb.New(time.Date(2020, 1, 2, 0, 0, 0, 0, time.UTC))},
	} {
		c.Key, c.Name = strconv.Itoa(i), "Chapter"
		chapters = append(chapters, &plugintest.Chapter{Chapter: c})
	}
	f.plugin.Sources[0].Series[2].Chapters = chapters

	check := func(what string, got []apigen.SourceChapter) {
		t.Helper()
		if len(got) != len(chapters) {
			t.Fatalf("%s: %d chapters", what, len(got))
		}
		for i, c := range got[:5] {
			if c.Number != nil || c.UploadedAt != nil {
				t.Errorf("%s, chapter %d: %+v", what, i, c)
			}
		}
		if deref(got[5].Number) != 7.5 || got[5].UploadedAt == nil {
			t.Errorf("%s: %+v", what, got[5])
		}
	}
	check("user", call[apigen.SearchSeries](f.user, http.MethodGet, seriesPath("fake:1001", "/series/3"), nil, 200).Chapters)
	check("admin", call[apigen.SourceChapterList](f.admin, http.MethodGet,
		"/api/v1/sources/fake:1001/chapters?key=%2Fseries%2F3", nil, 200).Chapters)
}
