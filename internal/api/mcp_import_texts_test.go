// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"encoding/json"
	"maps"
	"net/http"
	"regexp"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/panelarr/server/internal/importer"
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

	// The Go client takes an answer without resultType; others don't, so the
	// raw answer is checked. 2026-07-28 requires it, older versions have none.
	for version, want := range map[string]any{mcpVersions[0]: "complete", mcpVersions[1]: nil} {
		params := obj{"name": "import_status", "arguments": obj{}}
		if version == mcpVersions[0] {
			params["_meta"] = obj{sdk.MetaKeyProtocolVersion: version, sdk.MetaKeyClientCapabilities: obj{}}
		}
		body := obj{"jsonrpc": "2.0", "id": 7, "method": "tools/call", "params": params}
		header := bearer(key)
		header.Set("Accept", "application/json, text/event-stream")
		var refused obj
		// As above: one that still got through is sent again.
		for range 20 {
			var answer struct{ Result obj }
			res = anon.doWith(http.MethodPost, MCPPath, body, header)
			if json.Unmarshal(res.body, &answer) == nil && strings.Contains(string(res.body), "rate_limited") {
				refused = answer.Result
				break
			}
		}
		if refused == nil || refused["isError"] != true || refused["resultType"] != want {
			t.Errorf("%s: %s", version, res.body)
		}
	}
}

// A repeated apply, as after a lost answer, is told that the import is being
// applied or was applied, not that it changed.
func TestMCPImportApplyRepeated(t *testing.T) {
	t.Parallel()
	f := newMCPImportFixture(t)
	id, _ := previewedList(t, f)
	s := f.h.mcpConnect(t, mcpVersions[0], bearer(f.user.newAPIKey("read", "write")))
	calls := 0
	status := func() mcpImport {
		return mcpTool[mcpStatus](t, s, &calls, "import_status", obj{"import_id": id}).Imports[0]
	}
	shown := status()
	args := obj{"import_id": id, "counts": shown.Counts, "revision": shown.Revision}
	repeat := func() string {
		t.Helper()
		_, msg := callTool[mcpImport](t, s, "import_apply", args)
		if strings.Contains(msg, "import_changed") || strings.Contains(msg, "agree") {
			t.Fatalf("repeated: %q", msg)
		}
		return msg
	}

	paused := func(on bool) {
		t.Helper()
		if err := f.h.queue.SetPaused(importer.KindApply, on); err != nil {
			t.Fatal(err)
		}
	}
	paused(true)
	mcpTool[mcpImport](t, s, &calls, "import_apply", args)
	if msg := repeat(); !strings.Contains(msg, "being applied") || !strings.Contains(msg, "(import_applying)") {
		t.Fatalf("while applying: %q", msg)
	}
	paused(false)
	mcpWait(t, s, &calls, id, "applying")
	waitQuiet(t, f.h)

	before := f.libraryState(t)
	msg := repeat()
	for _, want := range []string{"was already applied", `"applied":1`, `"ready":1`, "(import_applied)"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("done, want %s: %q", want, msg)
		}
	}
	if !maps.Equal(before, f.libraryState(t)) || status().State != "done" {
		t.Fatal("the repeated apply changed something")
	}
}
