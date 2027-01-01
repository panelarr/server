// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/panelarr/server/internal/api/apigen"
	"github.com/panelarr/server/internal/auth"
	"github.com/panelarr/server/internal/expression"
	"github.com/panelarr/server/internal/store/db"
	"github.com/panelarr/server/internal/updates"
)

// Updates of the library: runs that check many series (docs/updates.md).

func updatesError(ctx context.Context, err error) error {
	admin := isAdmin(ctx)
	var active *updates.ActiveError
	var bad *updates.SettingsError
	var cond *updates.ConditionsError
	switch {
	case errors.As(err, &active):
		return &Problem{Status: http.StatusConflict, Code: "already_running", Detail: "an update is running as " + active.Run.ID.String(), CurrentRunID: &active.Run.ID}
	case errors.As(err, &bad):
		return placedProblem(bad.Field, bad.Reason, bad.Position)
	case errors.As(err, &cond):
		// What the admins wrote is theirs to see.
		p := NewProblem(http.StatusConflict, "conditions_invalid", "the conditions of this update can't be used; an admin has to correct them")
		if admin {
			p.Fields = placedProblem("conditions.expression", cond.Err.Message, cond.Err.Position).Fields
		}
		return p
	case errors.Is(err, updates.ErrNotFound):
		return NewProblem(http.StatusNotFound, CodeNotFound, "no such update")
	case errors.Is(err, updates.ErrNotRunning):
		return NewProblem(http.StatusConflict, "not_running", "the update has ended")
	}
	return err
}

func updateViewer(ctx context.Context) updates.Viewer {
	p := auth.FromContext(ctx)
	return updates.Viewer{UserID: p.User.ID, Admin: p.IsAdmin()}
}

func updateKind(body *apigen.UpdateRunStart) string {
	if body != nil && body.Kind != nil {
		return string(*body.Kind)
	}
	return updates.KindFull
}

// toConditions leaves the expression out for all but admins: it is their text,
// and may name a work others don't get to see.
func toConditions(ctx context.Context, c updates.Conditions) apigen.UpdateConditions {
	out := apigen.UpdateConditions{Match: apigen.UpdateConditionsMatch(c.Match), Started: c.Started, NotCompleted: c.NotCompleted, AutoDownload: c.AutoDownload}
	if isAdmin(ctx) {
		out.Expression = nonEmpty(c.Expression)
	}
	return out
}

func toExpressionError(e *expression.Error) *apigen.ExpressionError {
	if e == nil {
		return nil
	}
	return &apigen.ExpressionError{Message: e.Message, Position: positionOf(e.Position)}
}

func (s *Server) toUpdateRun(ctx context.Context, r db.UpdateRun, startedBy string) apigen.UpdateRun {
	c := updates.CountsOf(r)
	out := apigen.UpdateRun{
		Id: r.ID, Kind: apigen.UpdateKind(r.Kind), Everyone: !r.UserID.Valid, Trigger: apigen.UpdateRunTrigger(r.Trigger),
		State: apigen.UpdateRunState(r.State), StartedAt: r.StartedAt, FinishedAt: r.FinishedAt,
		Counts: apigen.UpdateRunCounts{
			Total: c.Total, Queued: c.Queued, Checking: c.Checking, Waiting: c.Waiting, Done: c.Done, Failed: c.Failed,
			Skipped: c.Skipped, Cancelled: c.Cancelled, NewChapters: c.NewChapters,
		},
	}
	if !r.UserID.Valid {
		out.StartedBy = nonEmpty(startedBy)
	}
	if len(r.Conditions) > 0 {
		var cond updates.RunConditions
		if json.Unmarshal(r.Conditions, &cond) == nil {
			out.Conditions = ptr(toConditions(ctx, cond.Conditions))
			if isAdmin(ctx) {
				out.ExpressionError = toExpressionError(cond.Error)
			}
		}
	}
	if r.State == updates.StateRunning && s.deps.Updates.Paused() {
		out.Paused = ptr(true)
	}
	return out
}

