// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/panelarr/source-api/sdk/plugin"
	"github.com/panelarr/source-api/sdk/plugintest"

	"github.com/panelarr/server/internal/api/apigen"
	"github.com/panelarr/server/internal/chapters"
	"github.com/panelarr/server/internal/importer"
	"github.com/panelarr/server/internal/importer/mihonbackup/backuptest"
	"github.com/panelarr/server/internal/library"
)

// restedImport is an import whose reading waits for the first check of a
// series at a source that rests, noticed by a look.
type restedImport struct {
	importFixture
	t    *testing.T
	src  *brokenSites
	imp  uuid.UUID
	work string
}

func importAtRest(t *testing.T, series backuptest.Series) restedImport {
	t.Helper()
	src := &brokenSites{}
	src.first.Store(true)
	f := newImportFixture(t, true, func(fk *plugintest.Fake) plugin.Plugin { src.Fake = fk; return src })
	restSoon(f.h)
	// Only the first check is left to wait for: no matching.
	hold(t, f.h, true, library.KindMatchWork, library.KindMatchSource, chapters.KindUpdateSeries)
	series.SourceID, series.URL, series.Title, series.Author = 1001, "/series/1", "The Lantern Keeper", "A. Author"
	r := restedImport{importFixture: f, t: t, src: src, imp: appliedBackup(t, f, series)}
	exec(t, f.h, `DELETE FROM tasks WHERE kind = ANY($1)`, []string{library.KindMatchWork, library.KindMatchSource})
	r.work = workOf(t, f.h, "e1")
	hold(t, f.h, false, chapters.KindUpdateSeries)
	waitCheckAtRest(t, f.h)
	retryPending(t, f.h)
	return r
}

// waitCheckAtRest waits until the source rests and the check that failed is
// recorded as waiting: the rest is noted first.
func waitCheckAtRest(t *testing.T, h *harness) {
	t.Helper()
	waitFor(t, "the check to wait for the source", func() bool {
		if len(resting(h)) != 1 {
			return false
		}
		var n int
		if err := h.st.Pool.QueryRow(context.Background(), `SELECT count(*) FROM tasks
			WHERE kind = $1 AND state = 'queued' AND last_error <> ''`, chapters.KindUpdateSeries).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 1
	})
}

func (r restedImport) item() apigen.ImportItem {
	return importItems(r.t, r.user, r.imp, "")[0]
}

func (r restedImport) message() string { return deref(r.item().Message) }

// giveUp lets the deadline pass and the next look notice it.
func (r restedImport) giveUp() {
	r.t.Helper()
	aDayLater(r.t, r.h)
	retryPending(r.t, r.h)
	if it := r.item(); it.Pending != 0 {
		r.t.Fatalf("given up: %+v", it)
	}
}

func (r restedImport) live(kinds ...string) (n int) {
	r.t.Helper()
	if err := r.h.st.Pool.QueryRow(context.Background(), `SELECT count(*) FROM tasks
		WHERE kind = ANY($1) AND state IN ('queued', 'running')`, kinds).Scan(&n); err != nil {
		r.t.Fatal(err)
	}
	return n
}

// repair makes the source answer again and has a person check the work.
// The imports' placing runs once the check is over, after meanwhile.
func (r restedImport) repair(meanwhile func()) {
	r.t.Helper()
	r.src.first.Store(false)
	hold(r.t, r.h, true, importer.KindPlace)
	call[apigen.RefreshQueued](r.user, http.MethodPost, "/api/v1/works/"+r.work+"/refresh", nil, 202)
	waitFor(r.t, "the check", func() bool { return r.live(chapters.KindUpdateSeries) == 0 })
	if meanwhile != nil {
		meanwhile()
	}
	hold(r.t, r.h, false, importer.KindPlace)
	waitFor(r.t, "the imports' placing", func() bool { return r.live(importer.KindPlace) == 0 })
}

// TestImportReadingBackByTheSourcesKey: reading given up at a resting source
// comes back also for chapters that only the source's chapter key places,
// and the key wins over the number, as when it is placed the first time.
func TestImportReadingBackByTheSourcesKey(t *testing.T) {
	t.Parallel()
	for name, number := range map[string]float32{
		"no number":                 -1,
		"a number Panelarr has not": 20,
		"another chapter's number":  1,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := importAtRest(t, backuptest.Series{Chapters: []backuptest.Chapter{{URL: "/series/1/2", Number: number, Read: true}}})
			r.giveUp()
			// Another series of the work goes on failing: it mustn't matter.
			exec(t, r.h, `INSERT INTO source_series (work_id, source_id, key, title, state, origin)
				VALUES ($1, 'fake:2001', '/series/none', 'Gone', 'attached', 'manual')`, r.work)
			r.repair(nil)
			if it := r.item(); it.Placed != 1 || it.Pending != 0 || it.Unplaced != 0 || r.message() != "" {
				t.Fatalf("back: %+v %q", it, r.message())
			}
			if got := readPages(t, r.h); got != "2:0+" {
				t.Errorf("read %q", got)
			}
		})
	}
}

