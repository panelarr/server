// SPDX-License-Identifier: GPL-3.0-or-later

package importer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	sourcev1 "github.com/panelarr/source-api/gen/panelarr/source/v1"

	"github.com/panelarr/server/internal/events"
	"github.com/panelarr/server/internal/library"
	"github.com/panelarr/server/internal/meta"
	"github.com/panelarr/server/internal/plugins"
	"github.com/panelarr/server/internal/queue"
	"github.com/panelarr/server/internal/store/db"
)

// Task kinds of applying an import.
const (
	// KindApply applies an import's series.
	KindApply = "import.apply"
	// KindPlace places the chapters waiting for one work's chapters, after
	// they were rebuilt.
	KindPlace = "import.place"
	// KindPending retries an import's waiting chapters with a backoff
	// until PendingFor is over, then reports what was left. One is live as
	// long as a series of a backup waits (see keepLooking).
	KindPending = "import.pending"
)

// What apply did with a series (its result); its outcome stays what the
// preview found.
const (
	ResultApplied         = "applied"
	ResultAlreadyImported = "already_imported"
	ResultSkipped         = "skipped"
)

// How an applied series stands whose source didn't answer (its attach).
const (
	attachWanted = "wanted"
	// attachQueued: the run under way is still to ask for it.
	attachQueued = "queued"
)

// PendingFor is how long chapters an apply couldn't place wait for their
// work's chapters (a newly attached series has none until its first
// check) before they are reported as not placed. It counts from when the
// work's matching and first chapter check are done: those wait behind
// downloads, for as long as that takes, and until then an item has no
// deadline. Only for backups: what a list has waits without a deadline.
const PendingFor = 24 * time.Hour

// Errors callers map to responses.
var (
	// ErrState: the import isn't in a state that allows this: apply needs
	// preview, or cancelled or failed after a finished preview.
	ErrState = errors.New("importer: the import isn't in a state for that")
	// ErrChanged: apply of a revision that isn't the import's any more.
	ErrChanged = errors.New("importer: the import changed since it was looked at")
	// ErrNotRunning: cancel of an import that isn't running.
	ErrNotRunning = errors.New("importer: the import isn't running")
	// ErrNoSuchItem: no series at that position.
	ErrNoSuchItem = errors.New("importer: no such series in the import")
	// ErrItemState: the series can't be resolved that way in its state.
	ErrItemState = errors.New("importer: the series can't be resolved in its state")
	// ErrAttachState: sources are asked again only on an import that was
	// applied, with nothing left to apply.
	ErrAttachState = errors.New("importer: the import isn't applied")
	// ErrNothingToAttach: no series is waiting for its source.
	ErrNothingToAttach = errors.New("importer: no series is without its source")
	// ErrNoSuchEntry: the catalogue has no such entry the user may see.
	ErrNoSuchEntry = errors.New("importer: no such catalogue entry")
)

// NotAllowedError: the user's grants don't allow adding the work.
type NotAllowedError struct{ Reason string }

func (e *NotAllowedError) Error() string { return e.Reason }

// Why a series isn't applied, for the user.
const (
	whyHidden      = "the work is above your content rating limit or only on sources you may not use"
	whyMayNotAdd   = "your account may not add works"
	whySource      = "you may not use this source"
	whyEntryGone   = "the catalogue entry is gone or above your content rating limit"
	whyKeptOther   = "kept the series already attached on this source; chapters are placed by number"
	whyRejected    = "the series was detached from this work before, so it isn't attached again; chapters are placed by number"
	whyUnavailable = "the source didn't answer, so the series isn't attached; chapters are placed by number"
	whyNoAnswer    = "the source didn't answer for this series, so only the backup's title was looked up: choose the work, or match again later"
	whyGivenUp     = "the source had stopped answering, so it wasn't asked about this series: choose the work, or match again later"
	whyNotTried    = "the source had stopped answering, so it wasn't asked and the series isn't attached; chapters are placed by number"
	// whyNoAnswerOld was whyNoAnswer on imports previewed before.
	whyNoAnswerOld  = "the source didn't answer in time, so only the backup's title was looked up: choose the work"
	whyNoSuchSeries = "the source has no such series, so it isn't attached; chapters are placed by number"
	whyMayNotAttach = "reading imported; the series isn't attached: your account may not add works or fix matches, so chapters are placed by number"
	whyNotPlacedFmt = "%d chapters couldn't be placed: Panelarr has no such chapters"
	// At a source that rests (see queue.RestRule).
	whyResting   = "waiting for a source that keeps failing: if it stays so, the chapters are given up 24 hours after this was noticed"
	whyRestedFmt = "%d chapters couldn't be placed: " + whyRestedNote + ", so not all of the work's chapters are known; check the work for updates to try again"
	// Where nothing was listed, there is no saying what Panelarr has.
	whyNotListedFmt = "%d chapters couldn't be placed: " + whyUnlistedNote
	// PlaceableImportItems finds whyRestedFmt and whyNotListedFmt by these.
	whyRestedNote   = "the source keeps failing"
	whyUnlistedNote = "no chapters of the work are listed"
)

// Apply starts applying one of the user's imports, which must be in
// preview. With a revision, only an import that still has it.
func (s *Service) Apply(ctx context.Context, userID, id uuid.UUID, revision string) (db.Import, error) {
	imp, err := s.Get(ctx, userID, id)
	if err != nil {
		return db.Import{}, err
	}
	switch imp.State {
	case StatePreview, StateCancelled, StateFailed:
	default:
		return db.Import{}, ErrState
	}
	err = s.st.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		var err error
		imp, err = q.StartImportApply(ctx, db.StartImportApplyParams{ID: id, UserID: userID})
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return ErrState // its preview didn't finish, or it moved on meanwhile
		case isUniqueViolation(err):
			return ErrRunning
		case err != nil:
			return err
		}
		if err := q.UnqueueImportAttach(ctx, id); err != nil {
			return err
		}
		if revision != "" {
			// After the state changed: no choice can be made any more.
			now, err := q.ImportRevision(ctx, id)
			if err != nil {
				return err
			}
			if now != revision {
				return ErrChanged
			}
		}
		return s.enqueueApply(ctx, q, &imp)
	})
	if err != nil {
		return db.Import{}, err
	}
	s.log.InfoContext(ctx, "import applying", "component", "audit", "actor", userID, "import", id)
	return imp, nil
}

// enqueueApply queues the run of an import that is applying.
func (s *Service) enqueueApply(ctx context.Context, q *db.Queries, imp *db.Import) error {
	t, created, err := s.queue.EnqueueWith(ctx, q, queue.NewTask{
		Kind: KindApply, Payload: payload{ImportID: imp.ID}, DedupeKey: "import.apply." + imp.ID.String(),
		Priority: -10, CreatedBy: imp.UserID,
	})
	if err != nil {
		return err
	}
	if !created {
		// The previous apply's task is still live: cancelled, it runs
		// until its handler sees that. Reusing it would end this apply
		// with it, so the user tries again once it stopped.
		return ErrRunning
	}
	imp.TaskID = uuid.NullUUID{UUID: t.ID, Valid: true}
	return q.SetImportTask(ctx, db.SetImportTaskParams{ID: imp.ID, TaskID: imp.TaskID})
}