// updateRun is toUpdateRun for one run, with who started it.
func (s *Server) updateRun(ctx context.Context, r db.UpdateRun) (apigen.UpdateRun, error) {
	name := ""
	if !r.UserID.Valid && r.StartedBy.Valid {
		u, err := s.deps.Store.GetUser(ctx, r.StartedBy.UUID)
		if err != nil {
			return apigen.UpdateRun{}, err
		}
		name = u.Username
	}
	return s.toUpdateRun(ctx, r, name), nil
}

// GetMyUpdatesStatus says how the chapter checks of the caller's library
// stand, and which updates are going on or due.
func (s *Server) GetMyUpdatesStatus(ctx context.Context, _ apigen.GetMyUpdatesStatusRequestObject) (apigen.GetMyUpdatesStatusResponseObject, error) {
	v := s.libraryViewer(ctx)
	works, err := s.deps.Library.VisibleWorks(ctx, v)
	if err != nil {
		return nil, err
	}
	st, err := s.deps.Chapters.ChecksOf(ctx, works)
	if err != nil {
		return nil, err
	}
	set, err := s.deps.Updates.Settings(ctx)
	if err != nil {
		return nil, err
	}
	next, err := s.deps.Updates.Next(ctx)
	if err != nil {
		return nil, err
	}
	out := apigen.GetMyUpdatesStatus200JSONResponse{
		LastCheckedAt: st.LastCheckedAt, Checking: st.Checking, Waiting: st.Waiting, Failing: st.Failing,
		NextReadingAt: next.Reading, NextFullAt: next.Full, NextCheckAt: earlier(next.Reading, next.Full),
		Conditions: ptr(toConditions(ctx, set.Conditions)),
	}
	if s.deps.Updates.Paused() {
		out.Paused = ptr(true)
	}
	own, err := s.deps.Updates.Active(ctx, v.UserID)
	if err != nil {
		return nil, err
	}
	if own != nil {
		out.ActiveRun = ptr(s.toUpdateRun(ctx, *own, ""))
	}
	all, err := s.deps.Updates.Active(ctx, uuid.Nil)
	if err != nil {
		return nil, err
	}
	if all != nil {
		out.EveryoneRun = &apigen.EveryoneUpdate{Kind: apigen.UpdateKind(all.Kind), StartedAt: all.StartedAt}
		if updateViewer(ctx).Admin {
			out.EveryoneRun.Id = &all.ID
		}
	}
	return out, nil
}

func earlier(a, b *time.Time) *time.Time {
	if a == nil || (b != nil && b.Before(*a)) {
		return b
	}
	return a
}

// RefreshMyUpdates starts an update of the caller's library.
func (s *Server) RefreshMyUpdates(ctx context.Context, req apigen.RefreshMyUpdatesRequestObject) (apigen.RefreshMyUpdatesResponseObject, error) {
	v := s.libraryViewer(ctx)
	works, err := s.deps.Library.VisibleWorks(ctx, v)
	if err != nil {
		return nil, err
	}
	run, err := s.deps.Updates.Start(ctx, updates.Start{Kind: updateKind(req.Body), User: v.UserID, Works: works, By: v.UserID})
	if err != nil {
		return nil, updatesError(ctx, err)
	}
	return apigen.RefreshMyUpdates202JSONResponse{Queued: updates.CountsOf(run).Total, RunId: &run.ID}, nil
}

// StartUpdateRun starts an update of everyone's library.
func (s *Server) StartUpdateRun(ctx context.Context, req apigen.StartUpdateRunRequestObject) (apigen.StartUpdateRunResponseObject, error) {
	run, err := s.deps.Updates.Start(ctx, updates.Start{Kind: updateKind(req.Body), By: auth.FromContext(ctx).User.ID})
	if err != nil {
		return nil, updatesError(ctx, err)
	}
	out, err := s.updateRun(ctx, run)
	if err != nil {
		return nil, err
	}
	return apigen.StartUpdateRun202JSONResponse(out), nil
}

