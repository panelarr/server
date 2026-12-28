// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/durationpb"

	sourcev1 "github.com/panelarr/source-api/gen/panelarr/source/v1"
	"github.com/panelarr/source-api/sdk/plugin"
	"github.com/panelarr/source-api/sdk/plugintest"

	"github.com/panelarr/server/internal/api/apigen"
	"github.com/panelarr/server/internal/importer/mihonbackup/backuptest"
)

// readSources is limitedSources whose series reads of fake:1001 can be slow,
// fail or never be answered.
type readSources struct {
	*limitedSources

	mu    sync.Mutex
	delay time.Duration
	hang  bool
	fail  error
	reads []readAt
	stop  chan struct{}
	// bad limits delay, hang and fail to keys starting with it.
	bad string
	// unlisted leaves fake:1001 out of the sources listed.
	unlisted bool
	lists    int
}

func (r *readSources) ListSources(ctx context.Context, q *sourcev1.ListSourcesRequest) (*sourcev1.ListSourcesResponse, error) {
	res, err := r.limitedSources.ListSources(ctx, q)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lists++
	if r.unlisted {
		res.Sources = slices.DeleteFunc(res.Sources, func(s *sourcev1.Source) bool { return s.GetId() == "1001" })
	}
	return res, err
}

// offer lists fake:1001, or stops listing it.
func (r *readSources) offer(listed bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.unlisted = !listed
}

// listed is how often the sources were listed.
func (r *readSources) listed() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lists
}

type readAt struct {
	key string
	at  time.Time
}

func newReadSources(fk *plugintest.Fake, limit *sourcev1.Limits) *readSources {
	return &readSources{limitedSources: &limitedSources{Fake: fk, limit: limit}, stop: make(chan struct{})}
}

func (r *readSources) GetSeries(ctx context.Context, q *sourcev1.GetSeriesRequest) (*sourcev1.GetSeriesResponse, error) {
	r.mu.Lock()
	r.reads = append(r.reads, readAt{q.GetKey(), time.Now()})
	delay, hang, fail := r.delay, r.hang, r.fail
	ok := q.GetSourceId() != "1001" || !strings.HasPrefix(q.GetKey(), r.bad)
	r.mu.Unlock()
	if ok {
		return r.limitedSources.GetSeries(ctx, q)
	}
	if hang {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-r.stop:
			return nil, plugin.ErrSourceDown("the test is over")
		}
	}
	select {
	case <-time.After(delay):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if fail != nil {
		return nil, fail
	}
	return r.limitedSources.GetSeries(ctx, q)
}

func (r *readSources) answer(delay time.Duration, hang bool, fail error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.delay, r.hang, r.fail = delay, hang, fail
}

func (r *readSources) end() {
	r.mu.Lock()
	defer r.mu.Unlock()
	select {
	case <-r.stop:
	default:
		close(r.stop)
	}
}

// keys lists the keys read that start with prefix, in order.
func (r *readSources) keys(prefix string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, a := range r.reads {
		if strings.HasPrefix(a.key, prefix) {
			out = append(out, a.key)
		}
	}
	return out
}

// read lists when series with keys starting with prefix were read.
func (r *readSources) read(prefix string) []time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []time.Time
	for _, a := range r.reads {
		if strings.HasPrefix(a.key, prefix) {
			out = append(out, a.at)
		}
	}
	return out
}

func readImportFixture(t *testing.T, limit *sourcev1.Limits, opts ...harnessOpt) (importFixture, *readSources) {
	t.Helper()
	var r *readSources
	f := newImportFixtureOn(t, newHarness(t, opts...), true, func(fk *plugintest.Fake) plugin.Plugin {
		r = newReadSources(fk, limit)
		return r
	})
	t.Cleanup(func() { r.end() })
	return f, r
}

