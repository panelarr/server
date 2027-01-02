// SPDX-License-Identifier: GPL-3.0-or-later

package library

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/encoding/protojson"

	metav1 "github.com/panelarr/meta/gen/panelarr/meta/v1"
	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"

	"github.com/panelarr/server/internal/events"
	"github.com/panelarr/server/internal/meta"
	"github.com/panelarr/server/internal/queue"
	"github.com/panelarr/server/internal/store/db"
	"github.com/panelarr/server/internal/textmatch"
)

// Matching a work without an entry later. When no work has the entry, the
// work takes it in place and keeps its ID, chapters, files and everyone's
// reading. When another work has it, the two are joined, which only the joins
// service does. The rules are in docs/matching.md.

// What matching a work to an entry would do.
const (
	// OutcomeMatch: the work takes the entry in place.
	OutcomeMatch = "match"
	// OutcomeJoin: the work is joined into the one that has the entry.
	OutcomeJoin = "join"
	// OutcomeHeld: an admin has to decide.
	OutcomeHeld = "held"
	// OutcomeApart: an admin keeps the work and the entry's work apart.
	OutcomeApart = "apart"
)

// What became of a request to match.
const (
	EntryMatched = "matched"
	EntryJoining = "joining"
	EntryWaiting = "waiting"
)

// ReasonHidesWork: somebody who follows the work could no longer see it.
const ReasonHidesWork = "hides_work"

// Why a match can't be taken back.
const (
	// KeptAddedSince: somebody else put the work into their library since.
	KeptAddedSince = "added_since"
	// KeptJoinedSince: another work was joined into it since.
	KeptJoinedSince = "joined_since"
)

// Errors of matching later.
var (
	// ErrHasEntry: the work has another entry already.
	ErrHasEntry = errors.New("library: the work has an entry")
	// ErrMatchChanged: something isn't as it was at the preview.
	ErrMatchChanged = errors.New("library: the match has changed since the preview")
	// ErrKeptApart: an admin keeps the work and the entry's work apart.
	ErrKeptApart = errors.New("library: the works are kept apart")
	// ErrNothingToTakeBack: the work wasn't matched later and waits for
	// nothing.
	ErrNothingToTakeBack = errors.New("library: there is no match to take back")
)

// MatchHeldError is a match only force does. Only admins get it.
type MatchHeldError struct{ Reasons []string }

func (e *MatchHeldError) Error() string {
	return "library: the match is held: " + strings.Join(e.Reasons, ", ")
}

// MatchKeptError is a match that can't be taken back any more.
type MatchKeptError struct{ Reason string }

func (e *MatchKeptError) Error() string { return "library: the match stays: " + e.Reason }

// JoinLook is what joining two works would meet.
type JoinLook struct {
	Apart    bool
	Reasons  []string
	Revision string
}

// Joiner joins a work without an entry into the one that has it. Both methods
// run in the caller's transaction.
type Joiner interface {
	// LookAt changes nothing.
	LookAt(ctx context.Context, q *db.Queries, kept, joined db.Work, hideUnknown bool) (JoinLook, error)
	// Propose lists the pair for an admin or, with ask, asks for the join of
	// what LookAt saw. The caller holds the locks of both works.
	Propose(ctx context.Context, q *db.Queries, by uuid.UUID, kept, joined db.Work, look JoinLook, ask bool) error
}

// SetJoiner connects the joins service. Call before use.
func (s *Service) SetJoiner(j Joiner) { s.joiner = j }

// EntryPlan is what matching a work to an entry would do, as v may know it.
type EntryPlan struct {
	Entry   *metav1.EntrySummary
	Outcome string
	// Other is the work that has the entry, when v may see it.
	Other *db.Work
	// Reasons are why it is held, for admins only: they tell of other
	// people's limits.
	Reasons []string
	// Revision goes back with the request.
	Revision string

	other  *db.Work
	look   JoinLook
	series []db.SourceSeries
	queued bool
}

