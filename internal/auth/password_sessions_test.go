// SPDX-License-Identifier: GPL-3.0-or-later

package auth

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/panelarr/server/internal/store/db"
)

// With password login for admins only, the password sessions of everyone else
// stop being accepted, including those started before the setting was on.
func TestPasswordSessionsWhenAdminsOnly(t *testing.T) {
	t.Parallel()
	f := newWatchFixture(t)
	ctx := context.Background()
	reader := f.user
	admin, err := f.st.CreateUser(ctx, db.CreateUserParams{
		Username: "boss", PasswordHash: NoPassword, Role: RoleAdmin, ContentRatingCeiling: "safe", AllowedSources: []string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	start := func(u db.User, method string) string {
		t.Helper()
		sess, err := f.svc.startSession(ctx, f.st.Queries, u, ClientInfo{}, method)
		if err != nil {
			t.Fatal(err)
		}
		return sess.Token
	}
	password, sso := start(reader, SessionPassword), start(reader, SessionOIDC)
	adminPassword, adminSSO := start(admin, SessionPassword), start(admin, SessionOIDC)
	// A session from before the server recorded how it was started: the
	// database counts it as a password one, which is all there was then.
	old := start(reader, SessionOIDC)
	if _, err := f.st.Pool.Exec(ctx, "DELETE FROM sessions WHERE token_hash = $1", hashToken(old)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.Pool.Exec(ctx, `INSERT INTO sessions (token_hash, user_id, csrf_token, expires_at)
		VALUES ($1, $2, 'x', now() + interval '1 day')`, hashToken(old), reader.ID); err != nil {
		t.Fatal(err)
	}

	// The next start, with the setting on.
	svc := NewService(f.st, f.svc.hasher, nil)
	accepted := func(want bool, tokens ...string) {
		t.Helper()
		for i, token := range tokens {
			p, err := svc.AuthenticateSession(ctx, token)
			if err != nil {
				t.Fatal(err)
			}
			if (p != nil) != want {
				t.Errorf("session %d: accepted %v, want %v", i, p != nil, want)
			}
		}
	}
	methods := func(u db.User) []string {
		t.Helper()
		rows, err := svc.ListSessions(ctx, u)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range rows {
			out = append(out, r.AuthMethod)
		}
		slices.Sort(out)
		return out
	}
	accepted(true, password, sso, adminPassword, adminSSO, old)
	svc.SetPasswordAdminsOnly(true)
	accepted(false, password, old)
	accepted(true, sso, adminPassword, adminSSO)
	if got := methods(reader); !slices.Equal(got, []string{SessionOIDC}) {
		t.Errorf("listed %v", got)
	}
	if got := methods(admin); !slices.Equal(got, []string{SessionOIDC, SessionPassword}) {
		t.Errorf("the admin's listed %v", got)
	}
	// Nothing was deleted: the setting decides.
	svc.SetPasswordAdminsOnly(false)
	accepted(true, password, old)
}

// An admin role taken away without this process being told (another process,
// say) ends the open connections of their password session too.
func TestWatchPasswordSessionOfAFormerAdmin(t *testing.T) {
	t.Parallel()
	f := newWatchFixture(t)
	f.svc.WatchEvery = 5 * time.Millisecond
	f.svc.SetPasswordAdminsOnly(true)
	ctx := context.Background()
	u, err := f.st.SetUserRole(ctx, db.SetUserRoleParams{ID: f.user.ID, Role: RoleAdmin})
	if err != nil {
		t.Fatal(err)
	}
	f.user = u
	w := f.svc.Watch(f.session())
	defer w.Close()
	if _, err := f.elsewhere().SetUserRole(ctx, db.SetUserRoleParams{ID: u.ID, Role: RoleUser}); err != nil {
		t.Fatal(err)
	}
	f.ends(w)
}
