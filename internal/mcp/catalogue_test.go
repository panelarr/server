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

// A failure part way through, as when the metadata service goes away, keeps
// what was found; one before anything was found fails the call.
func TestSearchCatalogueFailsPartway(t *testing.T) {
	t.Parallel()
	api := &API{
		from: httptest.NewRequest(http.MethodPost, "/mcp", nil),
		handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("q") == "down" {
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte(`{"code":"meta_unavailable","detail":"the metadata service is unavailable"}`))
				return
			}
			_, _ = w.Write([]byte(`{"hits":[{"entry":{"id":"e1","title":"Found"}}]}`))
		}),
	}
	out, err := searchCatalogue(t.Context(), api, searchInput{Queries: []searchQuery{{Text: "up"}, {Text: "down"}, {Text: "later"}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Results) != 3 || len(out.Results[0].Entries) != 1 {
		t.Fatalf("results %+v", out.Results)
	}
	for _, r := range out.Results[1:] {
		if !strings.Contains(r.Error, "meta_unavailable") {
			t.Errorf("missing: %+v", r)
		}
	}
	if _, err := searchCatalogue(t.Context(), api, searchInput{Queries: []searchQuery{{Text: "down"}}}); err == nil {
		t.Error("nothing found and no error")
	}
}
