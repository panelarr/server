// SPDX-License-Identifier: GPL-3.0-or-later

package joins

import (
	"context"
	"errors"

	"github.com/google/uuid"

	"github.com/panelarr/server/internal/library"
	"github.com/panelarr/server/internal/queue"
	"github.com/panelarr/server/internal/store/db"
)

// Pairs with a work that has no entry: a person matched it to the entry of
// another work. Nothing was merged in the catalogue, so the pair is recorded
// with an empty entry for that work, and the daily pass neither finds nor
// drops it. The library decides who may ask (library.SetEntry).

// LookAt says what joining a work without an entry into kept would meet.
func (s *Service) LookAt(ctx context.Context, q *db.Queries, kept, joined db.Work, hideUnknown bool) (library.JoinLook, error) {
	var out library.JoinLook
	p, err := load(ctx, q, db.WorkJoin{
		State: StateFound, KeptWorkID: kept.ID, JoinedWorkID: joined.ID,
		KeptEntryID: kept.MetaEntryID.String, JoinedEntryID: joined.MetaEntryID.String,
	}, false)
	if errors.Is(err, ErrGone) {
		// The other work changed since it was read.
		return out, library.ErrMatchChanged
	}
	if err != nil {
		return out, err
	}
	if out.Apart, err = q.KeptApart(ctx, db.KeptApartParams{A: kept.ID, B: joined.ID}); err != nil {
		return out, err
	}
	if out.Reasons, err = p.reasons(ctx, q, hideUnknown); err != nil {
		return out, err
	}
	out.Revision = p.revision(out.Reasons)
	return out, nil
}

// Propose records the pair for an admin to decide or, with ask, asks for the
// join of exactly what was looked at.
func (s *Service) Propose(ctx context.Context, q *db.Queries, by uuid.UUID, kept, joined db.Work, look library.JoinLook, ask bool) error {
	pair, err := found(ctx, q, kept, joined)
	if err != nil {
		return err
	}
	if pair.State == StateApart {
		return ErrApart
	}
	if err := q.SetJoinReasons(ctx, db.SetJoinReasonsParams{ID: pair.ID, Reasons: look.Reasons, Revision: look.Revision}); err != nil || !ask {
		return err
	}
	t, _, err := s.queue.EnqueueWith(ctx, q, queue.NewTask{Kind: KindJoin, Priority: askedPriority, CreatedBy: by})
	if err != nil {
		return err
	}
	return q.AskJoin(ctx, db.AskJoinParams{ID: pair.ID, TaskID: nullID(t.ID), Force: len(look.Reasons) > 0, Revision: look.Revision, DecidedBy: nullID(by)})
}