// unreadBackup has four series of fake:1001 and two of a source nothing
// provides, none found by its title, so all are left to choose.
func unreadBackup() backuptest.Backup {
	var b backuptest.Backup
	for i, key := range []string{"/none/0", "/none/1", "/none/2", "/none/3", "/x/4", "/x/5"} {
		source := int64(1001)
		if i > 3 {
			source = 9999
		}
		b.Series = append(b.Series, backuptest.Series{SourceID: source, URL: key, Title: "Unknown " + key})
	}
	b.Sources = []backuptest.Source{{ID: 1001, Name: "Example Comics"}, {ID: 9999, Name: "Gone Comics"}}
	return b
}

func pauseMatching(t *testing.T, h *harness) {
	t.Helper()
	for _, kind := range []string{"match.work", "match.source"} {
		if err := h.queue.SetPaused(kind, true); err != nil {
			t.Fatal(err)
		}
	}
}

// appliedImport is unreadBackup applied: every series waits to be chosen.
func appliedImport(t *testing.T, f importFixture) string {
	t.Helper()
	return appliedImportOf(t, f, unreadBackup())
}

func appliedImportOf(t *testing.T, f importFixture, b backuptest.Backup) string {
	t.Helper()
	// Matching the works added by a choice would take turns at the source too.
	pauseMatching(t, f.h)
	imp := waitImport(t, f.user, f.user.uploadImport(b.File(), 202).Id)
	path := "/api/v1/me/imports/" + imp.Id.String()
	call[apigen.Import](f.user, http.MethodPost, path+"/apply", nil, 202)
	eventually(t, func() bool {
		return call[apigen.Import](f.user, http.MethodGet, path, nil, 200).State == apigen.ImportStateDone
	})
	return path
}

func uuidOf(t *testing.T, path string) uuid.UUID {
	t.Helper()
	return uuid.MustParse(path[strings.LastIndex(path, "/")+1:])
}

// manyChoices chooses the five first series of unreadBackup and skips the
// last, and tells what became of each: its status, else the code.
func manyChoices(t *testing.T, f importFixture, path string) (string, []string) {
	t.Helper()
	choices := []map[string]any{
		{"idx": 0, "entry_id": "e1"}, {"idx": 1, "entry_id": "e2"}, {"idx": 2, "entry_id": "e3"},
		{"idx": 3, "entry_id": "e1"}, {"idx": 4, "entry_id": "e2"}, {"idx": 5, "skip": true},
	}
	res := f.user.do(http.MethodPost, path+"/items/resolve", map[string]any{"choices": choices})
	if res.status != 200 || res.header.Get("Retry-After") != "" {
		t.Fatalf("many choices: %d, Retry-After %q: %s", res.status, res.header.Get("Retry-After"), res.body)
	}
	var got apigen.ImportItemsResolved
	if err := json.Unmarshal(res.body, &got); err != nil {
		t.Fatal(err)
	}
	var what, messages []string
	for _, r := range got.Results {
		if r.Code != nil {
			what = append(what, *r.Code)
		} else {
			what = append(what, string(r.Status))
		}
		messages = append(messages, deref(r.Message))
	}
	return strings.Join(what, " "), messages
}

// A source that gives one of many choices no turn is not waited for again.
func TestManyChoicesBusySource(t *testing.T) {
	t.Parallel()
	const wait = time.Second
	f, r := readImportFixture(t, oneSlot(), func(d *Deps) { d.Library.SetSearchWait(wait) })
	path := appliedImport(t, f)
	release := holdSlot(t, f.admin, r.limitedSources)
	before := len(r.read("/none/"))

	began := time.Now()
	got, _ := manyChoices(t, f, path)
	if took := time.Since(began); took > 3*wait {
		t.Errorf("waited for each: %s", took)
	}
	if got != "source_busy source_busy source_busy source_busy resolved skipped" {
		t.Errorf("choices: %s", got)
	}
	if n := len(r.read("/none/")); n != before {
		t.Errorf("%d reads while the slot was taken", n-before)
	}
	release()
	if got, _ := manyChoices(t, f, path); got != "resolved resolved resolved resolved resolved skipped" {
		t.Errorf("sent again: %s", got)
	}
}