// ListUpdateRuns lists the caller's runs and, for admins, those for everyone.
func (s *Server) ListUpdateRuns(ctx context.Context, req apigen.ListUpdateRunsRequestObject) (apigen.ListUpdateRunsResponseObject, error) {
	at, id, err := parseTimeCursor(req.Params.PageToken)
	if err != nil {
		return nil, err
	}
	v, limit := updateViewer(ctx), pageSize(req.Params.PageSize)
	p := db.ListUpdateRunsParams{
		UserID: uuid.NullUUID{UUID: v.UserID, Valid: true}, Own: true, Everyone: v.Admin, Before: at, Lim: int32(limit + 1), //nolint:gosec // bounded
	}
	if at != nil {
		p.BeforeID = uuid.NullUUID{UUID: id, Valid: true}
	}
	switch scope := deref(req.Params.Scope); {
	case scope == apigen.ListUpdateRunsParamsScopeEveryone && !v.Admin:
		return nil, NewProblem(http.StatusForbidden, "forbidden", "only admins see updates for everyone")
	case scope == apigen.ListUpdateRunsParamsScopeEveryone:
		p.Own = false
	case scope == apigen.ListUpdateRunsParamsScopeMine:
		p.Everyone = false
	}
	rows, err := s.deps.Store.ListUpdateRuns(ctx, p)
	if err != nil {
		return nil, err
	}
	out := apigen.ListUpdateRuns200JSONResponse{Runs: []apigen.UpdateRun{}}
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[len(rows)-1].UpdateRun
		out.NextPageToken = timeCursor(last.StartedAt, last.ID)
	}
	for _, r := range rows {
		out.Runs = append(out.Runs, s.toUpdateRun(ctx, r.UpdateRun, r.StartedByName))
	}
	return out, nil
}

// GetUpdateRun returns one run.
func (s *Server) GetUpdateRun(ctx context.Context, req apigen.GetUpdateRunRequestObject) (apigen.GetUpdateRunResponseObject, error) {
	run, err := s.deps.Updates.Get(ctx, updateViewer(ctx), req.RunId)
	if err != nil {
		return nil, updatesError(ctx, err)
	}
	out, err := s.updateRun(ctx, run)
	if err != nil {
		return nil, err
	}
	return apigen.GetUpdateRun200JSONResponse(out), nil
}

// ListUpdateRunItems lists the series of a run.
func (s *Server) ListUpdateRunItems(ctx context.Context, req apigen.ListUpdateRunItemsRequestObject) (apigen.ListUpdateRunItemsResponseObject, error) {
	run, err := s.deps.Updates.Get(ctx, updateViewer(ctx), req.RunId)
	if err != nil {
		return nil, updatesError(ctx, err)
	}
	after, err := decodePageToken(req.Params.PageToken)
	if err != nil {
		return nil, err
	}
	limit := pageSize(req.Params.PageSize)
	p := db.ListUpdateRunItemsParams{RunID: run.ID, Lim: int32(limit + 1)} //nolint:gosec // bounded
	if after != "" {
		title, id, ok := strings.Cut(after, "\x00")
		uid, uerr := uuid.Parse(id)
		if !ok || uerr != nil {
			return nil, fieldProblem("page_token", "not a token from this API")
		}
		p.AfterTitle.String, p.AfterTitle.Valid = title, true
		p.AfterID = uuid.NullUUID{UUID: uid, Valid: true}
	}
	if req.Params.State != nil {
		p.State.String, p.State.Valid = string(*req.Params.State), true
	}
	v := s.libraryViewer(ctx)
	if !v.Admin {
		p.OnlyWorks = true
		if p.WorkIds, err = s.deps.Library.VisibleWorks(ctx, v); err != nil {
			return nil, err
		}
	}
	rows, err := s.deps.Store.ListUpdateRunItems(ctx, p)
	if err != nil {
		return nil, err
	}
	out := apigen.ListUpdateRunItems200JSONResponse{Items: make([]apigen.UpdateRunItem, 0, len(rows))}
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[len(rows)-1]
		out.NextPageToken = encodePageToken(last.SortTitle + "\x00" + last.UpdateRunItem.SeriesID.String())
	}
	for _, r := range rows {
		it := r.UpdateRunItem
		item := apigen.UpdateRunItem{
			SeriesId: it.SeriesID, WorkId: r.WorkID, WorkTitle: r.WorkTitle, State: apigen.UpdateRunItemState(it.State),
			NewChapters: int(it.NewChapters), StartedAt: it.StartedAt, FinishedAt: it.FinishedAt,
		}
		if r.CoverUrl != "" {
			item.WorkCoverUrl = ptr(BasePath + "/works/" + r.WorkID.String() + "/cover")
		}
		if v.Admin || v.Grants.AllSources || slices.Contains(v.Grants.AllowedSources, r.SourceID) {
			item.SourceId, item.SourceName = &r.SourceID, nonEmpty(r.SourceName)
		}
		if it.State == string(apigen.UpdateRunItemStateSkipped) {
			item.Error = nonEmpty(it.Error) // the server's own words
		} else {
			item.Error = nonEmpty(taskError(v.Admin, it.Error))
		}
		if c := updateErrorCode(it.State == string(apigen.UpdateRunItemStateSkipped), it.Error); c != "" {
			item.ErrorCode = ptr(c)
		}
		out.Items = append(out.Items, item)
	}
	return out, nil
}