// Cancel stops one of the user's imports while it previews or applies.
// What was applied stays.
func (s *Service) Cancel(ctx context.Context, userID, id uuid.UUID) (db.Import, error) {
	imp, err := s.Get(ctx, userID, id)
	if err != nil {
		return db.Import{}, err
	}
	if imp.State != StatePreviewing && imp.State != StateApplying {
		return db.Import{}, ErrNotRunning
	}
	out, err := s.st.CancelImport(ctx, db.CancelImportParams{ID: id, UserID: userID})
	if errors.Is(err, pgx.ErrNoRows) {
		return db.Import{}, ErrNotRunning // ended meanwhile
	}
	if err != nil {
		return db.Import{}, err
	}
	// The task of the run that was cancelled: one may have ended and the next
	// begun since imp was read.
	if out.TaskID.Valid {
		if _, err := s.queue.Cancel(ctx, out.TaskID.UUID); err != nil && !errors.Is(err, queue.ErrFinished) && !errors.Is(err, queue.ErrNotFound) {
			s.log.WarnContext(ctx, "cancel import task", "import", id, "err", err)
		}
	}
	s.log.InfoContext(ctx, "import cancelled", "component", "audit", "actor", userID, "import", id)
	s.hub.Publish(EventFinished, FinishedEvent{ImportID: id, State: StateCancelled}, events.Audience{Users: []uuid.UUID{userID}})
	return out, nil
}

// handleApply goes through an import's series that apply hasn't reached
// yet, in file order, so an apply interrupted by a restart picks up where
// it stopped.
func (s *Service) handleApply(ctx context.Context, t *queue.Task) (any, error) {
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
	// A task whose run has ended can come again, if the server stopped before
	// the task was recorded as finished: a later run is not its to carry on.
	if imp.State != StateApplying || imp.TaskID.UUID != t.ID {
		return nil, nil
	}
	err = s.apply(ctx, t, imp)
	if err == nil {
		return nil, nil
	}
	if ctx.Err() == nil && t.Attempts >= t.MaxAttempts {
		if ferr := s.finishApply(context.WithoutCancel(ctx), imp, err.Error()); ferr != nil {
			// SettleStale ends it once the task is over.
			s.log.WarnContext(ctx, "finish import apply", "import", imp.ID, "err", ferr)
		}
	}
	return nil, err
}

func (s *Service) apply(ctx context.Context, t *queue.Task, imp db.Import) error {
	// The grants as they are now: they may have changed since the preview.
	v, err := s.viewer(ctx, imp.UserID)
	if err != nil {
		return err
	}
	prog, err := s.st.ImportApplyProgress(ctx, imp.ID)
	if err != nil {
		return err
	}
	done, total := int64(prog.Done), int64(prog.Total)
	report := s.reporter(t, imp, "applying", &done, &total)
	report(true)
	m := s.newMatcher(v)
	m.read = s.patient(imp.ID, internalOf(imp).Streaks, m.read)
	// Series a source didn't answer for before come last, as in the preview:
	// apply stops asking a source after a few that hang, and those would
	// otherwise take the others with them.
	late := append([]int32{}, internalOf(imp).Unanswered...)
	for _, isLate := range []bool{false, true} {
		after := int32(-1)
		for {
			// Stop when the import was cancelled or deleted meanwhile.
			cur, err := s.st.GetImportByID(ctx, imp.ID)
			if errors.Is(err, pgx.ErrNoRows) || (err == nil && cur.State != StateApplying) {
				return nil
			}
			if err != nil {
				return err
			}
			rows, err := s.st.ImportItemsToApply(ctx, db.ImportItemsToApplyParams{ImportID: imp.ID, After: after, Late: late, IsLate: isLate, Lim: 20})
			if err != nil {
				return err
			}
			if len(rows) == 0 {
				break
			}
			for _, it := range rows {
				if err := ctx.Err(); err != nil {
					return err // cancelled, or the server stops
				}
				after = it.Idx
				run := s.applyItem
				if it.Attach == attachQueued {
					run = s.attachItem
				}
				if err := run(ctx, m, imp, it); err != nil {
					return err
				}
				done++
				report(false)
				if s.afterApplyItem != nil {
					s.afterApplyItem(it.Idx)
				}
			}
		}
	}
	report(true)
	return s.finishApply(ctx, imp, "")
}

// reporter reports an import task's progress: on the task, and as
// import.progress to the user, throttled.
func (s *Service) reporter(t *queue.Task, imp db.Import, phase string, done, total *int64) func(force bool) {
	var last time.Time
	return func(force bool) {
		t.SetProgress(queue.Progress{Phase: phase, Done: *done, Total: *total, Unit: "series"})
		if force || time.Since(last) >= progressEvery {
			last = time.Now()
			s.hub.Publish(EventProgress, ProgressEvent{ImportID: imp.ID, Done: *done, Total: *total}, events.Audience{Users: []uuid.UUID{imp.UserID}})
		}
	}
}

