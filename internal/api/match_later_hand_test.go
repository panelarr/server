// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"net/http"
	"testing"

	"github.com/panelarr/server/internal/api/apigen"
)

// TestTakeBackKeepsHandChoices: a chapter pinned by hand to a copy of a series
// the entry brought in, and that series' priority, outlive taking the match
// back and the next search of the source.
func TestTakeBackKeepsHandChoices(t *testing.T) {
	t.Parallel()
	f := newLibraryFixture(t)
	work := addOrbit(t, f.admin).Work.Id
	base := "/api/v1/works/" + work.String()
	f.meta.AddEntry(orbitEntry("orbit", ratedSafe))
	matchTo(f.admin, work, "orbit")
	query := func(sql string) (out string) {
		t.Helper()
		if err := f.h.st.Pool.QueryRow(context.Background(), sql, work).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	const brought = `SELECT coalesce(string_agg(s.id::text, ''), '') FROM source_series s WHERE s.work_id = $1 AND s.source_id = 'fake:2001'
		AND EXISTS (SELECT 1 FROM source_chapters c WHERE c.source_series_id = s.id)`
	waitFor(t, "the series the entry brings in", func() bool { return query(brought) != "" })
	waitQuiet(t, f.h)
	series := query(brought)
	call[apigen.MatchSeries](f.admin, http.MethodPatch, base+"/series/"+series, map[string]int{"priority": 5}, 200)
	var chapter, copyID string
	if err := f.h.st.Pool.QueryRow(context.Background(), `SELECT chapter_id::text, id::text FROM source_chapters
		WHERE source_series_id = $1 AND chapter_id IS NOT NULL ORDER BY position LIMIT 1`, series).Scan(&chapter, &copyID); err != nil {
		t.Fatal(err)
	}
	exec(t, f.h, "UPDATE chapters SET pinned_variant_id = $2 WHERE id = $1", chapter, copyID)
	const pinned = `SELECT coalesce(string_agg(pinned_variant_id::text, ''), '') FROM chapters WHERE work_id = $1`

	call[struct{}](f.admin, http.MethodDelete, entryPath(work), nil, 204)
	waitQuiet(t, f.h)
	call[apigen.TaskRef](f.admin, http.MethodPost, base+"/match", map[string]bool{"force": true}, 202)
	waitQuiet(t, f.h)
	if got := query(pinned); got != copyID {
		t.Errorf("pinned %q, want %s", got, copyID)
	}
	if got := query(`SELECT coalesce(string_agg(priority::text, ''), '') FROM source_series WHERE work_id = $1 AND source_id = 'fake:2001' AND priority <> 0`); got != "5" {
		t.Errorf("priority %q", got)
	}
}

// TestForceTakeBack: force is for admins, and only past "added since".
func TestForceTakeBack(t *testing.T) {
	t.Parallel()
	f := newLibraryFixture(t)
	fixer, _ := f.h.createUser(f.admin, "fixer", map[string]any{"may_manage_matches": true})
	work := addOrbit(t, fixer).Work.Id
	f.meta.AddEntry(orbitEntry("orbit", ratedSafe))
	matchTo(fixer, work, "orbit")
	call[apigen.LibraryEntry](f.user, http.MethodPut, "/api/v1/library/"+work.String(), nil, 201)
	fixer.expectProblem(http.MethodDelete, entryPath(work), nil, 409, "match_kept")
	fixer.expectProblem(http.MethodDelete, entryPath(work)+"?force=true", nil, 403, "admin_required")
	f.admin.expectProblem(http.MethodDelete, entryPath(work), nil, 409, "match_kept")
	call[struct{}](f.admin, http.MethodDelete, entryPath(work)+"?force=true", nil, 204)
	if w := call[apigen.Work](f.user, http.MethodGet, "/api/v1/works/"+work.String(), nil, 200); w.EntryId != "" || !w.InLibrary {
		t.Errorf("work %+v", w)
	}
}