// Nor is one that didn't answer a choice, which changes nothing then.
func TestManyChoicesSilentSource(t *testing.T) {
	t.Parallel()
	const answer = 500 * time.Millisecond
	f, r := readImportFixture(t, oneSlot(), func(d *Deps) { d.Library.SetSearchCallTimeout(answer) })
	path := appliedImport(t, f)
	r.answer(0, true, nil)
	before := len(r.read("/none/"))

	got, _ := manyChoices(t, f, path)
	if got != "source_failed source_failed source_failed source_failed resolved skipped" {
		t.Errorf("choices: %s", got)
	}
	if n := len(r.read("/none/")) - before; n != 1 {
		t.Errorf("asked %d times", n)
	}
	p := f.user.expectProblem(http.MethodPost, path+"/items/1/resolve", map[string]string{"entry_id": "e2"}, 502, "source_failed")
	if !strings.Contains(deref(p.Detail), "didn't answer in time") {
		t.Errorf("detail %q", deref(p.Detail))
	}
	if it := importItems(t, f.user, uuidOf(t, path), "")[1]; it.Outcome != apigen.ImportOutcomeNotFound || it.Result != nil || it.EntryId != nil {
		t.Errorf("half chosen: %+v", it)
	}
}

// Many choices that each hear "no such series" check once that the plugin
// still offers the source.
func TestManyChoicesCheckTheSourceOnce(t *testing.T) {
	t.Parallel()
	f, r := readImportFixture(t, oneSlot())
	path := appliedImport(t, f)
	r.answer(0, false, plugin.Errorf(plugin.CodeNotFound, "gone"))
	reads, lists := len(r.read("/none/")), r.listed()
	if got, _ := manyChoices(t, f, path); got != "resolved resolved resolved resolved resolved skipped" {
		t.Fatalf("choices: %s", got)
	}
	if n := len(r.read("/none/")) - reads; n < 2 {
		t.Fatalf("%d reads: nothing to share the check between", n)
	}
	if n := r.listed() - lists; n != 1 {
		t.Errorf("the sources were listed %d times", n)
	}
}

// A source that answers, but slowly, is read from for so long and no longer;
// what is left is said, and can be sent again.
func TestManyChoicesTakeTooLong(t *testing.T) {
	t.Parallel()
	f, r := readImportFixture(t, oneSlot(), func(d *Deps) { d.Importer.SetChoicesTime(3500 * time.Millisecond) })
	path := appliedImport(t, f)
	// Two reads begin in time and a third doesn't, also where everything
	// between them takes a second.
	r.answer(2*time.Second, false, nil)
	before := len(r.read("/none/"))

	got, messages := manyChoices(t, f, path)
	if got != "resolved resolved source_busy source_busy resolved skipped" {
		t.Fatalf("choices: %s", got)
	}
	if !strings.Contains(messages[2], "took too long") || len(r.read("/none/"))-before != 2 {
		t.Errorf("%q, %d reads", messages[2], len(r.read("/none/"))-before)
	}
	r.answer(0, false, nil)
	// Those made before count as made.
	if got, _ := manyChoices(t, f, path); got != "resolved resolved resolved resolved resolved skipped" {
		t.Errorf("sent again: %s", got)
	}
}

// Choosing reads the series once, and not at all when the chosen work has it
// attached already.
func TestChoiceReadsOnce(t *testing.T) {
	t.Parallel()
	f, r := readImportFixture(t, oneSlot(), func(d *Deps) { d.Library.SetSearchWait(300 * time.Millisecond) })
	// Matching reads series too.
	pauseMatching(t, f.h)
	b := unreadBackup()
	b.Series[0].URL, b.Series[1].URL = "/series/1", "/series/2"
	r.answer(0, false, plugin.ErrSourceDown("down"))
	imp := waitImport(t, f.user, f.user.uploadImport(b.File(), 202).Id)
	path := "/api/v1/me/imports/" + imp.Id.String()
	r.answer(0, false, nil)
	call[apigen.LibraryEntry](f.user, http.MethodPost, "/api/v1/library",
		map[string]any{"entry_id": "e1", "source": map[string]string{"source_id": "fake:1001", "key": "/series/1"}}, 201)
	call[apigen.Import](f.user, http.MethodPost, path+"/apply", nil, 202)
	eventually(t, func() bool {
		return call[apigen.Import](f.user, http.MethodGet, path, nil, 200).State == apigen.ImportStateDone
	})

	before := len(r.read("/series/2"))
	call[apigen.ImportItem](f.user, http.MethodPost, path+"/items/1/resolve", map[string]string{"entry_id": "e2"}, 200)
	if n := len(r.read("/series/2")) - before; n != 1 {
		t.Errorf("%d reads for one choice", n)
	}
	// Attached already: no turn is needed.
	release := holdSlot(t, f.admin, r.limitedSources)
	defer release()
	before = len(r.read("/series/1"))
	got := call[apigen.ImportItem](f.user, http.MethodPost, path+"/items/0/resolve", map[string]string{"entry_id": "e1"}, 200)
	if n := len(r.read("/series/1")) - before; n != 0 || deref(got.SourceId) != "fake:1001" {
		t.Errorf("%d reads, %+v", n, got)
	}
}

