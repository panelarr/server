// SPDX-License-Identifier: GPL-3.0-or-later

package library

import (
	"context"
	"fmt"
	"time"

	"github.com/panelarr/server/internal/jobs"
)

// RetryFailedJob is the job an admin runs to have RetryFailed; every is how
// often a run looks at how far its tasks are.
func (s *Service) RetryFailedJob(every time.Duration) jobs.Definition {
	return jobs.Definition{
		ID: "works.rematch-failed", Name: "Match again where a source failed", Group: "Library",
		Description:    "Searches sources again for the works whose matching failed there, behind people's own actions and downloads. Where a source keeps failing, the run ends and the other works wait until it answers. A run takes over what an earlier one left queued. Cancelling drops the searches that haven't started.",
		ScheduleSource: "run by hand", Cancellable: true, Now: s.FailedMatchSummary,
		Params: []jobs.Param{{Name: "source", Type: jobs.ParamString, Description: "ID of the one source to ask again; empty asks all of them."}},
		Run: func(ctx context.Context, r *jobs.Run) error {
			out, waiting, err := s.RetryFailed(ctx, r.Params["source"], every, jobs.ErrCancelled, func(now []RetrySource) {
				p := jobs.Progress{Phase: "matching", Unit: "searches"}
				for _, src := range now {
					p.Total += int64(src.Asked)
					p.Done += int64(src.Asked - src.Waiting)
				}
				r.SetProgress(p)
			})
			// A run that ended before it queued anything has nothing to say.
			if err == nil || len(out) > 0 {
				reportRetry(r, out, waiting)
			}
			return err
		},
	}
}

// reportRetry records a run's outcome: counts over all sources, a note per
// source and one line.
func reportRetry(r *jobs.Run, out []RetrySource, waiting int) {
	var total RetrySource
	failing := 0
	for _, src := range out {
		asked := src.Asked - src.Resting - src.Skipped - src.Waiting
		total.Asked += asked
		total.Matched += src.Matched
		total.Candidates += src.Candidates
		total.NoMatch += src.NoMatch
		total.Failed += src.Failed
		total.Resting += src.Resting
		name := fmt.Sprintf("%s (%s)", src.Name, src.ID)
		r.Note("info", fmt.Sprintf("%s: asked %d again: %d matched, %d with candidates, %d no match, %d failed",
			name, asked, src.Matched, src.Candidates, src.NoMatch, src.Failed), src.ID)
		if src.Resting > 0 {
			failing++
			r.Note("warn", fmt.Sprintf("%s: keeps failing; %d works wait and are asked when it answers again", name, src.Resting), src.ID)
		}
	}
	for name, n := range map[string]int{
		"asked": total.Asked, "matched": total.Matched, "candidates": total.Candidates,
		"no_match": total.NoMatch, "failed": total.Failed, "waiting": total.Resting,
	} {
		r.Count(name, int64(n))
	}
	msg := "Nothing to ask again."
	if len(out) > 0 {
		msg = fmt.Sprintf("Asked %d again: %d matched, %d with candidates, %d no match, %d failed.",
			total.Asked, total.Matched, total.Candidates, total.NoMatch, total.Failed)
	}
	if failing > 0 {
		msg += fmt.Sprintf(" %d source(s) keep failing: %d works wait until they answer.", failing, total.Resting)
	}
	if waiting > 0 {
		msg += fmt.Sprintf(" %d searches were already queued.", waiting)
	}
	r.SetMessage(msg)
}
