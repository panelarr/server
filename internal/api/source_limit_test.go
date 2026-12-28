// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"net/http"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	sourcev1 "github.com/panelarr/source-api/gen/panelarr/source/v1"
	"github.com/panelarr/source-api/sdk/plugin"
	"github.com/panelarr/source-api/sdk/plugintest"

	"github.com/panelarr/server/internal/api/apigen"
)

// Every request to a source takes part in its limit (docs/matching.md). The
// tests here hold the only slot of fake:1001 with a search that the source
// doesn't answer until the test lets it.

// oneSlot is a limit of one request at a time, at a rate that doesn't get in
// the way.
func oneSlot() *sourcev1.Limits {
	return &sourcev1.Limits{MaxConcurrencyPerSource: 1, DefaultRateLimit: &sourcev1.RateLimit{
		Requests: 1000, Period: durationpb.New(time.Second), Burst: 1000, Scope: sourcev1.RateLimitScope_RATE_LIMIT_SCOPE_SOURCE,
	}}
}

// holdSlot has c search fake:1001 and returns once the source has the search.
// The returned func lets it answer.
func holdSlot(t *testing.T, c *client, l *limitedSources) func() {
	t.Helper()
	hold := make(chan struct{})
	before, _, _ := l.count()
	l.set(func() { l.hold = hold })
	done := start(c, "fake:1001")
	eventually(t, func() bool { searched, _, _ := l.count(); return searched > before })
	// Only that one is held: a call that wrongly gets through answers.
	l.set(func() { l.hold = nil })
	open := sync.OnceFunc(func() { close(hold) })
	// So that a call which wrongly waits fails the test rather than hangs it.
	giveUp := time.AfterFunc(15*time.Second, open)
	release := sync.OnceFunc(func() {
		giveUp.Stop()
		open()
		if status := <-done; status != 200 {
			t.Errorf("the held search: %d", status)
		}
	})
	t.Cleanup(release)
	return release
}

// expectBusy is a call refused because the source's slot is taken.
func expectBusy(t *testing.T, c *client, method, path string, body any) {
	t.Helper()
	res := c.do(method, path, body)
	if res.status != 429 || res.problem(t).Code != "source_busy" || res.header.Get("Retry-After") != "5" {
		t.Errorf("%s %s: %d %q %s", method, path, res.status, res.header.Get("Retry-After"), res.body)
	}
}

func libraryEntries(t *testing.T, c *client) int {
	t.Helper()
	return len(call[apigen.LibraryPage](c, http.MethodGet, "/api/v1/library", nil, 200).Entries)
}