// Queued reads aren't held to what a person waits.
func TestImportWaitsForASlowSource(t *testing.T) {
	t.Parallel()
	f, r := readImportFixture(t, oneSlot(), func(d *Deps) { d.Library.SetSearchCallTimeout(200 * time.Millisecond) })
	r.answer(600*time.Millisecond, false, nil)
	imp := waitImport(t, f.user, f.user.uploadImport(importBackup().File(), 202).Id)
	path := "/api/v1/me/imports/" + imp.Id.String()
	if it := importItems(t, f.user, imp.Id, "")[0]; it.Outcome != apigen.ImportOutcomeReady {
		t.Fatalf("previewed %+v", it)
	}
	call[apigen.Import](f.user, http.MethodPost, path+"/apply", nil, 202)
	eventually(t, func() bool {
		return call[apigen.Import](f.user, http.MethodGet, path, nil, 200).State == apigen.ImportStateDone
	})
	if it := importItems(t, f.user, imp.Id, "")[0]; deref(it.SourceId) != "fake:1001" || strings.Contains(deref(it.Message), "answer") {
		t.Errorf("applied %+v", it)
	}
}

// A series the source didn't answer for in time is never "not found".
func TestImportSilentSource(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		hang bool
		fail error
	}{
		"no answer":          {hang: true},
		"the plugin gave up": {fail: context.DeadlineExceeded},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, r := readImportFixture(t, oneSlot(), func(d *Deps) { d.Library.SetQueuedCallTimeout(300 * time.Millisecond) })
			r.answer(0, c.hang, c.fail)
			b := unreadBackup()
			b.Series = append(b.Series, backuptest.Series{SourceID: 1001, URL: "/none/6", Title: "Salt and Iron", Author: "Somebody Else"})
			imp := waitImport(t, f.user, f.user.uploadImport(b.File(), 202).Id)
			items := importItems(t, f.user, imp.Id, "")
			if it := items[0]; it.Outcome != apigen.ImportOutcomeNeedsChoice || !strings.Contains(deref(it.Message), "didn't answer for this series") {
				t.Errorf("unanswered: %s %q", it.Outcome, deref(it.Message))
			}
			// The backup's own title is enough here.
			if it := items[6]; it.Outcome != apigen.ImportOutcomeReady || deref(it.Message) != "" {
				t.Errorf("clear by its title: %s %q", it.Outcome, deref(it.Message))
			}
			// No source to ask.
			if it := items[4]; it.Outcome != apigen.ImportOutcomeNotFound {
				t.Errorf("no source: %s", it.Outcome)
			}
		})
	}
}

// Queued reads keep the source's rate.
func TestImportKeepsTheRate(t *testing.T) {
	t.Parallel()
	const every = 400 * time.Millisecond
	f, r := readImportFixture(t, &sourcev1.Limits{MaxConcurrencyPerSource: 2, DefaultRateLimit: &sourcev1.RateLimit{
		Requests: 1, Period: durationpb.New(every), Burst: 1, Scope: sourcev1.RateLimitScope_RATE_LIMIT_SCOPE_SOURCE,
	}})
	waitImport(t, f.user, f.user.uploadImport(unreadBackup().File(), 202).Id)
	reads := r.read("/none/")
	if len(reads) != 4 {
		t.Fatalf("%d reads", len(reads))
	}
	// Some room for what comes between the rate and the plugin.
	if took := reads[3].Sub(reads[0]); took < 3*every-100*time.Millisecond {
		t.Errorf("4 reads in %s", took)
	}
}

