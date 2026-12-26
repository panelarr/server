// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"bufio"
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/panelarr/source-api/sdk/plugin"

	"github.com/panelarr/server/internal/api/apigen"
	"github.com/panelarr/server/internal/downloads"
	"github.com/panelarr/server/internal/importer/mihonbackup/backuptest"
	"github.com/panelarr/server/internal/library"
	"github.com/panelarr/server/internal/plugins"
	"github.com/panelarr/server/internal/queue"
)

// leaky is what a plugin might say: an internal address with credentials and
// no scheme.
const leaky = "can't reach user:pass@example.com:8080/path now"

const cleaned = "can't reach (credentials) now"

func TestSafeMessage(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		leaky:                                  cleaned,
		"proxy=user:p@ss/word@10.0.0.1 failed": "proxy=(credentials) failed",
		"token:@example.com refused":           "(credentials) refused",
		"(user:pass@[::1]:80) refused":         "((credentials)) refused",
		"see https://user:pass@example.com/x":  "see (URL)",
		"write to alice@example.com":           "write to alice@example.com",
		"mailto:alice@example.com":             "mailto:alice@example.com",
		"failed at 10:30@example.com":          "failed at 10:30@example.com",
		"failed at 10:30:05@worker":            "failed at 10:30:05@worker",
		"at 10:30@… again":                     "at 10:30@… again",
		"HTTP 403: blocked,\n  see the source": "HTTP 403: blocked, see the source",
		"package name@1.2.3: not found":        "package name@1.2.3: not found",
		// Long ones keep the cause at their end.
		strings.Repeat("a", 400) + " the cause": strings.Repeat("a", 100) + "…" + strings.Repeat("a", 190) + " the cause",
		// Cleaned before it is cut: here the cut would split the password.
		strings.Repeat("a ", 40) + "user:" + strings.Repeat("p", 60) + "@example.com " + strings.Repeat("b ", 150): strings.Repeat("a ", 40) + "(credentials)" + " " + strings.Repeat("b ", 3) + "…" + strings.Repeat(" b", 100),
	} {
		if got := safeMessage(in); got != want {
			t.Errorf("safeMessage(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTaskAndHealthText(t *testing.T) {
	t.Parallel()
	raw := "page 2: " + plugin.ErrSourceDown("%s", leaky).Error()
	for in, want := range map[string]string{
		raw:                  "the source is unreachable or failing",
		"dial tcp: " + leaky: "the task failed",
		"cancelled":          "cancelled",
		"interrupted":        "interrupted",
		"":                   "",
	} {
		if got := taskError(false, in); got != want {
			t.Errorf("taskError(%q) = %q, want %q", in, got, want)
		}
	}
	if got := taskError(true, raw); got != "page 2: unavailable (SOURCE_DOWN): "+cleaned {
		t.Errorf("admin %q", got)
	}
	for _, c := range []struct {
		admin               bool
		reason, msg         string
		wantReason, wantMsg string
	}{
		{true, "NEEDS_WEBVIEW", leaky, "NEEDS_WEBVIEW", cleaned},
		{false, "NEEDS_WEBVIEW", leaky, "NEEDS_WEBVIEW", "the source needs the browser service"},
		{false, leaky, leaky, "", generalSourceFailure},
		{false, "SOURCE_DOWN", "", "SOURCE_DOWN", ""},
	} {
		if r, m := healthText(c.admin, c.reason, c.msg); r != c.wantReason || m != c.wantMsg {
			t.Errorf("healthText(%v, %q, %q) = %q, %q", c.admin, c.reason, c.msg, r, m)
		}
	}
}

// The server's own reasons are for everyone, only as whole sentences.
func TestTaskReasonsByRole(t *testing.T) {
	t.Parallel()
	for _, reason := range []string{
		queue.ReasonChapterUnlisted, queue.ReasonCopyGone, queue.ReasonNoPages, queue.ReasonSourceGone, queue.ReasonImportStopped,
		queue.ReasonCancelled, queue.ReasonInterrupted, queue.ReasonChaptersWaiting,
	} {
		if got := taskError(false, reason); got != reason {
			t.Errorf("taskError(%q) = %q", reason, got)
		}
		for _, added := range []string{"page 1: " + reason, reason + ": " + leaky} {
			if got := taskError(false, added); got != "the task failed" {
				t.Errorf("taskError(%q) = %q", added, got)
			}
		}
	}
	noReason := func(code plugin.Code) string { return plugin.Errorf(code, "%s", leaky).Error() }
	for in, want := range map[string]string{
		noReason(plugin.CodeNotFound):                     generalByCode[plugin.CodeNotFound],
		"page 3: " + noReason(plugin.CodeInvalidArgument): generalByCode[plugin.CodeInvalidArgument],
		noReason(plugin.CodeInternal):                     generalSourceFailure,
		"unavailable (SOMETHING_NEW): " + leaky:           generalSourceFailure,
		"error: " + leaky:                                 "the task failed",
	} {
		if got := taskError(false, in); got != want {
			t.Errorf("taskError(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPluginRefusalsAreCleaned(t *testing.T) {
	t.Parallel()
	const raw, want = "can't use https://example.com/a?b or /c?token=abc123", "can't use (URL) or /c?token=(hidden)"
	ctx := context.Background()
	for code, err := range map[string]error{
		"package_rejected":   packageError(ctx, plugin.ErrInvalidArgument("%s", raw)),
		"not_installed":      packageError(ctx, plugin.Errorf(plugin.CodeFailedPrecondition, "%s", raw)),
		"plugin_unreachable": pluginError(ctx, &plugins.UnreachableError{Reason: raw}),
	} {
		var p *Problem
		if !errors.As(err, &p) || p.Code != code || p.Detail != want {
			t.Errorf("%s: %+v", code, err)
		}
	}
}

// An import's message may be any error, such as the metadata service's.
func TestImportMessageByRole(t *testing.T) {
	t.Parallel()
	f := newImportFixture(t, false)
	backup := backuptest.Backup{Series: []backuptest.Series{{SourceID: 1001, URL: "/series/1", Title: "Salt and Iron"}}}
	set := func(c *client, sql string, args ...any) string {
		t.Helper()
		imp := waitImport(t, c, c.uploadImport(backup.File(), 202).Id)
		if _, err := f.h.st.Pool.Exec(context.Background(), sql, append(args, imp.Id)...); err != nil {
			t.Fatal(err)
		}
		return imp.Id.String()
	}
	const failed = "UPDATE imports SET state = 'failed', message = $1 WHERE id = $2"
	const raw = "meta: search: unavailable: Post http://meta.example.com:8080/search?api_key=abc123: refused"
	for c, want := range map[*client]string{
		f.user:  "the import failed",
		f.admin: "meta: search: unavailable: Post (URL) refused",
	} {
		id := set(c, failed, raw)
		if got := call[apigen.Import](c, http.MethodGet, "/api/v1/me/imports/"+id, nil, 200); deref(got.Message) != want {
			t.Errorf("message %q, want %q", deref(got.Message), want)
		}
		if got := call[apigen.ImportList](c, http.MethodGet, "/api/v1/me/imports", nil, 200); deref(got.Imports[0].Message) != want {
			t.Errorf("listed %q, want %q", deref(got.Imports[0].Message), want)
		}
	}
	// The server's own sentence, for an import whose task is gone.
	other, _ := f.h.createUser(f.admin, "other", nil)
	id := set(other, "UPDATE imports SET state = 'previewing', task_id = NULL WHERE id = $1")
	if got := call[apigen.Import](other, http.MethodGet, "/api/v1/me/imports/"+id, nil, 200); deref(got.Message) != queue.ReasonImportStopped {
		t.Errorf("stopped %q", deref(got.Message))
	}
}

func TestMatchAndHealthMessagesByRole(t *testing.T) {
	t.Parallel()
	f, broken := newBrokenFixture(t)
	broken.set("search", plugin.ErrUnsupported("%s", leaky))
	entry := call[apigen.LibraryEntry](f.user, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "e1"}, 201)
	id := entry.Work.Id.String()
	call[apigen.LibraryEntry](f.admin, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "e1"}, 201)
	w := waitWorkMatched(t, f.user, id)
	settledTasks(t, f.h, library.KindMatchSource, len(w.Sources))
	if _, err := f.h.st.Pool.Exec(context.Background(),
		"UPDATE sources SET health = 'failing', health_reason = 'SOURCE_DOWN', health_message = $1", leaky); err != nil {
		t.Fatal(err)
	}
	for c, want := range map[*client][2]string{
		f.admin: {"UNSUPPORTED: " + cleaned, cleaned},
		f.user:  {"the source doesn't support this", "the source is unreachable or failing"},
	} {
		w := call[apigen.Work](c, http.MethodGet, "/api/v1/works/"+id, nil, 200)
		for _, s := range w.Sources {
			if s.Status != apigen.WorkSourceStateStatusFailed || deref(s.Message) != want[0] || deref(s.Source.Health.Message) != want[1] {
				t.Errorf("source %s: %s %q, health %q, want %q", s.Source.Id, s.Status, deref(s.Message), deref(s.Source.Health.Message), want)
			}
		}
	}
}

func TestSourceProblemsByRole(t *testing.T) {
	t.Parallel()
	f, broken := newBrokenFixture(t)
	entry := call[apigen.LibraryEntry](f.user, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "e1"}, 201)
	id := entry.Work.Id.String()
	source := waitWorkMatched(t, f.user, id).Sources[0].Source.Id
	matcher, _ := f.h.createUser(f.admin, "matcher", map[string]any{"may_manage_matches": true})
	call[apigen.LibraryEntry](matcher, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "e1"}, 201)

	noReason := plugin.ErrNotFound("%s", leaky)
	noReason.Reason = ""
	for _, c := range []struct {
		err          error
		status       int
		code         string
		admin, other string
	}{
		{plugin.ErrSourceDown("%s", leaky), 502, "source_failed", "SOURCE_DOWN: " + cleaned, "the source is unreachable or failing"},
		{plugin.Errorf(plugin.CodeInternal, "%s", leaky), 502, "source_failed", cleaned, "the source request failed"},
		{plugin.ErrInvalidArgument("%s", leaky), 400, CodeInvalidRequest, cleaned,
			"the source didn't accept the request; check the series address or key, or the search words"},
		{plugin.ErrNotFound("%s", leaky), 404, CodeNotFound, cleaned, "the source doesn't have this series, chapter or page"},
		{noReason, 404, CodeNotFound, cleaned, "the source doesn't have this series, chapter or page"},
	} {
		broken.set("popular", c.err)
		broken.set("search", c.err)
		p := f.admin.expectProblem(http.MethodGet, "/api/v1/sources/"+source+"/popular", nil, c.status, c.code)
		if deref(p.Detail) != c.admin {
			t.Errorf("%v: admin %q", c.err, deref(p.Detail))
		}
		p = matcher.expectProblem(http.MethodPost, "/api/v1/works/"+id+"/sources/"+source+"/search", map[string]string{"query": "lantern"}, c.status, c.code)
		if deref(p.Detail) != c.other {
			t.Errorf("%v: user %q", c.err, deref(p.Detail))
		}
	}
}

// taskEvents reads c's event stream and returns, once ready is called, the
// data of the next event of a failed task.
func taskEvents(t *testing.T, c *client) (next func() string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, c.h.srv.URL+"/api/v1/events", nil)
	res, err := c.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = res.Body.Close() })
	sc := bufio.NewScanner(res.Body)
	// The first line is sent once the subscription is in place.
	if !sc.Scan() {
		t.Fatal("no ready event", sc.Err())
	}
	return func() string {
		t.Helper()
		for sc.Scan() {
			data, ok := strings.CutPrefix(sc.Text(), "data: ")
			if ok && strings.Contains(data, `"last_error"`) {
				return data
			}
		}
		t.Fatal("no failed task event", sc.Err())
		return ""
	}
}

