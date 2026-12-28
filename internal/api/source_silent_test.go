// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/panelarr/source-api/sdk/plugin"

	"github.com/panelarr/server/internal/api/apigen"
	"github.com/panelarr/server/internal/importer"
	"github.com/panelarr/server/internal/importer/mihonbackup/backuptest"
	"github.com/panelarr/server/internal/library"
)

const (
	saidNoAnswer = "didn't answer for this series"
	saidGivenUp  = "had stopped answering"
)

// seriesOn is n series of a source, none found by its title.
func seriesOn(source int64, prefix string, n int) []backuptest.Series {
	out := make([]backuptest.Series, n)
	for i := range out {
		key := prefix + strconv.Itoa(i)
		out[i] = backuptest.Series{SourceID: source, URL: key, Title: "Unknown " + key}
	}
	return out
}

func backupOf(series ...[]backuptest.Series) backuptest.Backup {
	b := backuptest.Backup{Sources: []backuptest.Source{{ID: 1001, Name: "Example Comics"}, {ID: 2001, Name: "Other Comics"}}}
	for _, s := range series {
		b.Series = append(b.Series, s...)
	}
	return b
}

// longPreview waits for the preview of a large import.
func longPreview(t *testing.T, c *client, id uuid.UUID) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Minute); ; time.Sleep(100 * time.Millisecond) {
		imp := call[apigen.Import](c, http.MethodGet, "/api/v1/me/imports/"+id.String(), nil, 200)
		if imp.State == apigen.ImportStatePreview {
			return
		}
		if imp.State != apigen.ImportStatePreviewing || time.Now().After(deadline) {
			t.Fatalf("preview not finished: %+v", imp.State)
		}
	}
}

func rematchUnanswered(c *client, id uuid.UUID) {
	call[apigen.Import](c, http.MethodPost, "/api/v1/me/imports/"+id.String()+"/rematch",
		map[string]any{"outcomes": []string{"needs_choice"}}, 202)
}

// A source that never answers is asked a few times, not once for each of its
// series; other sources go on, and matching again asks for the rest first.
func TestImportGivesUpOnASilentSource(t *testing.T) {
	t.Parallel()
	const n = 1000
	var lib *library.Service
	f, r := readImportFixture(t, oneSlot(), func(d *Deps) {
		lib = d.Library
		lib.SetQueuedCallTimeout(time.Second)
	})
	r.answer(0, true, nil)
	imp := f.user.uploadImport(backupOf(seriesOn(1001, "/none/", n), seriesOn(2001, "/other/", 2)).File(), 202)
	longPreview(t, f.user, imp.Id)

	asked := func(prefix string) int { return len(r.read(prefix)) }
	if got := asked("/none/"); got != 3 {
		t.Fatalf("the silent source was asked %d times", got)
	}
	if got := asked("/other/"); got != 2 {
		t.Errorf("the other source was asked %d times", got)
	}
	items := importItems(t, f.user, imp.Id, "")
	for idx, want := range map[int]string{0: saidNoAnswer, 2: saidNoAnswer, 3: saidGivenUp, n - 1: saidGivenUp} {
		if it := items[idx]; it.Outcome != apigen.ImportOutcomeNeedsChoice || !strings.Contains(deref(it.Message), want) {
			t.Errorf("item %d: %s %q, want %q", idx, it.Outcome, deref(it.Message), want)
		}
	}
	if it := items[n]; it.Outcome != apigen.ImportOutcomeNotFound {
		t.Errorf("other source: %s %q", it.Outcome, deref(it.Message))
	}

	// Still silent: those never asked for come first, so each time gets
	// further.
	rematchUnanswered(f.user, imp.Id)
	longPreview(t, f.user, imp.Id)
	if got := r.keys("/none/")[3:]; fmt.Sprint(got) != "[/none/3 /none/4 /none/5]" {
		t.Errorf("matched again, asked for %v", got)
	}

	// Well again: every series is asked for, those that hung last. No read
	// may run out of time on a busy machine.
	lib.SetQueuedCallTimeout(time.Minute)
	r.answer(0, false, nil)
	before := asked("/none/")
	rematchUnanswered(f.user, imp.Id)
	longPreview(t, f.user, imp.Id)
	got := r.keys("/none/")[before:]
	if len(got) != n || fmt.Sprint(got[n-6:]) != "[/none/0 /none/1 /none/2 /none/3 /none/4 /none/5]" {
		t.Errorf("%d reads, the last %v", len(got), got[max(len(got)-6, 0):])
	}
	// The source has none of them: nothing is left that it didn't answer for.
	f.user.expectProblem(http.MethodPost, "/api/v1/me/imports/"+imp.Id.String()+"/rematch",
		map[string]any{"outcomes": []string{"needs_choice"}}, 409, "import_nothing_to_match")
	f.user.expectProblem(http.MethodPost, "/api/v1/me/imports/"+imp.Id.String()+"/rematch",
		map[string]any{"outcomes": []string{"not_found"}}, 409, "import_state")
}

