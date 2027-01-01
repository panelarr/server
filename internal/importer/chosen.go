// SPDX-License-Identifier: GPL-3.0-or-later

package importer

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/panelarr/server/internal/queue"
	"github.com/panelarr/server/internal/store/db"
)

// A series chosen for after an import was applied is applied right away. Until
// it is applied or refused it is marked (import_items.chosen_at), so that a
// server that stops in between doesn't lose the choice: the next start applies
// it. Only marked series are applied then. Others can look the same and be
// years old.

// KindChoices applies the choices of an import that a stop left unapplied.
const KindChoices = "import.choices"

// choicesDelay leaves a starting server time to reach its plugins.
const choicesDelay = time.Minute

// ResumeChoices queues applying the series that were chosen for and not
// applied. Call it at startup. It returns for how many imports.
func (s *Service) ResumeChoices(ctx context.Context) (int, error) {
	rows, err := s.st.ImportsWithChoiceToApply(ctx)
	if err != nil {
		return 0, err
	}
	for i, r := range rows {
		if _, _, err := s.queue.Enqueue(ctx, queue.NewTask{
			Kind: KindChoices, Payload: payload{ImportID: r.ID}, DedupeKey: "import.choices." + r.ID.String(),
			Priority: -10, CreatedBy: r.UserID, RunAfter: s.now().Add(choicesDelay),
		}); err != nil {
			return i, err
		}
	}
	if len(rows) > 0 {
		s.log.InfoContext(ctx, "applying series chosen before the server stopped", "imports", len(rows))
	}
	return len(rows), nil
}

// handleChoices applies an import's marked series, leaving the import's state
// as it is. One that fails stays marked: for this task's next attempt, or for
// the next start.
func (s *Service) handleChoices(ctx context.Context, t *queue.Task) (any, error) {
	var p payload
	if err := t.Decode(&p); err != nil {
		return nil, queue.Permanent(err)
	}
	imp, err := s.st.GetImportByID(ctx, p.ImportID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	items, err := s.st.ImportChoicesToApply(ctx, imp.ID)
	if err != nil || len(items) == 0 {
		return nil, err
	}
	v, err := s.viewer(ctx, imp.UserID)
	if err != nil {
		return nil, err
	}
	m := s.newMatcher(v)
	m.resuming = true
	// All are looked at before any is applied: what one places must not count
	// against another on the same work.
	var standing []db.ImportItem
	for _, it := range items {
		dropped, err := s.dropOvertaken(ctx, imp.UserID, it)
		if err != nil {
			return nil, err
		}
		if !dropped {
			standing = append(standing, it)
		}
	}
	var failed []error
	for _, it := range standing {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := s.applyItem(ctx, m, imp, it); err != nil {
			failed = append(failed, fmt.Errorf("series %d: %w", it.Idx, err))
		}
	}
	return nil, errors.Join(failed...)
}

// dropOvertaken takes the mark off a choice that the user's reading has moved
// past, so that the series is left as it is, and reports whether it did. What
// they took away since has taken the mark off already (see the migration).
func (s *Service) dropOvertaken(ctx context.Context, userID uuid.UUID, it db.ImportItem) (bool, error) {
	if it.ChosenAt == nil {
		return true, nil
	}
	read, err := s.st.ReadingSince(ctx, db.ReadingSinceParams{UserID: userID, WorkID: it.WorkID, EntryID: it.EntryID, Since: *it.ChosenAt})
	if err != nil || !read {
		return false, err
	}
	s.log.InfoContext(ctx, "not applying a series chosen before the server stopped: read since", "import", it.ImportID, "idx", it.Idx)
	return true, s.st.DropImportItemChoiceMark(ctx, db.DropImportItemChoiceMarkParams{ImportID: it.ImportID, Idx: it.Idx})
}
