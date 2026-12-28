// SPDX-License-Identifier: GPL-3.0-or-later

package library_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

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

// TestSourceComesBackToAnotherSource: the work got a series on another source
// while its own was gone. It is still the same work, unless a person detached
// the series there.
func TestSourceComesBackToAnotherSource(t *testing.T) {
	t.Parallel()
	for name, detached := range map[string]bool{"source removed": false, "detached by hand": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			ctx := context.Background()
			w := addOrbit(t, f)
			if detached {
				if _, err := f.lib.Detach(ctx, f.user, w.ID, attachedOn(t, f, w.ID, orbit.SourceID).ID); err != nil {
					t.Fatal(err)
				}
			} else if _, err := f.st.Pool.Exec(ctx, `DELETE FROM source_series`); err != nil {
				t.Fatal(err)
			}
			if _, err := f.lib.AttachRef(ctx, f.user, w.ID, library.SourceRef{SourceID: "fake:2001", Key: "/series/3"}, library.OriginManual); err != nil {
				t.Fatal(err)
			}
			res, err := f.lib.AddFromSource(ctx, f.user, orbit, true)
			if err != nil || res.Added == nil || (res.Added.Work.ID == w.ID) == detached {
				t.Fatalf("again: %v %+v", err, res)
			}
			attachedOn(t, f, res.Added.Work.ID, orbit.SourceID)
		})
	}
}

// TestSourceComesBackDuringAnAttach: another series of the same source is
// attached while the add waits for the work. That one stays, and the series
// becomes a work of its own.
func TestSourceComesBackDuringAnAttach(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	w := addOrbit(t, f)
	tx, err := f.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := f.st.Pool.Exec(ctx, `DELETE FROM source_series`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM works WHERE id = $1 FOR UPDATE`, w.ID); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	var res library.FromSource
	go func() {
		var err error
		res, err = f.lib.AddFromSource(ctx, f.user, orbit, true)
		done <- err
	}()
	waitForLock(t, f, 1)
	if _, err := tx.Exec(ctx, `INSERT INTO source_series (work_id, source_id, key, title, state, origin) VALUES ($1, 'fake:1001', '/series/4', 'x', 'attached', 'manual')`, w.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil || res.Added == nil || res.Added.Work.ID == w.ID {
		t.Fatalf("add: %v %+v", err, res)
	}
	if se := attachedOn(t, f, w.ID, "fake:1001"); se.Key != "/series/4" {
		t.Errorf("the work's series is %s", se.Key)
	}
}

// waitForLock waits until n statements wait for a lock.
func waitForLock(t *testing.T, f *fixture, n int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting int
		if err := f.st.Pool.QueryRow(context.Background(), `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d statements wait for a lock, want %d", waiting, n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func attachedOn(t *testing.T, f *fixture, work uuid.UUID, source string) db.SourceSeries {
	t.Helper()
	se, err := f.st.AttachedOnSource(context.Background(), db.AttachedOnSourceParams{WorkID: work, SourceID: source})
	if err != nil {
		t.Fatalf("attached on %s: %v", source, err)
	}
	return se
}

// recordedHooks notes what the chapters service is told.
type recordedHooks struct {
	mu                sync.Mutex
	attached, changed []uuid.UUID
}

func (h *recordedHooks) SeriesAttached(_ context.Context, se db.SourceSeries, _ bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.attached = append(h.attached, se.ID)
}

func (h *recordedHooks) WorkChanged(_ context.Context, work uuid.UUID) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.changed = append(h.changed, work)
}

// TestAddAgainRebuildsChapters: a series that comes back has its chapters
// built from what is stored, also when its source doesn't answer the check.
func TestAddAgainRebuildsChapters(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	w := addOrbit(t, f)
	if _, err := f.lib.Detach(ctx, f.user, w.ID, attachedOn(t, f, w.ID, orbit.SourceID).ID); err != nil {
		t.Fatal(err)
	}
	h := &recordedHooks{}
	f.lib.SetChapterHooks(h)
	addOrbit(t, f)
	if len(h.attached) != 1 || !slices.Equal(h.changed, []uuid.UUID{w.ID}) {
		t.Errorf("told about series %v and works %v", h.attached, h.changed)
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
