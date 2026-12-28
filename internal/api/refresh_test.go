// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"net/http"
	"sync"
	"testing"

	sourcev1 "github.com/panelarr/source-api/gen/panelarr/source/v1"
	"github.com/panelarr/source-api/sdk/plugin"
	"github.com/panelarr/source-api/sdk/plugintest"

	"github.com/panelarr/server/internal/api/apigen"
	"github.com/panelarr/server/internal/chapters"
)

// heldLists is a source that reads its chapter list and then, while held,
// doesn't send it until the test lets it.
type heldLists struct {
	*plugintest.Fake

	mu   sync.Mutex
	hold chan struct{}
	held int // calls that have read their list and wait
}

func (h *heldLists) ListChapters(ctx context.Context, req *sourcev1.ListChaptersRequest) (*sourcev1.ListChaptersResponse, error) {
	list, err := h.Fake.ListChapters(ctx, req)
	h.mu.Lock()
	hold := h.hold
	if hold != nil {
		h.held++
	}
	h.mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return list, err
}

// TestRefreshWhileChecking: the checks a refresh finds running have read
// their lists, so the series are checked once more, however often it is
// asked.
func TestRefreshWhileChecking(t *testing.T) {
	t.Parallel()
	var src *heldLists
	f := newLibraryFixture(t, func(fake *plugintest.Fake) plugin.Plugin {
		src = &heldLists{Fake: fake}
		return src
	})
	user := f.user
	entry := call[apigen.LibraryEntry](user, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "e1"}, 201)
	id := entry.Work.Id.String()
	waitWorkMatched(t, user, id)
	waitChapters(t, user, id, func(cs []apigen.UnifiedChapter) bool {
		return len(cs) == 3 && cs[0].Variants == 2 && cs[2].Variants == 2
	})
	waitQuiet(t, f.h)

	hold := make(chan struct{})
	release := sync.OnceFunc(func() { close(hold) })
	t.Cleanup(release)
	src.mu.Lock()
	src.hold = hold
	src.mu.Unlock()
	refresh := func() {
		t.Helper()
		if q := call[apigen.RefreshQueued](user, http.MethodPost, "/api/v1/works/"+id+"/refresh", nil, 202); q.Queued != 2 {
			t.Fatalf("queued %d", q.Queued)
		}
	}
	checks := func() (n int) {
		t.Helper()
		if err := f.h.st.Pool.QueryRow(t.Context(), "SELECT count(*) FROM tasks WHERE kind = $1", chapters.KindUpdateSeries).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := checks()
	refresh()
	eventually(t, func() bool {
		src.mu.Lock()
		defer src.mu.Unlock()
		return src.held == 2
	})

	// Both checks hold the old lists. Now the sources have nothing.
	f.plugin.Sources[0].Series[0].Chapters = nil
	f.plugin.Sources[1].Series[0].Chapters = nil
	refresh()
	call[apigen.RefreshQueued](user, http.MethodPost, "/api/v1/me/updates/refresh", nil, 202)
	src.mu.Lock()
	src.hold = nil
	src.mu.Unlock()
	release()

	waitChapters(t, user, id, func(cs []apigen.UnifiedChapter) bool {
		for _, c := range cs {
			if c.Available {
				return false
			}
		}
		return true
	})
	waitQuiet(t, f.h)
	// One task per series, run twice.
	if n := checks() - before; n != 2 {
		t.Fatalf("%d check tasks", n)
	}
}
