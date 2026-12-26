// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"regexp"
	"strings"

	"github.com/panelarr/source-api/sdk/plugin"

	"github.com/panelarr/server/internal/auth"
	"github.com/panelarr/server/internal/queue"
)

// What a plugin or a source says about a failure is for admins: it can name
// internal addresses or carry secrets, even once cleaned. Everyone else gets
// a general sentence picked by the failure's reason. Messages are stored as
// they came, and this is decided when they are written for a caller.

// reasonNeedsWebView is a source health reason with no error reason of its
// own.
const reasonNeedsWebView plugin.Reason = "NEEDS_WEBVIEW"

var generalMessages = map[plugin.Reason]string{
	plugin.ReasonChallenge:        "an anti-bot check blocked the source",
	plugin.ReasonRateLimited:      "the source is rate limiting; try again later",
	plugin.ReasonSourceDown:       "the source is unreachable or failing",
	plugin.ReasonNotFound:         "the source doesn't have it",
	plugin.ReasonLoginRequired:    "the source refused the request or wants a login",
	plugin.ReasonUnsupported:      "the source doesn't support this",
	plugin.ReasonStoreFetchFailed: "a package store couldn't be fetched",
	plugin.ReasonStoreInvalid:     "a package store can't be used",
	reasonNeedsWebView:            "the source needs the browser service",
}

// generalSourceFailure is said when the reason isn't known.
const generalSourceFailure = "the source request failed"

func generalMessage(reason plugin.Reason) string {
	if msg, ok := generalMessages[reason]; ok {
		return msg
	}
	return generalSourceFailure
}

func isAdmin(ctx context.Context) bool { return auth.FromContext(ctx).IsAdmin() }

// What a caller's own request got wrong, when the plugin gave no reason.
var generalByCode = map[plugin.Code]string{
	plugin.CodeInvalidArgument: "the source didn't accept the request; check the series address or key, or the search words",
	plugin.CodeNotFound:        "the source doesn't have this series, chapter or page",
}

// pluginDetail is a problem's detail for a plugin's error.
func pluginDetail(ctx context.Context, pe *plugin.Error) string {
	if msg := safeMessage(pe.Message); msg != "" && isAdmin(ctx) {
		return msg
	}
	if msg, ok := generalMessages[pe.Reason]; ok && pe.Reason != plugin.ReasonNotFound {
		return msg
	}
	if msg, ok := generalByCode[pe.Code]; ok {
		return msg
	}
	return generalMessage(pe.Reason)
}

// storedFailure is a failure kept as "REASON: message" (a series' check
// error, a failed match) as the caller may see it.
func storedFailure(admin bool, stored string) string {
	if stored == "" {
		return ""
	}
	if admin {
		return safeMessage(stored)
	}
	reason, _, _ := strings.Cut(stored, ": ")
	return generalMessage(plugin.Reason(reason))
}

// errorReason finds the reason in the text of a plugin error.
var errorReason = regexp.MustCompile(`\(([A-Z_]+)\): `)

// errorCode finds the code at the start of the text of a plugin error, which
// a download may lead with its page.
var errorCode = regexp.MustCompile(`^(?:page \d+: )?([a-z_]+)(?: \([A-Z_]+\))?: `)

// taskError is a task's last error as the caller may see it. A task's
// requester needn't be an admin.
func taskError(admin bool, lastError string) string {
	switch {
	case lastError == "":
		return ""
	case admin:
		return safeMessage(lastError)
	case queue.OwnReason(lastError):
		return lastError
	}
	if m := errorReason.FindStringSubmatch(lastError); m != nil {
		if msg, ok := generalMessages[plugin.Reason(m[1])]; ok {
			return msg
		}
	}
	var code plugin.Code
	if m := errorCode.FindStringSubmatch(lastError); m != nil && code.UnmarshalText([]byte(m[1])) == nil {
		if msg, ok := generalByCode[code]; ok {
			return msg
		}
		return generalSourceFailure
	}
	return "the task failed"
}

// importMessage is why an import failed as the caller may see it: it may hold
// any error, such as the metadata service's with its address.
func importMessage(admin bool, message string) string {
	switch {
	case message == "" || queue.OwnReason(message):
		return message
	case admin:
		return safeMessage(message)
	}
	return "the import failed"
}

// eventData is an event's data as a subscriber may see it. An event is
// shared by all its subscribers, so it is copied, never changed.
func eventData(admin bool, data any) any {
	if e, ok := data.(queue.Event); ok {
		e.LastError = taskError(admin, e.LastError)
		return e
	}
	return data
}

// reasonCode is the form of a source health reason.
var reasonCode = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)

// healthText is a source's health reason and message as the caller may see
// them.
func healthText(admin bool, reason, msg string) (string, string) {
	if admin {
		return reason, safeMessage(msg)
	}
	if !reasonCode.MatchString(reason) {
		reason = ""
	}
	if msg != "" {
		msg = generalMessage(plugin.Reason(reason))
	}
	return reason, msg
}