// PreviewEntry says what matching a work without an entry to one would do.
func (s *Service) PreviewEntry(ctx context.Context, v Viewer, workID uuid.UUID, entryID string) (EntryPlan, error) {
	w, err := s.Get(ctx, v, workID)
	if err != nil {
		return EntryPlan{}, err
	}
	if !Unmatched(w.Work) {
		return EntryPlan{}, ErrHasEntry
	}
	e, err := s.meta.GetEntry(ctx, entryID, "", v.meta())
	if err != nil {
		return EntryPlan{}, err
	}
	hide := s.meta.HideUnknown(ctx)
	var plan EntryPlan
	err = s.st.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		// Read again, and kept from getting an entry or being joined away
		// while it is looked at.
		now, err := q.ShareWorkRow(ctx, workID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if !Unmatched(now) {
			return ErrHasEntry
		}
		plan, err = s.planEntry(ctx, q, v, now, e, hide)
		return err
	})
	return plan, err
}

// planEntry works out what a match would do. It changes nothing; the answer
// holds for as long as the caller has the works locked.
func (s *Service) planEntry(ctx context.Context, q *db.Queries, v Viewer, w db.Work, e *metav1.Entry, hide bool) (EntryPlan, error) {
	p := EntryPlan{Entry: summaryOf(e), Outcome: OutcomeMatch}
	var err error
	if p.series, err = q.AttachedSourceSeries(ctx, w.ID); err != nil {
		return p, err
	}
	other, err := q.WorkOfEntry(ctx, e.GetId())
	seen := v.Admin
	var reasons []string
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		hides, err := hidesFrom(ctx, q, w, meta.RatingName(e.GetContentRating()), hide)
		if err != nil {
			return p, err
		}
		if hides {
			p.Outcome, reasons = OutcomeHeld, []string{ReasonHidesWork}
		}
	case err != nil:
		return p, err
	default:
		p.other = &other
		if !seen {
			if seen, err = sees(ctx, q, v, other); err != nil {
				return p, err
			}
		}
		if p.look, err = s.joiner.LookAt(ctx, q, other, w, hide); err != nil {
			return p, err
		}
		reasons = p.look.Reasons
		switch {
		case p.look.Apart && seen:
			p.Outcome = OutcomeApart
		case p.look.Apart || len(reasons) > 0 || !seen:
			// Without a word about a work v may not see.
			p.Outcome = OutcomeHeld
		default:
			p.Outcome = OutcomeJoin
		}
		if seen {
			p.Other = &other
		}
	}
	if v.Admin {
		p.Reasons = reasons
	}
	open, err := openRequest(ctx, q, w.ID)
	if err != nil {
		return p, err
	}
	p.queued = open.pair != nil && open.queued && p.other != nil && open.pair.KeptWorkID == p.other.ID
	parts := []string{w.ID.String(), w.Title, e.GetId(), e.GetTitle(), e.GetContentRating().String(), p.Outcome}
	fixed := len(parts)
	for _, se := range p.series {
		parts = append(parts, se.SourceID+" "+se.Key)
	}
	slices.Sort(parts[fixed:])
	// A revision can be worked out from a guess. So for who is only told that
	// an admin decides, or keeps the works apart, it covers nothing of why.
	if (p.Outcome == OutcomeHeld || p.Outcome == OutcomeApart) && !v.Admin {
		parts = append(parts, "open", open.entry())
	} else {
		if p.other != nil {
			parts = append(parts, p.other.ID.String(), p.look.Revision, strconv.FormatBool(p.look.Apart))
		}
		parts = append(append(parts, reasons...), "open", open.key())
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	p.Revision = hex.EncodeToString(sum[:12])
	return p, nil
}

// EntrySet is the outcome of SetEntry.
type EntrySet struct {
	// State is one of matched, joining and waiting (for an admin).
	State string
	// Into is the work this one is being joined into.
	Into *uuid.UUID
}

