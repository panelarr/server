// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"

	metav1 "github.com/panelarr/meta/gen/panelarr/meta/v1"
	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"

	"github.com/panelarr/server/internal/api/apigen"
	"github.com/panelarr/server/internal/meta"
)

// silentMeta makes the fixture's metadata service stop answering some calls.
// The time limit runs out as soon as such a call arrives, so nothing waits.
type silentMeta struct {
	mu sync.Mutex
	// which picks the requests that are never answered.
	which  func(request any) bool
	expire context.CancelCauseFunc
	hung   int
}

func silence(t *testing.T, f importFixture) *silentMeta {
	t.Helper()
	s := &silentMeta{}
	f.h.meta.SetPersonLimit(func(ctx context.Context) (context.Context, context.CancelFunc) {
		ctx, cancel := context.WithCancelCause(ctx)
		s.mu.Lock()
		s.expire = cancel
		s.mu.Unlock()
		return ctx, func() { cancel(nil) }
	})
	release := make(chan struct{})
	// Registered after the fake, so run before it waits for its handlers.
	t.Cleanup(func() { close(release) })
	f.meta.Before(func(request any) {
		s.mu.Lock()
		silent, expire := s.which != nil && s.which(request), s.expire
		if silent {
			s.hung++
		}
		s.mu.Unlock()
		if silent {
			expire(meta.ErrSlow)
			<-release
		}
	})
	return s
}

// on picks what goes unanswered from here on; nil answers everything again.
func (s *silentMeta) on(which func(request any) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.which, s.hung = which, 0
}

func (s *silentMeta) calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hung
}

func searches(r any) bool { _, ok := r.(*metav1.SearchRequest); return ok }

func entryReads(r any) bool { _, ok := r.(*metav1.GetEntryRequest); return ok }

func expectSlow(c *client, method, path string, body any) {
	c.h.t.Helper()
	p := c.expectProblem(method, path, body, http.StatusServiceUnavailable, "meta_unavailable")
	if !strings.Contains(deref(p.Detail), "metadata service is slow") {
		c.h.t.Errorf("%s: detail %q", path, deref(p.Detail))
	}
}

func expectNoWorks(t *testing.T, f importFixture) {
	t.Helper()
	n, err := f.h.st.CountWorks(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("%d works were left behind", n)
	}
}

// A metadata service that never answers ends a person's request with a
// message saying so; adding leaves nothing behind and works when tried again.
func TestSilentMetadataService(t *testing.T) {
	t.Parallel()
	f := newImportFixture(t, true)
	silent := silence(t, f)
	fromSeries := map[string]any{"source_id": "fake:1001", "key": "/series/1"}
	add := map[string]string{"entry_id": "e1"}

	silent.on(searches)
	expectSlow(f.user, http.MethodGet, "/api/v1/catalog/search?q=lantern", nil)
	expectSlow(f.user, http.MethodPost, fromSource, fromSeries)
	expectNoWorks(t, f)

	silent.on(entryReads)
	expectSlow(f.user, http.MethodGet, "/api/v1/catalog/entries/e1", nil)
	expectSlow(f.user, http.MethodPost, "/api/v1/library", add)
	expectNoWorks(t, f)

	silent.on(nil)
	if res := f.user.do(http.MethodPost, "/api/v1/library", add); res.status != http.StatusCreated {
		t.Errorf("tried again: %d %s", res.status, res.body)
	}
}

// Adding from a source reads entries in turn; one that is too slow is the
// last, or the person would wait out the limit for each.
func TestSilentMetadataServiceIsAskedForOneEntry(t *testing.T) {
	t.Parallel()
	f := newImportFixture(t, true)
	se := call[apigen.SearchSeries](f.user, http.MethodGet, "/api/v1/search/sources/fake:1001/series?key=/series/1", nil, http.StatusOK)
	for _, id := range []string{"t1", "t2", "t3"} {
		f.meta.AddEntry(&metav1.Entry{Id: id, Title: se.Series.Title, ContentRating: metadatav1.ContentRating_CONTENT_RATING_SAFE})
	}
	silent := silence(t, f)
	silent.on(entryReads)
	res := call[apigen.AddFromSourceResult](f.user, http.MethodPost, fromSource, map[string]any{"source_id": "fake:1001", "key": "/series/1"}, http.StatusOK)
	if res.Added || len(res.Candidates) < 2 {
		t.Fatalf("want candidates to choose from: %+v", res)
	}
	if n := silent.calls(); n != 1 {
		t.Errorf("%d entries were asked for", n)
	}
}