// finishApply ends an apply and tells the user. With a message it failed,
// unless every series was gone through all the same: then it was only its end
// that couldn't be recorded before. An error means that the
// end isn't recorded: the task has to come again.
func (s *Service) finishApply(ctx context.Context, imp db.Import, message string) error {
	end, err := s.endRun(ctx, func(q *db.Queries) (db.Import, error) {
		p := db.FinishImportApplyParams{ID: imp.ID, State: StateDone}
		if message != "" {
			left, err := q.ImportHasItemsToApply(ctx, imp.ID)
			if err != nil {
				return db.Import{}, err
			}
			if left {
				p.State, p.Message = StateFailed, message
			}
		}
		return q.FinishImportApply(ctx, p)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // cancelled or deleted meanwhile
	}
	if err != nil {
		return err
	}
	s.log.InfoContext(ctx, "import applied", "component", "audit", "actor", imp.UserID, "import", imp.ID, "state", end.State)
	s.hub.Publish(EventFinished, FinishedEvent{ImportID: imp.ID, State: end.State}, events.Audience{Users: []uuid.UUID{imp.UserID}})
	return nil
}

// prepared is a series ready for its chapters: the work in the user's
// library and the source series attached when it could be.
type prepared struct {
	outcome, message, entryID string
	workID                    uuid.NullUUID
	// sourceID is set when the backup's series is the work's attached
	// series on it: chapters are then placed by key first.
	sourceID string
	// changed: the entry was added or the series attached; added: this
	// import added it to the user's library.
	changed, added bool
	// unanswered: the source didn't answer, so it can be asked again.
	unanswered bool
}

// prepareItem checks the user's grants as they are now, adds the work to
// their library when it isn't there yet and attaches the backup's series
// when the rules allow. outcome is set only when the series can't be
// applied.
func (s *Service) prepareItem(ctx context.Context, m *matcher, it db.ImportItem) (prepared, error) {
	p := prepared{entryID: it.EntryID, workID: it.WorkID}
	refuse := func(why string) (prepared, error) {
		p.outcome, p.message = OutcomeNotAllowed, why
		return p, nil
	}
	si, err := m.source(ctx, it.SourceCompatID)
	if err != nil {
		return prepared{}, err
	}
	if !p.workID.Valid && p.entryID != "" {
		w, err := s.st.GetWorkByEntry(ctx, p.entryID)
		switch {
		case err == nil:
			p.workID = uuid.NullUUID{UUID: w.ID, Valid: true}
		case !errors.Is(err, pgx.ErrNoRows):
			return prepared{}, err
		}
	}
	inLibrary := false
	if p.workID.Valid {
		w, err := s.openWork(ctx, m.v, p.workID.UUID)
		switch {
		case errors.Is(err, library.ErrNotFound):
			why, err := s.workRefusal(ctx, m.v, p.workID.UUID)
			if err != nil {
				return prepared{}, err
			}
			return refuse(why)
		case err != nil:
			return prepared{}, err
		}
		inLibrary, p.entryID, p.workID.UUID = w.InLibrary, w.MetaEntryID.String, w.ID
	}
	if p.entryID == "" && !p.workID.Valid {
		p.outcome, p.message = OutcomeNotFound, ""
		return p, nil
	}
	if !inLibrary {
		if !m.v.Grants.MayAdd {
			return refuse(whyMayNotAdd)
		}
		if si.state == sourceNotAllowed {
			return refuse(whySource)
		}
		if !it.Added {
			// First, so an apply interrupted right after adding it still
			// knows that it did.
			if err := s.st.SetImportItemAdded(ctx, db.SetImportItemAddedParams{ImportID: it.ImportID, Idx: it.Idx}); err != nil {
				return prepared{}, err
			}
		}
		var addedAt *time.Time
		if it.AddedAt != nil {
			at := earliest(*it.AddedAt, s.now())
			addedAt = &at
		}
		opts := library.AddOptions{AddedAt: addedAt, Bulk: true}
		var added library.Added
		if p.entryID == "" {
			added, err = s.lib.AddExisting(ctx, m.v, p.workID.UUID, opts)
		} else {
			added, err = s.lib.AddWith(ctx, m.v, p.entryID, nil, opts)
		}
		switch {
		case errors.Is(err, library.ErrNotFound):
			why, err := s.workRefusal(ctx, m.v, p.workID.UUID)
			if err != nil {
				return prepared{}, err
			}
			return refuse(why)
		case errors.Is(err, meta.ErrNotFound):
			why, err := s.entryRefusal(ctx, m.v, p.entryID)
			if err != nil {
				return prepared{}, err
			}
			if why == "" {
				why = whyEntryGone
			}
			return refuse(why)
		case err != nil:
			return prepared{}, err
		}
		p.workID = uuid.NullUUID{UUID: added.Work.ID, Valid: true}
		p.added = added.New
	} else {
		p.added = it.Added // by an attempt that was interrupted
	}
	p.changed = p.added
	if si.usable != nil && !mayAttach(m.v) {
		// Works are shared: attaching changes them for everyone, which
		// this user may do neither by adding (may_add) nor by fixing
		// matches (may_manage_matches). Their reading still goes on the
		// work's chapters: by key when this very series is attached
		// already, else by number.
		cur, err := s.st.AttachedOnSource(ctx, db.AttachedOnSourceParams{WorkID: p.workID.UUID, SourceID: si.usable.ID})
		switch {
		case err == nil && cur.Key == it.SeriesKey:
			p.sourceID = si.usable.ID
		case err == nil || errors.Is(err, pgx.ErrNoRows):
			p.message = whyMayNotAttach
		default:
			return prepared{}, err
		}
		return p, nil
	}
	if si.usable != nil {
		state, why, err := s.attachSource(ctx, m, it, p.workID.UUID, si.usable.ID)
		if err != nil {
			return prepared{}, err
		}
		switch state {
		case library.ImportAttached:
			p.changed, p.sourceID = true, si.usable.ID
		case library.ImportAttachedBefore:
			p.sourceID = si.usable.ID
		default:
			p.message = why
			p.unanswered = why == whyUnavailable || why == whyNotTried
		}
	}
	return p, nil
}

// attachSource is AttachImported for an import's series. When the series
// isn't attached, why says so.
func (s *Service) attachSource(ctx context.Context, m *matcher, it db.ImportItem, workID uuid.UUID, sourceID string) (state, why string, err error) {
	var failed error
	read := func(ctx context.Context, pv plugins.Viewer, ref library.SourceRef) (*sourcev1.Series, error) {
		se, err := m.read(ctx, pv, ref)
		if failed = err; err != nil && !errors.Is(err, errGivenUp) && !noSuchSeries(err) && ctx.Err() == nil {
			s.noteUnanswered(ctx, it.ImportID, it.Idx)
		}
		return se, err
	}
	state, err = s.lib.AttachImported(ctx, m.v, workID, sourceID, it.SeriesKey, read)
	if err != nil {
		return "", "", err
	}
	switch {
	case state == library.ImportKeptOther:
		why = whyKeptOther
	case state == library.ImportRejected:
		why = whyRejected
	case state != library.ImportUnavailable:
	case errors.Is(failed, errGivenUp):
		why = whyNotTried
	case noSuchSeries(failed) && s.stillOffered(ctx, m, sourceID):
		why = whyNoSuchSeries
	default:
		why = whyUnavailable
	}
	return state, why, nil
}

// mayAttach: v may attach a series to a shared work, as adding it with a
// source (may_add) or fixing its matches (may_manage_matches) would.
func mayAttach(v library.Viewer) bool {
	return v.Grants.MayAdd || v.Grants.MayManageMatches
}

// applyItem applies one series: its work and source series, then its
// chapters' reading, recorded with the series in one transaction.
func (s *Service) applyItem(ctx context.Context, m *matcher, imp db.Import, it db.ImportItem) error {
	p, err := s.prepareItem(ctx, m, it)
	if err != nil {
		return err
	}
	waiting := false
	err = s.st.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		if p.outcome == "" {
			if err := lockWork(ctx, q, p.workID.UUID); err != nil {
				return err
			}
		}
		row, err := q.LockImportItem(ctx, db.LockImportItemParams{ImportID: it.ImportID, Idx: it.Idx})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // deleted meanwhile
		}
		if err != nil {
			return err
		}
		if r := row.ImportItem.Result; r == ResultApplied || r == ResultAlreadyImported {
			return nil // applied meanwhile (a resolve)
		}
		fin := db.FinishImportItemParams{
			ImportID: it.ImportID, Idx: it.Idx, Outcome: p.outcome, WorkID: p.workID, EntryID: p.entryID,
			SourceID: p.sourceID, Message: p.message, PendingChapters: nil, Added: p.added,
		}
		if p.unanswered {
			fin.Attach = attachWanted
		}
		if p.outcome != "" {
			// Not applied: keep what the preview found.
			fin.WorkID, fin.EntryID, fin.SourceID = it.WorkID, it.EntryID, it.SourceID
			return q.FinishImportItem(ctx, fin)
		}
		var chs []Chapter
		if err := json.Unmarshal(it.Chapters, &chs); err != nil {
			return err
		}
		var res placement
		var deadline *time.Time
		if it.List != nil {
			lp, err := s.placeList(ctx, q, imp.UserID, it, p.workID.UUID, chs, nil, false, imp.CreatedAt, s.now())
			if err != nil {
				return err
			}
			res, fin.ReadNumbers, fin.ReadMarked = lp.placement, lp.readNumbers, lp.marked
			if lp.keptUnread > 0 {
				fin.Message = joinMessage(fin.Message, fmt.Sprintf(whyKeptUnreadFmt, lp.keptUnread))
			}
		} else {
			if deadline, _, err = s.pendingDeadline(ctx, q, p.workID.UUID, nil, false); err != nil {
				return err
			}
			if res, err = s.place(ctx, q, imp.UserID, p.workID.UUID, p.sourceID, it.SeriesKey, chs, imp.CreatedAt); err != nil {
				return err
			}
		}
		fin.Placed, fin.Unplaced = res.placed, res.unplaced
		if err := res.count(ctx, q, it.ImportID); err != nil {
			return err
		}
		if err := res.setPending(&fin.Pending, &fin.PendingChapters, &fin.PendingUntil, deadline); err != nil {
			return err
		}
		fin.Outcome, fin.Result = it.Outcome, ResultAlreadyImported
		if p.changed || res.changed > 0 || len(res.pending) > 0 {
			fin.Result = ResultApplied
		}
		if res.unplaced > 0 && len(res.pending) == 0 {
			fin.Message = joinMessage(fin.Message, fmt.Sprintf(whyNotPlacedFmt, res.unplaced))
		}
		// A list's placing holds the work's chapters in place, so nothing
		// can have come in between.
		waiting = fin.Pending > 0 && it.List == nil
		if err := q.FinishImportItem(ctx, fin); err != nil || !waiting {
			return err
		}
		return s.keepLooking(ctx, q, it.ImportID, imp.UserID)
	})
	if err != nil || !waiting {
		return err
	}
	// The work's chapters may have been rebuilt after place looked for them
	// and before the commit above: WorkChaptersChanged saw nothing waiting
	// then, so nobody would place them until import.pending's next try. Now
	// that what waits is visible, look once more. The series is applied
	// either way: an error here is left to import.pending.
	if _, _, _, err := s.placePending(ctx, it.ImportID, it.Idx, false); err != nil {
		s.log.WarnContext(ctx, "place imported chapters after apply", "import", it.ImportID, "idx", it.Idx, "err", err)
	}
	return nil
}