// SetEntry matches a work without an entry to one, as the preview with this
// revision said. What only an admin may decide waits for one. force is an
// admin's decision to match in spite of the reasons against it.
func (s *Service) SetEntry(ctx context.Context, v Viewer, workID uuid.UUID, entryID, revision string, force bool) (EntrySet, error) {
	w, err := s.Get(ctx, v, workID)
	if err != nil {
		return EntrySet{}, err
	}
	e, err := s.meta.GetEntry(ctx, entryID, "", v.meta())
	if err != nil {
		return EntrySet{}, err
	}
	if !Unmatched(w.Work) {
		if w.MetaEntryID.String == e.GetId() {
			return EntrySet{State: EntryMatched}, nil // asked again
		}
		return EntrySet{}, ErrHasEntry
	}
	hide := s.meta.HideUnknown(ctx)
	ids := []uuid.UUID{workID}
	other, err := s.st.WorkOfEntry(ctx, e.GetId())
	if err == nil {
		ids = append(ids, other.ID)
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return EntrySet{}, err
	}
	var out EntrySet
	err = s.st.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		// Both at once, in the order everybody locks works in.
		works, err := q.LockJoinWorks(ctx, ids)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(works, func(w db.Work) bool { return w.ID == workID })
		if i < 0 {
			return ErrNotFound
		}
		now := works[i]
		if !Unmatched(now) {
			return ErrMatchChanged
		}
		plan, err := s.planEntry(ctx, q, v, now, e, hide)
		if err != nil {
			return err
		}
		if plan.other != nil && !slices.Contains(ids, plan.other.ID) {
			return ErrMatchChanged // it isn't locked
		}
		if plan.queued {
			out = EntrySet{State: EntryJoining}
			if plan.Other != nil {
				out.Into = &plan.Other.ID
			}
			return nil
		}
		if plan.Revision != revision {
			return ErrMatchChanged
		}
		switch {
		case plan.Outcome == OutcomeApart:
			return ErrKeptApart
		case plan.Outcome == OutcomeHeld && v.Admin && !force:
			return &MatchHeldError{Reasons: plan.Reasons}
		case plan.Outcome == OutcomeHeld && !v.Admin:
			out.State = EntryWaiting
			return s.wait(ctx, q, v, now, plan)
		case plan.other != nil:
			out = EntrySet{State: EntryJoining, Into: &plan.other.ID}
			if err := s.request(ctx, q, v, workID, plan); err != nil {
				return err
			}
			return s.joiner.Propose(ctx, q, v.UserID, *plan.other, now, plan.look, true)
		}
		out.State = EntryMatched
		return s.takeEntry(ctx, q, now, e, v.UserID, plan.series)
	})
	if isUniqueViolation(err) {
		return EntrySet{}, ErrMatchChanged // somebody added the entry just now
	}
	if err != nil {
		return EntrySet{}, err
	}
	s.log.InfoContext(ctx, "work matched to an entry", "component", "audit", "actor", v.UserID, "work", workID, "entry", e.GetId(), "state", out.State, "force", force)
	s.entryChanged(ctx, out.State == EntryMatched, v.UserID, workID)
	return out, nil
}

// clearFor forgets what else was asked for the work, and that the entry was
// rejected: a person says otherwise now.
func (s *Service) clearFor(ctx context.Context, q *db.Queries, workID uuid.UUID, entryID string) error {
	if _, err := q.AllowEntry(ctx, db.AllowEntryParams{WorkID: workID, EntryID: entryID}); err != nil {
		return err
	}
	return q.DropEntryRequest(ctx, workID)
}

// request notes what was asked for and by whom, for as long as the work has no
// entry. The same for a pair of works as for a match in place, so that what
// waits looks the same to who may not know which it is.
func (s *Service) request(ctx context.Context, q *db.Queries, v Viewer, workID uuid.UUID, plan EntryPlan) error {
	if err := s.clearFor(ctx, q, workID, plan.Entry.GetId()); err != nil {
		return err
	}
	return q.PutEntryRequest(ctx, db.PutEntryRequestParams{
		WorkID: workID, EntryID: plan.Entry.GetId(), Entry: summaryJSON(plan.Entry),
		ContentRating: meta.RatingName(plan.Entry.GetContentRating()), AskedBy: uuid.NullUUID{UUID: v.UserID, Valid: true},
	})
}

