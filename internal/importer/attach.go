// SPDX-License-Identifier: GPL-3.0-or-later

package importer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/panelarr/server/internal/library"
	"github.com/panelarr/server/internal/plugins"
	"github.com/panelarr/server/internal/store/db"
)

// WithoutSource counts the series of an import that were applied without
// their source because it didn't answer: those Attach asks for.
func (s *Service) WithoutSource(ctx context.Context, id uuid.UUID) (int, error) {
	n, err := s.st.ImportWithoutSource(ctx, id)
	return int(n), err
}

// unansweredMessages are what a preview says of a series it leaves to choose
// because the source didn't answer for it.
var unansweredMessages = []string{whyNoAnswer, whyGivenUp, whyNoAnswerOld}

// SourceUnanswered reports whether matching a backup again would ask a
// series' source for it: the preview left it to choose because the source
// didn't answer, and nobody has chosen or skipped it since.
func SourceUnanswered(outcome, result, message string) bool {
	return outcome == OutcomeNeedsChoice && result == "" && slices.Contains(unansweredMessages, message)
}

// SourceUnanswered counts the series of an import SourceUnanswered is true of.
func (s *Service) SourceUnanswered(ctx context.Context, id uuid.UUID) (int, error) {
	n, err := s.st.ImportSourceUnanswered(ctx, db.ImportSourceUnansweredParams{ImportID: id, Unanswered: unansweredMessages})
	return int(n), err
}

// Attach starts asking again for the series of one of the user's applied
// imports that were imported without their source, because it didn't answer.
// The run is an apply that goes through those series only: it attaches them
// where apply would have, and places the reading that only their source's
// chapters could take. Nothing else is applied again.
func (s *Service) Attach(ctx context.Context, userID, id uuid.UUID) (db.Import, error) {
	imp, err := s.Get(ctx, userID, id)
	if err != nil {
		return db.Import{}, err
	}
	switch imp.State {
	case StateDone, StateCancelled, StateFailed:
	case StatePreviewing, StateApplying:
		return db.Import{}, ErrRunning
	default:
		return db.Import{}, ErrAttachState
	}
	v, err := s.viewer(ctx, userID)
	if err != nil {
		return db.Import{}, err
	}
	if !mayAttach(v) {
		return db.Import{}, &NotAllowedError{"your account may not add works or fix matches"}
	}
	var n int64
	err = s.st.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		var err error
		imp, err = q.StartImportAttach(ctx, db.StartImportAttachParams{ID: id, UserID: userID})
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return ErrAttachState // something is left to apply, or it moved on meanwhile
		case isUniqueViolation(err):
			return ErrRunning
		case err != nil:
			return err
		}
		if n, err = q.QueueImportAttach(ctx, id); err != nil {
			return err
		}
		if n == 0 {
			return ErrNothingToAttach
		}
		return s.enqueueApply(ctx, q, &imp)
	})
	if err != nil {
		return db.Import{}, err
	}
	s.log.InfoContext(ctx, "import asking sources again", "component", "audit", "actor", userID, "import", id, "series", n)
	return imp, nil
}

// attachItem asks again for the source of one applied series.
func (s *Service) attachItem(ctx context.Context, m *matcher, _ db.Import, it db.ImportItem) error {
	err := s.attachQueuedItem(ctx, m, it)
	if err == nil || ctx.Err() != nil || !it.WorkID.Valid {
		return err
	}
	// A work deleted while its source was asked isn't a failure of the run.
	if _, gone := s.st.ShareWork(ctx, it.WorkID.UUID); !errors.Is(gone, pgx.ErrNoRows) {
		return err
	}
	cur, gerr := s.st.GetImportItem(ctx, db.GetImportItemParams{ImportID: it.ImportID, Idx: it.Idx})
	if errors.Is(gerr, pgx.ErrNoRows) {
		return nil
	}
	if gerr != nil {
		return errors.Join(err, gerr)
	}
	return s.st.SetImportItemAttach(ctx, db.SetImportItemAttachParams{
		ImportID: cur.ImportID, Idx: cur.Idx, Result: cur.Result, WorkID: cur.WorkID, SourceID: cur.SourceID,
		Message: cur.Message, Unplaced: cur.Unplaced, Pending: cur.Pending, PendingChapters: cur.PendingChapters, PendingUntil: cur.PendingUntil,
	})
}