// placement is what placing a series' chapters did.
type placement struct {
	placed, unplaced int32
	// pending are the chapters to place later.
	pending []Chapter
	// changed counts progress rows and bookmarks written.
	changed int64
	// clamped counts read times from the future, capped at now.
	clamped int32
	// droppedDates counts exact dates of a list left out so that
	// "continue" doesn't move back.
	droppedDates int32
}

// count adds the read times placing capped or dropped to the import's
// report.
func (r placement) count(ctx context.Context, q *db.Queries, importID uuid.UUID) error {
	if r.droppedDates > 0 {
		if err := q.AddImportDroppedDates(ctx, db.AddImportDroppedDatesParams{ID: importID, Dropped: r.droppedDates}); err != nil {
			return err
		}
	}
	if r.clamped == 0 {
		return nil
	}
	return q.AddImportClampedTimes(ctx, db.AddImportClampedTimesParams{ID: importID, Clamped: r.clamped})
}

func (r placement) setPending(n *int32, raw *[]byte, until **time.Time, deadline *time.Time) error {
	*n, *raw, *until = int32(len(r.pending)), nil, nil //nolint:gosec // a series' chapters
	if len(r.pending) == 0 {
		return nil
	}
	b, err := json.Marshal(r.pending)
	if err != nil {
		return err
	}
	*raw, *until = b, deadline
	return nil
}

// pendingDeadline is until when chapters wait on a work, given the
// deadline they have now (nil: none yet). There is none while the work's
// matching or first check is still to come; PendingFor starts when a look
// finds that over, however it ended: chapters listed, no source for the
// work, a check that failed for good or one that was cancelled. It starts
// too when all that is still to come waits at a source that rests, which
// resting says: that may last for ever. waited says that the current
// deadline was started by such a rest: once that is over it counts no more,
// so a rest that ends late leaves PendingFor all the same.
func (s *Service) pendingDeadline(ctx context.Context, q *db.Queries, workID uuid.UUID, current *time.Time, waited bool) (until *time.Time, resting bool, err error) {
	live, resting, err := s.workStart(ctx, q, workID)
	switch {
	case err != nil:
		return nil, false, err
	case live && !resting:
		return nil, false, nil
	case current != nil && (resting || !waited):
		return current, resting, nil
	}
	d := s.now().Add(PendingFor)
	return &d, resting, nil
}

// workStart says whether a work's matching or a first check of it is queued
// or running, and if so whether all of it waits for a source that rests.
func (s *Service) workStart(ctx context.Context, q *db.Queries, workID uuid.UUID) (live, resting bool, err error) {
	tasks, err := q.WorkStartTasks(ctx, workID)
	if err != nil {
		return false, false, err
	}
	for i := range tasks {
		if !s.queue.Waits(&tasks[i]) {
			return true, false, nil
		}
	}
	return len(tasks) > 0, len(tasks) > 0, nil
}

// mark is the reading to write on one Panelarr chapter, merged from the
// backup's chapters placed on it (two copies of one chapter, say).
type mark struct {
	progress, read bool
	page           int32
	at             time.Time
	// dated: at is a time from the backup. An undated mark has only the
	// upload's time, which says nothing about when it was read: it may
	// add a row or a read flag, never move Panelarr's page or time.
	dated               bool
	bookmark, markDated bool
	markAt              time.Time
}

// newer: a time at (from the backup when dated) beats the one a mark
// has (if it has one, from the backup when haveDated). A dated time beats
// the upload's time stamped on undated reading; else the later one wins.
func newer(have bool, haveAt time.Time, haveDated bool, at time.Time, dated bool) bool {
	if !have || dated != haveDated {
		return !have || dated
	}
	return at.After(haveAt)
}

