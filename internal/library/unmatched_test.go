// SPDX-License-Identifier: GPL-3.0-or-later

package library_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/google/uuid"

	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"

	"github.com/panelarr/server/internal/library"
	"github.com/panelarr/server/internal/store/db"
	"github.com/panelarr/server/internal/users"
)

var orbit = library.SourceRef{SourceID: "fake:1001", Key: "/series/3"} // no entry has its title

func addOrbit(t *testing.T, f *fixture) db.Work {
	t.Helper()
	res, err := f.lib.AddFromSource(context.Background(), f.user, orbit, true)
	if err != nil || res.Added == nil || !library.Unmatched(res.Added.Work) {
		t.Fatalf("add: %v %+v", err, res)
	}
	return res.Added.Work
}

// TestSimultaneousAdds: many people add one series at once and share one work.
func TestSimultaneousAdds(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	const n = 6
	var wg sync.WaitGroup
	works, errs := make([]uuid.UUID, n), make([]error, n)
	start := make(chan struct{})
	for i := range n {
		u, err := f.st.CreateUser(ctx, db.CreateUserParams{Username: "user" + string(rune('1'+i)), PasswordHash: "x", Role: "user", MayAdd: true,
			ContentRatingCeiling: "safe", AllSources: true, AllowedSources: []string{}})
		if err != nil {
			t.Fatal(err)
		}
		wg.Go(func() {
			<-start
			res, err := f.lib.AddFromSource(ctx, library.Viewer{UserID: u.ID, Grants: users.GrantsOf(u)}, orbit, true)
			if errs[i] = err; err == nil {
				works[i] = res.Added.Work.ID
			}
		})
	}
	close(start)
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
	if len(slices.Compact(works)) != 1 {
		t.Errorf("works %v", works)
	}
	var rows, series, libs int
	if err := f.st.Pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM works), (SELECT count(*) FROM source_series), (SELECT count(*) FROM library_entries)`).Scan(&rows, &series, &libs); err != nil ||
		rows != 1 || series != 1 || libs != n {
		t.Errorf("%d works, %d series, %d in libraries (%v)", rows, series, libs, err)
	}
}

// TestRefreshLeavesUnmatched: the refresh job asks nothing about a work
// without an entry, doesn't change it, and refreshes the others as before.
func TestRefreshLeavesUnmatched(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	w := addOrbit(t, f)
	added, err := f.lib.Add(ctx, f.user, "e1", nil)
	if err != nil {
		t.Fatal(err)
	}
	waitMatched(t, f, added.Work.ID)
	f.meta.SetRating("e1", metadatav1.ContentRating_CONTENT_RATING_SUGGESTIVE)
	f.meta.Calls()
	updated, conflicts, err := f.lib.RefreshFromMeta(ctx, 100)
	if err != nil || updated != 1 || conflicts != 0 {
		t.Fatalf("refresh: %d %d %v", updated, conflicts, err)
	}
	if _, asked, _ := f.meta.Calls(); asked != 1 {
		t.Errorf("%d entries asked for, want the matched work's", asked)
	}
	now, err := f.st.GetWork(ctx, w.ID)
	if err != nil || now != w {
		t.Errorf("the unmatched work changed (%v)\n got %+v\nwant %+v", err, now, w)
	}
	if m, err := f.st.GetWork(ctx, added.Work.ID); err != nil || m.ContentRating != "suggestive" {
		t.Errorf("the matched work wasn't refreshed: %v %+v", err, m)
	}
}

// TestUnmatchedOnOtherSources: nobody looks for such a work elsewhere by
// itself; asked to, matching uses what the source said, also with the
// metadata service down.
func TestUnmatchedOnOtherSources(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	f.fake.Sources[0].Series[2].Series.AltTitles = []string{"Stille\x00 Bahn"} // PostgreSQL can't store a NUL
	w := addOrbit(t, f)
	got, err := f.lib.Get(ctx, f.user, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	if de := sourceOf(t, got, "fake:2001"); de.Attached != nil || de.Status != "unchecked" {
		t.Fatalf("looked for unasked: %+v", de)
	}
	f.meta.SetDown(true)
	if _, err := f.lib.Rematch(ctx, w.ID, f.user.UserID, false); err != nil {
		t.Fatal(err)
	}
	got = waitMatched(t, f, w.ID)
	if de := sourceOf(t, got, "fake:2001"); de.Attached == nil || de.Attached.Title != "Stille Bahn" || library.EvidenceOf(*de.Attached).EntryTitle != "A Quiet Orbit" {
		t.Fatalf("not found on the other source: %+v", de)
	}
	if en := sourceOf(t, got, "fake:1001"); en.Attached == nil || en.Attached.Key != orbit.Key {
		t.Fatalf("own source %+v", en)
	}
}

// TestWithoutEntryUsesWhatIsThere: a clear entry, or a work that has the
// series already, is used instead of a new work.
func TestWithoutEntryUsesWhatIsThere(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	res, err := f.lib.AddFromSource(ctx, f.user, library.SourceRef{SourceID: "fake:1001", Key: "/series/1"}, true)
	if err != nil || res.Added == nil || res.Added.Work.MetaEntryID.String != "e1" {
		t.Fatalf("clear: %v %+v", err, res)
	}
	// Unclear (another author), but somebody attached it to the entry's work.
	ref := library.SourceRef{SourceID: "fake:1001", Key: "/series/2"}
	picked, err := f.lib.Add(ctx, f.user, "e2", &ref)
	if err != nil {
		t.Fatal(err)
	}
	res, err = f.lib.AddFromSource(ctx, f.user, ref, true)
	if err != nil || res.Added == nil || res.Added.New || res.Added.Work.ID != picked.Work.ID {
		t.Fatalf("attached before: %v %+v", err, res)
	}
}

// TestSourceComesBack: the series of a removed source go with it. Added
// again once it is back, the series is the same work.
func TestSourceComesBack(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	w := addOrbit(t, f)
	if _, err := f.st.Pool.Exec(ctx, `DELETE FROM source_series`); err != nil {
		t.Fatal(err)
	}
	res, err := f.lib.AddFromSource(ctx, f.user, orbit, true)
	if err != nil || res.Added == nil || res.Added.New || res.Added.Work.ID != w.ID {
		t.Fatalf("again: %v %+v", err, res)
	}
	got, err := f.lib.Get(ctx, f.user, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	if en := sourceOf(t, got, "fake:1001"); en.Attached == nil || en.Attached.Key != orbit.Key {
		t.Errorf("attached %+v", en)
	}
}

// TestWithoutEntryIsNoWayAroundARating: a series that clearly is an entry
// above the user's ceiling, or attached only to a work they may not see,
// isn't added without its rating. The answer is the same for both.
func TestWithoutEntryIsNoWayAroundARating(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	f.meta.AddEntry(entry("adult", "A Quiet Orbit", metadatav1.ContentRating_CONTENT_RATING_PORNOGRAPHIC, "A. Author"))
	if _, err := f.lib.AddFromSource(ctx, f.user, orbit, true); !errors.Is(err, library.ErrSeriesRefused) {
		t.Errorf("above the ceiling: %v", err)
	}
	adult := f.user
	adult.Grants.ContentRatingCeiling = "pornographic"
	if res, err := f.lib.AddFromSource(ctx, adult, orbit, true); err != nil || res.Added.Work.MetaEntryID.String != "adult" {
		t.Fatalf("within the ceiling: %v %+v", err, res)
	}
	other, err := f.st.CreateUser(ctx, db.CreateUserParams{Username: "user1", PasswordHash: "x", Role: "user", MayAdd: true,
		ContentRatingCeiling: "safe", AllSources: true, AllowedSources: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	f.meta.SetDown(true)
	if _, err := f.lib.AddFromSource(ctx, library.Viewer{UserID: other.ID, Grants: users.GrantsOf(other)}, orbit, true); !errors.Is(err, library.ErrSeriesRefused) {
		t.Errorf("on a hidden work: %v", err)
	}
}
