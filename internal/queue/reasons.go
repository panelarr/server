// SPDX-License-Identifier: GPL-3.0-or-later

package queue

import "slices"

// Why a task or an import failed or has to wait, in the server's own words. Anyone may read
// these, while other errors are for admins, so each is a whole sentence with
// nothing added to it: whatever fails with one uses it from here.
const (
	ReasonCancelled       = "cancelled"
	ReasonInterrupted     = "interrupted"
	ReasonGaveUp          = "the server stopped while running it, too many times"
	ReasonChapterUnlisted = "no source lists this chapter any more"
	ReasonCopyGone        = "the chosen copy is gone; trying again after the next update"
	ReasonNoPages         = "the source lists no pages for this chapter"
	ReasonSourceGone      = "the source is gone or turned off"
	ReasonImportStopped   = "the import stopped before it finished"
	ReasonChaptersWaiting = "waiting for chapters to be placed; trying again later"
)

var ownReasons = []string{
	ReasonCancelled, ReasonInterrupted, ReasonChapterUnlisted, ReasonCopyGone, ReasonNoPages, ReasonSourceGone, ReasonImportStopped,
	ReasonChaptersWaiting, ReasonGaveUp,
}

// OwnReason says whether msg is exactly one of the server's reasons.
func OwnReason(msg string) bool { return slices.Contains(ownReasons, msg) }
