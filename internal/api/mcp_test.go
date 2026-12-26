// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	metav1 "github.com/panelarr/meta/gen/panelarr/meta/v1"
	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"

	"github.com/panelarr/server/internal/api/apigen"
	"github.com/panelarr/server/internal/auth"
	"github.com/panelarr/server/internal/mcp"
)

const mcpOrigin = "https://panelarr.example.com"

func withMCP() harnessOpt {
	return func(d *Deps) { d.MCP, d.PublicURL = true, mcpOrigin+"/" }
}

// The protocol versions clients speak today: the current, sessionless one
// and the one before it, with its handshake.
var mcpVersions = []string{"2026-07-28", "2025-11-25"}

type headerTransport struct{ header http.Header }

func (t headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, v := range t.header {
		r.Header[k] = v
	}
	return http.DefaultTransport.RoundTrip(r)
}

// mcpConnect connects the SDK's client, sending header with every request.
func (h *harness) mcpConnect(t *testing.T, version string, header http.Header) *sdk.ClientSession {
	t.Helper()
	session, err := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, nil).Connect(t.Context(), &sdk.StreamableClientTransport{
		Endpoint:             h.srv.URL + MCPPath,
		HTTPClient:           &http.Client{Transport: headerTransport{header}},
		DisableStandaloneSSE: true,
		MaxRetries:           -1,
	}, &sdk.ClientSessionOptions{ProtocolVersion: version})
	if err != nil {
		t.Fatalf("connect (%s): %v", version, err)
	}
	t.Cleanup(func() { _ = session.Close() })
	if got := session.InitializeResult().ProtocolVersion; got != version {
		t.Fatalf("negotiated %s, want %s", got, version)
	}
	return session
}

func bearer(key string) http.Header { return http.Header{"Authorization": {"Bearer " + key}} }

