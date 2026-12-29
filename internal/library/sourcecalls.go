// SPDX-License-Identifier: GPL-3.0-or-later

package library

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	sourcev1 "github.com/panelarr/source-api/gen/panelarr/source/v1"
	"github.com/panelarr/source-api/sdk/plugin"

	"github.com/panelarr/server/internal/limits"
	"github.com/panelarr/server/internal/plugins"
)

// Every request to a source takes part in the source's limit. A person's
// waits for its turn a short while (CallSource), queued work as long as it
// takes, after people (QueuedSeries). Neither may be called while the caller holds a slot of
// the source, a lock on a work or a database transaction.

// ErrSourceSilent: the source didn't answer a call in time.
var ErrSourceSilent = errors.New("library: the source didn't answer in time")

// queuedCallTimeout is how long a source has to answer queued work. Nobody
// waits for it, and a plugin may take two minutes for a call (to solve a
// challenge first, say), so it only ends calls that will never be answered.
const queuedCallTimeout = 5 * time.Minute

// queuedSlowAfter is how long a queued read may take before its failure
// counts as no answer, as a timeout does. A plugin reports its own timeout
// like any other failure of the source; a source that refuses does so at
// once.
const queuedSlowAfter = 30 * time.Second

// silent marks err as ErrSourceSilent when the source didn't answer in time:
// within cctx, the limit of this call, or within the plugin's own.
func silent(ctx, cctx context.Context, err error) error {
	if err == nil || ctx.Err() != nil {
		return err
	}
	if errors.Is(cctx.Err(), context.DeadlineExceeded) || plugin.ErrorCode(err) == connect.CodeDeadlineExceeded {
		return fmt.Errorf("%w: %w", ErrSourceSilent, err)
	}
	return err
}

// CallSource makes one request to a source for a person, in the same turns as
// their searches: ErrSourceBusy when its turn doesn't come in time. f gets a
// context that ends when the source has had long enough to answer.
//
// A source pv may not use, or without the capability need ("" for none),
// answers as such without waiting for a turn.
func (s *Service) CallSource(ctx context.Context, userID uuid.UUID, pv plugins.Viewer, sourceID, need string,
	f func(ctx context.Context) error,
) error {
	src, err := s.host.Source(ctx, sourceID, pv)
	if err != nil {
		return err
	}
	if need != "" && !slices.Contains(src.Capabilities, need) {
		return plugins.ErrUnsupported
	}
	err = s.inTurn(ctx, Viewer{UserID: userID}, sourceID, func(ctx context.Context, pace func() error) error {
		if err := pace(); err != nil {
			return err
		}
		cctx, cancel := context.WithTimeout(ctx, s.searches.answerWithin())
		defer cancel()
		return silent(ctx, cctx, f(cctx))
	})
	if err == nil && need == "search" {
		s.searchWorked(sourceID)
	}
	return err
}

// searchWorked: a person's search was answered, so matching that rests there
// is tried now.
func (s *Service) searchWorked(sourceID string) { s.queue.TryNow(KindMatchSource, "source:"+sourceID) }

// PersonSeries reads a series of a source for a person who is waiting. The
// series has a key, the one asked for when the source names none.
func (s *Service) PersonSeries(ctx context.Context, v Viewer, ref SourceRef) (*sourcev1.Series, error) {
	var se *sourcev1.Series
	err := s.CallSource(ctx, v.UserID, v.plugins(), ref.SourceID, "", func(ctx context.Context) (err error) {
		se, err = s.host.Series(ctx, v.plugins(), ref.SourceID, ref.Key)
		return err
	})
	if err != nil {
		return nil, err
	}
	return keyed(se, ref.Key), nil
}

// QueuedSeries is PersonSeries for queued work, which waits for its turn as
// long as it takes: a busy source never fails it. The source has
// queuedCallTimeout to answer; a read it didn't answer in that time, or one
// that failed only after queuedSlowAfter, is ErrSourceSilent. The task must
// not run under the source's limit key, as it would then wait for a second
// slot.
func (s *Service) QueuedSeries(ctx context.Context, v plugins.Viewer, ref SourceRef) (*sourcev1.Series, error) {
	if _, err := s.host.Source(ctx, ref.SourceID, v); err != nil {
		return nil, err
	}
	key := s.limits.For("source:" + ref.SourceID)
	if err := key.Acquire(ctx, limits.Background); err != nil {
		return nil, err
	}
	defer key.Release()
	if err := key.Wait(ctx, limits.Background); err != nil {
		return nil, err
	}
	cctx, cancel := context.WithTimeout(ctx, s.searches.queuedAnswerWithin())
	defer cancel()
	began := time.Now()
	se, err := s.host.Series(cctx, v, ref.SourceID, ref.Key)
	if err != nil {
		if err = silent(ctx, cctx, err); ctx.Err() == nil && !errors.Is(err, ErrSourceSilent) && time.Since(began) >= s.searches.queuedSlowFor() {
			err = fmt.Errorf("%w: %w", ErrSourceSilent, err)
		}
		return nil, err
	}
	return keyed(se, ref.Key), nil
}

func keyed(se *sourcev1.Series, key string) *sourcev1.Series {
	if se.GetKey() == "" {
		se.Key = key
	}
	return se
}