// CancelUpdateRun ends a run.
func (s *Server) CancelUpdateRun(ctx context.Context, req apigen.CancelUpdateRunRequestObject) (apigen.CancelUpdateRunResponseObject, error) {
	run, err := s.deps.Updates.Cancel(ctx, updateViewer(ctx), req.RunId)
	if err != nil {
		return nil, updatesError(ctx, err)
	}
	if !run.UserID.Valid {
		s.deps.Log.InfoContext(ctx, "update for everyone cancelled", "component", "audit", "run", run.ID, "actor", auth.FromContext(ctx).User.ID)
	}
	out, err := s.updateRun(ctx, run)
	if err != nil {
		return nil, err
	}
	return apigen.CancelUpdateRun200JSONResponse(out), nil
}

func (s *Server) toUpdateSettings(ctx context.Context, v updates.Settings) apigen.UpdateSettings {
	return apigen.UpdateSettings{
		Reading:    apigen.UpdateSchedule{Enabled: v.Reading.Enabled, IntervalHours: v.Reading.IntervalHours},
		Full:       apigen.UpdateSchedule{Enabled: v.Full.Enabled, IntervalHours: v.Full.IntervalHours},
		Conditions: toConditions(ctx, v.Conditions),

		ExpressionError: toExpressionError(s.deps.Updates.ExpressionError(v.Conditions)),
	}
}

// GetUpdateSettings returns the scheduled updates.
func (s *Server) GetUpdateSettings(ctx context.Context, _ apigen.GetUpdateSettingsRequestObject) (apigen.GetUpdateSettingsResponseObject, error) {
	set, err := s.deps.Updates.Settings(ctx)
	if err != nil {
		return nil, err
	}
	return apigen.GetUpdateSettings200JSONResponse(s.toUpdateSettings(ctx, set)), nil
}

// SetUpdateSettings changes the scheduled updates.
func (s *Server) SetUpdateSettings(ctx context.Context, req apigen.SetUpdateSettingsRequestObject) (apigen.SetUpdateSettingsResponseObject, error) {
	b := req.Body
	set := updates.Settings{
		Reading: updates.Schedule{Enabled: b.Reading.Enabled, IntervalHours: b.Reading.IntervalHours},
		Full:    updates.Schedule{Enabled: b.Full.Enabled, IntervalHours: b.Full.IntervalHours},
		Conditions: updates.Conditions{
			Match: string(b.Conditions.Match), Started: b.Conditions.Started, NotCompleted: b.Conditions.NotCompleted, AutoDownload: b.Conditions.AutoDownload,
		},
	}
	var err error
	if b.Conditions.Expression != nil {
		set.Conditions.Expression = *b.Conditions.Expression
		err = s.deps.Updates.SetSettings(ctx, callerID(ctx), set)
	} else {
		set, err = s.deps.Updates.SetOtherSettings(ctx, set)
	}
	if err != nil {
		return nil, updatesError(ctx, err)
	}
	s.deps.Log.InfoContext(ctx, "update settings changed", "component", "audit", "actor", auth.FromContext(ctx).User.ID)
	return apigen.SetUpdateSettings200JSONResponse(s.toUpdateSettings(ctx, set)), nil
}