// The import counts the series matching again would ask their source for, and
// marks them: not one chosen or skipped since, nor any being matched.
func TestImportSaysWhichSeriesWentUnanswered(t *testing.T) {
	t.Parallel()
	f, r := readImportFixture(t, oneSlot())
	r.bad = "/bad/"
	r.answer(0, false, plugin.ErrSourceDown("down"))
	// The last has no such trouble: it is left to choose for another reason.
	b := importBackup()
	ordinary := len(b.Series)
	b.Series = append(b.Series, seriesOn(1001, "/bad/", 3)...)
	imp := waitImport(t, f.user, f.user.uploadImport(b.File(), 202).Id)
	path := "/api/v1/me/imports/" + imp.Id.String()
	says := func(when string, want ...int) {
		t.Helper()
		var got []int
		for idx, it := range importItems(t, f.user, imp.Id, "") {
			if deref(it.SourceUnanswered) {
				got = append(got, idx)
			}
		}
		slices.Sort(got)
		n := call[apigen.Import](f.user, http.MethodGet, path, nil, 200).SourceUnanswered
		if fmt.Sprint(got) != fmt.Sprint(want) || n == nil || *n != len(want) {
			t.Errorf("%s: items %v, counted %d, want %v", when, got, deref(n), want)
		}
	}
	a, c, d := ordinary, ordinary+1, ordinary+2
	says("previewed", a, c, d)

	if err := f.h.queue.SetPaused(importer.KindPreview, true); err != nil {
		t.Fatal(err)
	}
	rematchUnanswered(f.user, imp.Id)
	says("being matched again")
	if err := f.h.queue.SetPaused(importer.KindPreview, false); err != nil {
		t.Fatal(err)
	}
	waitImport(t, f.user, imp.Id)
	says("matched again, still unanswered", a, c, d)

	item := path + "/items/"
	call[apigen.ImportItem](f.user, http.MethodPost, item+strconv.Itoa(a)+"/resolve", map[string]any{"entry_id": "e1"}, 200)
	says("after a choice", c, d)
	call[apigen.ImportItem](f.user, http.MethodPost, item+strconv.Itoa(c)+"/resolve", map[string]any{"skip": true}, 200)
	says("after a skip", d)
}

// A failed read is never "not found", and a source that refuses at once is
// given up only when it has done so many times over some time.
func TestImportRefusingSource(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		fail       error
		failingFor time.Duration
		reads      int
	}{
		"a short hiccup":   {plugin.ErrSourceDown("down"), time.Hour, 30},
		"down for a while": {plugin.ErrSourceDown("down"), 0, 20},
		"rate limited":     {plugin.ErrRateLimited(time.Second, "slow down"), 0, 20},
		"challenged":       {plugin.ErrChallenge("blocked"), 0, 20},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, r := readImportFixture(t, nil, func(d *Deps) { d.Importer.SetFailingFor(c.failingFor) })
			r.answer(0, false, c.fail)
			imp := waitImport(t, f.user, f.user.uploadImport(backupOf(seriesOn(1001, "/none/", 30)).File(), 202).Id)
			if got := len(r.read("/none/")); got != c.reads {
				t.Errorf("%d reads, want %d", got, c.reads)
			}
			items := importItems(t, f.user, imp.Id, "")
			want := saidNoAnswer
			if c.reads < 30 {
				want = saidGivenUp
			}
			for idx, w := range map[int]string{0: saidNoAnswer, 29: want} {
				if it := items[idx]; it.Outcome != apigen.ImportOutcomeNeedsChoice || !strings.Contains(deref(it.Message), w) {
					t.Errorf("item %d: %s %q", idx, it.Outcome, deref(it.Message))
				}
			}
		})
	}
}

// A plugin reports its own timeout like any failure of the source: one that
// came late counts as no answer.
func TestImportSlowFailureIsNoAnswer(t *testing.T) {
	t.Parallel()
	f, r := readImportFixture(t, oneSlot(), func(d *Deps) { d.Library.SetQueuedSlowAfter(100 * time.Millisecond) })
	r.answer(200*time.Millisecond, false, plugin.ErrSourceDown("the request timed out"))
	imp := waitImport(t, f.user, f.user.uploadImport(backupOf(seriesOn(1001, "/none/", 6)).File(), 202).Id)
	if got := len(r.read("/none/")); got != 3 {
		t.Errorf("%d reads", got)
	}
	if it := importItems(t, f.user, imp.Id, "")[5]; !strings.Contains(deref(it.Message), saidGivenUp) {
		t.Errorf("%q", deref(it.Message))
	}
}

