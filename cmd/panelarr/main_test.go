// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/panelarr/server/internal/config"
	"github.com/panelarr/server/internal/importer"
	"github.com/panelarr/server/internal/store"
	"github.com/panelarr/server/internal/store/storetest"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestUsage(t *testing.T) {
	for _, args := range [][]string{nil, {"bogus"}, {"migrate", "sideways"}} {
		if err := run(context.Background(), args, io.Discard, io.Discard, env(nil)); !errors.Is(err, errUsage) {
			t.Fatalf("%v: %v", args, err)
		}
	}
}

func TestServeNeedsDatabase(t *testing.T) {
	err := run(context.Background(), []string{"serve"}, io.Discard, io.Discard, env(map[string]string{config.EnvConfigDir: t.TempDir()}))
	if err == nil || !strings.Contains(err.Error(), config.EnvDatabaseURL) {
		t.Fatalf("got %v", err)
	}
}

func get(t *testing.T, url string) (int, string) {
	t.Helper()
	res, err := http.Get(url) //nolint:noctx // test helper
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func TestServeEndToEnd(t *testing.T) {
	dir := t.TempDir()
	e := env(map[string]string{
		config.EnvDatabaseURL:    storetest.URL(t),
		config.EnvConfigDir:      dir + "/config",
		config.EnvDataDir:        dir + "/data",
		config.EnvMetricsEnabled: "true",
		config.EnvMetricsListen:  "127.0.0.1:0",
	})

	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan []string, 1)
	done := make(chan error, 1)
	var logs bytes.Buffer
	go func() { done <- serve(ctx, []string{"--listen", "127.0.0.1:0"}, &logs, io.Discard, e, ready) }()

	var addr, metricsAddr string
	select {
	case addrs := <-ready:
		addr, metricsAddr = addrs[0], addrs[1]
	case err := <-done:
		t.Fatalf("serve stopped: %v\n%s", err, logs.String())
	case <-time.After(60 * time.Second):
		t.Fatal("serve did not start")
	}
	base := "http://" + addr

	if code, _ := get(t, base+"/healthz"); code != 200 {
		t.Fatalf("healthz %d", code)
	}
	if code, body := get(t, base+"/readyz"); code != 200 || !strings.Contains(body, `"database":{"status":"ok"}`) {
		t.Fatalf("readyz %d %s", code, body)
	}
	if code, body := get(t, base+"/api/v1/system/info"); code != 200 || !strings.Contains(body, `"name":"panelarr"`) {
		t.Fatalf("system info %d %s", code, body)
	}
	if code, body := get(t, "http://"+metricsAddr+"/metrics"); code != 200 || !strings.Contains(body, "panelarr_http_requests_total") {
		t.Fatalf("metrics %d", code)
	}
	if code, _ := get(t, base+"/metrics"); code == 200 {
		t.Fatal("metrics are open on the API port")
	}
	// The web app answers every other path; the API keeps its own 404s.
	if code, body := get(t, base+"/library/anything"); code != 200 || !strings.Contains(body, "<title>Panelarr</title>") {
		t.Fatalf("web app %d %s", code, body)
	}
	if code, body := get(t, base+"/api/v1/nope"); code != 404 || !strings.Contains(body, `"code":"not_found"`) {
		t.Fatalf("api 404 %d %s", code, body)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("serve: %v", err)
	}
	if !strings.Contains(logs.String(), `"service":"server"`) || !strings.Contains(logs.String(), `"msg":"migration applied"`) {
		t.Fatalf("logs:\n%s", logs.String())
	}

	// The database is migrated now; migrate reports it and can roll back.
	var out bytes.Buffer
	if err := run(context.Background(), []string{"migrate", "status"}, &out, io.Discard, e); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "applied") || strings.Contains(out.String(), "pending") {
		t.Fatalf("status:\n%s", out.String())
	}
	out.Reset()
	if err := run(context.Background(), []string{"migrate", "up"}, &out, io.Discard, e); err != nil || !strings.Contains(out.String(), "up to date") {
		t.Fatalf("up: %v %s", err, out.String())
	}
	out.Reset()
	if err := run(context.Background(), []string{"migrate", "down"}, &out, io.Discard, e); err != nil || !strings.Contains(out.String(), "rolled back") {
		t.Fatalf("down: %v %s", err, out.String())
	}
}

// startOnce runs the server until it listens, stops it and returns its log.
func startOnce(t *testing.T, vars map[string]string) string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan []string, 1)
	done := make(chan error, 1)
	var logs bytes.Buffer
	go func() { done <- serve(ctx, []string{"--listen", "127.0.0.1:0"}, &logs, io.Discard, env(vars), ready) }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("serve stopped: %v\n%s", err, logs.String())
	case <-time.After(60 * time.Second):
		t.Fatal("serve did not start")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("serve: %v", err)
	}
	return logs.String()
}

