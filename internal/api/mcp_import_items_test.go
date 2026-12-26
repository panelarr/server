// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// One wrong value among 100 items refuses that item alone, saying which it
// is and what is wrong; a day without a time is a date.
func TestMCPImportOneWrongValue(t *testing.T) {
	t.Parallel()
	f := newMCPImportFixture(t)
	s := f.h.mcpConnect(t, mcpVersions[0], bearer(f.user.newAPIKey("read", "write")))
	calls := 0
	imp := mcpTool[mcpImport](t, s, &calls, "import_start", obj{"name": "Mine"})
	wrong := map[int]struct {
		item          any
		field, reason string
	}{
		3:  {obj{"ref": "r3", "title": "Title 3", "year": nil}, "year", "null"},
		10: {obj{"ref": "r10", "title": "Title 10", "year": "2001"}, "year", "a whole number, not text"},
		17: {obj{"ref": "r17", "title": "Title 17", "rating": 5}, "", `unknown field "rating"`},
		25: {obj{"ref": "r25", "title": "Title 25", "added_at": "2024-13-45"}, "added_at", "date"},
		31: {obj{"ref": "r31", "title": "Title 31", "chapters": []obj{{"number": "1"}}}, "chapters.0.number", "a number, not text"},
		40: {obj{"ref": 40, "title": "Title 40"}, "ref", "text"},
		55: {obj{"ref": "r55"}, "title", ""},
		62: {nil, "", "null"},
		77: {obj{"ref": "r77", "title": "Title\x0077"}, "title", "NUL"},
	}
	items := make([]any, 100)
	for i := range items {
		items[i] = obj{"ref": fmt.Sprintf("r%d", i), "title": fmt.Sprintf("Title %d", i)}
		if w, ok := wrong[i]; ok {
			items[i] = w.item
		}
	}
	items[1] = obj{
		"ref": "r1", "title": "Title 1", "added_at": "2024-03-01", "last_read_at": "2024-03-02",
		"chapters": []obj{{"number": 1, "read": true, "read_at": "2024-03-02"}},
	}
	type results struct {
		Results []struct {
			Ref, Status, Field, Reason, Title string
			Position                          int
		}
		Accepted, Invalid, Items int
	}
	got := mcpTool[results](t, s, &calls, "import_add_items", obj{"import_id": imp.ID, "items": items})
	if got.Accepted != 100-len(wrong) || got.Invalid != len(wrong) || got.Items != got.Accepted || len(got.Results) != 100 {
		t.Fatalf("accepted %d, invalid %d, items %d of %d", got.Accepted, got.Invalid, got.Items, len(got.Results))
	}
	for i, r := range got.Results {
		w, bad := wrong[i]
		if !bad {
			if r.Status != "accepted" || r.Position != 0 {
				t.Errorf("item %d: %+v", i, r)
			}
			continue
		}
		title := fmt.Sprintf("Title %d", i)
		if i == 55 || i == 62 {
			title = ""
		}
		if r.Status != "invalid" || r.Position != i+1 || r.Field != w.field || !strings.Contains(r.Reason, w.reason) || r.Title != title {
			t.Errorf("item %d: %+v", i, r)
		}
	}
	// The days arrived, as noon.
	list := call[obj](f.user, http.MethodGet, "/api/v1/me/imports/"+imp.ID+"/items?page_size=10", nil, 200)
	raw, err := json.Marshal(list["items"].([]any)[1])
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"added_at":"2024-03-01T12:00:00Z"`, `"last_read_at":"2024-03-02T12:00:00Z"`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("no %s in %s", want, raw)
		}
	}
	// Nothing but wrong items: still an answer for each.
	none := mcpTool[results](t, s, &calls, "import_add_items", obj{"import_id": imp.ID, "items": []any{nil, "text"}})
	if none.Invalid != 2 || none.Items != got.Items || none.Results[1].Position != 2 {
		t.Fatalf("none %+v", none)
	}
}