// callTool calls a tool and returns its structured result, or its error
// text.
func callTool[T any](t *testing.T, s *sdk.ClientSession, name string, args any) (T, string) {
	t.Helper()
	var out T
	res, err := s.CallTool(t.Context(), &sdk.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	if res.IsError {
		return out, res.Content[0].(*sdk.TextContent).Text
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("%s: %v: %s", name, err, raw)
	}
	return out, ""
}

type mcpSearch struct {
	Results []struct {
		Query   string
		Error   string
		Entries []struct {
			ID, Title, Type, Status string
			Year                    int
		}
	}
}

type mcpEntries struct {
	Entries []struct {
		ID, Title, Type, Description string
		Year                         int
		Titles                       []struct{ Text, Language string }
		Authors                      []struct{ Name, Role string }
		ExternalIDs                  []struct{ Provider, ID string } `json:"external_ids"`
	}
	NotFound []string `json:"not_found"`
}

func queries(texts ...string) map[string]any {
	q := make([]map[string]any, len(texts))
	for i, text := range texts {
		q[i] = map[string]any{"text": text}
	}
	return map[string]any{"queries": q}
}

func (r mcpSearch) ids(i int) string {
	var ids []string
	for _, e := range r.Results[i].Entries {
		ids = append(ids, e.ID)
	}
	return strings.Join(ids, ",")
}

func TestMCPCatalogueTools(t *testing.T) {
	t.Parallel()
	f := newCatalogFixture(t, withMCP())
	userKey := f.user.newAPIKey("read")
	adminKey := f.admin.newAPIKey("read")

	for _, version := range mcpVersions {
		t.Run(version, func(t *testing.T) {
			s := f.h.mcpConnect(t, version, bearer(userKey))
			tools, err := s.ListTools(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, tool := range tools.Tools {
				names = append(names, tool.Name)
				if !strings.HasPrefix(tool.Name, "import_") && !tool.Annotations.ReadOnlyHint {
					t.Errorf("%s isn't marked read-only", tool.Name)
				}
			}
			want := append(append([]string{"get_catalogue_entries"}, mcpImportTools...), "search_catalogue")
			if strings.Join(names, ",") != strings.Join(want, ",") {
				t.Fatalf("tools %v", names)
			}

			// The user's content-rating ceiling applies: e2 is erotic.
			found, msg := callTool[mcpSearch](t, s, "search_catalogue", map[string]any{"queries": []map[string]any{
				{"text": "story", "year": 2019, "type": "manhwa"},
				{"text": "story", "year": 1999},
				{"text": "story", "type": "scroll"},
				{"text": "gentle"},
			}})
			if msg != "" {
				t.Fatal(msg)
			}
			if len(found.Results) != 4 || found.ids(0) != "e1,e3" || found.ids(2) != "" || found.ids(3) != "e1" {
				t.Fatalf("results %+v", found.Results)
			}
			if first := found.Results[0].Entries[0]; first.Title != "Gentle Story" || first.Type != "manhwa" || first.Status != "releasing" || first.Year != 2019 {
				t.Fatalf("entry %+v", first)
			}
			// One bad query doesn't lose the others.
			if !strings.Contains(found.Results[2].Error, "invalid_request") {
				t.Fatalf("bad type: %+v", found.Results[2])
			}

			got, msg := callTool[mcpEntries](t, s, "get_catalogue_entries", map[string]any{"ids": []string{"e1", "e2", "nope"}})
			if msg != "" {
				t.Fatal(msg)
			}
			if len(got.Entries) != 1 || strings.Join(got.NotFound, ",") != "e2,nope" {
				t.Fatalf("entries %+v", got)
			}
			if e := got.Entries[0]; e.Title != "Gentle Story" || len(e.Titles) != 1 || e.Titles[0].Text != "Native Gentle Story" ||
				len(e.Authors) != 1 || e.Authors[0].Name != "Some Author" || e.Description != "A made-up story." ||
				len(e.ExternalIDs) != 1 || e.ExternalIDs[0].ID != "123" || e.Year != 2019 {
				t.Fatalf("details %+v", e)
			}

			// The admin's key sees what the admin does, in either header.
			admin := f.h.mcpConnect(t, version, http.Header{APIKeyHeader: {adminKey}})
			all, msg := callTool[mcpSearch](t, admin, "search_catalogue", queries("story"))
			if msg != "" || all.ids(0) != "e1,e2,e3" {
				t.Fatalf("admin: %s %+v", msg, all)
			}
		})
	}
}

func TestMCPInputsAndMethods(t *testing.T) {
	t.Parallel()
	f := newCatalogFixture(t, withMCP())
	key := f.user.newAPIKey("read")
	for _, version := range mcpVersions {
		s := f.h.mcpConnect(t, version, bearer(key))
		tooMany := make([]string, 21)
		for i := range tooMany {
			tooMany[i] = "x"
		}
		for name, args := range map[string]map[string]any{
			"search_catalogue": queries(tooMany...),
		} {
			if _, msg := callTool[mcpSearch](t, s, name, args); !strings.Contains(msg, "validating") {
				t.Errorf("%s: %q", name, msg)
			}
		}
		for _, args := range []any{
			queries(), queries(""), queries(strings.Repeat("x", 201)),
			map[string]any{"queries": []map[string]any{{"text": "x", "page_size": 100}}},
		} {
			if _, msg := callTool[mcpSearch](t, s, "search_catalogue", args); !strings.Contains(msg, "validating") {
				t.Errorf("search %v: %q", args, msg)
			}
		}
		// An ID goes into a URL path: nothing else gets there.
		for _, id := range []string{"..", "../../users", "e1/cover", "e1?lang=x", "%2e%2e", ""} {
			if _, msg := callTool[mcpEntries](t, s, "get_catalogue_entries", map[string]any{"ids": []string{id}}); !strings.Contains(msg, "validating") {
				t.Errorf("id %q: %q", id, msg)
			}
		}
		if _, err := s.ListResources(t.Context(), nil); err == nil {
			t.Errorf("%s: resources are served", version)
		}
		if _, err := s.ListPrompts(t.Context(), nil); err == nil {
			t.Errorf("%s: prompts are served", version)
		}
		if caps := s.InitializeResult().Capabilities; caps.Logging != nil || caps.Tools == nil || caps.Tools.ListChanged { //nolint:staticcheck // deprecated, and must stay unset
			t.Errorf("%s: capabilities %+v", version, caps)
		}
	}

	// No sessions, so no stream to open and none to end.
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		if res := f.h.keyClient(key).do(method, MCPPath, nil); res.status != http.StatusMethodNotAllowed {
			t.Errorf("%s: %d", method, res.status)
		}
	}
	// One request can't carry many calls past the call rate, and a huge one
	// isn't read.
	ping := `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	header := http.Header{"Authorization": {"Bearer " + key}, "Accept": {"application/json, text/event-stream"}}
	if res := f.h.client().doWith(http.MethodPost, MCPPath, " \n["+ping+","+ping+"]", header); res.status != http.StatusBadRequest {
		t.Errorf("batch: %d %s", res.status, res.body)
	}
	if res := f.h.client().doWith(http.MethodPost, MCPPath, ping+strings.Repeat(" ", 1<<20), header); res.status != http.StatusRequestEntityTooLarge {
		t.Errorf("huge request: %d %s", res.status, res.body)
	}

	// A long-lived subscription is refused at once.
	body := `{"jsonrpc":"2.0","id":1,"method":"subscriptions/listen","params":{"notifications":{"toolsListChanged":true},"_meta":{` +
		`"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`
	res := f.h.client().doWith(http.MethodPost, MCPPath, body, http.Header{
		"Authorization": {"Bearer " + key}, "Accept": {"application/json, text/event-stream"},
		"Mcp-Protocol-Version": {"2026-07-28"}, "Mcp-Method": {"subscriptions/listen"},
	})
	if !strings.Contains(string(res.body), "-32601") {
		t.Errorf("subscriptions/listen: %d %s", res.status, res.body)
	}

	// The API's errors come through as tool errors.
	f.fake.SetDown(true)
	s := f.h.mcpConnect(t, mcpVersions[0], bearer(key))
	if _, msg := callTool[mcpSearch](t, s, "search_catalogue", queries("story")); !strings.Contains(msg, "meta_unavailable") {
		t.Errorf("meta down: %q", msg)
	}
}

const initializeBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25",` +
	`"capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`

// mcpPost sends an initialize request with these headers and no key of the
// client's own.
func (c *client) mcpPost(path string, header http.Header) response {
	c.h.t.Helper()
	h := http.Header{"Accept": {"application/json, text/event-stream"}}
	for k, v := range header {
		h[k] = v
	}
	return c.doWith(http.MethodPost, path, initializeBody, h)
}

func TestMCPOffByDefault(t *testing.T) {
	t.Parallel()
	web := func(d *Deps) {
		d.Web = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "the web app") })
	}
	h := newHarness(t, web)
	admin, _ := h.setupAdmin()
	key := admin.newAPIKey("read", "write")
	for _, path := range []string{"/mcp", "/mcp/", "/mcp/sse"} {
		for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete, http.MethodOptions} {
			res := h.client().doWith(method, path, nil, bearer(key))
			if res.status != http.StatusNotFound || res.problem(t).Code != CodeNotFound {
				t.Errorf("%s %s: %d %s", method, path, res.status, res.body)
			}
		}
	}
	if res := h.client().do(http.MethodGet, "/somewhere", nil); string(res.body) != "the web app" {
		t.Fatalf("web app: %s", res.body)
	}

	// On, only the exact path is MCP, and none below it is the web app's.
	on := newHarness(t, web, withMCP())
	if res := on.client().do(http.MethodGet, "/mcp/x", nil); res.status != http.StatusNotFound {
		t.Errorf("/mcp/x: %d %s", res.status, res.body)
	}
}