func TestServeLogsSetupCode(t *testing.T) {
	dir := t.TempDir()
	vars := map[string]string{
		config.EnvDatabaseURL: storetest.URL(t),
		config.EnvConfigDir:   dir + "/config",
		config.EnvDataDir:     dir + "/data",
		// The code shows at every log level.
		config.EnvLogLevel: "error",
	}
	line := regexp.MustCompile(`first-run setup code: ([A-Z0-9]{4}(-[A-Z0-9]{4}){3}) \(open Panelarr in your browser`)
	first := line.FindAllStringSubmatch(startOnce(t, vars), -1)
	second := line.FindAllStringSubmatch(startOnce(t, vars), -1)
	if len(first) != 1 || len(second) != 1 || first[0][1] == second[0][1] {
		t.Fatalf("one new code per start: %v %v", first, second)
	}

	vars[config.EnvSetupCode] = "Chosen-Code-1234-5678"
	vars[config.EnvBaseURL] = "https://panelarr.example.com"
	logs := startOnce(t, vars)
	if !strings.Contains(logs, "first-run setup code is set by PANELARR_SETUP_CODE (open https://panelarr.example.com in your browser") ||
		strings.Contains(strings.ToLower(logs), "chosen") {
		t.Fatalf("chosen code:\n%s", logs)
	}

	vars[config.EnvSetupCode] = "Too-Short-Code-1"
	err := run(context.Background(), []string{"serve", "--listen", "127.0.0.1:0"}, io.Discard, io.Discard, env(vars))
	if err == nil || !strings.Contains(err.Error(), config.EnvSetupCode) ||
		!strings.Contains(err.Error(), "at least 16 characters") || strings.Contains(err.Error(), "Too-Short") {
		t.Fatalf("short code: %v", err)
	}
}

// TestServeResumesImports: a start picks up what imports were left with when
// the server stopped: series that wait for chapters without a look, and
// choices that were recorded and not applied are asked for again.
func TestServeResumesImports(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	vars := map[string]string{
		config.EnvDatabaseURL: storetest.URL(t),
		config.EnvConfigDir:   dir + "/config",
		config.EnvDataDir:     dir + "/data",
	}
	if err := run(ctx, []string{"migrate", "up"}, io.Discard, io.Discard, env(vars)); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, vars[config.EnvDatabaseURL])
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	db := st.Pool
	var waiting string
	err = db.QueryRow(ctx, `WITH u AS (
			INSERT INTO users (username, password_hash, role) VALUES ('alice', 'x', 'user') RETURNING id
		), w AS (
			INSERT INTO works (meta_entry_id, title, sort_title) VALUES ('e0', 'A Work', 'a work') RETURNING id
		), i AS (
			INSERT INTO imports (user_id, format, file_sha256, state)
			SELECT u.id, 'mihon_backup', 'waiting', 'done' FROM u RETURNING id
		), items AS (
			INSERT INTO import_items (import_id, idx, title, source_compat_id, series_key, chapters, outcome, result, work_id, pending, pending_chapters)
			SELECT i.id, 0, 'A Work', 'mihon:1', '/a', '[]', 'ready', 'applied', w.id, 1, '[{"number":1}]'::jsonb
			FROM i, w
		), chosen AS (
			INSERT INTO import_items (import_id, idx, title, source_compat_id, series_key, chapters, outcome, work_id, chosen_at)
			SELECT i.id, 1, 'A Work', 'mihon:1', '/b', '[]', 'ready', w.id, now() FROM i, w
		)
		SELECT id::text FROM i`).Scan(&waiting)
	if err != nil {
		t.Fatal(err)
	}

	startOnce(t, vars)

	var n int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM tasks WHERE kind = $1 AND payload ->> 'import_id' = $2`, importer.KindPending, waiting).Scan(&n); err != nil || n != 1 {
		t.Errorf("%d %s tasks (%v)", n, importer.KindPending, err)
	}
	var result string
	var marked bool
	if err := db.QueryRow(ctx, `SELECT result, chosen_at IS NOT NULL FROM import_items WHERE import_id = $1 AND idx = 1`, waiting).Scan(&result, &marked); err != nil || result != importer.ResultSkipped || marked {
		t.Errorf("chosen series: result %q, marked %v (%v)", result, marked, err)
	}
}

func TestHealthcheck(t *testing.T) {
	srv := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			w.WriteHeader(http.StatusNotFound)
		}
	}), ReadHeaderTimeout: time.Second}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	_, port, _ := net.SplitHostPort(ln.Addr().String())
	if code := runHealthcheck(nil, io.Discard, env(map[string]string{config.EnvListen: ":" + port})); code != 0 {
		t.Fatalf("healthy server: exit %d", code)
	}
	if code := runHealthcheck([]string{"--url", "http://" + ln.Addr().String() + "/nope"}, io.Discard, env(nil)); code != 1 {
		t.Fatalf("404: exit %d", code)
	}
}