// place writes a series' reading on its work's chapters for the user: by
// the source's chapter key when the backup's series is attached
// (sourceID), else by chapter number. Chapters it can't place yet are
// returned as pending, except those it never could (no number, and no key
// to go by), which count as unplaced. Reading is written with the import
// upsert: it never loses newer reading in Panelarr.
func (s *Service) place(ctx context.Context, q *db.Queries, userID, workID uuid.UUID, sourceID, seriesKey string, chs []Chapter, undated time.Time) (placement, error) {
	var out placement
	if len(chs) == 0 {
		return out, nil
	}
	// A list's placing and bulk marking take this lock too: without it they
	// and this lock the same progress rows in different orders.
	if err := q.LockReading(ctx, db.LockReadingParams{UserID: userID, WorkID: workID}); err != nil {
		return out, err
	}
	byKey := map[string]uuid.UUID{}
	if sourceID != "" {
		keys := make([]string, len(chs))
		for i, c := range chs {
			keys[i] = c.Key
		}
		rows, err := q.ChaptersBySourceKey(ctx, db.ChaptersBySourceKeyParams{WorkID: workID, SourceID: sourceID, SeriesKey: seriesKey, Keys: keys})
		if err != nil {
			return out, err
		}
		for _, r := range rows {
			byKey[r.Key] = r.ChapterID
		}
	}
	nums, err := q.ChapterNumbers(ctx, workID)
	if err != nil {
		return out, err
	}
	byNumber := make(map[float64]uuid.UUID, len(nums))
	for _, r := range nums {
		byNumber[r.Number] = r.ID
	}
	now := s.now()
	marks := map[uuid.UUID]*mark{}
	var order []uuid.UUID
	for _, c := range chs {
		id, ok := byKey[c.Key]
		if !ok && c.Number >= 0 {
			id, ok = byNumber[number(c.Number)]
		}
		if !ok {
			if c.Number < 0 && sourceID == "" {
				out.unplaced++
			} else {
				out.pending = append(out.pending, c)
			}
			continue
		}
		out.placed++
		if c.ReadAt != 0 && time.UnixMilli(c.ReadAt).After(now) {
			out.clamped++
		}
		mk := marks[id]
		if mk == nil {
			mk = &mark{}
			marks[id] = mk
			order = append(order, id)
		}
		at, dated := readTime(c.ReadAt, undated, now)
		if c.Read || c.Page > 0 {
			if newer(mk.progress, mk.at, mk.dated, at, dated) {
				mk.at, mk.dated, mk.page = at, dated, int32(min(c.Page, math.MaxInt32)) //nolint:gosec // clamped
			}
			mk.progress = true
			mk.read = mk.read || c.Read
		}
		if c.Bookmark {
			if newer(mk.bookmark, mk.markAt, mk.markDated, at, dated) {
				mk.markAt, mk.markDated = at, dated
			}
			mk.bookmark = true
		}
	}
	slices.SortFunc(order, func(a, b uuid.UUID) int { return slices.Compare(a[:], b[:]) })
	pp := db.ImportProgressParams{UserID: userID}
	up := db.ImportUndatedProgressParams{UserID: userID}
	bp := db.ImportBookmarksParams{UserID: userID}
	for _, id := range order {
		mk := marks[id]
		switch {
		case mk.progress && mk.dated:
			pp.ChapterIds = append(pp.ChapterIds, id)
			pp.Pages = append(pp.Pages, mk.page)
			pp.Completed = append(pp.Completed, mk.read)
			pp.ReadAt = append(pp.ReadAt, mk.at)
		case mk.progress:
			up.ChapterIds = append(up.ChapterIds, id)
			up.Pages = append(up.Pages, mk.page)
			up.Completed = append(up.Completed, mk.read)
			up.ReadAt = append(up.ReadAt, mk.at)
		}
		if mk.bookmark {
			bp.ChapterIds = append(bp.ChapterIds, id)
			bp.CreatedAt = append(bp.CreatedAt, mk.markAt)
		}
	}
	if len(pp.ChapterIds) > 0 {
		n, err := q.ImportProgress(ctx, pp)
		if err != nil {
			return out, err
		}
		out.changed += n
	}
	if len(up.ChapterIds) > 0 {
		n, err := q.ImportUndatedProgress(ctx, up)
		if err != nil {
			return out, err
		}
		out.changed += n
	}
	if len(bp.ChapterIds) > 0 {
		n, err := q.ImportBookmarks(ctx, bp)
		if err != nil {
			return out, err
		}
		out.changed += n
	}
	return out, nil
}

// number is a backup's chapter number (a float32) as the float64 Panelarr
// stores: by its shortest decimal form, so 1.1 stays 1.1.
func number(f float32) float64 {
	n, err := strconv.ParseFloat(strconv.FormatFloat(float64(f), 'g', -1, 32), 64)
	if err != nil {
		return float64(f)
	}
	return n
}

// readTime is a chapter's last-read time and whether the backup had one:
// undated marks get undated (the import's upload), and a time in the
// future (a wrong clock, or a crafted file) is now, so it can't outrank
// later reading forever.
func readTime(ms int64, undated, now time.Time) (time.Time, bool) {
	if ms == 0 {
		return earliest(undated, now), false
	}
	return earliest(time.UnixMilli(ms).UTC(), now), true
}

func earliest(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

func joinMessage(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}

// keepLooking makes sure an import's waiting chapters are retried, and given up
// on once their deadline is past (PendingFor). Whoever makes a series of a
// backup wait calls it last in the same transaction, so that no series waits
// without a live import.pending, whatever stops the run or the server. A look
// that is queued is brought forward; one that runs goes on after its pause.
func (s *Service) keepLooking(ctx context.Context, q *db.Queries, importID, userID uuid.UUID) error {
	if err := q.LockImportLook(ctx, importID); err != nil {
		return err
	}
	_, _, err := s.queue.EnqueueWith(ctx, q, queue.NewTask{
		Kind: KindPending, Payload: payload{ImportID: importID}, DedupeKey: "import.pending." + importID.String(),
		Priority: -10, CreatedBy: userID, RunAfter: s.now().Add(pendingBackoff(1)),
	})
	return err
}

// endLooking ends an import's look for good when nothing waits any more, and
// reports whether it did. Its key is freed with that, so a series that starts
// to wait from then on gets a new look.
func (s *Service) endLooking(ctx context.Context, t *queue.Task, importID uuid.UUID) (bool, error) {
	ended := false
	err := s.st.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		if err := q.LockImportLook(ctx, importID); err != nil {
			return err
		}
		rows, err := q.PendingImportItemsOfImport(ctx, importID)
		if err != nil || len(rows) > 0 {
			return err // one started to wait during this look
		}
		ended = true
		return s.queue.ReleaseKey(ctx, q, t.ID)
	})
	return ended && err == nil, err
}

// ResumeLooking queues a look for the imports whose series wait without one:
// an earlier version lost it when the server stopped at the wrong moment, or
// somebody cancelled the task. Call it at startup. A look only reads what
// Panelarr has, and asks no source. It returns how many were queued.
func (s *Service) ResumeLooking(ctx context.Context) (int, error) {
	rows, err := s.st.ImportsWithoutLook(ctx)
	if err != nil {
		return 0, err
	}
	for i, r := range rows {
		if err := s.st.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
			return s.keepLooking(ctx, q, r.ID, r.UserID)
		}); err != nil {
			return i, err
		}
	}
	if len(rows) > 0 {
		s.log.InfoContext(ctx, "looking again for the chapters imports wait for", "imports", len(rows))
	}
	return len(rows), nil
}

// ResumeChoices starts a run for the applied imports with a series that was
// chosen for and not applied: the server stopped in between. Call it at
// startup. It returns how many runs it queued; a user who has another import
// running gets theirs at a later start.
func (s *Service) ResumeChoices(ctx context.Context) (int, error) {
	ids, err := s.st.ImportsWithUnappliedChoice(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, id := range ids {
		err := s.st.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
			imp, err := q.StartImportChoices(ctx, id)
			if err != nil {
				return err
			}
			return s.enqueueApply(ctx, q, &imp)
		})
		switch {
		case err == nil:
			n++
		case errors.Is(err, pgx.ErrNoRows), errors.Is(err, ErrRunning), isUniqueViolation(err):
		default:
			return n, err
		}
	}
	if n > 0 {
		s.log.InfoContext(ctx, "applying series chosen before the server stopped", "imports", n)
	}
	return n, nil
}

// pendingBackoff is the wait before the attempt-th retry of waiting
// chapters: 5 minutes, doubling, at most 3 hours.
func pendingBackoff(attempt int32) time.Duration {
	d := 5 * time.Minute
	for i := int32(1); i < attempt && d < 3*time.Hour; i++ {
		d *= 2
	}
	return min(d, 3*time.Hour)
}

// placeable lists the applied series with reading for a work's chapters, and
// those whose given up chapters are to be reported anew (Stale).
func (s *Service) placeable(ctx context.Context, workID uuid.UUID) ([]db.PlaceableImportItemsRow, error) {
	return s.st.PlaceableImportItems(ctx, db.PlaceableImportItemsParams{WorkID: workID, RestedNote: whyRestedNote, UnlistedNote: whyUnlistedNote})
}

