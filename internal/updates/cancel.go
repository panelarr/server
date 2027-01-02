// SPDX-License-Identifier: GPL-3.0-or-later

package updates

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/panelarr/server/internal/store/db"
)

// Cancel ends a run v may see. Its queued checks are dropped, except those a
// person asked for and those another run counts on. Checks that are running
// finish and keep their result; one that fails isn't tried again. The schedule
// goes on at its normal time.
func (s *Service) Cancel(ctx context.Context, v Viewer, id uuid.UUID) (db.UpdateRun, error) {
	run, err := s.Get(ctx, v, id)
	if err != nil {
		return db.UpdateRun{}, err
	}
	var changed []db.UpdateRun
	ended := false
	err = s.st.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		if err := q.LockUpdateRuns(ctx); err != nil {
			return err
		}
		var err error
		if changed, err = s.settleIn(ctx, q); err != nil {
			return err
		}
		if _, err := q.EndCancelledUpdateRun(ctx, id); errors.Is(err, pgx.ErrNoRows) {
			ended = true
			return nil
		} else if err != nil {
			return err
		}
		if err := q.LockRunChecks(ctx, id); err != nil {
			return err
		}
		if _, err := q.DropRunChecks(ctx, id); err != nil {
			return err
		}
		more, err := s.settleIn(ctx, q, id)
		changed = append(changed, more...)
		return err
	})
	if err != nil {
		return db.UpdateRun{}, err
	}
	s.note(changed)
	s.poke()
	for _, r := range changed {
		if r.ID == id {
			run = r
		}
	}
	if ended {
		return run, ErrNotRunning
	}
	return run, nil
}
