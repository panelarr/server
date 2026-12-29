// SPDX-License-Identifier: GPL-3.0-or-later

package plugins

import (
	"context"
	"errors"
	"slices"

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

// AnswerOf is what a call to a plugin that ended with err says about its
// source, for the rule that lets work at a failing source rest. Every failure
// counts but those about the one thing asked for, and those that never got to
// the source. It counts a definite answer such as "unsupported" too: that is
// how a plugin says that it lacks its browser service, or can't read a site
// that changed.
func AnswerOf(err error) queue.Answer {
	if err == nil {
		return queue.Answered
	}
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrUnsupported) || errors.Is(err, ErrDisabled) || errors.Is(err, context.Canceled) {
		return queue.AskedNothing
	}
	var pe *plugin.Error
	if errors.As(err, &pe) && (pe.Reason == plugin.ReasonNotFound || pe.Reason == "" && pe.Code == plugin.CodeNotFound) {
		return queue.AboutOne
	}
	return queue.NoAnswer
}

// TaskError tells the queue what to do about err, the failure of a task's
// call to a plugin. The reason decides, and the status code when there is
// none. A definite answer (not found, unsupported, a rejected key) would be
// the same next time, so it fails the task at once; a rate limit waits as
// long as the source asked; anything else may pass (the source or the browser
// service being down, a timeout, a challenge) and is tried again. It ends only
// this task: a scheduled one is queued again as usual.
//
// A login wall is tried again: plugins report a refused request that way too,
// and a short block looks no different. So is an invalid argument without a
// reason, which a plugin may answer when a site sends a page in place of
// data; a caller for which it is definite names it in definite.
func TaskError(err error, definite ...plugin.Code) error {
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrUnsupported) {
		return queue.Permanent(err)
	}
	var pe *plugin.Error
	if !errors.As(err, &pe) {
		return err
	}
	switch pe.Reason {
	case plugin.ReasonNotFound, plugin.ReasonUnsupported, plugin.ReasonStoreInvalid:
		return queue.Permanent(err)
	case plugin.ReasonRateLimited:
		return &queue.RetryAfterError{Err: err, After: pe.RetryAfter}
	case plugin.ReasonSourceDown, plugin.ReasonChallenge, plugin.ReasonLoginRequired, plugin.ReasonStoreFetchFailed:
		return err
	}
	if slices.Contains(definite, pe.Code) {
		return queue.Permanent(err)
	}
	switch pe.Code {
	case plugin.CodeResourceExhausted:
		return &queue.RetryAfterError{Err: err, After: pe.RetryAfter}
	case plugin.CodeNotFound, plugin.CodeUnimplemented, plugin.CodeFailedPrecondition,
		plugin.CodePermissionDenied, plugin.CodeUnauthenticated:
		return queue.Permanent(err)
	}
	return err
}
