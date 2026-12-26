// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"github.com/panelarr/server/internal/auth"
	"github.com/panelarr/server/internal/meta"
	"github.com/panelarr/server/internal/store/db"
)

// What the metadata service says about a failure is for admins, cleaned;
// everyone else gets a general sentence.
func TestMetaMessagesByRole(t *testing.T) {
	t.Parallel()
	admin := auth.WithPrincipal(context.Background(), &auth.Principal{User: db.User{Role: auth.RoleAdmin}})
	detail := func(ctx context.Context, err error) string {
		t.Helper()
		var p *Problem
		if !errors.As(metaError(ctx, err), &p) {
			t.Fatalf("not a problem: %v", err)
		}
		return p.Detail
	}
	for _, code := range []connect.Code{
		connect.CodeNotFound, connect.CodeAlreadyExists, connect.CodeFailedPrecondition, connect.CodeInvalidArgument, connect.CodeInternal,
	} {
		err := connect.NewWireError(code, errors.New(leaky))
		if got := detail(context.Background(), err); strings.Contains(got, "reach (") || strings.Contains(got, "pass") || got == "" {
			t.Errorf("%s: a user reads %q", code, got)
		}
		if got := detail(admin, err); !strings.HasSuffix(got, cleaned) {
			t.Errorf("%s: an admin reads %q", code, got)
		}
	}
	err := &meta.ProviderUnavailableError{Provider: "books", Message: leaky}
	if got := detail(context.Background(), err); strings.Contains(got, "books") {
		t.Errorf("a user reads %q", got)
	}
	if got := detail(admin, err); !strings.Contains(got, "'books'") {
		t.Errorf("an admin reads %q", got)
	}
}

// The catalogue, library and import routes answer a metadata service error
// with that sentence.
func TestMetaErrorRoutes(t *testing.T) {
	t.Parallel()
	f := newImportFixture(t, false)
	imp := waitImport(t, f.user, f.user.uploadImport(importBackup().File(), 202).Id)
	f.meta.FailWith(connect.CodeInternal)
	for _, r := range []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, "/api/v1/catalog/search?q=story", nil},
		{http.MethodGet, "/api/v1/catalog/browse", nil},
		{http.MethodGet, "/api/v1/catalog/entries/e1", nil},
		{http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "e1"}},
		{http.MethodPost, importPath(imp.Id, "/items/3/resolve"), map[string]any{"entry_id": "e2"}},
	} {
		p := f.user.expectProblem(r.method, r.path, r.body, 502, "meta_error")
		if deref(p.Detail) != "the metadata request failed" {
			t.Errorf("%s: a user reads %q", r.path, deref(p.Detail))
		}
	}
	p := f.admin.expectProblem(http.MethodGet, "/api/v1/catalog/search?q=story", nil, 502, "meta_error")
	if !strings.Contains(deref(p.Detail), "failing for the test") {
		t.Errorf("an admin reads %q", deref(p.Detail))
	}
}