// wait leaves the match to an admin. Two works to be joined are listed as a
// pair; a match in place, or one with a work v can't be told is kept apart, by
// the request alone.
func (s *Service) wait(ctx context.Context, q *db.Queries, v Viewer, w db.Work, plan EntryPlan) error {
	if err := s.request(ctx, q, v, w.ID, plan); err != nil {
		return err
	}
	if plan.other != nil && !plan.look.Apart {
		return s.joiner.Propose(ctx, q, v.UserID, *plan.other, w, plan.look, false)
	}
	_, err := q.DropOpenPairs(ctx, w.ID)
	return err
}

// takeEntry gives a work, which the caller has locked, its entry. Only the
// work's own row changes: whatever hangs on it stays. by is nobody when the
// server matched it by itself.
func (s *Service) takeEntry(ctx context.Context, q *db.Queries, w db.Work, e *metav1.Entry, by uuid.UUID, series []db.SourceSeries) error {
	if err := q.EnsureSourceDetails(ctx, w.ID); err != nil {
		return err
	}
	if _, err := q.UpdateWorkDisplay(ctx, displayOf(w, e)); err != nil {
		return err
	}
	person := by != uuid.Nil
	attached := make([]uuid.UUID, len(series))
	for i, se := range series {
		attached[i] = se.ID
	}
	if err := q.PutEntryMatch(ctx, db.PutEntryMatchParams{
		WorkID: w.ID, EntryID: e.GetId(), Automatic: !person, MatchedBy: uuid.NullUUID{UUID: by, Valid: person}, Attached: attached,
	}); err != nil {
		return err
	}
	if err := s.clearFor(ctx, q, w.ID, e.GetId()); err != nil {
		return err
	}
	if err := q.DropSuggestions(ctx, db.DropSuggestionsParams{WorkID: w.ID, Keep: []string{}}); err != nil {
		return err
	}
	if _, err := q.DropOpenPairs(ctx, w.ID); err != nil {
		return err
	}
	if err := q.RenameJoinEntry(ctx, db.RenameJoinEntryParams{WorkID: w.ID, EntryID: e.GetId()}); err != nil {
		return err
	}
	priority := int32(matchPriority)
	if !person {
		priority = bulkMatchPriority
	}
	// The entry's titles may find the work on more sources.
	_, _, err := s.queue.EnqueueWith(ctx, q, queue.NewTask{
		Kind: KindMatchWork, Payload: matchWorkPayload{WorkID: w.ID}, DedupeKey: "match:" + w.ID.String(), CreatedBy: by, Priority: priority,
		// A running one may have been through the sources already.
		Again: true,
	})
	return err
}

// TakeBack undoes a match that was made later: the work is again as its source
// described it, and the entry isn't suggested for it any more. For a work
// that only waits to be matched, it withdraws that. force is an admin's
// decision to take back a match although others added the work since; what a
// join combined can't be taken apart.
func (s *Service) TakeBack(ctx context.Context, v Viewer, workID uuid.UUID, force bool) error {
	if _, err := s.Get(ctx, v, workID); err != nil {
		return err
	}
	touched := []uuid.UUID{workID}
	released := false
	err := s.st.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		w, err := q.LockWorkRow(ctx, workID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if Unmatched(w) {
			open, err := openRequest(ctx, q, workID)
			if err != nil {
				return err
			}
			if !open.any() {
				return ErrNothingToTakeBack
			}
			return withdraw(ctx, q, workID, open)
		}
		row, err := q.GetEntryMatch(ctx, workID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNothingToTakeBack
		}
		if err != nil {
			return err
		}
		m := row.WorkEntryMatch
		forced := force && v.Admin
		if reason := keptBecause(row); reason != "" && (reason != KeptAddedSince || !forced) {
			return &MatchKeptError{Reason: reason}
		}
		pairs, err := release(ctx, q, w, m)
		if err != nil {
			return err
		}
		for _, p := range pairs {
			touched = append(touched, p.KeptWorkID, p.JoinedWorkID)
		}
		released = true
		return nil
	})
	if err != nil {
		return err
	}
	s.log.InfoContext(ctx, "match taken back", "component", "audit", "actor", v.UserID, "work", workID, "was_matched", released, "force", force)
	if released {
		s.hooks.WorkChanged(ctx, workID)
	}
	slices.SortFunc(touched, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	for _, id := range slices.Compact(touched) {
		to := uuid.Nil
		if id == workID {
			to = v.UserID
		}
		s.entryChanged(ctx, released && id == workID, to, id)
	}
	return nil
}