// WorkChaptersChanged queues placing the reading imports have for a work's
// chapters, after those were rebuilt. Cheap when there is nothing to place.
func (s *Service) WorkChaptersChanged(ctx context.Context, workID uuid.UUID) {
	rows, err := s.placeable(ctx, workID)
	if err != nil || len(rows) == 0 {
		if err != nil && ctx.Err() == nil {
			s.log.WarnContext(ctx, "pending imports of a work", "work", workID, "err", err)
		}
		return
	}
	if _, _, err := s.queue.Enqueue(context.WithoutCancel(ctx), queue.NewTask{
		Kind: KindPlace, Payload: placePayload{WorkID: workID}, DedupeKey: "import.place." + workID.String(), Priority: -5,
		// A running one may have looked already.
		Again: true,
	}); err != nil {
		s.log.WarnContext(ctx, "queue placing imported chapters", "work", workID, "err", err)
	}
}

type placePayload struct {
	WorkID uuid.UUID `json:"work_id"`
}

func (s *Service) handlePlace(ctx context.Context, t *queue.Task) (any, error) {
	var p placePayload
	if err := t.Decode(&p); err != nil {
		return nil, queue.Permanent(err)
	}
	rows, err := s.placeable(ctx, p.WorkID)
	if err != nil {
		return nil, err
	}
	synced := placedFor{s: s}
	synced.work(p.WorkID)
	defer synced.publish()
	for _, r := range rows {
		_, _, owner, err := s.placePending(ctx, r.ImportID, r.Idx, r.Stale)
		if err != nil {
			return nil, err
		}
		synced.add(owner)
	}
	return map[string]int{"series": len(rows)}, nil
}

func (s *Service) handlePending(ctx context.Context, t *queue.Task) (any, error) {
	var p payload
	if err := t.Decode(&p); err != nil {
		return nil, queue.Permanent(err)
	}
	if t.DedupeKey == "" {
		return nil, nil // it had ended; the server stopped before recording that
	}
	rows, err := s.st.PendingImportItemsOfImport(ctx, p.ImportID)
	if err != nil {
		return nil, err
	}
	var next *time.Time
	waiting := 0
	// A work at a time, so that each is told of once, as soon as its series
	// are through: all at the end would be a burst.
	slices.SortStableFunc(rows, func(a, b db.PendingImportItemsOfImportRow) int {
		return slices.Compare(a.WorkID.UUID[:], b.WorkID.UUID[:])
	})
	synced := placedFor{s: s}
	defer synced.publish()
	for _, r := range rows {
		synced.work(r.WorkID.UUID)
		// A series without a deadline whose work is still to be matched or
		// first checked has nothing to do here: chapters that arrive are
		// placed by import.place. Looking at each of thousands costs far
		// more than asking this.
		if r.PendingUntil == nil {
			live, resting, err := s.workStart(ctx, s.st.Queries, r.WorkID.UUID)
			if err != nil {
				return nil, err
			}
			if live && !resting {
				waiting++
				continue
			}
		}
		left, until, owner, err := s.placePending(ctx, p.ImportID, r.Idx, false)
		if err != nil {
			return nil, err
		}
		synced.add(owner)
		if left > 0 {
			waiting++
			if until != nil && (next == nil || until.Before(*next)) {
				next = until
			}
		}
	}
	if waiting == 0 {
		if s.beforeLookEnds != nil {
			s.beforeLookEnds()
		}
		if ended, err := s.endLooking(ctx, t, p.ImportID); err != nil || ended {
			return nil, err
		}
	}
	// Again later; once the deadline is past, the next attempt gives up.
	wait := pendingBackoff(t.Attempts + 1)
	if next != nil {
		wait = min(wait, max(next.Sub(s.now()), 0)+time.Second)
	}
	s.log.DebugContext(ctx, "imported chapters still waiting", "import", p.ImportID, "series", waiting)
	return nil, &queue.RetryAfterError{Err: errors.New(queue.ReasonChaptersWaiting), After: wait}
}

// placedFor collects who got reading placed on one work after their import
// ran, and tells their open apps with progress.synced. Only what has
// committed is added.
type placedFor struct {
	s      *Service
	workID uuid.UUID
	users  []uuid.UUID
}

// work turns to the next work.
func (p *placedFor) work(id uuid.UUID) {
	if id != p.workID {
		p.publish()
		p.workID = id
	}
}

// add notes that the user got something placed; uuid.Nil: nobody did.
func (p *placedFor) add(userID uuid.UUID) {
	if userID != uuid.Nil && !slices.Contains(p.users, userID) {
		p.users = append(p.users, userID)
	}
}

func (p *placedFor) publish() {
	for _, u := range p.users {
		p.s.hub.Publish("progress.synced", map[string]any{"work_id": p.workID}, events.Audience{Users: []uuid.UUID{u}})
	}
	p.users = nil
}

// placePending places a series' waiting chapters that its work has now,
// and returns how many still wait and until when (nil while the work's
// matching or first check is still to come). Past its deadline, the rest
// are given up and reported: they no longer count as waiting, but are kept,
// and wait again once the work has one of them. stale asks to report them
// anew (see PlaceableImportItems). owner is the import's user when chapters
// were placed.
func (s *Service) placePending(ctx context.Context, importID uuid.UUID, idx int32, stale bool) (left int32, until *time.Time, owner uuid.UUID, err error) {
	cur, err := s.st.GetImportItem(ctx, db.GetImportItemParams{ImportID: importID, Idx: idx})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !cur.WorkID.Valid) {
		return 0, nil, uuid.Nil, nil // deleted, or its work was
	}
	if err != nil {
		return 0, nil, uuid.Nil, err
	}
	err = s.st.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		if err := lockWork(ctx, q, cur.WorkID.UUID); err != nil {
			return err
		}
		row, err := q.LockImportItem(ctx, db.LockImportItemParams{ImportID: importID, Idx: idx})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		it := row.ImportItem
		if it.WorkID != cur.WorkID {
			return errWorkGone
		}
		if it.List != nil {
			if it.Result != ResultApplied && it.Result != ResultAlreadyImported {
				return nil
			}
			var placed int32
			left, placed, err = s.placeWaitingList(ctx, q, row.UserID, it, row.ImportCreatedAt)
			if placed > 0 {
				owner = row.UserID
			}
			return err
		}
		// Set while the chapters are given up: the series as it is.
		var givenUp *db.ImportItem
		if it.Pending == 0 {
			if it.PendingUntil == nil {
				return nil // nothing was given up
			}
			kept := it
			givenUp = &kept
			if err := waitAgain(&it); err != nil {
				return err
			}
		}
		upd := db.SetImportItemPendingParams{ImportID: importID, Idx: idx, Placed: it.Placed, Unplaced: it.Unplaced}
		deadline, resting, err := s.pendingDeadline(ctx, q, it.WorkID.UUID, it.PendingUntil, strings.Contains(it.Message, whyResting))
		if err != nil {
			return err
		}
		upd.Message = dropNote(it.Message, whyResting)
		// Past its deadline, what is there is still placed first: nothing may
		// have looked since it arrived.
		over := deadline != nil && !s.now().Before(*deadline)
		if resting && !over {
			upd.Message = joinMessage(upd.Message, whyResting)
		}
		var chs []Chapter
		if err := json.Unmarshal(it.PendingChapters, &chs); err != nil {
			return err
		}
		res, err := s.place(ctx, q, row.UserID, it.WorkID.UUID, it.SourceID, it.SeriesKey, chs, row.ImportCreatedAt)
		if err != nil {
			return err
		}
		if givenUp != nil && res.placed == 0 && res.unplaced == 0 {
			// None of them is there: they stay as they are.
			if !stale || resting {
				return nil
			}
			return reportAnew(ctx, q, *givenUp)
		}
		if !over && res.placed == 0 && res.unplaced == 0 && deadline == it.PendingUntil && upd.Message == it.Message && givenUp == nil {
			left, until = it.Pending, deadline
			return nil // nothing new
		}
		if res.placed > 0 {
			owner = row.UserID
		}
		upd.Placed += res.placed
		upd.Unplaced += res.unplaced
		if err := res.count(ctx, q, importID); err != nil {
			return err
		}
		if err := res.setPending(&upd.Pending, &upd.PendingChapters, &upd.PendingUntil, deadline); err != nil {
			return err
		}
		if over && upd.Pending > 0 {
			// Given up: nothing waits, but time passing alone never drops
			// reading. PlaceableImportItems finds it by the deadline that
			// stays.
			kept := upd.Pending
			upd.Pending = 0
			// Counted again below.
			upd.Message = dropNote(upd.Message, fmt.Sprintf(whyNotPlacedFmt, it.Unplaced))
			if resting {
				if upd.Unplaced > 0 {
					upd.Message = joinMessage(upd.Message, fmt.Sprintf(whyNotPlacedFmt, upd.Unplaced))
				}
				upd.Message = joinMessage(upd.Message, fmt.Sprintf(whyRestedFmt, kept))
				upd.Unplaced += kept
			} else {
				upd.Unplaced += kept
				listed, err := q.WorkHasChapters(ctx, it.WorkID.UUID)
				if err != nil {
					return err
				}
				upd.Message = joinMessage(upd.Message, notPlaced(upd.Unplaced, listed))
			}
			return q.SetImportItemPending(ctx, upd)
		}
		if upd.Pending == 0 {
			upd.Message = dropNote(upd.Message, whyResting)
		}
		left, until = upd.Pending, upd.PendingUntil
		if err := q.SetImportItemPending(ctx, upd); err != nil || upd.Pending == 0 || givenUp == nil {
			return err
		}
		// They wait again: the look that gave up may have been the last one.
		return s.keepLooking(ctx, q, importID, row.UserID)
	})
	if err != nil {
		owner = uuid.Nil // rolled back
	}
	return left, until, owner, err
}

