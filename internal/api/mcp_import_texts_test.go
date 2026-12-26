// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"testing"
)

// The tools say what an assistant has to know: a previewed import isn't the
// draft any more, and how long to wait for a running one.
func TestMCPImportTexts(t *testing.T) {
	t.Parallel()
	f := newMCPImportFixture(t)
	s := f.h.mcpConnect(t, mcpVersions[0], bearer(f.user.newAPIKey("read", "write")))
	tools, err := s.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	says := map[string]string{"import_start": "isn't a draft any more", "import_status": "check_again_in_seconds"}
	for _, tool := range tools.Tools {
		if want := says[tool.Name]; want != "" {
			delete(says, tool.Name)
			if !strings.Contains(tool.Description, want) {
				t.Errorf("%s: %s", tool.Name, tool.Description)
			}
		}
		// What is shown of an item still says its types, though the tool
		// checks them itself.
		if tool.Name == "import_add_items" {
			raw, err := json.Marshal(tool.InputSchema)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(raw), `"required":["ref","title"]`) {
				t.Errorf("item schema %s", raw)
			}
		}
	}
	if len(says) != 0 {
		t.Errorf("missing tools %v", says)
	}
}

// A call over the call rate is answered as the tool's error, with the wait;
// other requests stay HTTP 429, and nothing of the call runs.
func TestMCPRateLimitReadable(t *testing.T) {
	t.Parallel()
	f := newMCPImportFixture(t)
	key := f.user.newAPIKey("read", "write")
	s := f.h.mcpConnect(t, mcpVersions[0], bearer(key))
	anon := f.h.client()
	var res response
	for range 300 {
		if res = anon.mcpPost(MCPPath, bearer(key)); res.status != http.StatusOK {
			break
		}
	}
	if res.status != http.StatusTooManyRequests || res.header.Get("Retry-After") == "" {
		t.Fatalf("flood: %d %s", res.status, res.body)
	}
	readable := regexp.MustCompile(`too many calls: try again in \d+ seconds \(rate_limited\)`)
	// The bucket refills while this runs: a call may still get through.
	msg := ""
	for range 20 {
		if _, msg = callTool[mcpImport](t, s, "import_start", obj{"name": "Mine"}); msg != "" {
			break
		}
	}
	if !readable.MatchString(msg) {
		t.Fatalf("over the rate: %q", msg)
	}
}
