// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"errors"
	"net/http"
	"strings"

	metav1 "github.com/panelarr/meta/gen/panelarr/meta/v1"

	"github.com/panelarr/server/internal/api/apigen"
	"github.com/panelarr/server/internal/auth"
	"github.com/panelarr/server/internal/library"
	"github.com/panelarr/server/internal/users"
)

// Error codes of matching a work later.
const (
	codeMatchChanged = "match_changed"
	codeMatchHeld    = "match_held"
	codeMatchKept    = "match_kept"
	codeHasEntry     = "has_entry"
	codeNoMatch      = "no_match"
)

func entryError(ctx context.Context, err error) error {
	var held *library.MatchHeldError
	var kept *library.MatchKeptError
	switch {
	case errors.As(err, &held):
		return NewProblem(http.StatusConflict, codeMatchHeld, "there are reasons against this match ("+strings.Join(held.Reasons, ", ")+"); set force to do it anyway")
	case errors.As(err, &kept):
		why := "somebody else added the series to their library since"
		if kept.Reason == library.KeptJoinedSince {
			why = "another series was joined into this one since"
		}
		msg := "the match can't be taken back: " + why
		if kept.Reason == library.KeptAddedSince && isAdmin(ctx) {
			msg += "; set force to do it anyway: they keep the series, as its source described it"
		}
		return NewProblem(http.StatusConflict, codeMatchKept, msg)
	case errors.Is(err, library.ErrMatchChanged):
		return NewProblem(http.StatusConflict, codeMatchChanged, "something changed since the preview; look at it again")
	case errors.Is(err, library.ErrHasEntry):
		return NewProblem(http.StatusConflict, codeHasEntry, "the work has a catalogue entry already")
	case errors.Is(err, library.ErrKeptApart):
		return NewProblem(http.StatusConflict, codeKeptApart, "an admin keeps this series and the entry's apart")
	case errors.Is(err, library.ErrNothingToTakeBack):
		return NewProblem(http.StatusNotFound, codeNoMatch, "there is no match to take back")
	}
	return libraryError(ctx, err)
}

func toEntryMatch(ctx context.Context, m *library.LaterMatch) *apigen.WorkEntryMatch {
	if m == nil {
		return nil
	}
	may := mayManageMatches(users.Effective(auth.FromContext(ctx).User))
	out := &apigen.WorkEntryMatch{Automatic: m.Automatic, MatchedAt: m.MatchedAt, CanTakeBack: may && m.Kept == ""}
	if may {
		out.KeptBecause = nonEmpty(m.Kept)
	}
	return out
}

func entrySummaryOf(e *metav1.EntrySummary) *apigen.CatalogEntrySummary {
	if e == nil {
		return nil
	}
	return ptr(toSummary(e))
}

// GetWorkEntry says how a work stands with the catalogue.
func (s *Server) GetWorkEntry(ctx context.Context, req apigen.GetWorkEntryRequestObject) (apigen.GetWorkEntryResponseObject, error) {
	if err := requireGrant(ctx, "may_manage_matches", mayManageMatches); err != nil {
		return nil, err
	}
	st, err := s.deps.Library.EntryState(ctx, s.libraryViewer(ctx), req.WorkId)
	if err != nil {
		return nil, entryError(ctx, err)
	}
	out := apigen.GetWorkEntry200JSONResponse{
		EntryId: st.Work.MetaEntryID.String, Match: toEntryMatch(ctx, st.Match),
		Suggestions: make([]apigen.EntryCandidate, len(st.Suggestions)), Rejected: make([]apigen.CatalogEntrySummary, len(st.Rejected)),
	}
	for i, c := range st.Suggestions {
		out.Suggestions[i] = toEntryCandidate(c)
	}
	for i, e := range st.Rejected {
		out.Rejected[i] = toSummary(e)
	}
	if w := st.Waiting; w != nil {
		out.Waiting = &apigen.WorkEntryWaiting{State: w.State, Entry: entrySummaryOf(w.Entry), Into: w.Into, AskedAt: w.Asked}
	}
	return out, nil
}