func TestMCPAuthentication(t *testing.T) {
	t.Parallel()
	h := newHarness(t, withMCP())
	admin, _ := h.setupAdmin()
	user, u := h.createUser(admin, "reader", nil)
	key := user.newAPIKey("read")
	anon := h.client()

	refused := func(name string, res response, status int, code string) {
		t.Helper()
		if res.status != status || res.problem(t).Code != code {
			t.Errorf("%s: %d %s, want %d %s", name, res.status, res.body, status, code)
		}
		if status == http.StatusUnauthorized && !strings.HasPrefix(res.header.Get("WWW-Authenticate"), "Bearer") {
			t.Errorf("%s: WWW-Authenticate %q", name, res.header.Get("WWW-Authenticate"))
		}
	}
	refused("no key", anon.mcpPost(MCPPath, nil), 401, "unauthenticated")
	refused("bad key", anon.mcpPost(MCPPath, bearer(auth.APIKeyPrefix+"nope")), 401, "invalid_api_key")
	refused("not a key", anon.mcpPost(MCPPath, bearer("nope")), 401, "invalid_api_key")
	refused("basic", anon.mcpPost(MCPPath, http.Header{"Authorization": {"Basic " + key}}), 401, "unauthenticated")
	for _, name := range []string{"api_key", "apikey", "access_token", "key"} {
		refused("key in the URL", anon.mcpPost(MCPPath+"?"+url.Values{name: {key}}.Encode(), nil), 401, "unauthenticated")
	}
	// A signed-in browser is nobody here, with its CSRF token or without.
	refused("session", user.mcpPost(MCPPath, nil), 401, "unauthenticated")
	refused("admin session", admin.mcpPost(MCPPath, nil), 401, "unauthenticated")
	// A scraper's key isn't an assistant's.
	refused("metrics key", anon.mcpPost(MCPPath, bearer(admin.newAPIKey("metrics:read"))), 403, "insufficient_scope")

	if res := anon.mcpPost(MCPPath, bearer(key)); res.status != 200 || res.header.Get("WWW-Authenticate") != "" {
		t.Fatalf("good key: %d %s", res.status, res.body)
	}
	// A disabled user's key stops at once: there is no session to outlive it.
	call[apigen.User](admin, http.MethodPatch, "/api/v1/users/"+u.Id.String(), map[string]any{"disabled": true}, 200)
	refused("disabled user", anon.mcpPost(MCPPath, bearer(key)), 401, "invalid_api_key")
}

