// SPDX-License-Identifier: GPL-3.0-or-later

package plugins

import (
	"errors"

	"github.com/panelarr/source-api/sdk/plugin"

	"github.com/panelarr/server/internal/queue"
)

// reportedError is err with the message a task keeps.
type reportedError struct {
	msg string
	err error
}

func (e *reportedError) Error() string { return e.msg }
func (e *reportedError) Unwrap() error { return e.err }

// TaskError tells the queue what to do about err, the failure of a task's
// call to a plugin. The reason decides, and the status code when there is
// none. A definite answer (not found, unsupported, a login wall, a refused
// request) would be the same next time, so it fails the task at once; a rate
// limit waits as long as the source asked; anything else may pass (the source
// or the browser service being down, a timeout, a challenge) and is tried
// again. It ends only this task: a scheduled one is queued again as usual.
func TaskError(err error) error {
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrUnsupported) {
		return queue.Permanent(err)
	}
	var pe *plugin.Error
	if !errors.As(err, &pe) {
		return err
	}
	switch pe.Reason {
	case plugin.ReasonNotFound, plugin.ReasonUnsupported, plugin.ReasonLoginRequired, plugin.ReasonStoreInvalid:
		return queue.Permanent(err)
	case plugin.ReasonRateLimited:
		return &queue.RetryAfterError{Err: err, After: pe.RetryAfter}
	case plugin.ReasonSourceDown, plugin.ReasonChallenge, plugin.ReasonStoreFetchFailed:
		return err
	}
	switch pe.Code {
	case plugin.CodeResourceExhausted:
		return &queue.RetryAfterError{Err: err, After: pe.RetryAfter}
	case plugin.CodeNotFound, plugin.CodeInvalidArgument, plugin.CodeUnimplemented, plugin.CodeFailedPrecondition,
		plugin.CodePermissionDenied, plugin.CodeUnauthenticated:
		return queue.Permanent(err)
	}
	return err
}
