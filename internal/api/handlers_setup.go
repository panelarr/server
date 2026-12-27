// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"errors"
	"math"
	"strconv"

	"github.com/panelarr/server/internal/api/apigen"
	"github.com/panelarr/server/internal/auth"
	"github.com/panelarr/server/internal/users"
)

func (s *Server) toSetup(ctx context.Context, st users.SetupStatus) apigen.SetupStatus {
	out := apigen.SetupStatus{AdminCreated: st.AdminCreated, SetupCodeRequired: !st.AdminCreated, Completed: st.CompletedAt != nil, CompletedAt: st.CompletedAt}
	if _, err := s.deps.Meta.Client(); err == nil {
		out.MetaConfigured = true
		out.MetaReady = s.deps.Meta.Check(ctx, false).Ready
	}
	return out
}

// GetSetup reports the first-run wizard's state.
func (s *Server) GetSetup(ctx context.Context, _ apigen.GetSetupRequestObject) (apigen.GetSetupResponseObject, error) {
	st, err := s.deps.Users.SetupStatus(ctx)
	if err != nil {
		return nil, err
	}
	return apigen.GetSetup200JSONResponse(s.toSetup(ctx, st)), nil
}

// CreateSetupAdmin creates the first account and signs it in.
func (s *Server) CreateSetupAdmin(ctx context.Context, req apigen.CreateSetupAdminRequestObject) (apigen.CreateSetupAdminResponseObject, error) {
	b := req.Body
	u, sess, err := s.deps.Users.CreateFirstAdmin(ctx, deref(b.SetupCode), users.NewUser{
		Username: b.Username, Password: b.Password, DisplayName: deref(b.DisplayName),
	}, s.clientInfo(ctx))
	if err != nil {
		setRetryAfter(ctx, err)
		return nil, domainError(err)
	}
	s.setSessionCookies(ctx, sess)
	return apigen.CreateSetupAdmin201JSONResponse{User: toUser(u), CsrfToken: sess.CSRFToken}, nil
}

// CompleteSetup finishes the wizard.
func (s *Server) CompleteSetup(ctx context.Context, _ apigen.CompleteSetupRequestObject) (apigen.CompleteSetupResponseObject, error) {
	st, err := s.deps.Users.CompleteSetup(ctx, auth.FromContext(ctx).User.ID)
	if err != nil {
		return nil, err
	}
	return apigen.CompleteSetup200JSONResponse(s.toSetup(ctx, st)), nil
}

// setRetryAfter says when to try again after err, a refusal for too many
// failed attempts.
func setRetryAfter(ctx context.Context, err error) {
	var rl *auth.RateLimitedError
	if w := responseWriter(ctx); w != nil && errors.As(err, &rl) {
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(rl.RetryAfter.Seconds()))))
	}
}

func (s *Server) clientInfo(ctx context.Context) auth.ClientInfo {
	ua, _ := ctx.Value(userAgentKey).(string)
	return auth.ClientInfo{IP: ClientIP(ctx), UserAgent: ua}
}

func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}