// release takes the entry off a work the caller has locked. What people did
// since stays; what matching did because of the entry's titles is undone.
func release(ctx context.Context, q *db.Queries, w db.Work, m db.WorkEntryMatch) ([]db.DropOpenPairsRow, error) {
	d, err := q.GetWorkSourceDetails(ctx, w.ID)
	if err != nil {
		return nil, err
	}
	if err := q.ReleaseEntry(ctx, db.ReleaseEntryParams{
		ID: w.ID, Title: d.Title, SortTitle: cut(textmatch.Normalize(d.Title), maxTitle), Status: d.Status, CoverUrl: d.CoverRef,
	}); err != nil {
		return nil, err
	}
	if _, err := q.DemoteMatchedSince(ctx, db.DemoteMatchedSinceParams{WorkID: w.ID, Before: m.Attached}); err != nil {
		return nil, err
	}
	if err := q.DropFoundSince(ctx, db.DropFoundSinceParams{WorkID: w.ID, Since: m.MatchedAt}); err != nil {
		return nil, err
	}
	if err := q.SettleMatchesSince(ctx, db.SettleMatchesSinceParams{WorkID: w.ID, Since: m.MatchedAt}); err != nil {
		return nil, err
	}
	if err := q.DropMatchesSince(ctx, db.DropMatchesSinceParams{WorkID: w.ID, Since: m.MatchedAt}); err != nil {
		return nil, err
	}
	if err := q.CancelWorkMatching(ctx, w.ID); err != nil {
		return nil, err
	}
	pairs, err := q.DropOpenPairs(ctx, w.ID)
	if err != nil {
		return nil, err
	}
	// The entry may have been merged into another one since: neither is it.
	for _, id := range []string{m.EntryID, w.MetaEntryID.String} {
		if err := reject(ctx, q, w.ID, entryOfWork(w, id)); err != nil {
			return nil, err
		}
	}
	if err := q.DropEntryMatch(ctx, w.ID); err != nil {
		return nil, err
	}
	if err := q.SetAsked(ctx, db.SetAskedParams{WorkID: w.ID, Asks: 0, WaitHours: 24}); err != nil {
		return nil, err
	}
	return pairs, q.RenameJoinEntry(ctx, db.RenameJoinEntryParams{WorkID: w.ID, EntryID: ""})
}

// RejectEntry remembers that an entry isn't the work: it isn't suggested or
// matched by itself again, and waiting to be matched to it ends.
func (s *Service) RejectEntry(ctx context.Context, v Viewer, workID uuid.UUID, entryID string) error {
	w, err := s.Get(ctx, v, workID)
	if err != nil {
		return err
	}
	if !Unmatched(w.Work) {
		return ErrHasEntry
	}
	known, err := s.st.ListSuggestions(ctx, workID)
	if err != nil {
		return err
	}
	var e *metav1.EntrySummary
	for _, k := range known {
		if k.EntryID == entryID && allows(v, k.ContentRating) {
			e = summaryFrom(k.EntryID, k.Entry)
		}
	}
	if e == nil {
		full, err := s.meta.GetEntry(ctx, entryID, "", v.meta())
		if err != nil {
			return err
		}
		e = summaryOf(full)
	}
	err = s.st.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		now, err := q.LockWorkRow(ctx, workID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if !Unmatched(now) {
			return ErrHasEntry
		}
		open, err := openRequest(ctx, q, workID)
		if err != nil {
			return err
		}
		if open.entry() == e.GetId() {
			if err := withdraw(ctx, q, workID, open); err != nil {
				return err
			}
		}
		return reject(ctx, q, workID, e)
	})
	if err != nil {
		return err
	}
	s.log.InfoContext(ctx, "entry rejected for a work", "component", "audit", "actor", v.UserID, "work", workID, "entry", e.GetId())
	s.entryChanged(ctx, false, v.UserID, workID)
	return nil
}

