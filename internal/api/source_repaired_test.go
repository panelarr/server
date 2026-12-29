// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	sourcev1 "github.com/panelarr/source-api/gen/panelarr/source/v1"
	"github.com/panelarr/source-api/sdk/plugin"
	"github.com/panelarr/source-api/sdk/plugintest"

	"github.com/panelarr/server/internal/api/apigen"
	"github.com/panelarr/server/internal/queue"
)

// brokenSites is a source service whose chapter lists can't be read at the
// sources marked broken.
type brokenSites struct {
	*plugintest.Fake
	first, second atomic.Bool // fake:1001, fake:2001
}

func (b *brokenSites) ListChapters(ctx context.Context, r *sourcev1.ListChaptersRequest) (*sourcev1.ListChaptersResponse, error) {
	if (r.GetSourceId() == "1001" && b.first.Load()) || (r.GetSourceId() == "2001" && b.second.Load()) {
		return nil, plugin.Errorf(plugin.CodeFailedPrecondition, "the chapter list couldn't be read")
	}
	return b.Fake.ListChapters(ctx, r)
}

// restSoon makes one failure start a rest that no test sits out: only what
// ends it lets the waiting tasks go.
func restSoon(h *harness) {
	h.queue.Rest = queue.RestRule{After: 1, First: time.Hour, Longest: time.Hour}
}

func resting(h *harness) []string {
	var keys []string
	for _, r := range h.queue.Rests() {
		keys = append(keys, r.Key)
	}
	return keys
}

// TestRepairedExtensionEndsRests: what an admin does to an extension to
// repair it lets its sources' waiting work go at once, and no other's.
func TestRepairedExtensionEndsRests(t *testing.T) {
	t.Parallel()
	const pkg = "/api/v1/plugins/fake/packages/example.comics"
	for name, repair := range map[string]func(*client){
		"updated":   func(c *client) { call[apigen.TaskRef](c, http.MethodPost, pkg+"/update", nil, 202) },
		"installed": func(c *client) { call[apigen.TaskRef](c, http.MethodPost, pkg+"/install", nil, 202) },
		"reloaded":  func(c *client) { call[apigen.Package](c, http.MethodPost, pkg+"/reload", nil, 200) },
		"languages": func(c *client) {
			call[apigen.Package](c, http.MethodPut, pkg+"/languages", map[string]any{"enabled_langs": []string{"en"}}, 200)
		},
		"settings": func(c *client) {
			call[apigen.SourceSettings](c, http.MethodPatch, "/api/v1/sources/fake:1001/settings", map[string]any{"values": map[string]any{"show_adult": true}}, 200)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			src := &brokenSites{}
			src.first.Store(true)
			src.second.Store(true)
			f := newLibraryFixture(t, func(fk *plugintest.Fake) plugin.Plugin { src.Fake = fk; return src })
			restSoon(f.h)
			exec(t, f.h, `WITH w AS (
					INSERT INTO works (meta_entry_id, title, sort_title, content_rating)
					SELECT 'many' || i, 'Many ' || i, 'many ' || i, 'safe' FROM generate_series(1, 2) i RETURNING id, substr(meta_entry_id, 5)::int AS i
				), e AS (
					INSERT INTO library_entries (user_id, work_id) SELECT u.id, w.id FROM w, users u WHERE u.username = 'reader'
				)
				INSERT INTO source_series (work_id, source_id, key, title, state, origin)
				SELECT id, CASE WHEN i = 1 THEN 'fake:1001' ELSE 'fake:2001' END, '/series/1', 'Many', 'attached', 'manual' FROM w`)
			if n, err := f.h.chs.ScheduleAll(context.Background(), 0); err != nil || n != 2 {
				t.Fatalf("scheduled %d: %v", n, err)
			}
			waitFor(t, "both to rest", func() bool { return len(resting(f.h)) == 2 })
			// The other source is of another package.
			since := func() (at time.Time) {
				for _, r := range f.h.queue.Rests() {
					if r.Key == "source:fake:2001" {
						at = r.Since
					}
				}
				return at
			}
			other := since()

			src.first.Store(false)
			repair(f.admin)
			waitFor(t, "the check of the repaired source", func() bool {
				var n int
				if err := f.h.st.Pool.QueryRow(context.Background(), `SELECT count(*) FROM tasks
					WHERE kind = 'update.series' AND limit_key = 'source:fake:1001' AND state = 'succeeded'`).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n == 1
			})
			if got := resting(f.h); !slices.Equal(got, []string{"source:fake:2001"}) {
				t.Errorf("resting %v", got)
			}
			if at := since(); !at.Equal(other) {
				t.Errorf("another package's rest was ended: resting since %v, not %v", at, other)
			}
		})
	}
}
