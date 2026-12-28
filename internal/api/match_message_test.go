// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"net/http"
	"testing"

	"github.com/panelarr/server/internal/api/apigen"
)

// A search that finds nothing, while a candidate chosen by hand stays, doesn't
// say "0 candidates" next to it.
func TestMatchMessageWithAKeptCandidate(t *testing.T) {
	t.Parallel()
	f := newLibraryFixture(t)
	// fake:1001 has nothing like the work.
	for _, se := range f.plugin.Sources[0].Series {
		se.Series.Title, se.Series.AltTitles = "Unrelated", nil
	}
	entry := call[apigen.LibraryEntry](f.admin, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "e2"}, 201)
	id := entry.Work.Id.String()
	const source = "fake:1001"
	state := func() apigen.WorkSourceState {
		for _, s := range waitWorkMatched(t, f.admin, id).Sources {
			if s.Source.Id == source {
				return s
			}
		}
		t.Fatal("no such source")
		return apigen.WorkSourceState{}
	}
	if s := state(); s.Status != apigen.WorkSourceStateStatusNoMatch || deref(s.Message) != "0 candidates" {
		t.Fatalf("before: %s %q", s.Status, deref(s.Message))
	}
	waitQuiet(t, f.h)
	if _, err := f.h.st.Pool.Exec(t.Context(), `INSERT INTO source_series (work_id, source_id, key, title, state, origin, priority)
		VALUES ($1, $2, '/kept', 'Kept', 'candidate', 'auto', 5)`, entry.Work.Id, source); err != nil {
		t.Fatal(err)
	}
	call[apigen.TaskRef](f.admin, http.MethodPost, "/api/v1/works/"+id+"/match", map[string]bool{"force": true}, 202)
	waitQuiet(t, f.h)
	if s := state(); s.Status != apigen.WorkSourceStateStatusCandidates || deref(s.Message) != "nothing new found" {
		t.Errorf("after: %s %q", s.Status, deref(s.Message))
	}
}
