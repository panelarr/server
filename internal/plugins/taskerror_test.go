// SPDX-License-Identifier: GPL-3.0-or-later

package plugins

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/panelarr/source-api/sdk/plugin"

	"github.com/panelarr/server/internal/queue"
)

func TestAnswerOf(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		err  error
		want queue.Answer
	}{
		"answered":           {nil, queue.Answered},
		"not found":          {plugin.ErrNotFound("x"), queue.AboutOne},
		"not found, no more": {fmt.Errorf("page 1: %w", plugin.Errorf(plugin.CodeNotFound, "x")), queue.AboutOne},
		"source down":        {plugin.ErrSourceDown("x"), queue.NoAnswer},
		"no browser service": {plugin.ErrUnsupported("x"), queue.NoAnswer},
		"unreadable":         {plugin.Errorf(plugin.CodeFailedPrecondition, "x"), queue.NoAnswer},
		"rate limited":       {plugin.ErrRateLimited(time.Minute, "x"), queue.NoAnswer},
		"timeout":            {context.DeadlineExceeded, queue.NoAnswer},
		"plugin not ready":   {errRestarting, queue.NoAnswer},
		"source gone":        {ErrNotFound, queue.AskedNothing},
		"plugin turned off":  {ErrDisabled, queue.AskedNothing},
		"capability missing": {ErrUnsupported, queue.AskedNothing},
		"cut off":            {context.Canceled, queue.AskedNothing},
	} {
		if got := AnswerOf(c.err); got != c.want {
			t.Errorf("%s: %d, want %d", name, got, c.want)
		}
	}
}

func TestTaskError(t *testing.T) {
	t.Parallel()
	const temporary, permanent, later = "temporary", "permanent", "later"
	noReason := func(c plugin.Code) error { return plugin.Errorf(c, "x") }
	webView := plugin.ErrSourceDown("the browser service is unreachable")
	webView.Metadata = map[string]string{"detail": "WEBVIEW_UNAVAILABLE"}
	refused := plugin.ErrLoginRequired("the source refused the request (HTTP 403)")
	refused.Code = plugin.CodePermissionDenied
	for name, c := range map[string]struct {
		err  error
		want string
	}{
		"not found":           {plugin.ErrNotFound("x"), permanent},
		"unsupported":         {plugin.ErrUnsupported("x"), permanent},
		"unimplemented":       {noReason(plugin.CodeUnimplemented), permanent},
		"login required":      {plugin.ErrLoginRequired("x"), temporary},
		"refused":             {refused, temporary},
		"bad request":         {noReason(plugin.CodeInvalidArgument), temporary},
		"permission denied":   {noReason(plugin.CodePermissionDenied), permanent},
		"broken store":        {plugin.ErrStoreInvalid("x"), permanent},
		"rejected key":        {noReason(plugin.CodeUnauthenticated), permanent},
		"source gone":         {ErrNotFound, permanent},
		"capability missing":  {ErrUnsupported, permanent},
		"wrapped":             {fmt.Errorf("page 1: %w", plugin.ErrUnsupported("x")), permanent},
		"source down":         {plugin.ErrSourceDown("x"), temporary},
		"browser unavailable": {webView, temporary},
		"challenge":           {plugin.ErrChallenge("x"), temporary},
		"store unreachable":   {plugin.ErrStoreFetchFailed("x"), temporary},
		"unavailable":         {noReason(plugin.CodeUnavailable), temporary},
		"internal":            {noReason(plugin.CodeInternal), temporary},
		"timeout":             {context.DeadlineExceeded, temporary},
		"database":            {errors.New("x"), temporary},
		"rate limited":        {plugin.ErrRateLimited(time.Minute, "x"), later},
		"exhausted":           {noReason(plugin.CodeResourceExhausted), later},
	} {
		got := TaskError(c.err)
		var after *queue.RetryAfterError
		kind := permanent
		switch {
		case errors.As(got, &after):
			kind = later
		case got == c.err: //nolint:errorlint // unchanged means retried
			kind = temporary
		}
		if kind != c.want {
			t.Errorf("%s: %s, want %s", name, kind, c.want)
		}
		if !errors.Is(got, c.err) || got.Error() != c.err.Error() {
			t.Errorf("%s: the error changed: %v", name, got)
		}
	}
	bad := noReason(plugin.CodeInvalidArgument)
	if TaskError(bad, plugin.CodeInvalidArgument) == bad { //nolint:errorlint // unchanged means retried
		t.Fatal("a code the caller names is definite")
	}
	var after *queue.RetryAfterError
	if !errors.As(TaskError(plugin.ErrRateLimited(time.Minute, "x")), &after) || after.After != time.Minute {
		t.Fatalf("retry hint %+v", after)
	}
}
