// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/panelarr/source-api/sdk/plugin"

	"github.com/panelarr/server/internal/api/apigen"
	"github.com/panelarr/server/internal/chapters"
	"github.com/panelarr/server/internal/plugins"
	"github.com/panelarr/server/internal/queue"
)

// TestUpdateErrorCode covers every class of a line's error, written as the
// queue stores it.
func TestUpdateErrorCode(t *testing.T) {
	t.Parallel()
	const at = "dial tcp 10.0.0.5:8080: "
	for _, c := range []struct {
		skipped bool
		stored  string
		want    string
	}{
		{false, plugin.ErrRateLimited(time.Minute, at).Error(), "rate_limited"},
		{false, plugin.Errorf(plugin.CodeResourceExhausted, at).Error(), "rate_limited"},
		{false, plugin.ErrSourceDown(at).Error(), "unreachable"},
		{false, plugin.Errorf(plugin.CodeUnavailable, at).Error(), "unreachable"},
		{false, "deadline_exceeded: context deadline exceeded", "unreachable"},
		{false, plugin.ErrChallenge(at).Error(), "challenge"},
		{false, plugin.ErrLoginRequired(at).Error(), "refused"},
		{false, plugin.Errorf(plugin.CodePermissionDenied, at).Error(), "refused"},
		{false, plugin.Errorf(plugin.CodeUnauthenticated, at).Error(), "refused"},
		{false, plugin.ErrNotFound(at).Error(), "gone"},
		{false, plugin.Errorf(plugin.CodeNotFound, at).Error(), "gone"},
		{false, plugin.ErrUnsupported(at).Error(), "unsupported"},
		{false, plugin.Errorf(plugin.CodeUnimplemented, at).Error(), "unsupported"},
		{false, plugins.ErrUnsupported.Error(), "unsupported"},
		{false, plugins.ErrDisabled.Error(), "source_off"},
		{true, "source unavailable", "source_off"},
		{true, "not attached", "not_attached"},
		// Nothing says what to do about these.
		{false, plugin.Errorf(plugin.CodeInternal, at).Error(), "other"},
		{false, plugin.ErrInvalidArgument(at).Error(), "other"},
		{false, queue.ReasonInterrupted, "other"},
		{false, queue.ReasonGaveUp, "other"},
		{true, "something new", "other"},
		// What a message says, or a wrapped error, doesn't count.
		{false, plugin.Errorf(plugin.CodeInternal, "said not_found (RATE_LIMITED): no").Error(), "other"},
		{false, fmt.Errorf("store the chapters: %w", plugin.ErrSourceDown(at)).Error(), "other"},
		{false, errors.New("source unavailable").Error(), "other"},
		{false, "", ""},
		{true, "", ""},
	} {
		if got := updateErrorCode(c.skipped, c.stored); got != c.want {
			t.Errorf("updateErrorCode(%v, %q) = %q, want %q", c.skipped, c.stored, got, c.want)
		}
	}
}

// TestUpdateRunLinesSayWhy runs checks that fail and that are skipped: each
// line has a code, which an admin and the person whose update it is both get.
func TestUpdateRunLinesSayWhy(t *testing.T) {
	t.Parallel()
	f, broken := newBrokenFixture(t)
	user, admin := f.user, f.admin
	id := call[apigen.LibraryEntry](user, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "e1"}, 201).Work.Id.String()
	waitChapters(t, user, id, func(cs []apigen.UnifiedChapter) bool { return len(cs) == 3 })
	waitQuiet(t, f.h)

	lines := func(c *client, path string) []apigen.UpdateRunItem {
		t.Helper()
		l := call[apigen.UpdateRunItemList](c, http.MethodGet, path, nil, 200)
		if len(l.Items) != 2 {
			t.Fatalf("items %+v", l.Items)
		}
		return l.Items
	}
	broken.set("chapters", plugin.ErrNotFound("no series at http://10.0.0.5/x"))
	mine := call[apigen.RefreshQueued](user, http.MethodPost, "/api/v1/me/updates/refresh", nil, 202)
	waitRun(t, user, *mine.RunId)
	for _, it := range lines(user, "/api/v1/updates/runs/"+mine.RunId.String()+"/items") {
		if it.State != apigen.UpdateRunItemStateFailed || deref(it.ErrorCode) != "gone" || deref(it.Error) != "the source doesn't have it" {
			t.Errorf("a reader's line %s %q %q", it.State, deref(it.ErrorCode), deref(it.Error))
		}
	}
	all := call[apigen.UpdateRun](admin, http.MethodPost, "/api/v1/updates/runs", nil, 202)
	exec(t, f.h, `UPDATE tasks SET run_after = now() WHERE state = 'queued'`)
	waitRun(t, admin, all.Id)
	for _, it := range lines(admin, "/api/v1/updates/runs/"+all.Id.String()+"/items") {
		if it.State != apigen.UpdateRunItemStateFailed || deref(it.ErrorCode) != "gone" || deref(it.Error) == "" {
			t.Errorf("an admin's line %s %q %q", it.State, deref(it.ErrorCode), deref(it.Error))
		}
	}

	// A source turned off between the start and the check.
	broken.set("chapters", nil)
	hold(t, f.h, true, chapters.KindUpdateSeries)
	off := call[apigen.RefreshQueued](user, http.MethodPost, "/api/v1/me/updates/refresh", nil, 202)
	exec(t, f.h, `UPDATE sources SET enabled = false`)
	hold(t, f.h, false, chapters.KindUpdateSeries)
	waitRun(t, user, *off.RunId)
	for _, it := range lines(user, "/api/v1/updates/runs/"+off.RunId.String()+"/items") {
		if it.State != apigen.UpdateRunItemStateSkipped || deref(it.ErrorCode) != "source_off" || deref(it.Error) != "source unavailable" {
			t.Errorf("a skipped line %s %q %q", it.State, deref(it.ErrorCode), deref(it.Error))
		}
	}
}