func TestMCPOrigin(t *testing.T) {
	t.Parallel()
	h := newHarness(t, withMCP())
	admin, _ := h.setupAdmin()
	key := admin.newAPIKey("read")
	anon := h.client()
	post := func(origins ...string) int {
		header := bearer(key)
		if len(origins) > 0 {
			header["Origin"] = origins
		}
		return anon.mcpPost(MCPPath, header).status
	}
	if got := post(); got != 200 {
		t.Fatalf("no origin: %d", got)
	}
	if got := post(mcpOrigin); got != 200 {
		t.Fatalf("own origin: %d", got)
	}
	for _, origin := range []string{
		"https://evil.example.org", "null", "", "http://panelarr.example.com", "https://panelarr.example.com:8443",
		"https://panelarr.example.com.evil.example.org",
		// The request's own host proves nothing (DNS rebinding).
		h.srv.URL,
	} {
		if got := post(origin); got != http.StatusForbidden {
			t.Errorf("origin %q: %d", origin, got)
		}
	}
	if got := post(mcpOrigin, "https://evil.example.org"); got != http.StatusForbidden {
		t.Errorf("two origins: %d", got)
	}
	// Refused before the key is looked at.
	if res := anon.mcpPost(MCPPath, http.Header{"Origin": {"https://evil.example.org"}}); res.status != http.StatusForbidden {
		t.Errorf("foreign origin without a key: %d", res.status)
	}

	// Without a public URL no web origin is the server's.
	noURL := newHarness(t, func(d *Deps) { d.MCP = true })
	other, _ := noURL.setupAdmin()
	header := bearer(other.newAPIKey("read"))
	header["Origin"] = []string{noURL.srv.URL}
	if res := noURL.client().mcpPost(MCPPath, header); res.status != http.StatusForbidden {
		t.Errorf("no public URL: %d", res.status)
	}
}

func TestMCPOriginOf(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"https://Panelarr.Example.com/":    "https://panelarr.example.com",
		"https://panelarr.example.com:443": "https://panelarr.example.com",
		"http://panelarr.example.com:80/x": "http://panelarr.example.com",
		"http://[::1]:8900":                "http://[::1]:8900",
		"":                                 "",
		"panelarr.example.com":             "",
	} {
		if got := originOf(in); got != want {
			t.Errorf("originOf(%q) = %q, want %q", in, got, want)
		}
	}
}

type viewInput struct {
	Name string `json:"name"`
}

// addView is a test tool that writes through the API.
func addView(name, scope string) mcp.Tool[viewInput, map[string]any] {
	return mcp.Tool[viewInput, map[string]any]{
		Name: name, Scope: scope,
		Run: func(ctx context.Context, api *mcp.API, in viewInput) (map[string]any, error) {
			var out map[string]any
			err := api.Do(ctx, http.MethodPost, "/me/library-views", nil, map[string]any{"name": in.Name, "definition": map[string]any{}}, &out)
			return out, err
		},
	}
}

