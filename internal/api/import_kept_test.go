// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"

	sourcev1 "github.com/panelarr/source-api/gen/panelarr/source/v1"
	"github.com/panelarr/source-api/sdk/plugin"
	"github.com/panelarr/source-api/sdk/plugintest"

	"github.com/panelarr/server/internal/api/apigen"
	"github.com/panelarr/server/internal/chapters"
	"github.com/panelarr/server/internal/importer"
	"github.com/panelarr/server/internal/importer/mihonbackup/backuptest"
	"github.com/panelarr/server/internal/library"
	"github.com/panelarr/server/internal/queue"
)

// cutSites is brokenSites whose chapter lists can lack chapters, as at a
// source that changed under its extension.
type cutSites struct {
	brokenSites
	only atomic.Pointer[int] // the highest number listed; nil: all
}

func (s *cutSites) cut(n int) { s.only.Store(&n) }

func (s *cutSites) ListChapters(ctx context.Context, r *sourcev1.ListChaptersRequest) (*sourcev1.ListChaptersResponse, error) {
	res, err := s.brokenSites.ListChapters(ctx, r)
	if n := s.only.Load(); n != nil && err == nil {
		res.Chapters = slices.DeleteFunc(res.Chapters, func(c *sourcev1.Chapter) bool { return c.GetNumber() > float64(*n) })
	}
	return res, err
}

// keptImport is an import of two read chapters whose first check is queued
// and held: what the source answers is for the caller to set.
func keptImport(t *testing.T) (restedImport, *cutSites) {
	t.Helper()
	src := &cutSites{}
	f := newImportFixture(t, true, func(fk *plugintest.Fake) plugin.Plugin { src.Fake = fk; return src })
	hold(t, f.h, true, library.KindMatchWork, library.KindMatchSource, chapters.KindUpdateSeries)
	imp := appliedBackup(t, f, backuptest.Series{
		SourceID: 1001, URL: "/series/1", Title: "The Lantern Keeper", Author: "A. Author",
		Chapters: []backuptest.Chapter{{URL: "/series/1/1", Number: 1, Read: true}, {URL: "/series/1/2", Number: 2, Read: true}},
	})
	exec(t, f.h, `DELETE FROM tasks WHERE kind = ANY($1)`, []string{library.KindMatchWork, library.KindMatchSource})
	r := restedImport{importFixture: f, t: t, src: &src.brokenSites, imp: imp}
	r.work = workOf(t, f.h, "e1")
	return r, src
}

// check has a person check the work and waits for what follows from it.
func (r restedImport) check() {
	r.t.Helper()
	call[apigen.RefreshQueued](r.user, http.MethodPost, "/api/v1/works/"+r.work+"/refresh", nil, 202)
	r.settle()
}

func (r restedImport) settle() {
	r.t.Helper()
	waitFor(r.t, "the check and placing", func() bool { return r.live(chapters.KindUpdateSeries, importer.KindPlace) == 0 })
}

// dayPasses moves every deadline into the past and lets a look notice it, if
// one is still queued.
func (r restedImport) dayPasses() {
	r.t.Helper()
	aDayLater(r.t, r.h)
	var queued int
	if err := r.h.st.Pool.QueryRow(context.Background(), `SELECT count(*) FROM tasks WHERE kind = $1 AND state = 'queued'`,
		importer.KindPending).Scan(&queued); err != nil {
		r.t.Fatal(err)
	}
	if queued > 0 {
		retryPending(r.t, r.h)
	}
}

// kept: the import is over, says how much it couldn't place, and doesn't
// claim more than it knows.
func (r restedImport) kept(unplaced int, says string) {
	r.t.Helper()
	it, m := r.item(), r.message()
	if it.Pending != 0 || it.Unplaced != unplaced || !strings.Contains(m, "couldn't be placed") || !strings.Contains(m, says) {
		r.t.Fatalf("kept: %+v %q", it, m)
	}
	if w := call[apigen.Import](r.user, http.MethodGet, "/api/v1/me/imports/"+r.imp.String(), nil, 200).Waiting; w != nil {
		r.t.Fatalf("still waiting: %+v", w)
	}
}

func (r restedImport) placedAll() {
	r.t.Helper()
	if it := r.item(); it.Placed != 2 || it.Pending != 0 || it.Unplaced != 0 || r.message() != "" {
		r.t.Fatalf("placed: %+v %q", it, r.message())
	}
	if got := readPages(r.t, r.h); got != "1:0+,2:0+" {
		r.t.Errorf("read %q", got)
	}
}

