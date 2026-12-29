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
		Description:    fmt.Sprintf("Searches sources again for the works whose matching failed there, behind people's own actions and downloads. A source that fails %d works in a row is left alone for the rest of the run. Cancelling drops the searches that haven't started.", retryStopAfter),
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
	stopped := 0
	for _, src := range out {
		asked := src.Asked - src.NotAsked - src.Skipped - src.Waiting
		total.Asked += asked
		total.Matched += src.Matched
		total.Candidates += src.Candidates
		total.NoMatch += src.NoMatch
		total.Failed += src.Failed
		total.NotAsked += src.NotAsked
		name := fmt.Sprintf("%s (%s)", src.Name, src.ID)
		r.Note("info", fmt.Sprintf("%s: asked %d again: %d matched, %d with candidates, %d no match, %d failed",
			name, asked, src.Matched, src.Candidates, src.NoMatch, src.Failed), src.ID)
		if src.NotAsked > 0 {
			stopped++
			r.Note("warn", fmt.Sprintf("%s: stopped asking after %d failures in a row; %d works left as failed without asking",
				name, retryStopAfter, src.NotAsked), src.ID)
		}
	}
	for name, n := range map[string]int{
		"asked": total.Asked, "matched": total.Matched, "candidates": total.Candidates,
		"no_match": total.NoMatch, "failed": total.Failed, "not_asked": total.NotAsked,
	} {
		r.Count(name, int64(n))
	}
	msg := "Nothing to ask again."
	if len(out) > 0 {
		msg = fmt.Sprintf("Asked %d again: %d matched, %d with candidates, %d no match, %d failed.",
			total.Asked, total.Matched, total.Candidates, total.NoMatch, total.Failed)
	}
	if stopped > 0 {
		msg += fmt.Sprintf(" Stopped asking %d failing source(s), %d works not asked.", stopped, total.NotAsked)
	}
	if waiting > 0 {
		msg += fmt.Sprintf(" %d searches were already queued.", waiting)
	}
	r.SetMessage(msg)
}
