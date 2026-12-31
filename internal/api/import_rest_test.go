// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sourcev1 "github.com/panelarr/source-api/gen/panelarr/source/v1"
	"github.com/panelarr/source-api/sdk/plugin"
	"github.com/panelarr/source-api/sdk/plugintest"

	"github.com/panelarr/server/internal/api/apigen"
	"github.com/panelarr/server/internal/chapters"
	"github.com/panelarr/server/internal/importer"
	"github.com/panelarr/server/internal/library"
)

// heldSites is brokenSites whose first source can hold its answer.
type heldSites struct {
	brokenSites
	hold    atomic.Pointer[chan struct{}]
	entered chan struct{}
}

func (s *heldSites) ListChapters(ctx context.Context, r *sourcev1.ListChaptersRequest) (*sourcev1.ListChaptersResponse, error) {
	if ch := s.hold.Load(); ch != nil {
		select {
		case s.entered <- struct{}{}:
		default:
		}
		select {
		case <-*ch:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return s.brokenSites.ListChapters(ctx, r)
}

// TestImportReadingAtASourceThatStaysDown: reading that waits for a first
// chapter check at a source that rests says so, is given up PendingFor after
// that was noticed, and is placed after all once a person's check brings the
// chapters.
func TestImportReadingAtASourceThatStaysDown(t *testing.T) {
	t.Parallel()
	src := &heldSites{entered: make(chan struct{}, 1)}
	src.first.Store(true)
	f := newImportFixture(t, true, func(fk *plugintest.Fake) plugin.Plugin { src.Fake = fk; return src })
	restSoon(f.h)
	// Only the first check is left to wait for: no matching.
	hold(t, f.h, true, library.KindMatchWork, library.KindMatchSource, chapters.KindUpdateSeries)
	imp := appliedBackup(t, f, readChapter(1001, "/series/1", "The Lantern Keeper", 1))
	exec(t, f.h, `DELETE FROM tasks WHERE kind = ANY($1)`, []string{library.KindMatchWork, library.KindMatchSource})
	item := func() apigen.ImportItem { return importItems(t, f.user, imp, "")[0] }
	says := func(what string) bool { it := item(); return it.Message != nil && strings.Contains(*it.Message, what) }
	rests := func() {
		t.Helper()
		hold(t, f.h, false, chapters.KindUpdateSeries)
		waitFor(t, "the source to rest", func() bool {
			var n int
			if err := f.h.st.Pool.QueryRow(context.Background(), `SELECT count(*) FROM tasks
				WHERE kind = $1 AND state = 'queued' AND last_error <> ''`, chapters.KindUpdateSeries).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n == 1 && len(resting(f.h)) == 1
		})
	}
	noticed := func() {
		t.Helper()
		retryPending(t, f.h)
		pending, until := waitingFor(t, f.h, imp)
		if pending != 1 || until == nil || time.Until(*until) < importer.PendingFor-time.Minute || time.Until(*until) > importer.PendingFor {
			t.Fatalf("at a resting source: %d pending until %v", pending, until)
		}
		if !says("keeps failing") {
			t.Fatalf("doesn't say why it waits: %+v", item())
		}
	}
	rests()
	noticed()

	// The rest ends and the check isn't over: no deadline again. The source
	// holds its answer: pausing the checks wouldn't stop a claim that has
	// begun.
	release := make(chan struct{})
	src.hold.Store(&release)
	f.h.queue.EndRests("source:fake:1001")
	<-src.entered
	retryPending(t, f.h)
	if pending, until := waitingFor(t, f.h, imp); pending != 1 || until != nil || says("keeps failing") {
		t.Fatalf("after the rest: %d pending until %v, %+v", pending, until, item())
	}
	src.hold.Store(nil)
	close(release)
	rests()
	noticed()

	aDayLater(t, f.h)
	retryPending(t, f.h)
	if it := item(); it.Pending != 0 || it.Unplaced != 1 || !says("couldn't be placed") || !says("keeps failing") || says("given up 24 hours") {
		t.Fatalf("given up: %+v", it)
	}

	// The source is repaired and a person asks for the work.
	src.first.Store(false)
	call[apigen.RefreshQueued](f.user, http.MethodPost, "/api/v1/works/"+workOf(t, f.h, "e1")+"/refresh", nil, 202)
	waitFor(t, "the chapter to be placed", func() bool { return item().Placed == 1 })
	if it := item(); it.Pending != 0 || it.Unplaced != 0 || says("couldn't be placed") || says("keeps failing") {
		t.Fatalf("placed after all: %+v", it)
	}
}