// waitAgain makes given up chapters wait like before (see placePending).
func waitAgain(it *db.ImportItem) error {
	var kept []Chapter
	if err := json.Unmarshal(it.PendingChapters, &kept); err != nil {
		return err
	}
	n := int32(len(kept)) //nolint:gosec // a series' chapters
	it.Message = dropGivenUp(it.Message, it.Unplaced, n)
	it.Unplaced, it.Pending, it.PendingUntil = max(it.Unplaced-n, 0), n, nil
	if it.Unplaced > 0 {
		it.Message = joinMessage(it.Message, fmt.Sprintf(whyNotPlacedFmt, it.Unplaced))
	}
	return nil
}

// reportAnew brings the message about given up chapters up to date with what
// the work's series have listed since. The chapters stay as they are.
func reportAnew(ctx context.Context, q *db.Queries, it db.ImportItem) error {
	var kept []Chapter
	if err := json.Unmarshal(it.PendingChapters, &kept); err != nil {
		return err
	}
	listed, err := q.WorkHasChapters(ctx, it.WorkID.UUID)
	if err != nil {
		return err
	}
	message := dropGivenUp(it.Message, it.Unplaced, int32(len(kept))) //nolint:gosec // a series' chapters
	return q.SetImportItemPending(ctx, db.SetImportItemPendingParams{
		ImportID: it.ImportID, Idx: it.Idx, Placed: it.Placed, Unplaced: it.Unplaced,
		PendingChapters: it.PendingChapters, PendingUntil: it.PendingUntil,
		Message: joinMessage(message, notPlaced(it.Unplaced, listed)),
	})
}

// notPlaced says that n chapters couldn't be placed, on a work with listed
// chapters or without any.
func notPlaced(n int32, listed bool) string {
	if !listed {
		return fmt.Sprintf(whyNotListedFmt, n)
	}
	return fmt.Sprintf(whyNotPlacedFmt, n)
}

// dropGivenUp takes out of a message what it says about unplaced chapters,
// kept of them given up.
func dropGivenUp(message string, unplaced, kept int32) string {
	for _, note := range []string{
		fmt.Sprintf(whyRestedFmt, kept), fmt.Sprintf(whyNotPlacedFmt, unplaced-kept),
		notPlaced(unplaced, true), notPlaced(unplaced, false),
	} {
		message = dropNote(message, note)
	}
	return message
}

// Resolution is the user's choice for a series: a catalogue entry, or
// skipping it.
type Resolution struct {
	EntryID string
	Skip    bool
}

// Resolve sets the work of one of an import's series by hand, or skips it.
// A series that goes to a work without a metadata entry takes an entry in
// place of it, and a choice that is refused leaves it as it was. Before apply the choice waits for apply; after, the series is applied
// right away. While a list's preview is stopped early, no entry can be
// chosen: nothing was applied yet, and the preview can go on. A series that
// isn't matched yet can't be skipped either: the preview would match it.
func (s *Service) Resolve(ctx context.Context, userID, id uuid.UUID, idx int32, r Resolution) (db.ImportItem, error) {
	return s.resolve(ctx, userID, id, idx, r, nil, nil)
}

