// SPDX-License-Identifier: GPL-3.0-or-later

package library

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/panelarr/server/internal/plugins"
	"github.com/panelarr/server/internal/queue"
	"github.com/panelarr/server/internal/store/db"
)

// Asking again where matching failed. A source that was down leaves works
// "failed" there, and nothing else asks them again. The rules are in
// docs/matching.md.

// retrySkipped is the outcome of a task that asked nothing, beside the match
// statuses.
const retrySkipped = "skipped"

// ErrRetrySource: the source can't be asked again.
var ErrRetrySource = errors.New("no such source, or it is turned off or can't search")

// RetrySource is how asking again stands at one source.
type RetrySource struct {
	ID, Name string
	// Asked works were queued; Waiting of them have no outcome yet.
	Asked, Waiting int
	// Matched, Candidates, NoMatch and Failed are how the asked ones ended.
	Matched, Candidates, NoMatch, Failed int
	// Resting wait in the queue because the source keeps failing, and are
	// asked when it answers again.
	Resting int
	// Skipped needed no asking any more, or their task was cancelled.
	Skipped int
}

// searchSources are the sources matching asks: turned on and able to search.
func (s *Service) searchSources(ctx context.Context) ([]plugins.Source, error) {
	srcs, err := s.host.Sources(ctx, adminViewer.plugins(), false)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(srcs, func(src plugins.Source) bool { return !slices.Contains(src.Capabilities, "search") }), nil
}

// FailedMatchSummary says how many works RetryFailed would ask about, per
// source, in one line.
func (s *Service) FailedMatchSummary(ctx context.Context) (string, error) {
	srcs, err := s.searchSources(ctx)
	if err != nil {
		return "", err
	}
	ids := make([]string, len(srcs))
	names := map[string]string{}
	for i, src := range srcs {
		ids[i], names[src.ID] = src.ID, src.Name
	}
	counts, err := s.st.CountFailedMatches(ctx, ids)
	if err != nil {
		return "", err
	}
	if len(counts) == 0 {
		return "Nothing to ask again now.", nil
	}
	parts := make([]string, len(counts))
	for i, c := range counts {
		parts[i] = fmt.Sprintf("%d at %s (%s)", c.N, names[c.SourceID], c.SourceID)
	}
	return "To ask again now: " + strings.Join(parts, ", ") + ".", nil
}

// RetryFailed asks again, at one source or with sourceID "" at all, about
// every work whose matching failed there. It queues one match task per work
// and source, behind people's actions and downloads, and then watches them,
// telling report how they stand every so often until all have ended or wait for
// a source that keeps failing. The
// tasks don't depend on it: they stay queued when the server stops. When ctx
// is cancelled with a cause other than the server stopping (stop says so),
// those still queued are cancelled. A run takes over the searches that earlier
// ones left at its sources, and reports on them and cancels them like its own.
// waiting counts the other failed works that had a task already, which this run
// leaves to it.
func (s *Service) RetryFailed(ctx context.Context, sourceID string, every time.Duration, stop error, report func([]RetrySource)) (out []RetrySource, waiting int, err error) {
	srcs, err := s.searchSources(ctx)
	if err != nil {
		return nil, 0, err
	}
	if sourceID != "" {
		srcs = slices.DeleteFunc(srcs, func(src plugins.Source) bool { return src.ID != sourceID })
		if len(srcs) == 0 {
			return nil, 0, ErrRetrySource
		}
	}
	ids := make([]string, len(srcs))
	for i, src := range srcs {
		ids[i] = src.ID
	}
	// By the database's clock, as checks are dated: it names this run and
	// says from when a source's failures count.
	since, err := s.st.DatabaseNow(ctx)
	if err != nil {
		return nil, 0, err
	}
	retry := since.UTC().Format(time.RFC3339Nano)
	works, err := s.st.FailedMatches(ctx, ids)
	if err != nil {
		return nil, 0, err
	}
	asked := map[string]int{}
	cancelled := func() {
		if stop != nil && errors.Is(context.Cause(ctx), stop) {
			if err := s.cancelRetried(context.WithoutCancel(ctx), retry); err != nil {
				s.log.Warn("cancel asking again", "err", err)
			}
		}
	}
	// Only one run goes at a time, so what an earlier one left is nobody's.
	left, err := s.st.AdoptRetriedTasks(ctx, db.AdoptRetriedTasksParams{Retry: retry, SourceIds: ids})
	if err != nil {
		cancelled()
		return nil, 0, err
	}
	for _, id := range left {
		asked[id]++
	}
	already, err := s.st.CountWaitingMatches(ctx, db.CountWaitingMatchesParams{SourceIds: ids, Retry: retry})
	if err != nil {
		cancelled()
		return nil, 0, err
	}
	waiting = int(already)
	for _, w := range works {
		_, created, err := s.queue.Enqueue(ctx, queue.NewTask{
			Kind: KindMatchSource, Payload: matchSourcePayload{WorkID: w.WorkID, SourceID: w.SourceID, Retry: retry},
			DedupeKey: matchSourceKey(w.WorkID, w.SourceID), LimitKey: "source:" + w.SourceID, Priority: bulkMatchPriority,
		})
		if err != nil {
			cancelled()
			return nil, waiting, err
		}
		if created {
			asked[w.SourceID]++
		}
	}
	// Whoever runs this thinks that the sources may answer again: one that
	// rests is tried now, not when its wait is over.
	for _, src := range srcs {
		s.queue.TryNow(KindMatchSource, "source:"+src.ID)
	}
	// What to report if the run ends before it first looked.
	for _, src := range srcs {
		if n := asked[src.ID]; n > 0 {
			out = append(out, RetrySource{ID: src.ID, Name: src.Name, Asked: n, Waiting: n})
		}
	}
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		now, left, err := s.retryProgress(ctx, retry, srcs, asked)
		if err != nil {
			cancelled()
			// A query cut off by the end of the run doesn't lose what is
			// known, and needn't fail with the context's error.
			if ctx.Err() != nil {
				return out, waiting, ctx.Err()
			}
			return nil, waiting, err
		}
		out = now
		report(out)
		if left == 0 {
			return out, waiting, nil
		}
		select {
		case <-ctx.Done():
			cancelled()
			return out, waiting, ctx.Err()
		case <-tick.C:
		}
	}
}