func TestTaskErrorsByRole(t *testing.T) {
	t.Parallel()
	f, broken := newBrokenFixture(t)
	entry := call[apigen.LibraryEntry](f.user, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "e1"}, 201)
	id := entry.Work.Id.String()
	waitChapters(t, f.user, id, func(cs []apigen.UnifiedChapter) bool { return len(cs) == 3 })
	downloader, _ := f.h.createUser(f.admin, "downloader", map[string]any{"may_download": true})
	call[apigen.LibraryEntry](downloader, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "e1"}, 201)

	// Both watch the same task.
	adminEvent, userEvent := taskEvents(t, f.admin), taskEvents(t, downloader)
	broken.set("pages", plugin.ErrUnsupported("%s", leaky))
	chs := call[apigen.ChapterList](downloader, http.MethodGet, "/api/v1/works/"+id+"/chapters", nil, 200)
	call[apigen.DownloadsQueued](downloader, http.MethodPost, "/api/v1/works/"+id+"/downloads", map[string]any{"chapter_ids": []string{chs.Chapters[0].Id.String()}}, 202)
	task := settledTasks(t, f.h, downloads.KindDownload, 1)[0]
	if task.State != queue.StateFailed {
		t.Fatalf("download %s %q", task.State, task.LastError)
	}

	const general = "the source doesn't support this"
	full := "unimplemented (UNSUPPORTED): " + cleaned
	if got := adminEvent(); !strings.Contains(got, full) || strings.Contains(got, "user:pass") {
		t.Errorf("admin event %s", got)
	}
	if got := userEvent(); !strings.Contains(got, general) || strings.Contains(got, "example.com") {
		t.Errorf("user event %s", got)
	}
	list := call[apigen.DownloadPage](downloader, http.MethodGet, "/api/v1/downloads", nil, 200)
	if len(list.Items) != 1 || deref(list.Items[0].Task.LastError) != general {
		t.Errorf("user downloads %+v", list.Items)
	}
	list = call[apigen.DownloadPage](f.admin, http.MethodGet, "/api/v1/downloads?all=true", nil, 200)
	if len(list.Items) != 1 || deref(list.Items[0].Task.LastError) != full {
		t.Errorf("admin downloads %+v", list.Items)
	}
	if got := call[apigen.Task](f.admin, http.MethodGet, "/api/v1/tasks/"+task.ID.String(), nil, 200); deref(got.LastError) != full {
		t.Errorf("admin task %q", deref(got.LastError))
	}
}