func works(t *testing.T, h *harness) int {
	t.Helper()
	var n int
	if err := h.st.Pool.QueryRow(t.Context(), "SELECT count(*) FROM works").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestAddFromSourceTakesItsTurn(t *testing.T) {
	t.Parallel()
	f, l := newLimitedFixture(t, oneSlot(), 300*time.Millisecond)
	other, _ := f.h.createUser(f.admin, "other", nil)
	release := holdSlot(t, other, l)

	expectBusy(t, f.user, http.MethodPost, fromSource, orbit(true))
	expectBusy(t, f.user, http.MethodPost, fromSource, orbit(false))
	if n := f.plugin.Calls()["GetSeries"]; n != 0 || works(t, f.h) != 0 {
		t.Errorf("%d series reads, %d works", n, works(t, f.h))
	}
	release()
	// The source has one slot: adding reads the series once and holds nothing
	// while it adds.
	addOrbit(t, f.user)
	if n := f.plugin.Calls()["GetSeries"]; n != 1 {
		t.Errorf("%d series reads for one add", n)
	}
}

func TestAddWithSourceTakesItsTurn(t *testing.T) {
	t.Parallel()
	f, l := newLimitedFixture(t, oneSlot(), 300*time.Millisecond)
	other, _ := f.h.createUser(f.admin, "other", nil)
	release := holdSlot(t, other, l)

	add := map[string]any{"entry_id": "e1", "source": map[string]string{"source_id": "fake:1001", "key": "/series/1"}}
	expectBusy(t, f.user, http.MethodPost, "/api/v1/library", add)
	if n := f.plugin.Calls()["GetSeries"]; n != 0 || works(t, f.h) != 0 || libraryEntries(t, f.user) != 0 {
		t.Errorf("half added: %d reads, %d works", n, works(t, f.h))
	}
	release()
	call[apigen.LibraryEntry](f.user, http.MethodPost, "/api/v1/library", add, 201)
}

func TestAttachSeriesTakesItsTurn(t *testing.T) {
	t.Parallel()
	f, l := newLimitedFixture(t, oneSlot(), 300*time.Millisecond)
	other, _ := f.h.createUser(f.admin, "other", nil)
	work := addOrbit(t, f.admin).Work.Id.String()
	waitQuiet(t, f.h)
	release := holdSlot(t, other, l)

	path := "/api/v1/works/" + work + "/series"
	attach := map[string]string{"source_id": "fake:1001", "key": "/series/1"}
	before := f.plugin.Calls()["GetSeries"]
	expectBusy(t, f.admin, http.MethodPost, path, attach)
	if n := f.plugin.Calls()["GetSeries"]; n != before {
		t.Errorf("read while the slot was taken")
	}
	release()
	call[apigen.MatchSeries](f.admin, http.MethodPost, path, attach, 201)
}

func TestSearchWorkSourceTakesItsTurn(t *testing.T) {
	t.Parallel()
	f, l := newLimitedFixture(t, oneSlot(), 300*time.Millisecond)
	other, _ := f.h.createUser(f.admin, "other", nil)
	work := addOrbit(t, f.admin).Work.Id.String()
	waitQuiet(t, f.h)
	release := holdSlot(t, other, l)

	path := "/api/v1/works/" + work + "/sources/fake:1001/search"
	before, _, _ := l.count()
	expectBusy(t, f.admin, http.MethodPost, path, query("orbit"))
	if n, _, _ := l.count(); n != before {
		t.Errorf("searched while the slot was taken")
	}
	release()
	call[apigen.SourceSeriesPage](f.admin, http.MethodPost, path, query("orbit"), 200)
}

func TestAdminBrowsingTakesItsTurn(t *testing.T) {
	t.Parallel()
	f, l := newLimitedFixture(t, oneSlot(), 300*time.Millisecond)
	other, _ := f.h.createUser(f.admin, "other", nil)
	release := holdSlot(t, other, l)

	const src = "/api/v1/sources/fake:1001/"
	calls := []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, src + "popular", nil},
		{http.MethodGet, src + "latest", nil},
		{http.MethodPost, src + "search", query("orbit")},
		{http.MethodGet, src + "filters", nil},
		{http.MethodGet, src + "series?key=%2Fseries%2F1", nil},
		{http.MethodGet, src + "chapters?key=%2Fseries%2F1", nil},
	}
	for _, c := range calls {
		expectBusy(t, f.admin, c.method, c.path, c.body)
	}
	release()
	for _, c := range calls {
		if res := f.admin.do(c.method, c.path, c.body); res.status != 200 {
			t.Errorf("%s: %d %s", c.path, res.status, res.body)
		}
	}
}