// AllowEntry takes RejectEntry back.
func (s *Service) AllowEntry(ctx context.Context, v Viewer, workID uuid.UUID, entryID string) error {
	if _, err := s.Get(ctx, v, workID); err != nil {
		return err
	}
	n, err := s.st.AllowEntry(ctx, db.AllowEntryParams{WorkID: workID, EntryID: entryID})
	if err == nil && n > 0 {
		s.entryChanged(ctx, false, v.UserID, workID)
	}
	return err
}

func reject(ctx context.Context, q *db.Queries, workID uuid.UUID, e *metav1.EntrySummary) error {
	return q.RejectEntry(ctx, db.RejectEntryParams{
		WorkID: workID, EntryID: e.GetId(), Entry: summaryJSON(e), ContentRating: meta.RatingName(e.GetContentRating()),
	})
}

// openEntry is what a work waits for.
type openEntry struct {
	request *db.WorkEntryRequest
	pair    *db.WorkJoin
	// queued: the join of the pair is about to run.
	queued bool
}

func openRequest(ctx context.Context, q *db.Queries, workID uuid.UUID) (openEntry, error) {
	var o openEntry
	r, err := q.GetEntryRequest(ctx, workID)
	if err == nil {
		o.request = &r
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return o, err
	}
	p, err := q.OpenPairOf(ctx, workID)
	if err == nil {
		o.pair, o.queued = &p.WorkJoin, p.Queued
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return o, err
	}
	return o, nil
}

func (o openEntry) any() bool { return o.request != nil || o.pair != nil }

func (o openEntry) entry() string {
	switch {
	case o.request != nil:
		return o.request.EntryID
	case o.pair != nil:
		return o.pair.KeptEntryID
	}
	return ""
}

func (o openEntry) key() string {
	key := o.entry()
	if o.pair != nil {
		key += " " + o.pair.ID.String() + " " + strconv.FormatBool(o.queued)
	}
	return key
}