// A person who adds or attaches is told when the source doesn't answer, and
// nothing is added.
func TestAddSilentSource(t *testing.T) {
	t.Parallel()
	var r *readSources
	h := newHarness(t, func(d *Deps) { d.Library.SetSearchCallTimeout(500 * time.Millisecond) })
	f := newLibraryFixtureOn(t, h, func(fk *plugintest.Fake) plugin.Plugin {
		r = newReadSources(fk, oneSlot())
		return r
	})
	// A read that is never answered ends with the test, so that a failing one
	// doesn't hang: cleanups run newest first, before the servers close.
	t.Cleanup(r.end)
	silent := func(c *client, path string, body any) {
		t.Helper()
		p := c.expectProblem(http.MethodPost, path, body, 502, "source_failed")
		if !strings.Contains(deref(p.Detail), "didn't answer in time") {
			t.Errorf("%s: %q", path, deref(p.Detail))
		}
	}
	r.answer(0, true, nil)
	silent(f.user, fromSource, orbit(true))
	silent(f.user, "/api/v1/library", map[string]any{"entry_id": "e1", "source": map[string]string{"source_id": "fake:1001", "key": "/series/1"}})
	if n := works(t, f.h); n != 0 {
		t.Errorf("%d works", n)
	}
	// Once for a series the catalogue knows, too, however it was asked for.
	r.answer(0, false, nil)
	// Matching the new work would read it as well.
	pauseMatching(t, f.h)
	var res apigen.AddFromSourceResult
	for _, without := range []bool{false, true} {
		before := len(r.read("/series/1"))
		res = call[apigen.AddFromSourceResult](f.user, http.MethodPost, fromSource,
			map[string]any{"source_id": "fake:1001", "key": "/series/1", "without_entry": without}, 200)
		if res.Entry == nil || res.Entry.Work.EntryId != "e1" || len(r.read("/series/1"))-before != 1 {
			t.Errorf("without_entry %v: %+v, %d reads", without, res, len(r.read("/series/1"))-before)
		}
	}
	work := res.Entry.Work.Id.String()
	r.answer(0, true, nil)
	silent(f.admin, "/api/v1/works/"+work+"/series", map[string]string{"source_id": "fake:1001", "key": "/series/2"})
}

// noLatest is limitedSources whose fake:1001 has no latest list.
type noLatest struct{ *limitedSources }

func (n noLatest) ListSources(ctx context.Context, q *sourcev1.ListSourcesRequest) (*sourcev1.ListSourcesResponse, error) {
	res, err := n.limitedSources.ListSources(ctx, q)
	for _, s := range res.GetSources() {
		if s.GetId() == "1001" {
			s.Capabilities = slices.DeleteFunc(slices.Clone(s.Capabilities), func(c sourcev1.SourceCapability) bool {
				return c == sourcev1.SourceCapability_SOURCE_CAPABILITY_LATEST
			})
		}
	}
	return res, err
}

// What a source can't do is said at once, busy or not.
func TestUnsupportedDoesNotWait(t *testing.T) {
	t.Parallel()
	var l *limitedSources
	h := newHarness(t, func(d *Deps) { d.Library.SetSearchWait(300 * time.Millisecond) })
	f := newLibraryFixtureOn(t, h, func(fk *plugintest.Fake) plugin.Plugin {
		l = &limitedSources{Fake: fk, limit: oneSlot()}
		return noLatest{l}
	})
	other, _ := f.h.createUser(f.admin, "other", nil)
	defer holdSlot(t, other, l)()
	if res := f.admin.do(http.MethodGet, "/api/v1/sources/fake:1001/latest", nil); res.status == 429 || res.problem(t).Code == "source_busy" {
		t.Errorf("waited for a turn: %d %s", res.status, res.body)
	}
}