// PreviewWorkEntry says what matching a work to an entry would do.
func (s *Server) PreviewWorkEntry(ctx context.Context, req apigen.PreviewWorkEntryRequestObject) (apigen.PreviewWorkEntryResponseObject, error) {
	if err := requireGrant(ctx, "may_manage_matches", mayManageMatches); err != nil {
		return nil, err
	}
	p, err := s.deps.Library.PreviewEntry(ctx, s.libraryViewer(ctx), req.WorkId, req.Params.EntryId)
	if err != nil {
		return nil, entryError(ctx, err)
	}
	out := apigen.PreviewWorkEntry200JSONResponse{Entry: toSummary(p.Entry), Outcome: p.Outcome, Revision: p.Revision}
	if p.Other != nil {
		out.Into, out.IntoTitle = &p.Other.ID, &p.Other.Title
	}
	if isAdmin(ctx) {
		out.Reasons = ptr(nonNil(p.Reasons))
	}
	return out, nil
}

// SetWorkEntry matches a work without an entry to one.
func (s *Server) SetWorkEntry(ctx context.Context, req apigen.SetWorkEntryRequestObject) (apigen.SetWorkEntryResponseObject, error) {
	if err := requireGrant(ctx, "may_manage_matches", mayManageMatches); err != nil {
		return nil, err
	}
	force := deref(req.Body.Force)
	if force && !isAdmin(ctx) {
		return nil, NewProblem(http.StatusForbidden, "admin_required", "only an admin may force a match")
	}
	res, err := s.deps.Library.SetEntry(ctx, s.libraryViewer(ctx), req.WorkId, req.Body.EntryId, req.Body.Revision, force)
	if err != nil {
		return nil, entryError(ctx, err)
	}
	return apigen.SetWorkEntry200JSONResponse{State: res.State, Into: res.Into}, nil
}

// TakeBackWorkEntry undoes a match that was made later.
func (s *Server) TakeBackWorkEntry(ctx context.Context, req apigen.TakeBackWorkEntryRequestObject) (apigen.TakeBackWorkEntryResponseObject, error) {
	if err := requireGrant(ctx, "may_manage_matches", mayManageMatches); err != nil {
		return nil, err
	}
	force := deref(req.Params.Force)
	if force && !isAdmin(ctx) {
		return nil, NewProblem(http.StatusForbidden, "admin_required", "only an admin may force taking a match back")
	}
	if err := s.deps.Library.TakeBack(ctx, s.libraryViewer(ctx), req.WorkId, force); err != nil {
		return nil, entryError(ctx, err)
	}
	return apigen.TakeBackWorkEntry204Response{}, nil
}

// RejectWorkEntry says that an entry isn't the work.
func (s *Server) RejectWorkEntry(ctx context.Context, req apigen.RejectWorkEntryRequestObject) (apigen.RejectWorkEntryResponseObject, error) {
	if err := requireGrant(ctx, "may_manage_matches", mayManageMatches); err != nil {
		return nil, err
	}
	if err := s.deps.Library.RejectEntry(ctx, s.libraryViewer(ctx), req.WorkId, req.EntryId); err != nil {
		return nil, entryError(ctx, err)
	}
	return apigen.RejectWorkEntry204Response{}, nil
}

// AllowWorkEntry takes that back.
func (s *Server) AllowWorkEntry(ctx context.Context, req apigen.AllowWorkEntryRequestObject) (apigen.AllowWorkEntryResponseObject, error) {
	if err := requireGrant(ctx, "may_manage_matches", mayManageMatches); err != nil {
		return nil, err
	}
	if err := s.deps.Library.AllowEntry(ctx, s.libraryViewer(ctx), req.WorkId, req.EntryId); err != nil {
		return nil, entryError(ctx, err)
	}
	return apigen.AllowWorkEntry204Response{}, nil
}

// ListEntryMatches lists the matches that wait for an admin.
func (s *Server) ListEntryMatches(ctx context.Context, req apigen.ListEntryMatchesRequestObject) (apigen.ListEntryMatchesResponseObject, error) {
	at, id, err := parseTimeCursor(req.Params.PageToken)
	if err != nil {
		return nil, err
	}
	var after *library.WaitingCursor
	if at != nil {
		after = &library.WaitingCursor{At: *at, ID: id}
	}
	rows, next, err := s.deps.Library.WaitingMatches(ctx, after, pageSize(req.Params.PageSize))
	if err != nil {
		return nil, err
	}
	out := apigen.ListEntryMatches200JSONResponse{Matches: make([]apigen.EntryMatchRequest, len(rows))}
	for i, r := range rows {
		out.Matches[i] = apigen.EntryMatchRequest{Work: toWorkSummary(r.Work, r.Attached), Entry: toSummary(r.Entry), AskedAt: r.Asked}
	}
	if next != nil {
		out.NextPageToken = timeCursor(next.At, next.ID)
	}
	return out, nil
}