// cancelRetried cancels a run's queued searches, except those a person has
// asked for since. The tasks are locked first: who asks for one of them from
// then on waits, finds it cancelled and queues another.
func (s *Service) cancelRetried(ctx context.Context, retry string) error {
	return s.st.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		ids, err := q.LockRetriedTasks(ctx, retry)
		if err != nil {
			return err
		}
		return q.CancelRetriedTasks(ctx, ids)
	})
}

// retryProgress counts a run's tasks; a source without any is left out.
func (s *Service) retryProgress(ctx context.Context, retry string, srcs []plugins.Source, asked map[string]int) ([]RetrySource, int, error) {
	// Looked at before the tasks and after them: a rest that begins or ends in
	// between is seen the next time.
	atRest := map[string]bool{}
	for _, src := range srcs {
		atRest[src.ID] = s.queue.AtRest(KindMatchSource, "source:"+src.ID)
	}
	rows, err := s.st.RetriedTasks(ctx, retry)
	if err != nil {
		return nil, 0, err
	}
	var out []RetrySource
	waiting := 0
	for _, src := range srcs {
		r := RetrySource{ID: src.ID, Name: src.Name, Asked: asked[src.ID]}
		if r.Asked == 0 {
			continue
		}
		running := false
		for _, row := range rows {
			if row.SourceID != src.ID {
				continue
			}
			n := int(row.N)
			running = running || row.State == queue.StateRunning
			switch {
			case row.State == queue.StateQueued || row.State == queue.StateRunning:
				r.Waiting += n
			case row.State == queue.StateFailed:
				r.Failed += n
			case row.Outcome == MatchMatched:
				r.Matched += n
			case row.Outcome == MatchCandidates:
				r.Candidates += n
			case row.Outcome == MatchNone:
				r.NoMatch += n
			case row.Outcome == MatchFailed:
				r.Failed += n
			default:
				r.Skipped += n
			}
		}
		if atRest[src.ID] && !running && s.queue.AtRest(KindMatchSource, "source:"+src.ID) {
			r.Resting, r.Waiting = r.Waiting, 0
		}
		waiting += r.Waiting
		out = append(out, r)
	}
	return out, waiting, nil
}

func matchSourceKey(workID uuid.UUID, sourceID string) string {
	return "match:" + workID.String() + ":" + sourceID
}

// retryOutcome says whether a task that asks again has anything to ask: ""
// when it does, else its outcome. A work a person asked to match meanwhile
// ("pending") is searched like any other.
func (s *Service) retryOutcome(ctx context.Context, p matchSourcePayload) (string, error) {
	st, err := s.st.RetryState(ctx, db.RetryStateParams{WorkID: p.WorkID, SourceID: p.SourceID})
	if errors.Is(err, pgx.ErrNoRows) {
		return retrySkipped, nil
	}
	if err != nil {
		return "", err
	}
	switch {
	case st.Status == MatchPending:
		return "", nil
	case st.Status != MatchFailed || st.Attached:
		return retrySkipped, nil
	}
	return "", nil
}