// Only reads in a row count: an answer, also "no such series", starts anew.
func TestImportAnswersStartTheCountAnew(t *testing.T) {
	t.Parallel()
	f, r := readImportFixture(t, oneSlot(), func(d *Deps) { d.Library.SetQueuedCallTimeout(2 * time.Second) })
	r.answer(0, true, nil)
	r.bad = "/bad/"
	b := backupOf(seriesOn(1001, "/bad/a", 2), seriesOn(1001, "/ok/a", 1), seriesOn(1001, "/bad/b", 2),
		seriesOn(1001, "/ok/b", 1), seriesOn(1001, "/bad/c", 1))
	imp := waitImport(t, f.user, f.user.uploadImport(b.File(), 202).Id)
	if bad, ok := len(r.read("/bad/")), len(r.read("/ok/")); bad != 5 || ok != 2 {
		t.Errorf("%d and %d reads", bad, ok)
	}
	items := importItems(t, f.user, imp.Id, "")
	if it := items[2]; it.Outcome != apigen.ImportOutcomeNotFound {
		t.Errorf("no such series: %s %q", it.Outcome, deref(it.Message))
	}
}

// Apply stops asking a silent source too; the series are imported without
// being attached.
func TestApplyGivesUpOnASilentSource(t *testing.T) {
	t.Parallel()
	f, r := readImportFixture(t, oneSlot(), func(d *Deps) { d.Library.SetQueuedCallTimeout(time.Second) })
	pauseMatching(t, f.h)
	b := backupOf(seriesOn(1001, "/none/", 6))
	for i := range b.Series {
		b.Series[i].Title, b.Series[i].Author = "The Lantern Keeper", "A. Author"
	}
	r.answer(0, false, plugin.ErrSourceDown("down"))
	imp := waitImport(t, f.user, f.user.uploadImport(b.File(), 202).Id)
	r.answer(0, true, nil)
	before := len(r.read("/none/"))
	path := "/api/v1/me/imports/" + imp.Id.String()
	call[apigen.Import](f.user, http.MethodPost, path+"/apply", nil, 202)
	eventually(t, func() bool {
		return call[apigen.Import](f.user, http.MethodGet, path, nil, 200).State == apigen.ImportStateDone
	})
	if got := len(r.read("/none/")) - before; got != 3 {
		t.Errorf("%d reads", got)
	}
	items := importItems(t, f.user, imp.Id, "")
	for idx, want := range map[int]string{0: "the source didn't answer", 2: "the source didn't answer", 3: saidGivenUp, 5: saidGivenUp} {
		it := items[idx]
		if it.Result == nil || !strings.Contains(deref(it.Message), want) {
			t.Errorf("item %d: %+v %q", idx, it.Result, deref(it.Message))
		}
	}
}

// A series that always hangs is asked for after the others when its choice is
// sent again, so it holds them up only once.
func TestManyChoicesOneHangingSeries(t *testing.T) {
	t.Parallel()
	f, r := readImportFixture(t, oneSlot(), func(d *Deps) { d.Library.SetSearchCallTimeout(500 * time.Millisecond) })
	path := appliedImport(t, f)
	r.bad = "/none/0"
	r.answer(0, true, nil)

	if got, _ := manyChoices(t, f, path); got != "source_failed source_failed source_failed source_failed resolved skipped" {
		t.Errorf("choices: %s", got)
	}
	if got, _ := manyChoices(t, f, path); got != "source_failed resolved resolved resolved resolved skipped" {
		t.Errorf("sent again: %s", got)
	}
}

// A source that is busy or silent holds up no choice of another one.
func TestManyChoicesOtherSourceGoesOn(t *testing.T) {
	t.Parallel()
	two := func() backuptest.Backup {
		return backupOf(seriesOn(1001, "/none/a", 2), seriesOn(2001, "/other/", 2), seriesOn(1001, "/none/b", 2))
	}
	const want = " resolved resolved "
	t.Run("busy", func(t *testing.T) {
		t.Parallel()
		f, r := readImportFixture(t, oneSlot(), func(d *Deps) { d.Library.SetSearchWait(500 * time.Millisecond) })
		path := appliedImportOf(t, f, two())
		defer holdSlot(t, f.admin, r.limitedSources)()
		if got, _ := manyChoices(t, f, path); got != "source_busy source_busy"+want+"source_busy skipped" {
			t.Errorf("choices: %s", got)
		}
	})
	t.Run("silent", func(t *testing.T) {
		t.Parallel()
		f, r := readImportFixture(t, oneSlot(), func(d *Deps) { d.Library.SetSearchCallTimeout(500 * time.Millisecond) })
		path := appliedImportOf(t, f, two())
		r.answer(0, true, nil)
		if got, _ := manyChoices(t, f, path); got != "source_failed source_failed"+want+"source_failed skipped" {
			t.Errorf("choices: %s", got)
		}
	})
}

