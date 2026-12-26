// SPDX-License-Identifier: GPL-3.0-or-later

package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A search that runs out of time keeps what it found and names the queries
// it has no answer for.
func TestSearchCatalogueTimeLimit(t *testing.T) {
	t.Parallel()
	var asked []string
	api := &API{
		from: httptest.NewRequest(http.MethodPost, "/mcp", nil),
		handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query().Get("q")
			asked = append(asked, q)
			if q == "slow" {
				<-r.Context().Done()
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte(`{"hits":[{"entry":{"id":"e1","title":"Found"}}]}`))
		}),
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	out, err := searchCatalogue(ctx, api, searchInput{Queries: []searchQuery{{Text: "quick"}, {Text: "slow"}, {Text: "later"}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Results) != 3 || len(asked) != 2 {
		t.Fatalf("asked %v, results %+v", asked, out.Results)
	}
	if r := out.Results[0]; r.Error != "" || len(r.Entries) != 1 || r.Entries[0].Title != "Found" {
		t.Errorf("answered: %+v", r)
	}
	for i, q := range []string{"slow", "later"} {
		if r := out.Results[i+1]; r.Query != q || len(r.Entries) != 0 || !strings.Contains(r.Error, "(timeout)") {
			t.Errorf("missing: %+v", r)
		}
	}
}