// withdraw ends waiting, and rejects what was waited for.
func withdraw(ctx context.Context, q *db.Queries, workID uuid.UUID, o openEntry) error {
	if o.request != nil {
		if err := reject(ctx, q, workID, summaryFrom(o.request.EntryID, o.request.Entry)); err != nil {
			return err
		}
	}
	if o.pair != nil {
		kept, err := q.GetWork(ctx, o.pair.KeptWorkID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil {
			if err := reject(ctx, q, workID, entryOfWork(kept, o.pair.KeptEntryID)); err != nil {
				return err
			}
		}
	}
	if err := q.DropEntryRequest(ctx, workID); err != nil {
		return err
	}
	_, err := q.DropOpenPairs(ctx, workID)
	return err
}

// EntryRequest is a match that waits.
type EntryRequest struct {
	// State is waiting (for an admin) or joining.
	State string
	// Entry is nil when v may not see it.
	Entry *metav1.EntrySummary
	// Into is the work it is to be joined into, when v may see it.
	Into  *uuid.UUID
	Asked time.Time
}

// LaterMatch is how a work got its entry later.
type LaterMatch struct {
	Automatic bool
	MatchedAt time.Time
	// Kept is why it can't be taken back; empty when it can.
	Kept string
}

// EntryState is how a work stands with the catalogue.
type EntryState struct {
	Work        db.Work
	Match       *LaterMatch
	Waiting     *EntryRequest
	Suggestions []EntryCandidate
	Rejected    []*metav1.EntrySummary
}

// MatchedLater returns how the work got its entry later, or nil.
func (s *Service) MatchedLater(ctx context.Context, workID uuid.UUID) (*LaterMatch, error) {
	row, err := s.st.GetEntryMatch(ctx, workID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &LaterMatch{Automatic: row.WorkEntryMatch.Automatic, MatchedAt: row.WorkEntryMatch.MatchedAt, Kept: keptBecause(row)}, nil
}

func keptBecause(row db.GetEntryMatchRow) string {
	switch {
	case row.JoinedSince:
		return KeptJoinedSince
	case row.WorkEntryMatch.AddedSince:
		return KeptAddedSince
	}
	return ""
}

// EntryState returns how a work stands with the catalogue, without the entries
// and works v may not see.
func (s *Service) EntryState(ctx context.Context, v Viewer, workID uuid.UUID) (EntryState, error) {
	w, err := s.Get(ctx, v, workID)
	if err != nil {
		return EntryState{}, err
	}
	out := EntryState{Work: w.Work}
	if !Unmatched(w.Work) {
		out.Match, err = s.MatchedLater(ctx, workID)
		return out, err
	}
	rows, err := s.st.ListSuggestions(ctx, workID)
	if err != nil {
		return out, err
	}
	for _, r := range rows {
		if !allows(v, r.ContentRating) {
			continue
		}
		e := summaryFrom(r.EntryID, r.Entry)
		if r.Rejected {
			out.Rejected = append(out.Rejected, e)
			continue
		}
		c := EntryCandidate{Entry: e, Score: round(float64(r.Score)), MatchedTitle: r.MatchedTitle}
		if r.AuthorsMatch.Valid {
			c.AuthorsMatch = &r.AuthorsMatch.Bool
		}
		out.Suggestions = append(out.Suggestions, c)
	}
	open, err := openRequest(ctx, s.st.Queries, workID)
	if err != nil {
		return out, err
	}
	if !open.any() {
		return out, nil
	}
	out.Waiting = &EntryRequest{State: EntryWaiting}
	if r := open.request; r != nil {
		out.Waiting.Asked = r.AskedAt
		if allows(v, r.ContentRating) {
			out.Waiting.Entry = summaryFrom(r.EntryID, r.Entry)
		}
	}
	if open.pair == nil {
		return out, nil
	}
	if open.queued {
		out.Waiting.State = EntryJoining
	}
	kept, err := s.st.GetWork(ctx, open.pair.KeptWorkID)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	if open.request == nil { // an admin allowed the join again
		out.Waiting.Asked = open.pair.FoundAt
		if allows(v, kept.ContentRating) {
			out.Waiting.Entry = entryOfWork(kept, open.pair.KeptEntryID)
		}
	}
	seen := v.Admin
	if !seen {
		if seen, err = sees(ctx, s.st.Queries, v, kept); err != nil {
			return out, err
		}
	}
	if seen {
		out.Waiting.Into = &kept.ID
	}
	return out, nil
}

// WaitingMatch is a match in place that waits for an admin.
type WaitingMatch struct {
	Work db.Work
	// Attached is how many sources the work has a series on.
	Attached int
	Entry    *metav1.EntrySummary
	Asked    time.Time
}

// WaitingCursor is where a page of waiting matches ended.
type WaitingCursor struct {
	At time.Time
	ID uuid.UUID
}

// WaitingMatches lists the matches that wait for an admin, oldest first. Pairs
// of works are on the list of the joins service.
func (s *Service) WaitingMatches(ctx context.Context, after *WaitingCursor, limit int) ([]WaitingMatch, *WaitingCursor, error) {
	p := db.ListEntryRequestsParams{Lim: int32(limit + 1)} //nolint:gosec // bounded by the caller
	if after != nil {
		p.AfterAt, p.AfterID = &after.At, uuid.NullUUID{UUID: after.ID, Valid: true}
	}
	rows, err := s.st.ListEntryRequests(ctx, p)
	if err != nil {
		return nil, nil, err
	}
	var next *WaitingCursor
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[limit-1].WorkEntryRequest
		next = &WaitingCursor{At: last.AskedAt, ID: last.WorkID}
	}
	works := make([]uuid.UUID, len(rows))
	for i, r := range rows {
		works[i] = r.Work.ID
	}
	attached, err := s.attachedSources(ctx, works)
	if err != nil {
		return nil, nil, err
	}
	out := make([]WaitingMatch, len(rows))
	for i, r := range rows {
		out[i] = WaitingMatch{Work: r.Work, Attached: len(attached[r.Work.ID]), Entry: summaryFrom(r.WorkEntryRequest.EntryID, r.WorkEntryRequest.Entry), Asked: r.WorkEntryRequest.AskedAt}
	}
	return out, next, nil
}

// entryChanged tells open pages about a work's match: admins, who follows it
// and who did it (nobody: nil). A list shows the work's title and cover, so
// it changes with the entry.
func (s *Service) entryChanged(ctx context.Context, listed bool, by, workID uuid.UUID) {
	ids, err := s.st.LibraryUserIDs(ctx, workID)
	if err != nil {
		s.log.WarnContext(ctx, "library users", "work", workID, "err", err)
	}
	data := map[string]any{"work_id": workID}
	if listed && len(ids) > 0 {
		s.hub.Publish("library.changed", data, events.Audience{Users: ids})
	}
	if by != uuid.Nil && !slices.Contains(ids, by) {
		ids = append(slices.Clone(ids), by)
	}
	s.hub.Publish("work.updated", data, events.Audience{Admins: true, Users: ids})
}

// allows reports whether the catalogue shows v entries of a content rating.
func allows(v Viewer, rating string) bool {
	v.own = false
	return v.AllowsRating(rating) && v.InstanceAllows(rating)
}

// sees is what Get checks, in the caller's transaction.
func sees(ctx context.Context, q *db.Queries, v Viewer, w db.Work) (bool, error) {
	rows, err := q.AttachedSourceIDsByWork(ctx, []uuid.UUID{w.ID})
	if err != nil {
		return false, err
	}
	attached := make([]string, len(rows))
	for i, r := range rows {
		attached[i] = r.SourceID
	}
	_, err = q.GetLibraryEntry(ctx, db.GetLibraryEntryParams{UserID: v.UserID, WorkID: w.ID})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	v.own, v.attached = false, nil
	if err == nil {
		return v.InOwnLibrary(attached).Visible(w, attached), nil
	}
	return v.Visible(w, attached) && v.InstanceAllows(w.ContentRating), nil
}

// hidesFrom reports whether somebody who follows the work and sees it now
// couldn't with another content rating.
func hidesFrom(ctx context.Context, q *db.Queries, w db.Work, rating string, hideUnknown bool) (bool, error) {
	ids, err := q.LibraryUserIDs(ctx, w.ID)
	if err != nil || len(ids) == 0 {
		return false, err
	}
	us, err := q.UsersByID(ctx, ids)
	if err != nil {
		return false, err
	}
	rows, err := q.AttachedSourceIDsByWork(ctx, []uuid.UUID{w.ID})
	if err != nil {
		return false, err
	}
	attached := make([]string, len(rows))
	for i, r := range rows {
		attached[i] = r.SourceID
	}
	after := w
	after.ContentRating = rating
	for _, u := range us {
		v := ViewerOf(u, hideUnknown).InOwnLibrary(attached)
		if v.Visible(w, attached) && !v.Visible(after, attached) {
			return true, nil
		}
	}
	return false, nil
}

func summaryOf(e *metav1.Entry) *metav1.EntrySummary { return CandidateOf(e, nil, nil).Entry }

// RejectPartner remembers that the entry of kept isn't the work: an admin
// keeps the two apart. It goes on holding when the catalogue merges the entry
// into another one, which the work could otherwise take as its own. The caller
// holds the lock of the work.
func RejectPartner(ctx context.Context, q *db.Queries, workID uuid.UUID, kept db.Work, entryID string) error {
	return reject(ctx, q, workID, entryOfWork(kept, entryID))
}

// entryOfWork is what a work says about its entry.
func entryOfWork(w db.Work, id string) *metav1.EntrySummary {
	e := &metav1.EntrySummary{Id: id, Title: w.Title, OriginalLanguage: w.OriginalLanguage}
	e.ContentRating = metadatav1.ContentRating(metadatav1.ContentRating_value["CONTENT_RATING_"+strings.ToUpper(w.ContentRating)])
	e.Type = metadatav1.EntryType(metadatav1.EntryType_value["ENTRY_TYPE_"+strings.ToUpper(w.Type)])
	if w.Year != nil {
		e.Year = *w.Year
	}
	return e
}

func summaryJSON(e *metav1.EntrySummary) []byte {
	b, err := protojson.Marshal(e)
	if err != nil {
		return []byte("{}")
	}
	return b
}

func summaryFrom(id string, raw []byte) *metav1.EntrySummary {
	e := &metav1.EntrySummary{}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(raw, e); err != nil {
		e = &metav1.EntrySummary{}
	}
	e.Id = id
	return e
}