// Series the preview noted as hanging are applied last, so they don't keep
// the source's other series from being attached.
func TestApplyAsksForHangingSeriesLast(t *testing.T) {
	t.Parallel()
	f, r := readImportFixture(t, oneSlot(), func(d *Deps) { d.Library.SetQueuedCallTimeout(2 * time.Second) })
	pauseMatching(t, f.h)
	b := backupOf(seriesOn(1001, "/bad/", 3), []backuptest.Series{
		{SourceID: 1001, URL: "/series/1", Title: "The Lantern Keeper", Author: "A. Author"},
	})
	for i := range 3 {
		b.Series[i].Title, b.Series[i].Author = "The Lantern Keeper", "A. Author"
	}
	r.bad = "/bad/"
	r.answer(0, true, nil)
	imp := waitImport(t, f.user, f.user.uploadImport(b.File(), 202).Id)
	path := "/api/v1/me/imports/" + imp.Id.String()
	call[apigen.Import](f.user, http.MethodPost, path+"/apply", nil, 202)
	eventually(t, func() bool {
		return call[apigen.Import](f.user, http.MethodGet, path, nil, 200).State == apigen.ImportStateDone
	})
	if it := importItems(t, f.user, imp.Id, "")[3]; deref(it.SourceId) != "fake:1001" {
		t.Errorf("the series that answers: %+v %q", it.SourceId, deref(it.Message))
	}
}

// Matching a backup again takes only what its source didn't answer for, also
// as earlier versions said it; other series left to choose stay.
func TestImportRematchTakesOnlyUnanswered(t *testing.T) {
	t.Parallel()
	f, r := readImportFixture(t, oneSlot())
	r.bad = "/bad/"
	r.answer(0, false, plugin.ErrSourceDown("down"))
	b := importBackup()
	b.Series = append(b.Series, seriesOn(1001, "/bad/", 2)...)
	imp := waitImport(t, f.user, f.user.uploadImport(b.File(), 202).Id)
	n := len(b.Series)
	execSQL(t, f.h, fmt.Sprintf(`UPDATE import_items
		SET message = 'the source didn''t answer in time, so only the backup''s title was looked up: choose the work'
		WHERE idx = %d`, n-1))
	before := importItems(t, f.user, imp.Id, "")
	if o := before[1]; o.Outcome != apigen.ImportOutcomeNeedsChoice || strings.Contains(deref(o.Message), saidNoAnswer) {
		t.Fatalf("an ordinary series to choose: %+v %q", o.Outcome, deref(o.Message))
	}
	if err := f.h.queue.SetPaused(importer.KindPreview, true); err != nil {
		t.Fatal(err)
	}
	rematchUnanswered(f.user, imp.Id)
	for idx, it := range importItems(t, f.user, imp.Id, "") {
		want := before[idx].Outcome
		if idx >= n-2 {
			want = apigen.ImportOutcomePending
		}
		if it.Outcome != want {
			t.Errorf("item %d: %s, want %s", idx, it.Outcome, want)
		}
	}
}

// Apply counts a source's failed reads anew: that the preview stopped asking
// it doesn't stop apply.
func TestApplyCountsFailedReadsAnew(t *testing.T) {
	t.Parallel()
	f, r := readImportFixture(t, oneSlot(), func(d *Deps) { d.Library.SetQueuedCallTimeout(time.Second) })
	pauseMatching(t, f.h)
	b := backupOf(seriesOn(1001, "/none/", 4))
	for i := range b.Series {
		b.Series[i].Title, b.Series[i].Author = "The Lantern Keeper", "A. Author"
	}
	r.answer(0, true, nil)
	imp := waitImport(t, f.user, f.user.uploadImport(b.File(), 202).Id)
	before := len(r.read("/none/"))
	if before != 3 {
		t.Fatalf("%d reads in the preview", before)
	}
	path := "/api/v1/me/imports/" + imp.Id.String()
	call[apigen.Import](f.user, http.MethodPost, path+"/apply", nil, 202)
	waitDone(t, f.user, path)
	if got := len(r.read("/none/")) - before; got != 3 {
		t.Errorf("%d reads in the apply", got)
	}
}
