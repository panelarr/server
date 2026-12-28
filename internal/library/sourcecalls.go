// SPDX-License-Identifier: GPL-3.0-or-later

package library

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"

	sourcev1 "github.com/panelarr/source-api/gen/panelarr/source/v1"

	"github.com/panelarr/server/internal/plugins"
)

// Every request to a source takes part in the source's limit. A person's
// waits for its turn a short while (CallSource), queued work as long as it
// takes (QueuedSeries). Neither may be called while the caller holds a slot of
// the source, a lock on a work or a database transaction.

// ErrSourceSilent: the source didn't answer a person's call in time.
var ErrSourceSilent = errors.New("library: the source didn't answer in time")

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
	return s.inTurn(ctx, Viewer{UserID: userID}, sourceID, func(ctx context.Context, pace func() error) error {
		if err := pace(); err != nil {
			return err
		}
		cctx, cancel := context.WithTimeout(ctx, s.searches.answerWithin())
		defer cancel()
		err := f(cctx)
		if err != nil && ctx.Err() == nil && errors.Is(cctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("%w: %w", ErrSourceSilent, err)
		}
		return err
	})
}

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
// long as it takes: a busy source never fails it. The task must not run under
// the source's limit key, as it would then wait for a second slot.
func (s *Service) QueuedSeries(ctx context.Context, v plugins.Viewer, ref SourceRef) (*sourcev1.Series, error) {
	if _, err := s.host.Source(ctx, ref.SourceID, v); err != nil {
		return nil, err
	}
	key := s.limits.For("source:" + ref.SourceID)
	if err := key.Acquire(ctx); err != nil {
		return nil, err
	}
	defer key.Release()
	if err := key.Wait(ctx); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, s.searches.answerWithin())
	defer cancel()
	se, err := s.host.Series(ctx, v, ref.SourceID, ref.Key)
	if err != nil {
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