func TestMCPScopes(t *testing.T) {
	t.Parallel()
	h := newHarness(t, withMCP(), func(d *Deps) {
		d.mcpTools = []func(*mcp.Server){func(s *mcp.Server) {
			mcp.Add(s, addView("add_view", auth.ScopeWrite))
			// Declared wrongly on purpose: the API still says no.
			mcp.Add(s, addView("sneaky_add_view", auth.ScopeRead))
		}}
	})
	admin, _ := h.setupAdmin()
	user, _ := h.createUser(admin, "reader", nil)
	views := func() int {
		return len(call[apigen.LibraryViewList](user, http.MethodGet, "/api/v1/me/library-views", nil, 200).Views)
	}

	read := h.mcpConnect(t, mcpVersions[0], bearer(user.newAPIKey("read")))
	for _, name := range []string{"add_view", "sneaky_add_view"} {
		if _, msg := callTool[map[string]any](t, read, name, map[string]any{"name": name}); !strings.Contains(msg, "insufficient_scope") {
			t.Errorf("%s with a read key: %q", name, msg)
		}
	}
	if n := views(); n != 0 {
		t.Fatalf("a read key made %d views", n)
	}
	write := h.mcpConnect(t, mcpVersions[0], bearer(user.newAPIKey("read", "write")))
	if _, msg := callTool[map[string]any](t, write, "add_view", map[string]any{"name": "mine"}); msg != "" {
		t.Fatal(msg)
	}
	if n := views(); n != 1 {
		t.Fatalf("views %d", n)
	}
}

func TestMCPRateLimit(t *testing.T) {
	t.Parallel()
	f := newCatalogFixture(t, withMCP())
	key := f.user.newAPIKey("read")
	s := f.h.mcpConnect(t, mcpVersions[0], bearer(key))
	twenty := make([]string, 20)
	for i := range twenty {
		twenty[i] = "gentle"
	}
	// A call costs what it asks of the API, so a few big ones are enough.
	limited := ""
	for i := 0; i < 8 && limited == ""; i++ {
		_, limited = callTool[mcpSearch](t, s, "search_catalogue", queries(twenty...))
		if i < 4 && limited != "" {
			t.Fatalf("limited after %d calls: %s", i, limited)
		}
	}
	if !strings.Contains(limited, "rate_limited") {
		t.Fatalf("no limit: %q", limited)
	}

	// Plain requests count too, and another key of the user shares the rate.
	other := f.user.newAPIKey("read")
	anon := f.h.client()
	var res response
	for range 200 {
		if res = anon.mcpPost(MCPPath, bearer(other)); res.status != 200 {
			break
		}
	}
	if res.status != http.StatusTooManyRequests || res.problem(t).Code != "rate_limited" || res.header.Get("Retry-After") == "" {
		t.Fatalf("flood: %d %v %s", res.status, res.header, res.body)
	}
	// Another user has their own.
	if res := anon.mcpPost(MCPPath, bearer(f.admin.newAPIKey("read"))); res.status != 200 {
		t.Fatalf("admin: %d %s", res.status, res.body)
	}
}

// maxDescriptionRunes is the longest description the tools pass on.
const maxDescriptionRunes = 600