// What the person read in the meantime is newer than the backup's.
func TestImportReadingBackKeepsNewerReading(t *testing.T) {
	t.Parallel()
	r := importAtRest(t, backuptest.Series{
		Chapters: []backuptest.Chapter{{URL: "/series/1/2", Number: -1, LastPage: 1}},
		History:  []backuptest.History{{URL: "/series/1/2", LastRead: time.Now().Add(-time.Hour)}},
	})
	r.giveUp()
	r.repair(func() {
		var id uuid.UUID
		if err := r.h.st.Pool.QueryRow(context.Background(), `SELECT id FROM chapters WHERE number = 2`).Scan(&id); err != nil {
			t.Fatal(err)
		}
		call[apigen.ChapterProgress](r.user, http.MethodPut, "/api/v1/chapters/"+id.String()+"/progress", map[string]int{"page": 2, "pages": 4}, 200)
	})
	if it := r.item(); it.Placed != 1 {
		t.Fatalf("back: %+v", it)
	}
	if got := readPages(t, r.h); got != "2:2" {
		t.Errorf("read %q", got)
	}
}

// Chapters the repaired source doesn't have stop being reported as waiting
// for it, and what couldn't be placed is counted once.
func TestImportReadingBackWithoutTheChapter(t *testing.T) {
	t.Parallel()
	for name, found := range map[string]bool{"none is there": false, "some are there": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			chs := []backuptest.Chapter{{URL: "/series/1/99", Number: 99, Read: true}}
			if found {
				chs = append(chs, backuptest.Chapter{URL: "/series/1/1", Number: 1, Read: true})
			}
			r := importAtRest(t, backuptest.Series{Chapters: chs})
			// As after an apply that found one chapter it can never place.
			exec(t, r.h, `UPDATE import_items SET unplaced = 1,
				message = '1 chapters couldn''t be placed: Panelarr has no such chapters; ' || message`)
			r.giveUp()
			if m := r.message(); strings.Count(m, "couldn't be placed") != 2 || !strings.Contains(m, "keeps failing") {
				t.Fatalf("given up: %q", m)
			}
			r.repair(nil)
			want := 0
			if found {
				// The one still missing waits again, like after any check.
				want = 1
				if it := r.item(); it.Pending != 1 || it.Unplaced != 1 || strings.Contains(r.message(), "keeps failing") {
					t.Fatalf("back: %+v %q", it, r.message())
				}
				r.giveUp()
			}
			if it, m := r.item(), r.message(); it.Placed != want || it.Pending != 0 || it.Unplaced != 2 || m != "2 chapters couldn't be placed: Panelarr has no such chapters" {
				t.Fatalf("no such chapter: %+v %q", it, m)
			}
			// It isn't taken up again.
			call[apigen.RefreshQueued](r.user, http.MethodPost, "/api/v1/works/"+r.work+"/refresh", nil, 202)
			waitFor(t, "the check", func() bool { return r.live(chapters.KindUpdateSeries, importer.KindPlace) == 0 })
			if it := r.item(); it.Pending != 0 || it.Unplaced != 2 {
				t.Fatalf("after another check: %+v %q", it, r.message())
			}
		})
	}
}

// While what is still to come rests, a look at the work's chapters leaves
// given up reading as it is.
func TestImportReadingStaysGivenUpAtRest(t *testing.T) {
	t.Parallel()
	r := importAtRest(t, backuptest.Series{Chapters: []backuptest.Chapter{{URL: "/series/1/99", Number: 99, Read: true}}})
	r.giveUp()
	said := r.message()
	// Another series of the work was listed fine; this one's check still
	// rests.
	exec(t, r.h, `UPDATE source_series SET listed_at = now(), check_error = ''`)
	if _, err := r.h.chs.Unify(context.Background(), uuid.MustParse(r.work)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the imports' placing", func() bool { return r.live(importer.KindPlace) == 0 })
	if it := r.item(); it.Pending != 0 || it.Unplaced != 1 || r.message() != said {
		t.Fatalf("at rest: %+v %q", it, r.message())
	}
}

// A rest that ends late in the deadline doesn't leave only its rest of it.
func TestImportReadingAfterALateEndOfARest(t *testing.T) {
	t.Parallel()
	r := importAtRest(t, backuptest.Series{Chapters: []backuptest.Chapter{{URL: "/series/1/99", Number: 99, Read: true}}})
	exec(t, r.h, `UPDATE import_items SET pending_until = now() + interval '1 hour'`)
	r.repair(nil)
	retryPending(t, r.h)
	pending, until := waitingFor(t, r.h, r.imp)
	if pending != 1 || until == nil || time.Until(*until) < importer.PendingFor-time.Minute || r.message() != "" {
		t.Fatalf("after the rest: %d pending until %v, %q", pending, until, r.message())
	}
}
