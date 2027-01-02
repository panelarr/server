// SPDX-License-Identifier: GPL-3.0-or-later

package library_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/panelarr/server/internal/events"
	"github.com/panelarr/server/internal/library"
	"github.com/panelarr/server/internal/store/db"
	"github.com/panelarr/server/internal/users"
)

// listener is a person with a stream open.
type listener struct {
	viewer library.Viewer
	sub    *events.Subscription
}

// listen creates a user with a stream open. admin is the role the stream was
// opened with, which may not be the user's any more.
func (f *fixture) listen(t *testing.T, name, role, ceiling string, admin bool, sources ...string) listener {
	t.Helper()
	u, err := f.st.CreateUser(context.Background(), db.CreateUserParams{Username: name, PasswordHash: "x", Role: role,
		ContentRatingCeiling: ceiling, AllSources: len(sources) == 0, AllowedSources: append([]string{}, sources...)})
	if err != nil {
		t.Fatal(err)
	}
	sub := f.hub.Subscribe(events.Viewer{UserID: u.ID, Admin: admin})
	t.Cleanup(sub.Close)
	return listener{viewer: library.Viewer{UserID: u.ID, Admin: role == "admin", Grants: users.Effective(u)}, sub: sub}
}

// told announces work.updated for each work, then for seenByAll, and returns
// which of the works each listener was told about. Events go out in order, so
// the last one's arrival means that the others were judged.
func told(t *testing.T, f *fixture, who map[string]listener, seenByAll uuid.UUID, works ...uuid.UUID) map[string][]uuid.UUID {
	t.Helper()
	for _, id := range append(slices.Clone(works), seenByAll) {
		f.lib.Announce(id, events.Notice{Type: "work.updated", Data: id, To: events.Audience{All: true}})
	}
	out := map[string][]uuid.UUID{}
	for name, l := range who {
		deadline := time.After(10 * time.Second)
		for done := false; !done; {
			select {
			case e := <-l.sub.C:
				if e.Type != "work.updated" {
					continue
				}
				if id := e.Data.(uuid.UUID); id == seenByAll {
					done = true
				} else {
					out[name] = append(out[name], id)
				}
			case <-deadline:
				t.Fatalf("%s: no event", name)
			}
		}
	}
	return out
}

// TestWorkEventsReachWhoMaySee: an event of a work reaches whoever Get shows
// it to, followers or not, and nobody else.
func TestWorkEventsReachWhoMaySee(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	work := func(title, rating string, sources ...string) uuid.UUID {
		var id uuid.UUID
		if err := f.st.Pool.QueryRow(ctx, `INSERT INTO works (title, sort_title, content_rating) VALUES ($1, $1, $2) RETURNING id`,
			title, rating).Scan(&id); err != nil {
			t.Fatal(err)
		}
		for _, src := range sources {
			if _, err := f.st.Pool.Exec(ctx, `INSERT INTO source_series (work_id, source_id, key, title, state, origin)
				VALUES ($1, $2, $3, $3, 'attached', 'manual')`, id, src, title); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}
	open := work("Open", "safe", "fake:1001")
	erotic := work("Erotic", "erotic", "fake:1001")
	german := work("German", "safe", "fake:2001")
	public := work("Public", "safe")

	who := map[string]listener{
		"stranger": f.listen(t, "stranger", "user", "suggestive", false),
		"adult":    f.listen(t, "adult", "user", "erotic", false),
		"follower": f.listen(t, "follower", "user", "suggestive", false),
		"english":  f.listen(t, "english", "user", "erotic", false, "fake:1001"),
		"admin":    f.listen(t, "admin", "admin", "safe", true),
		// Made a user again while the stream is open.
		"demoted": f.listen(t, "demoted", "user", "safe", true),
		// Disabled while the stream is open.
		"disabled": f.listen(t, "disabled", "user", "erotic", false),
	}
	if _, err := f.st.Pool.Exec(ctx, "UPDATE users SET disabled = true WHERE id = $1", who["disabled"].viewer.UserID); err != nil {
		t.Fatal(err)
	}
	// Following a work above one's ceiling doesn't show it.
	if _, err := f.st.Pool.Exec(ctx, "INSERT INTO library_entries (user_id, work_id) VALUES ($1, $2), ($1, $3)",
		who["follower"].viewer.UserID, open, erotic); err != nil {
		t.Fatal(err)
	}
	disabled := who["disabled"]
	delete(who, "disabled")

	check := func(what string, want map[string][]uuid.UUID) {
		t.Helper()
		got := told(t, f, who, public, open, erotic, german)
		for name := range who {
			if !slices.Equal(got[name], want[name]) {
				t.Errorf("%s: %s was told of %v, want %v", what, name, got[name], want[name])
			}
		}
		// The same rule as reading the work.
		for name, l := range who {
			for _, id := range []uuid.UUID{open, erotic, german} {
				v := l.viewer
				v.MaxRating = f.metaSvc.MaxRating(ctx)
				_, err := f.lib.Get(ctx, v, id)
				if (err == nil) != slices.Contains(got[name], id) {
					t.Errorf("%s: %s, work %v: Get says %v", what, name, id, err)
				}
			}
		}
		if n := len(disabled.sub.C); n != 0 {
			t.Errorf("%s: a disabled user got %d events", what, n)
		}
	}
	check("no limit", map[string][]uuid.UUID{
		"stranger": {open, german},
		"adult":    {open, erotic, german},
		"follower": {open, german},
		"english":  {open, erotic},
		"admin":    {open, erotic, german},
		"demoted":  {open, german},
	})

	// A lowered rating limit counts from the next event on.
	if _, err := f.st.Pool.Exec(ctx, "UPDATE users SET content_rating_ceiling = 'safe' WHERE id = $1", who["adult"].viewer.UserID); err != nil {
		t.Fatal(err)
	}
	adult := who["adult"]
	adult.viewer.Grants.ContentRatingCeiling = "safe"
	who["adult"] = adult
	// The instance's limit hides what isn't in one's own library, from
	// admins too.
	if _, err := f.st.Pool.Exec(ctx, "UPDATE works SET content_rating = 'suggestive' WHERE id IN ($1, $2)", open, german); err != nil {
		t.Fatal(err)
	}
	if err := f.metaSvc.SetContentLimits(ctx, "safe", false); err != nil {
		t.Fatal(err)
	}
	check("limits", map[string][]uuid.UUID{"follower": {open}})
}

// TestWorkEventsOfAGoneWork: nobody is told about a work that isn't there.
func TestWorkEventsOfAGoneWork(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	var public uuid.UUID
	if err := f.st.Pool.QueryRow(context.Background(), `INSERT INTO works (title, sort_title, content_rating) VALUES ('P', 'P', 'safe') RETURNING id`).Scan(&public); err != nil {
		t.Fatal(err)
	}
	who := map[string]listener{"stranger": f.listen(t, "stranger", "user", "safe", false)}
	if got := told(t, f, who, public, uuid.New()); len(got) != 0 {
		t.Errorf("told %v", got)
	}
}