func (s *Service) attachQueuedItem(ctx context.Context, m *matcher, it db.ImportItem) error {
	// Before anything attaches the series: what the work has now is what
	// could have been placed.
	if err := s.keepGivenUp(ctx, it); err != nil {
		return err
	}
	set := db.SetImportItemAttachParams{
		ImportID: it.ImportID, Idx: it.Idx, Attach: attachWanted, Result: it.Result, WorkID: it.WorkID, SourceID: it.SourceID,
		Message: it.Message, Unplaced: it.Unplaced, Pending: it.Pending, PendingChapters: it.PendingChapters, PendingUntil: it.PendingUntil,
	}
	// record writes set, unless the series changed meanwhile.
	record := func(lock *uuid.UUID) error {
		return s.st.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
			if lock != nil {
				if err := lockWork(ctx, q, *lock); err != nil {
					return err
				}
			}
			row, err := q.LockImportItem(ctx, db.LockImportItemParams{ImportID: it.ImportID, Idx: it.Idx})
			if errors.Is(err, pgx.ErrNoRows) || (err == nil && row.ImportItem.Attach != attachQueued) {
				return nil
			}
			if err != nil {
				return err
			}
			// Waiting chapters may have been placed since it was read.
			cur := row.ImportItem
			set.Unplaced, set.Pending, set.PendingChapters, set.PendingUntil = cur.Unplaced, cur.Pending, cur.PendingChapters, cur.PendingUntil
			if set.SourceID != "" {
				if err := reviveChapters(&set, cur); err != nil {
					return err
				}
			}
			return q.SetImportItemAttach(ctx, set)
		})
	}
	si, err := m.source(ctx, it.SourceCompatID)
	if err != nil {
		return err
	}
	if !it.WorkID.Valid {
		set.Attach = "" // the work is gone
		return record(nil)
	}
	if si.usable == nil || !mayAttach(m.v) {
		return record(nil) // not now
	}
	w, err := s.openWork(ctx, m.v, it.WorkID.UUID)
	switch {
	case errors.Is(err, library.ErrNotFound):
		return record(nil)
	case err != nil:
		return err
	case !w.InLibrary:
		set.Attach = "" // they took it out of their library
		return record(nil)
	}
	state, why, err := s.attachSource(ctx, m, it, w.ID, si.usable.ID)
	if err != nil {
		return err
	}
	// Why it isn't attached takes the place of why it wasn't before.
	rest := dropNote(dropNote(it.Message, whyUnavailable), whyNotTried)
	switch {
	case why == "":
		set.Message = rest
	case rest == "":
		set.Message = why
	default:
		set.Message = joinMessage(why, rest)
	}
	switch {
	case state == library.ImportAttached || state == library.ImportAttachedBefore:
		set.Attach, set.SourceID, set.WorkID = "", si.usable.ID, uuid.NullUUID{UUID: w.ID, Valid: true}
		if state == library.ImportAttached {
			set.Result = ResultApplied
		}
	case why != whyUnavailable && why != whyNotTried:
		set.Attach = "" // it answered, or it isn't to be attached
	}
	if err := record(&w.ID); err != nil {
		return err
	}
	if set.Attach == "" && set.Pending > 0 {
		// The chapters may be known already; else as after apply.
		if _, _, err := s.placePending(ctx, it.ImportID, it.Idx); err != nil {
			s.log.WarnContext(ctx, "place imported chapters after attaching", "import", it.ImportID, "idx", it.Idx, "err", err)
		}
	}
	return nil
}