func TestMCPCleansOutsideText(t *testing.T) {
	t.Parallel()
	f := newCatalogFixture(t, withMCP())
	// Line breaks, a terminal escape, a direction override, a zero-width
	// space and invisible "tag" characters.
	dirty := "Odd\n\tTitle\x1b" + string([]rune{0x202E, 0x200B, 0xE0041, 0xE007F})
	f.fake.AddEntry(&metav1.Entry{
		Id: "e9", Title: dirty, ContentRating: metadatav1.ContentRating_CONTENT_RATING_SAFE,
		Titles:       []*metadatav1.Title{{Text: dirty + " alt", Language: "en\n"}},
		Descriptions: []*metadatav1.Description{{Language: "en", Text: dirty + strings.Repeat(" long", 400)}},
		Credits:      []*metadatav1.Credit{{Person: &metadatav1.Person{Name: dirty}, Role: metadatav1.PersonRole_PERSON_ROLE_ARTIST}},
		ExternalIds:  []*metadatav1.ExternalId{{Provider: dirty, Id: dirty}},
	})
	s := f.h.mcpConnect(t, mcpVersions[0], bearer(f.user.newAPIKey("read")))
	found, msg := callTool[mcpSearch](t, s, "search_catalogue", queries("odd"))
	if msg != "" || found.Results[0].Entries[0].Title != "Odd Title" {
		t.Fatalf("search: %s %+v", msg, found)
	}
	got, msg := callTool[mcpEntries](t, s, "get_catalogue_entries", map[string]any{"ids": []string{"e9"}})
	if msg != "" {
		t.Fatal(msg)
	}
	e := got.Entries[0]
	if e.Title != "Odd Title" || e.Titles[0].Text != "Odd Title alt" || e.Titles[0].Language != "en" || e.Authors[0].Name != "Odd Title" ||
		e.ExternalIDs[0].ID != "Odd Title" || e.ExternalIDs[0].Provider != "Odd Title" {
		t.Fatalf("cleaned: %+v", e)
	}
	if n := len([]rune(e.Description)); n > maxDescriptionRunes+1 || n < maxDescriptionRunes || !strings.HasSuffix(e.Description, "…") || strings.ContainsAny(e.Description, "\n\x1b") {
		t.Fatalf("description (%d): %q", n, e.Description)
	}
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func TestMCPLogs(t *testing.T) {
	t.Parallel()
	var logs lockedBuffer
	f := newCatalogFixture(t, withMCP(), withLog(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))))
	key := f.user.newAPIKey("read")
	header := bearer(key)
	header[RequestIDHeader] = []string{"from-the-client"}
	s := f.h.mcpConnect(t, mcpVersions[0], header)
	if _, msg := callTool[mcpSearch](t, s, "search_catalogue", queries("a-searched-title")); msg != "" {
		t.Fatal(msg)
	}
	out := logs.String()
	if strings.Contains(out, key) || strings.Contains(out, "a-searched-title") {
		t.Fatalf("the key or the query is logged:\n%s", out)
	}
	for _, want := range []string{
		`"msg":"mcp tool call","component":"audit","tool":"search_catalogue"`,
		`"route":"/api/v1/catalog/search"`, `"route":"/mcp"`, `"request_id":"from-the-client"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %s in:\n%s", want, out)
		}
	}
}

// A call the SDK refuses before the tool runs is audited like any other,
// with nothing of what was sent.
func TestMCPRefusedCallIsAudited(t *testing.T) {
	t.Parallel()
	var logs lockedBuffer
	f := newCatalogFixture(t, withMCP(), withLog(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))))
	key := f.user.newAPIKey("read")
	id := call[apigen.ApiKeyList](f.user, http.MethodGet, "/api/v1/me/api-keys", nil, 200).ApiKeys[0].Id.String()
	s := f.h.mcpConnect(t, mcpVersions[0], bearer(key))
	audited := func() []string {
		var lines []string
		for _, line := range strings.Split(logs.String(), "\n") {
			if strings.Contains(line, `"msg":"mcp tool call"`) {
				lines = append(lines, line)
			}
		}
		return lines
	}

	for i, tc := range []struct {
		tool, logged string
		args         map[string]any
	}{
		{"search_catalogue", "search_catalogue", map[string]any{"queries": "secret-text"}},
		{"search_catalogue", "search_catalogue", map[string]any{"queries": []any{}, "secret-text": 1}},
		{"get_catalogue_entries", "get_catalogue_entries", map[string]any{"ids": []string{"../secret-text"}}},
		{"secret-text", "unknown", nil},
	} {
		res, err := s.CallTool(t.Context(), &sdk.CallToolParams{Name: tc.tool, Arguments: tc.args})
		if err == nil && !res.IsError {
			t.Fatalf("%d: not refused", i)
		}
		lines := audited()
		if len(lines) != i+1 {
			t.Fatalf("%d: %d audit lines:\n%s", i, len(lines), logs.String())
		}
		for _, want := range []string{`"tool":"` + tc.logged + `"`, `"api_key":"` + id + `"`, `"ok":false`} {
			if !strings.Contains(lines[i], want) {
				t.Errorf("%d: no %s in %s", i, want, lines[i])
			}
		}
	}
	// Params the SDK can't read reach no middleware; the call is audited
	// all the same.
	before := len(audited())
	f.h.client().doWith(http.MethodPost, MCPPath, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":"secret-text"}`, http.Header{
		"Authorization": {"Bearer " + key}, "Accept": {"application/json, text/event-stream"}, "Content-Type": {"application/json"},
		"Mcp-Protocol-Version": {"2025-11-25"},
	})
	lines := audited()
	if len(lines) != before+1 || !strings.Contains(lines[before], `"tool":"unknown"`) || !strings.Contains(lines[before], `"ok":false`) ||
		!strings.Contains(lines[before], `"api_key":"`+id+`"`) {
		t.Fatalf("malformed params: %d new audit lines:\n%s", len(lines)-before, logs.String())
	}
	if strings.Contains(logs.String(), "secret-text") {
		t.Fatalf("what was sent is logged:\n%s", logs.String())
	}
}