// resolve is Resolve. mayRead, if any, is asked before the series is read at
// its source and refuses the choice by returning an error.
func (s *Service) resolve(ctx context.Context, userID, id uuid.UUID, idx int32, r Resolution,
	mayRead func(sourceID string) error, offered map[string]bool,
) (db.ImportItem, error) {
	// Read before the state: once nothing is pending, it stays so.
	pending, err := s.st.ImportHasPendingItems(ctx, id)
	if err != nil {
		return db.ImportItem{}, err
	}
	imp, err := s.Get(ctx, userID, id)
	if err != nil {
		return db.ImportItem{}, err
	}
	if imp.State == StatePreviewing || imp.State == StateApplying {
		return db.ImportItem{}, ErrRunning
	}
	it, err := s.st.GetImportItem(ctx, db.GetImportItemParams{ImportID: id, Idx: idx})
	if errors.Is(err, pgx.ErrNoRows) {
		return db.ImportItem{}, ErrNoSuchItem
	}
	if err != nil {
		return db.ImportItem{}, err
	}
	if it.Outcome == OutcomePending {
		return db.ImportItem{}, ErrPreviewUnfinished
	}
	choice := db.SetImportItemChoiceParams{
		ImportID: id, Idx: idx, Outcome: it.Outcome, WorkID: it.WorkID, EntryID: it.EntryID, SourceID: it.SourceID, SourceState: it.SourceState,
		WasOutcome: it.Outcome, WasResult: it.Result, WasEntryID: it.EntryID, WasPreview: imp.State == StatePreview,
	}
	if r.Skip {
		if it.Result != "" {
			return db.ImportItem{}, ErrItemState
		}
		switch it.Outcome {
		case OutcomeReady, OutcomeInLibrary, OutcomeSourceMissing, OutcomeNeedsChoice, OutcomeNotFound, OutcomeNotAllowed:
		default:
			return db.ImportItem{}, ErrItemState
		}
		choice.Result = ResultSkipped
		if err := s.setChoice(ctx, choice); err != nil {
			return db.ImportItem{}, err
		}
		s.log.InfoContext(ctx, "import series skipped", "component", "audit", "actor", userID, "import", id, "idx", idx)
		return s.st.GetImportItem(ctx, db.GetImportItemParams{ImportID: id, Idx: idx})
	}
	// A work without an entry can't be chosen, so a series that goes to one
	// is changed in one step: skipped first, nothing could bring it back.
	replacing := it.Result == "" && it.EntryID == "" &&
		(it.Outcome == OutcomeReady || it.Outcome == OutcomeInLibrary || it.Outcome == OutcomeSourceMissing)
	switch {
	case it.Result == ResultSkipped, replacing:
	case it.Result == "" && (it.Outcome == OutcomeNeedsChoice || it.Outcome == OutcomeNotFound):
	default:
		return db.ImportItem{}, ErrItemState
	}
	if pending && imp.Format == FormatList && (imp.State == StateCancelled || imp.State == StateFailed) {
		return db.ImportItem{}, ErrPreviewUnfinished
	}
	v, err := s.viewer(ctx, userID)
	if err != nil {
		return db.ImportItem{}, err
	}
	e, err := s.meta.GetEntry(ctx, r.EntryID, "", v.Meta())
	if errors.Is(err, meta.ErrNotFound) {
		return db.ImportItem{}, ErrNoSuchEntry
	}
	if err != nil {
		return db.ImportItem{}, err
	}
	r.EntryID = e.GetId() // of the entry it was merged into, if it was
	m := s.newMatcher(v)
	m.offered = offered
	si, err := m.source(ctx, it.SourceCompatID)
	if err != nil {
		return db.ImportItem{}, err
	}
	choice.EntryID, choice.WorkID, choice.SourceState, choice.SourceID = r.EntryID, uuid.NullUUID{}, si.state, ""
	if si.usable != nil {
		choice.SourceID = si.usable.ID
	}
	inLibrary := false
	w, err := s.st.GetWorkByEntry(ctx, r.EntryID)
	switch {
	case err == nil:
		lw, err := s.openWork(ctx, v, w.ID)
		if errors.Is(err, library.ErrNotFound) {
			why, err := s.workRefusal(ctx, v, w.ID)
			if err != nil {
				return db.ImportItem{}, err
			}
			return db.ImportItem{}, &NotAllowedError{why}
		}
		if err != nil {
			return db.ImportItem{}, err
		}
		choice.EntryID, choice.WorkID, inLibrary = lw.MetaEntryID.String, uuid.NullUUID{UUID: lw.ID, Valid: true}, lw.InLibrary
	case !errors.Is(err, pgx.ErrNoRows):
		return db.ImportItem{}, err
	}
	switch {
	case inLibrary:
		choice.Outcome = OutcomeInLibrary
	case !v.Grants.MayAdd:
		return db.ImportItem{}, &NotAllowedError{whyMayNotAdd}
	case si.state == sourceNotAllowed:
		return db.ImportItem{}, &NotAllowedError{whySource}
	default:
		choice.Outcome = si.clearOutcome()
	}
	if imp.State != StatePreview && si.usable != nil && mayAttach(v) {
		// Applying now reads the series at its source, for somebody who is
		// waiting: first, so that a source that is busy or doesn't answer
		// leaves the item as it was.
		m.read = func(ctx context.Context, _ plugins.Viewer, ref library.SourceRef) (*sourcev1.Series, error) {
			return s.lib.PersonSeries(ctx, v, ref)
		}
		attached := false
		if choice.WorkID.Valid {
			if attached, err = s.lib.AttachedAlready(ctx, choice.WorkID.UUID, si.usable.ID, it.SeriesKey); err != nil {
				return db.ImportItem{}, err
			}
		}
		if !attached {
			if mayRead != nil {
				if err := mayRead(si.usable.ID); err != nil {
					return db.ImportItem{}, err
				}
			}
			se, err := m.read(ctx, v.Plugins(), library.SourceRef{SourceID: si.usable.ID, Key: it.SeriesKey})
			if errors.Is(err, library.ErrSourceSilent) {
				s.noteUnanswered(ctx, id, idx)
			}
			if errors.Is(err, library.ErrSourceBusy) || errors.Is(err, library.ErrSourceSilent) || ctx.Err() != nil {
				return db.ImportItem{}, err
			}
			m.read = func(context.Context, plugins.Viewer, library.SourceRef) (*sourcev1.Series, error) { return se, err }
		}
	}
	if err := s.setChoice(ctx, choice); err != nil {
		return db.ImportItem{}, err
	}
	s.log.InfoContext(ctx, "import series resolved", "component", "audit", "actor", userID, "import", id, "idx", idx, "entry", r.EntryID)
	if imp.State != StatePreview {
		// Applied already: apply this series now.
		err := s.applyChosen(ctx, m, imp, idx)
		if err = s.keepOldChoice(ctx, it, choice.EntryID, err); err != nil {
			return db.ImportItem{}, err
		}
	}
	return s.st.GetImportItem(ctx, db.GetImportItemParams{ImportID: id, Idx: idx})
}

// applyChosen applies a series that was just resolved.
func (s *Service) applyChosen(ctx context.Context, m *matcher, imp db.Import, idx int32) error {
	it, err := s.st.GetImportItem(ctx, db.GetImportItemParams{ImportID: imp.ID, Idx: idx})
	if err != nil {
		return err
	}
	return s.applyItem(ctx, m, imp, it)
}

// keepOldChoice puts a series back as it was (before) when applying the entry
// chosen for it didn't work out: it failed, or the series was refused after
// all. It returns why.
func (s *Service) keepOldChoice(ctx context.Context, before db.ImportItem, entryID string, failed error) error {
	// Also when the caller has left meanwhile.
	ctx = context.WithoutCancel(ctx)
	now, err := s.st.GetImportItem(ctx, db.GetImportItemParams{ImportID: before.ImportID, Idx: before.Idx})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return failed // deleted meanwhile
	case err != nil:
		return errors.Join(failed, err)
	case now.Result != "":
		return failed // applied
	}
	if failed == nil {
		switch now.Outcome {
		case OutcomeNotAllowed:
			failed = &NotAllowedError{now.Message}
		case OutcomeNotFound:
			failed = ErrNoSuchEntry
		default:
			return nil
		}
	}
	if err := s.st.RestoreImportItem(ctx, db.RestoreImportItemParams{
		ImportID: before.ImportID, Idx: before.Idx, Chosen: entryID, Outcome: before.Outcome, Result: before.Result, WorkID: before.WorkID, EntryID: before.EntryID,
		SourceID: before.SourceID, SourceState: before.SourceState, Message: before.Message, Added: before.Added, AppliedAt: before.AppliedAt,
	}); err != nil {
		return errors.Join(failed, err)
	}
	return failed
}

// setChoice records a resolution unless the series was applied or chosen for
// meanwhile, or the import started running, also if that run is over by now.
func (s *Service) setChoice(ctx context.Context, p db.SetImportItemChoiceParams) error {
	if s.beforeChoice != nil {
		s.beforeChoice()
	}
	n, err := s.st.SetImportItemChoice(ctx, p)
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrItemState
	}
	return nil
}