// keepGivenUp restores, for a series applied by a version that dropped the
// chapters it gave up on, those with a number the work doesn't have. They are
// kept as given up, for reviveChapters. Chapters the work has are left alone:
// they may have been placed, and marked unread since.
func (s *Service) keepGivenUp(ctx context.Context, it db.ImportItem) error {
	if !it.WorkID.Valid || it.List != nil {
		return nil // lists never give up
	}
	return s.st.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		if err := lockWork(ctx, q, it.WorkID.UUID); err != nil {
			return err
		}
		row, err := q.LockImportItem(ctx, db.LockImportItemParams{ImportID: it.ImportID, Idx: it.Idx})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		cur := row.ImportItem
		if cur.Attach != attachQueued || cur.WorkID != it.WorkID || cur.Pending != 0 || cur.PendingChapters != nil {
			return nil
		}
		var all, numbered []Chapter
		if err := json.Unmarshal(cur.Chapters, &all); err != nil {
			return err
		}
		for _, c := range all {
			if c.Number >= 0 {
				numbered = append(numbered, c)
			}
		}
		// Only chapters without a number were never waiting.
		if int(cur.Unplaced) <= len(all)-len(numbered) {
			return nil
		}
		nums, err := q.ChapterNumbers(ctx, it.WorkID.UUID)
		if err != nil {
			return err
		}
		has := make(map[float64]bool, len(nums))
		for _, n := range nums {
			has[n.Number] = true
		}
		numbered = slices.DeleteFunc(numbered, func(c Chapter) bool { return has[number(c.Number)] })
		if len(numbered) == 0 {
			return nil
		}
		raw, err := json.Marshal(numbered)
		if err != nil {
			return err
		}
		return q.SetImportItemPending(ctx, db.SetImportItemPendingParams{
			ImportID: cur.ImportID, Idx: cur.Idx, Placed: cur.Placed, Unplaced: cur.Unplaced, Message: cur.Message,
			PendingChapters: raw, ReadNumbers: cur.ReadNumbers, ReadMarked: cur.ReadMarked,
		})
	})
}

// stillOffered reports whether the source is still listed, asking its plugin
// anew: one that stopped offering a source (its language was turned off, say)
// answers for its series as for one it doesn't have. When in doubt it isn't,
// so that the series can be asked again. A run asks once per source.
func (s *Service) stillOffered(ctx context.Context, m *matcher, sourceID string) bool {
	if offered, ok := m.offered[sourceID]; ok {
		return offered
	}
	pv := m.v.Plugins()
	offered := false
	src, err := s.host.Source(ctx, sourceID, pv)
	if err == nil {
		var p plugins.Plugin
		if p, err = s.host.Sync(ctx, src.PluginID); err == nil && p.Health != "down" {
			_, err = s.host.Source(ctx, sourceID, pv)
			offered = err == nil
		}
	}
	if err != nil && !errors.Is(err, plugins.ErrNotFound) {
		s.log.WarnContext(ctx, "import: check that a source is still offered", "source", sourceID, "err", err)
		return false
	}
	if m.offered == nil {
		m.offered = map[string]bool{}
	}
	m.offered[sourceID] = offered
	return offered
}

// reviveChapters puts back among the waiting chapters those that only the
// series' own source can place, now that it is attached: the ones without a
// number, which apply counted as unplaced, and the ones it gave up on. A
// chapter that was placed isn't among them.
func reviveChapters(set *db.SetImportItemAttachParams, cur db.ImportItem) error {
	var all, waiting []Chapter
	if err := json.Unmarshal(cur.Chapters, &all); err != nil {
		return err
	}
	if cur.PendingChapters != nil {
		if err := json.Unmarshal(cur.PendingChapters, &waiting); err != nil {
			return err
		}
	}
	back, givenUp := 0, len(waiting)
	if cur.Pending == 0 {
		back = givenUp
	}
	for _, c := range all {
		if c.Number < 0 {
			waiting = append(waiting, c)
			back++
		}
	}
	if back == 0 {
		return nil
	}
	raw, err := json.Marshal(waiting)
	if err != nil {
		return err
	}
	set.Message = dropNote(set.Message, whyResting)
	set.Message = dropNote(set.Message, fmt.Sprintf(whyNotPlacedFmt, cur.Unplaced))
	if cur.Pending == 0 && givenUp > 0 {
		// Given up at a resting source, what was unplaced before is told
		// apart.
		set.Message = dropNote(set.Message, fmt.Sprintf(whyRestedFmt, givenUp))
		set.Message = dropNote(set.Message, fmt.Sprintf(whyNotPlacedFmt, cur.Unplaced-int32(givenUp))) //nolint:gosec // a series' chapters
	}
	set.Unplaced = max(cur.Unplaced-int32(back), 0) //nolint:gosec // a series' chapters
	if set.Unplaced > 0 {
		set.Message = joinMessage(set.Message, fmt.Sprintf(whyNotPlacedFmt, set.Unplaced))
	}
	set.Pending, set.PendingChapters, set.PendingUntil = int32(len(waiting)), raw, nil //nolint:gosec // a series' chapters
	return nil
}

// dropNote takes a note out of a series' message (see joinMessage).
func dropNote(message, note string) string {
	if message == note {
		return ""
	}
	if rest, ok := strings.CutPrefix(message, note+"; "); ok {
		return rest
	}
	return strings.Replace(message, "; "+note, "", 1)
}