// A source that doesn't answer a person is given up on, and its slot comes
// back.
func TestManualSearchNoAnswer(t *testing.T) {
	t.Parallel()
	var l *limitedSources
	h := newHarness(t, func(d *Deps) { d.Library.SetSearchCallTimeout(500 * time.Millisecond) })
	f := newLibraryFixtureOn(t, h, func(fk *plugintest.Fake) plugin.Plugin {
		l = &limitedSources{Fake: fk, limit: oneSlot()}
		return l
	})
	work := addOrbit(t, f.admin).Work.Id.String()
	waitQuiet(t, f.h)
	path := "/api/v1/works/" + work + "/sources/fake:1001/search"
	hold := make(chan struct{})
	l.set(func() { l.hold = hold })
	// So that the test fails rather than hangs where nothing gives up.
	defer time.AfterFunc(10*time.Second, func() { close(hold) }).Stop()
	f.admin.expectProblem(http.MethodPost, path, query("orbit"), 502, "source_failed")
	f.admin.expectProblem(http.MethodPost, "/api/v1/sources/fake:1001/search", query("orbit"), 502, "source_failed")
	l.set(func() { l.hold = nil })
	call[apigen.SourceSeriesPage](f.admin, http.MethodPost, path, query("orbit"), 200)
}

// An import waits for its turn however long a person's call would: a busy
// source makes it slower and fails none of its series. Choosing an entry on an
// applied import has somebody waiting.
func TestImportTakesItsTurn(t *testing.T) {
	t.Parallel()
	const wait = 200 * time.Millisecond
	var l *limitedSources
	h := newHarness(t, func(d *Deps) { d.Library.SetSearchWait(wait) })
	f := newImportFixtureOn(t, h, true, func(fk *plugintest.Fake) plugin.Plugin {
		l = &limitedSources{Fake: fk, limit: oneSlot()}
		return l
	})

	release := holdSlot(t, f.admin, l)
	imp := f.user.uploadImport(importBackup().File(), 202)
	time.Sleep(5 * wait)
	path := "/api/v1/me/imports/" + imp.Id.String()
	if got := call[apigen.Import](f.user, http.MethodGet, path, nil, 200); got.State != apigen.ImportStatePreviewing {
		t.Fatalf("didn't wait: %s", got.State)
	}
	if n := l.Calls()["GetSeries"]; n != 0 {
		t.Errorf("%d series reads while the slot was taken", n)
	}
	release()
	imp = waitImport(t, f.user, imp.Id)
	// Ready through the source's own title of the series.
	if got := outcomes(importItems(t, f.user, imp.Id, "")); got[:len("0:ready")] != "0:ready" {
		t.Fatalf("outcomes %s", got)
	}

	release = holdSlot(t, f.admin, l)
	before := l.Calls()["GetSeries"]
	call[apigen.Import](f.user, http.MethodPost, path+"/apply", nil, 202)
	time.Sleep(5 * wait)
	if got := call[apigen.Import](f.user, http.MethodGet, path, nil, 200); got.State != apigen.ImportStateApplying {
		t.Fatalf("apply didn't wait: %s", got.State)
	}
	if n := l.Calls()["GetSeries"]; n != before {
		t.Errorf("apply read while the slot was taken")
	}
	release()
	eventually(t, func() bool {
		return call[apigen.Import](f.user, http.MethodGet, path, nil, 200).State == apigen.ImportStateDone
	})
	if it := importItems(t, f.user, imp.Id, "")[0]; it.Message != nil {
		t.Errorf("applied with %q", *it.Message)
	}
	waitQuiet(t, f.h)

	release = holdSlot(t, f.admin, l)
	choose := map[string]any{"entry_id": "e2"}
	expectBusy(t, f.user, http.MethodPost, path+"/items/1/resolve", choose)
	if it := importItems(t, f.user, imp.Id, "")[1]; it.Outcome != apigen.ImportOutcomeNeedsChoice || it.Result != nil || it.EntryId != nil {
		t.Errorf("changed by a refused call: %+v", it)
	}
	res := call[apigen.ImportItemsResolved](f.user, http.MethodPost, path+"/items/resolve",
		map[string]any{"choices": []map[string]any{{"idx": 1, "entry_id": "e2"}}}, 200)
	if res.Refused != 1 || deref(res.Results[0].Code) != "source_busy" {
		t.Errorf("many: %+v", res)
	}
	release()
	call[apigen.ImportItem](f.user, http.MethodPost, path+"/items/1/resolve", choose, 200)
}
