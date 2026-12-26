// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/panelarr/server/internal/api/apigen"
	"github.com/panelarr/server/internal/auth"
	"github.com/panelarr/server/internal/joins"
)

// Error codes of joining.
const (
	codePairChanged   = "pair_changed"
	codePairHeld      = "pair_held"
	codeKeptApart     = "kept_apart"
	codeAlreadyJoined = "already_joined"
)

func joinsError(err error) error {
	var held *joins.HeldError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &held):
		return NewProblem(http.StatusConflict, codePairHeld, "there are reasons against joining this pair ("+strings.Join(held.Reasons, ", ")+"); set force to join it anyway")
	case errors.Is(err, joins.ErrGone):
		return NewProblem(http.StatusNotFound, CodeNotFound, "no such pair, or its works changed; read the list again")
	case errors.Is(err, joins.ErrChanged):
		return NewProblem(http.StatusConflict, codePairChanged, "the pair changed since it was listed; read the list again")
	case errors.Is(err, joins.ErrApart):
		return NewProblem(http.StatusConflict, codeKeptApart, "the two works are kept apart; take that back first")
	case errors.Is(err, joins.ErrJoined):
		return NewProblem(http.StatusConflict, codeAlreadyJoined, "the two works are joined already")
	}
	return err
}

// ListWorkJoins lists pairs of works whose entries became one.
func (s *Server) ListWorkJoins(ctx context.Context, req apigen.ListWorkJoinsRequestObject) (apigen.ListWorkJoinsResponseObject, error) {
	at, id, err := parseTimeCursor(req.Params.PageToken)
	if err != nil {
		return nil, err
	}
	var after *joins.Cursor
	if at != nil {
		after = &joins.Cursor{At: *at, ID: id}
	}
	filter := joins.FilterOpen
	if req.Params.State != nil {
		filter = string(*req.Params.State)
	}
	// Taken before reading, so that a pair found meanwhile counts as later.
	asOf := time.Now().UTC()
	pairs, next, err := s.deps.Joins.List(ctx, filter, after, pageSize(req.Params.PageSize))
	if err != nil {
		return nil, err
	}
	counts, err := s.deps.Joins.Counts(ctx)
	if err != nil {
		return nil, err
	}
	out := apigen.ListWorkJoins200JSONResponse{
		Joins: make([]apigen.WorkJoin, 0, len(pairs)), AsOf: asOf,
		Counts: apigen.WorkJoinCounts{Safe: counts.Safe, Held: counts.Held, Queued: counts.Queued, Apart: counts.Apart, Joined: counts.Joined},
	}
	if next != nil {
		out.NextPageToken = timeCursor(next.At, next.ID)
	}
	for _, p := range pairs {
		out.Joins = append(out.Joins, toWorkJoin(p))
	}
	return out, nil
}

func toWorkJoin(p joins.Pair) apigen.WorkJoin {
	side := func(s joins.Side) apigen.WorkJoinSide {
		out := apigen.WorkJoinSide{WorkId: s.WorkID, Title: s.Title}
		if c := s.Counts; c != nil {
			out.Followers, out.Chapters, out.Files, out.Sources = &c.Followers, &c.Chapters, &c.Files, &c.Sources
		}
		return out
	}
	out := apigen.WorkJoin{
		Id: p.ID, State: p.State, Reasons: nonNil(p.Reasons), Kept: side(p.Kept), Joined: side(p.Joined),
		Revision: nonEmpty(p.Revision), Problem: nonEmpty(p.Problem), Forced: p.Forced,
		Automatic: p.Automatic, FoundAt: p.FoundAt, JoinedAt: p.JoinedAt,
	}
	if p.State == joins.StateAsked && p.TaskID.Valid {
		out.TaskId = &p.TaskID.UUID
	}
	return out
}

// GetWorkJoinSettings says whether safe pairs are joined automatically.
func (s *Server) GetWorkJoinSettings(ctx context.Context, _ apigen.GetWorkJoinSettingsRequestObject) (apigen.GetWorkJoinSettingsResponseObject, error) {
	return apigen.GetWorkJoinSettings200JSONResponse{Automatic: s.deps.Joins.Automatic(ctx)}, nil
}

// SetWorkJoinSettings turns joining automatically on or off.
func (s *Server) SetWorkJoinSettings(ctx context.Context, req apigen.SetWorkJoinSettingsRequestObject) (apigen.SetWorkJoinSettingsResponseObject, error) {
	if err := s.deps.Joins.SetAutomatic(ctx, req.Body.Automatic); err != nil {
		return nil, err
	}
	s.deps.Log.InfoContext(ctx, "joining works automatically changed", "component", "audit", "on", req.Body.Automatic)
	return apigen.SetWorkJoinSettings200JSONResponse(*req.Body), nil
}

// JoinSafeWorks asks for every safe pair.
func (s *Server) JoinSafeWorks(ctx context.Context, req apigen.JoinSafeWorksRequestObject) (apigen.JoinSafeWorksResponseObject, error) {
	var before *time.Time
	if req.Body != nil {
		before = req.Body.FoundBefore
	}
	task, n, err := s.deps.Joins.AskSafe(ctx, auth.FromContext(ctx).User.ID, before)
	if err != nil {
		return nil, err
	}
	out := apigen.JoinSafeWorks202JSONResponse{Queued: n}
	if n > 0 {
		out.TaskId = &task
		s.deps.Log.InfoContext(ctx, "safe pairs asked to be joined", "component", "audit", "pairs", n)
	}
	return out, nil
}

// JoinWorks asks for one pair.
func (s *Server) JoinWorks(ctx context.Context, req apigen.JoinWorksRequestObject) (apigen.JoinWorksResponseObject, error) {
	force := deref(req.Body.Force)
	task, err := s.deps.Joins.Ask(ctx, auth.FromContext(ctx).User.ID, req.JoinId, req.Body.Revision, force)
	if err != nil {
		return nil, joinsError(err)
	}
	s.deps.Log.InfoContext(ctx, "pair asked to be joined", "component", "audit", "pair", req.JoinId, "force", force)
	return apigen.JoinWorks202JSONResponse{Queued: 1, TaskId: &task}, nil
}

// KeepWorksApart remembers that a pair stays two works.
func (s *Server) KeepWorksApart(ctx context.Context, req apigen.KeepWorksApartRequestObject) (apigen.KeepWorksApartResponseObject, error) {
	if err := s.deps.Joins.KeepApart(ctx, auth.FromContext(ctx).User.ID, req.JoinId); err != nil {
		return nil, joinsError(err)
	}
	s.deps.Log.InfoContext(ctx, "pair kept apart", "component", "audit", "pair", req.JoinId)
	return apigen.KeepWorksApart204Response{}, nil
}

// AllowWorksJoin takes "keep apart" back.
func (s *Server) AllowWorksJoin(ctx context.Context, req apigen.AllowWorksJoinRequestObject) (apigen.AllowWorksJoinResponseObject, error) {
	if err := s.deps.Joins.AllowJoin(ctx, auth.FromContext(ctx).User.ID, req.JoinId); err != nil {
		return nil, joinsError(err)
	}
	s.deps.Log.InfoContext(ctx, "pair no longer kept apart", "component", "audit", "pair", req.JoinId)
	return apigen.AllowWorksJoin204Response{}, nil
}
