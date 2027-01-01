// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"regexp"

	"connectrpc.com/connect"
	"github.com/panelarr/source-api/sdk/plugin"

	"github.com/panelarr/server/internal/chapters"
	"github.com/panelarr/server/internal/plugins"
)

// The codes of an update's lines (UpdateRunItemErrorCode), chosen by what a
// person can do about the failure.
const (
	updateRateLimited = "rate_limited"
	updateUnreachable = "unreachable"
	updateChallenge   = "challenge"
	updateRefused     = "refused"
	updateGone        = "gone"
	updateUnsupported = "unsupported"
	updateSourceOff   = "source_off"
	updateNotAttached = "not_attached"
	updateOther       = "other"
)

var updateCodeByReason = map[plugin.Reason]string{
	plugin.ReasonRateLimited:   updateRateLimited,
	plugin.ReasonSourceDown:    updateUnreachable,
	plugin.ReasonChallenge:     updateChallenge,
	plugin.ReasonLoginRequired: updateRefused,
	plugin.ReasonNotFound:      updateGone,
	plugin.ReasonUnsupported:   updateUnsupported,
}

var updateCodeByStatus = map[plugin.Code]string{
	plugin.CodeResourceExhausted: updateRateLimited,
	plugin.CodeUnavailable:       updateUnreachable,
	connect.CodeDeadlineExceeded: updateUnreachable,
	plugin.CodeUnauthenticated:   updateRefused,
	plugin.CodePermissionDenied:  updateRefused,
	plugin.CodeNotFound:          updateGone,
	plugin.CodeUnimplemented:     updateUnsupported,
}

// pluginErrorStart is how the text of a plugin's error begins: its code and,
// when it has one, its reason. The message follows, and is not looked at.
var pluginErrorStart = regexp.MustCompile(`^([a-z_]+)(?: \(([A-Z_]+)\))?: `)

// updateErrorCode is the code of a line's error as it is stored: why a check
// was skipped, in the server's words, or the error of its last try. Empty
// without one.
func updateErrorCode(skipped bool, stored string) string {
	switch {
	case stored == "":
		return ""
	case skipped && stored == chapters.SkippedSourceUnavailable:
		return updateSourceOff
	case skipped && stored == chapters.SkippedNotAttached:
		return updateNotAttached
	case skipped:
		return updateOther
	case stored == plugins.ErrUnsupported.Error():
		return updateUnsupported
	case stored == plugins.ErrDisabled.Error():
		return updateSourceOff
	}
	m := pluginErrorStart.FindStringSubmatch(stored)
	if m == nil {
		return updateOther
	}
	if c, ok := updateCodeByReason[plugin.Reason(m[2])]; ok {
		return c
	}
	var status plugin.Code
	if status.UnmarshalText([]byte(m[1])) == nil {
		if c, ok := updateCodeByStatus[status]; ok {
			return c
		}
	}
	return updateOther
}