// TestImportReadingIsKept: time alone never drops reading of a backup. What
// a day of an empty list, a short list or no series at all left unplaced is
// placed when the chapters turn up.
func TestImportReadingIsKept(t *testing.T) {
	t.Parallel()
	const noneListed, noSuch = "no chapters of the work are listed", "Panelarr has no such chapters"
	for _, rested := range []bool{true, false} {
		// start leaves the first check to the given answer; a source that
		// rested first was given up on before it answers.
		start := func(t *testing.T, answer func(*cutSites)) (restedImport, *cutSites) {
			r, src := keptImport(t)
			if rested {
				restSoon(r.h)
				src.first.Store(true)
				hold(t, r.h, false, chapters.KindUpdateSeries)
				waitFor(t, "the source to rest", func() bool { return len(resting(r.h)) == 1 })
				retryPending(t, r.h)
				r.giveUp()
				src.first.Store(false)
				answer(src)
				r.check()
			} else {
				answer(src)
				hold(t, r.h, false, chapters.KindUpdateSeries)
				r.settle()
			}
			return r, src
		}
		name := map[bool]string{true: "rested, ", false: "never rested, "}[rested]
		t.Run(name+"empty list", func(t *testing.T) {
			t.Parallel()
			r, src := start(t, func(s *cutSites) { s.cut(0) })
			if !rested {
				retryPending(t, r.h)
			}
			r.dayPasses()
			r.kept(2, noneListed)
			src.only.Store(nil)
			r.check()
			r.placedAll()
		})
		t.Run(name+"short list", func(t *testing.T) {
			t.Parallel()
			r, src := start(t, func(s *cutSites) { s.cut(1) })
			if !rested {
				retryPending(t, r.h)
			}
			r.dayPasses()
			r.dayPasses()
			r.kept(1, noSuch)
			if it := r.item(); it.Placed != 1 {
				t.Fatalf("short list: %+v", it)
			}
			src.only.Store(nil)
			r.check()
			r.placedAll()
		})
		t.Run(name+"series detached", func(t *testing.T) {
			t.Parallel()
			r, src := keptImport(t)
			src.first.Store(true)
			if rested {
				restSoon(r.h)
				hold(t, r.h, false, chapters.KindUpdateSeries)
				waitFor(t, "the source to rest", func() bool { return len(resting(r.h)) == 1 })
				retryPending(t, r.h)
				r.giveUp()
			}
			exec(t, r.h, `UPDATE tasks SET state = 'failed', finished_at = now() WHERE kind = $1 AND state = 'queued'`, chapters.KindUpdateSeries)
			var series uuid.UUID
			if err := r.h.st.Pool.QueryRow(context.Background(), `SELECT id FROM source_series WHERE work_id = $1`, r.work).Scan(&series); err != nil {
				t.Fatal(err)
			}
			call[apigen.MatchSeries](r.admin, http.MethodPost, "/api/v1/works/"+r.work+"/series/"+series.String()+"/detach", nil, 200)
			hold(t, r.h, false, chapters.KindUpdateSeries)
			r.settle()
			if !rested {
				retryPending(t, r.h)
			}
			r.dayPasses()
			if m := r.message(); strings.Contains(m, noSuch) || r.item().Unplaced != 2 {
				t.Fatalf("nothing was ever listed: %+v %q", r.item(), m)
			}
			src.first.Store(false)
			call[apigen.MatchSeries](r.admin, http.MethodPost, "/api/v1/works/"+r.work+"/series",
				map[string]string{"source_id": "fake:1001", "key": "/series/1"}, 201)
			r.settle()
			r.placedAll()
		})
	}
}

// The message goes on blaming the source until every attached series was
// listed without an error.
func TestImportReadingBlamesTheSourceWhileASeriesIsUnlisted(t *testing.T) {
	t.Parallel()
	r := importAtRest(t, backuptest.Series{Chapters: []backuptest.Chapter{{URL: "/series/1/99", Number: 99, Read: true}}})
	r.giveUp()
	said := r.message()
	hold(t, r.h, true, chapters.KindUpdateSeries)
	exec(t, r.h, `DELETE FROM tasks WHERE kind = $1`, chapters.KindUpdateSeries)
	look := func() {
		t.Helper()
		if _, _, err := r.h.queue.Enqueue(context.Background(), queue.NewTask{
			Kind: importer.KindPlace, Payload: map[string]any{"work_id": r.work}, DedupeKey: "test.place", CreatedBy: r.userID,
		}); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "the look", func() bool { return r.live(importer.KindPlace) == 0 })
	}
	exec(t, r.h, `UPDATE source_series SET listed_at = now(), check_error = ''`)
	exec(t, r.h, `INSERT INTO source_series (work_id, source_id, key, title, state, origin)
		VALUES ($1, 'fake:2001', '/series/none', 'Gone', 'attached', 'manual')`, r.work)
	look()
	if m := r.message(); m != said {
		t.Fatalf("a series never listed: %q", m)
	}
	exec(t, r.h, `UPDATE source_series SET listed_at = now(), check_error = 'failed' WHERE source_id = 'fake:2001'`)
	look()
	if m := r.message(); m != said {
		t.Fatalf("a series that fails: %q", m)
	}
	exec(t, r.h, `UPDATE source_series SET check_error = ''`)
	look()
	if m := r.message(); m != "1 chapters couldn't be placed: no chapters of the work are listed" {
		t.Fatalf("all listed: %q", m)
	}
	if it := r.item(); it.Pending != 0 || it.Unplaced != 1 {
		t.Fatalf("all listed: %+v", it)
	}

	// Once chapters are listed, it says that this one isn't among them.
	r.src.first.Store(false)
	hold(t, r.h, false, chapters.KindUpdateSeries)
	r.check()
	if it, m := r.item(), r.message(); it.Pending != 0 || it.Unplaced != 1 || m != "1 chapters couldn't be placed: Panelarr has no such chapters" {
		t.Fatalf("listed: %+v %q", it, m)
	}
}
