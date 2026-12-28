// SPDX-License-Identifier: GPL-3.0-or-later

package library_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	metav1 "github.com/panelarr/meta/gen/panelarr/meta/v1"
	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"
	sourcev1 "github.com/panelarr/source-api/gen/panelarr/source/v1"

	"github.com/panelarr/server/internal/chapters"
	"github.com/panelarr/server/internal/events"
	"github.com/panelarr/server/internal/joins"
	"github.com/panelarr/server/internal/library"
	"github.com/panelarr/server/internal/meta"
	"github.com/panelarr/server/internal/store/db"
	"github.com/panelarr/server/internal/users"
)

const (
	safe   = metadatav1.ContentRating_CONTENT_RATING_SAFE
	erotic = metadatav1.ContentRating_CONTENT_RATING_EROTIC
)

// newEntryFixture is newFixture with the joins service connected.
func newEntryFixture(t *testing.T) *fixture {
	t.Helper()
	f, _ := newJoinsFixture(t)
	return f
}

func newJoinsFixture(t *testing.T) (*fixture, *joins.Service) {
	t.Helper()
	f := newFixture(t)
	hub := events.NewHub()
	jn := joins.NewService(f.st, chapters.NewService(f.st, nil, f.q, nil, hub, nil), hub, func(context.Context) bool { return false }, nil)
	jn.SetCatalog(f.lib)
	jn.SetQueue(f.q)
	f.lib.SetJoiner(jn)
	return f, jn
}

func (f *fixture) viewer(t *testing.T, name, ceiling string) library.Viewer {
	t.Helper()
	u, err := f.st.CreateUser(context.Background(), db.CreateUserParams{Username: name, PasswordHash: "x", Role: "user", MayAdd: true,
		ContentRatingCeiling: ceiling, AllSources: true, AllowedSources: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	return library.Viewer{UserID: u.ID, Grants: users.GrantsOf(u)}
}

func (f *fixture) admin(t *testing.T) library.Viewer {
	t.Helper()
	v := f.viewer(t, "admin", "pornographic")
	v.Admin, v.Grants = true, users.AdminGrants()
	return v
}

func (f *fixture) one(t *testing.T, sql string, args ...any) string {
	t.Helper()
	var v string
	if err := f.st.Pool.QueryRow(context.Background(), sql, args...).Scan(&v); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return v
}

// match previews and matches.
func (f *fixture) match(t *testing.T, v library.Viewer, work uuid.UUID, entry string, force bool) (library.EntrySet, error) {
	t.Helper()
	p, err := f.lib.PreviewEntry(context.Background(), v, work, entry)
	if err != nil {
		t.Fatal(err)
	}
	return f.lib.SetEntry(context.Background(), v, work, entry, p.Revision, force)
}

func (f *fixture) matched(t *testing.T, work uuid.UUID, entry string) {
	t.Helper()
	if set, err := f.match(t, f.user, work, entry, false); err != nil || set.State != library.EntryMatched {
		t.Fatalf("match: %+v %v", set, err)
	}
}

func (f *fixture) work(t *testing.T, id uuid.UUID) db.Work {
	t.Helper()
	w, err := f.st.GetWork(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

const row = `SELECT (to_jsonb(w) - 'updated_at' - 'meta_synced_at')::text FROM works w WHERE id = $1`

// TestMatchAndTakeBack: a work takes an entry and gives it back, and is then
// what it was. What matching found because of the entry goes, what a person
// attached stays, and the entry isn't suggested again.
func TestMatchAndTakeBack(t *testing.T) {
	t.Parallel()
	f := newEntryFixture(t)
	ctx := context.Background()
	w := addOrbit(t, f)
	before := f.one(t, row, w.ID)
	// By its own names the work isn't on the other source; by the entry's it is.
	f.meta.AddEntry(entry("orbit", "Quiet Orbit", safe, "A. Author", &metadatav1.Title{Text: "Stille Bahn", Language: "de"}))
	if err := f.lib.TakeBack(ctx, f.user, w.ID, false); !errors.Is(err, library.ErrNothingToTakeBack) {
		t.Fatalf("nothing to take back: %v", err)
	}

	p, err := f.lib.PreviewEntry(ctx, f.user, w.ID, "orbit")
	if err != nil || p.Outcome != library.OutcomeMatch || p.Other != nil || p.Reasons != nil {
		t.Fatalf("preview %+v %v", p, err)
	}
	if got := f.one(t, row, w.ID); got != before {
		t.Fatalf("the preview changed the work: %s", got)
	}
	if _, err := f.lib.SetEntry(ctx, f.user, w.ID, "orbit", "old", false); !errors.Is(err, library.ErrMatchChanged) {
		t.Fatalf("an old revision: %v", err)
	}
	set, err := f.lib.SetEntry(ctx, f.user, w.ID, "orbit", p.Revision, false)
	if err != nil || set.State != library.EntryMatched {
		t.Fatalf("match: %+v %v", set, err)
	}
	if now := f.work(t, w.ID); now.MetaEntryID.String != "orbit" || now.Title != "Quiet Orbit" || now.ContentRating != "safe" || *now.Year != 2020 {
		t.Errorf("matched work %+v", now)
	}
	// Asked again, as after an answer that got lost.
	if set, err := f.lib.SetEntry(ctx, f.user, w.ID, "orbit", p.Revision, false); err != nil || set.State != library.EntryMatched {
		t.Fatalf("again: %+v %v", set, err)
	}
	if _, err := f.lib.PreviewEntry(ctx, f.user, w.ID, "e2"); !errors.Is(err, library.ErrHasEntry) {
		t.Fatalf("another entry: %v", err)
	}
	got := waitMatched(t, f, w.ID)
	if de := sourceOf(t, got, "fake:2001"); de.Attached == nil || de.Attached.Origin != library.OriginAuto {
		t.Fatalf("not looked for by the entry's titles: %+v", de)
	}
	m, err := f.lib.MatchedLater(ctx, w.ID)
	if err != nil || m == nil || m.Automatic || m.Kept != "" {
		t.Fatalf("match %+v %v", m, err)
	}

	if err := f.lib.TakeBack(ctx, f.user, w.ID, false); err != nil {
		t.Fatal(err)
	}
	if after := f.one(t, row, w.ID); after != before {
		t.Errorf("taken back\n got %s\nwant %s", after, before)
	}
	got, err = f.lib.Get(ctx, f.user, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	if de := sourceOf(t, got, "fake:2001"); de.Attached != nil {
		t.Errorf("still attached by the entry: %+v", de.Attached)
	}
	if en := sourceOf(t, got, "fake:1001"); en.Attached == nil || en.Attached.Key != orbit.Key {
		t.Errorf("its own series: %+v", en)
	}
	st, err := f.lib.EntryState(ctx, f.user, w.ID)
	if err != nil || len(st.Rejected) != 1 || st.Rejected[0].GetId() != "orbit" || st.Match != nil || st.Waiting != nil {
		t.Errorf("state %+v %v", st, err)
	}
	// The server leaves it at that, a person needn't.
	f.exec(t, `UPDATE work_source_details SET ask_after = now()`)
	if res, err := f.lib.SuggestEntries(ctx, 10); err != nil || res != (library.SuggestResult{Asked: 1}) {
		t.Errorf("asked after taking back: %+v %v", res, err)
	}
	f.matched(t, w.ID, "orbit")
	if n := f.one(t, `SELECT count(*)::text FROM work_entry_suggestions`); n != "0" {
		t.Errorf("%s suggestions or rejections are left", n)
	}
}

func (f *fixture) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := f.st.Pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// TestTakeBackKeepsWhatPeopleDid: a series that a person attached after the
// match stays attached.
func TestTakeBackKeepsWhatPeopleDid(t *testing.T) {
	t.Parallel()
	f := newEntryFixture(t)
	ctx := context.Background()
	w := addOrbit(t, f)
	f.meta.AddEntry(entry("orbit", "Something Else", safe, "Nobody Here"))
	f.matched(t, w.ID, "orbit")
	waitMatched(t, f, w.ID)
	if _, err := f.lib.AttachRef(ctx, f.user, w.ID, library.SourceRef{SourceID: "fake:2001", Key: "/series/3"}, library.OriginManual); err != nil {
		t.Fatal(err)
	}
	if err := f.lib.TakeBack(ctx, f.user, w.ID, false); err != nil {
		t.Fatal(err)
	}
	attachedOn(t, f, w.ID, "fake:2001")
}

// TestTakeBackRefused: the match stays once somebody else added the work, or
// another was joined into it.
func TestTakeBackRefused(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		since func(t *testing.T, f *fixture, w uuid.UUID)
		want  string
	}{
		"added by its entry": {func(t *testing.T, f *fixture, _ uuid.UUID) {
			if _, err := f.lib.Add(context.Background(), f.viewer(t, "other", "safe"), "orbit", nil); err != nil {
				t.Fatal(err)
			}
		}, library.KeptAddedSince},
		"added from the source": {func(t *testing.T, f *fixture, _ uuid.UUID) {
			if _, err := f.lib.AddFromSource(context.Background(), f.viewer(t, "other", "safe"), orbit, true); err != nil {
				t.Fatal(err)
			}
		}, library.KeptAddedSince},
		"added again by who matched it": {func(t *testing.T, f *fixture, w uuid.UUID) {
			if err := f.lib.Remove(context.Background(), f.user, w); err != nil {
				t.Fatal(err)
			}
			if _, err := f.lib.Add(context.Background(), f.user, "orbit", nil); err != nil {
				t.Fatal(err)
			}
		}, ""},
		"joined": {func(t *testing.T, f *fixture, w uuid.UUID) {
			f.exec(t, `INSERT INTO work_joins (kept_work_id, joined_work_id, kept_entry_id, joined_entry_id, kept_title, joined_title, state, joined_at)
				VALUES ($1, gen_random_uuid(), 'orbit', 'x', '', '', 'joined', now())`, w)
		}, library.KeptJoinedSince},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEntryFixture(t)
			w := addOrbit(t, f)
			// Somebody who had it before the match doesn't count.
			if _, err := f.lib.AddFromSource(context.Background(), f.viewer(t, "before", "safe"), orbit, true); err != nil {
				t.Fatal(err)
			}
			f.meta.AddEntry(entry("orbit", "A Quiet Orbit", safe, "A. Author"))
			f.matched(t, w.ID, "orbit")
			c.since(t, f, w.ID)
			var kept *library.MatchKeptError
			err := f.lib.TakeBack(context.Background(), f.user, w.ID, false)
			if c.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if !errors.As(err, &kept) || kept.Reason != c.want {
				t.Fatalf("take back: %v", err)
			}
			if f.work(t, w.ID).MetaEntryID.String != "orbit" {
				t.Error("the entry is gone")
			}
		})
	}
}

// TestHeldForAFollower: a match that would hide the work from somebody who
// follows it waits for an admin, and isn't made by itself.
func TestHeldForAFollower(t *testing.T) {
	t.Parallel()
	f := newEntryFixture(t)
	ctx := context.Background()
	fixer, admin := f.viewer(t, "fixer", "pornographic"), f.admin(t)
	w := addOrbit(t, f) // its follower may see suggestive
	f.meta.AddEntry(entry("adult", "A Quiet Orbit", erotic, "A. Author"))

	if res, err := f.lib.SuggestEntries(ctx, 10); err != nil || res.Matched != 0 || res.Suggested != 1 {
		t.Fatalf("by itself: %+v %v", res, err)
	}
	// Its follower doesn't learn of the entry.
	if st, err := f.lib.EntryState(ctx, f.user, w.ID); err != nil || len(st.Suggestions) != 0 {
		t.Fatalf("suggested to its follower: %+v %v", st, err)
	}
	if _, err := f.lib.PreviewEntry(ctx, f.user, w.ID, "adult"); !errors.Is(err, meta.ErrNotFound) {
		t.Fatalf("preview for its follower: %v", err)
	}
	p, err := f.lib.PreviewEntry(ctx, fixer, w.ID, "adult")
	if err != nil || p.Outcome != library.OutcomeHeld || p.Reasons != nil {
		t.Fatalf("preview %+v %v", p, err)
	}
	set, err := f.lib.SetEntry(ctx, fixer, w.ID, "adult", p.Revision, true) // force is for admins
	if err != nil || set.State != library.EntryWaiting {
		t.Fatalf("%+v %v", set, err)
	}
	if !library.Unmatched(f.work(t, w.ID)) {
		t.Fatal("matched all the same")
	}
	if st, err := f.lib.EntryState(ctx, fixer, w.ID); err != nil || st.Waiting == nil || st.Waiting.State != library.EntryWaiting || st.Waiting.Entry.GetId() != "adult" {
		t.Fatalf("state %+v %v", st, err)
	}
	if st, err := f.lib.EntryState(ctx, f.user, w.ID); err != nil || st.Waiting == nil || st.Waiting.Entry != nil {
		t.Fatalf("its follower learns the entry: %+v %v", st.Waiting, err)
	}
	// Nothing is asked about it meanwhile.
	f.exec(t, `UPDATE work_source_details SET ask_after = now()`)
	if res, err := f.lib.SuggestEntries(ctx, 10); err != nil || res.Asked != 0 {
		t.Fatalf("asked while it waits: %+v %v", res, err)
	}

	waiting, next, err := f.lib.WaitingMatches(ctx, nil, 10)
	if err != nil || next != nil || len(waiting) != 1 || waiting[0].Work.ID != w.ID || waiting[0].Entry.GetTitle() != "A Quiet Orbit" {
		t.Fatalf("waiting %+v %v", waiting, err)
	}
	var held *library.MatchHeldError
	if _, err := f.match(t, admin, w.ID, "adult", false); !errors.As(err, &held) || !slices.Equal(held.Reasons, []string{library.ReasonHidesWork}) {
		t.Fatalf("admin without force: %v", err)
	}
	// Declined, then asked for and forced.
	if err := f.lib.TakeBack(ctx, admin, w.ID, false); err != nil {
		t.Fatal(err)
	}
	if st, err := f.lib.EntryState(ctx, admin, w.ID); err != nil || st.Waiting != nil || len(st.Rejected) != 1 || len(st.Suggestions) != 0 {
		t.Fatalf("declined %+v %v", st, err)
	}
	if set, err := f.match(t, fixer, w.ID, "adult", false); err != nil || set.State != library.EntryWaiting {
		t.Fatalf("%+v %v", set, err)
	}
	if set, err := f.match(t, admin, w.ID, "adult", true); err != nil || set.State != library.EntryMatched {
		t.Fatalf("forced: %+v %v", set, err)
	}
	if waiting, _, err := f.lib.WaitingMatches(ctx, nil, 10); err != nil || len(waiting) != 0 {
		t.Fatalf("still waiting: %+v %v", waiting, err)
	}
}

// TestPreviewSaysWhatChanged: whatever a person decided by changes the
// revision.
func TestPreviewSaysWhatChanged(t *testing.T) {
	t.Parallel()
	f := newEntryFixture(t)
	ctx := context.Background()
	w := addOrbit(t, f)
	f.meta.AddEntry(entry("orbit", "A Quiet Orbit", safe, "A. Author"))
	for what, change := range map[string]func(){
		"another series": func() {
			if _, err := f.lib.AttachRef(ctx, f.user, w.ID, library.SourceRef{SourceID: "fake:2001", Key: "/series/3"}, library.OriginManual); err != nil {
				t.Fatal(err)
			}
		},
		"another rating": func() { f.meta.SetRating("orbit", metadatav1.ContentRating_CONTENT_RATING_SUGGESTIVE) },
		"a work of the entry": func() {
			if _, err := f.lib.Add(ctx, f.viewer(t, "other", "suggestive"), "orbit", nil); err != nil {
				t.Fatal(err)
			}
		},
	} {
		p, err := f.lib.PreviewEntry(ctx, f.user, w.ID, "orbit")
		if err != nil {
			t.Fatal(err)
		}
		change()
		if _, err := f.lib.SetEntry(ctx, f.user, w.ID, "orbit", p.Revision, false); !errors.Is(err, library.ErrMatchChanged) {
			t.Errorf("%s: %v", what, err)
		}
	}
	if p, err := f.lib.PreviewEntry(ctx, f.user, w.ID, "orbit"); err != nil || p.Outcome == library.OutcomeMatch || p.Other == nil {
		t.Errorf("with a work of the entry: %+v %v", p, err)
	}
}

// TestMatchesAtOnce: works matched to one entry while somebody adds it end
// with one work that has it, and nobody gets an error that isn't an answer.
func TestMatchesAtOnce(t *testing.T) {
	t.Parallel()
	f := newEntryFixture(t)
	ctx := context.Background()
	other := f.viewer(t, "other", "safe")
	f.meta.AddEntry(entry("orbit", "Orbit", safe, "A. Author"))
	for range 5 {
		f.exec(t, `DELETE FROM works`)
		f.exec(t, `DELETE FROM work_joins`)
		a := addOrbit(t, f)
		res, err := f.lib.AddFromSource(ctx, f.user, library.SourceRef{SourceID: "fake:1001", Key: "/series/4"}, true)
		if err != nil || res.Added == nil {
			t.Fatalf("add: %+v %v", res, err)
		}
		works := []uuid.UUID{a.ID, res.Added.Work.ID}
		var revisions []string
		for _, w := range works {
			p, err := f.lib.PreviewEntry(ctx, f.user, w, "orbit")
			if err != nil {
				t.Fatal(err)
			}
			revisions = append(revisions, p.Revision)
		}
		var wg sync.WaitGroup
		errs := make([]error, 3)
		start := make(chan struct{})
		for i, w := range works {
			wg.Go(func() {
				<-start
				_, errs[i] = f.lib.SetEntry(ctx, f.user, w, "orbit", revisions[i], false)
			})
		}
		wg.Go(func() {
			<-start
			_, errs[2] = f.lib.Add(ctx, other, "orbit", nil)
		})
		close(start)
		wg.Wait()
		if errs[2] != nil {
			t.Fatalf("add: %v", errs[2])
		}
		for _, err := range errs[:2] {
			if err != nil && !errors.Is(err, library.ErrMatchChanged) {
				t.Fatalf("match: %v", err)
			}
		}
		if n := f.one(t, `SELECT count(*)::text FROM works WHERE meta_entry_id = 'orbit'`); n != "1" {
			t.Fatalf("%s works of the entry", n)
		}
		if n := f.one(t, `SELECT count(*)::text FROM work_entry_matches m JOIN works w ON w.id = m.work_id WHERE w.meta_entry_id IS NULL`); n != "0" {
			t.Fatalf("%s matches of works without an entry", n)
		}
	}
}

// TestTakeBackMeetsTheRest: whoever read the work while it had the entry
// doesn't give it back to it.
func TestTakeBackMeetsTheRest(t *testing.T) {
	t.Parallel()
	f := newEntryFixture(t)
	ctx := context.Background()
	w := addOrbit(t, f)
	f.meta.AddEntry(entry("orbit", "Quiet Orbit", safe, "A. Author"))
	f.meta.AddEntry(entry("newer", "Quieter Orbit", safe, "A. Author"))
	f.matched(t, w.ID, "orbit")
	waitMatched(t, f, w.ID)
	stale := f.work(t, w.ID)
	if err := f.lib.TakeBack(ctx, f.user, w.ID, false); err != nil {
		t.Fatal(err)
	}
	// The daily pass, for a work whose entry was merged.
	f.meta.Merge("orbit", "newer")
	if move, err := f.lib.CheckEntry(ctx, stale); err != nil || move.Taken {
		t.Fatalf("check: %+v %v", move, err)
	}
	if now := f.work(t, w.ID); !library.Unmatched(now) || now.Title != "A Quiet Orbit" {
		t.Fatalf("matched again: %+v", now)
	}
	// Matching that searched with the entry's titles.
	if _, err := library.SaveMatchesOf(ctx, f.lib, stale, "fake:2001", &sourcev1.Series{Key: "/x", Title: "x"}); err == nil {
		t.Fatal("candidates of the old entry were saved")
	}
	if n := f.one(t, `SELECT count(*)::text FROM source_series WHERE key = '/x'`); n != "0" {
		t.Fatalf("%s candidates", n)
	}
}

// TestAddMeetsTakeBack: a match is taken back while somebody adds the entry.
// They get a work of the entry, not the one that lost it.
func TestAddMeetsTakeBack(t *testing.T) {
	t.Parallel()
	f := newEntryFixture(t)
	ctx := context.Background()
	w := addOrbit(t, f)
	f.meta.AddEntry(entry("orbit", "Quiet Orbit", safe, "A. Author"))
	f.matched(t, w.ID, "orbit")
	waitMatched(t, f, w.ID)
	tx, err := f.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// As taking back does, held open: the add has read the work by now.
	other := f.viewer(t, "other", "safe")
	if _, err := tx.Exec(ctx, `SELECT 1 FROM works WHERE id = $1 FOR UPDATE`, w.ID); err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		added library.Added
		err   error
	}
	done := make(chan outcome, 1)
	go func() {
		added, err := f.lib.AddExisting(ctx, other, w.ID, library.AddOptions{})
		done <- outcome{added, err}
	}()
	waitForLock(t, f, 1)
	if _, err := tx.Exec(ctx, `UPDATE works SET meta_entry_id = NULL, title = 'back' WHERE id = $1`, w.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	// It says what it added: the work as it is now.
	if o := <-done; o.err != nil || o.added.Work.Title != "back" || !library.Unmatched(o.added.Work) {
		t.Fatalf("add: %+v", o)
	}
	added, err := f.lib.Add(ctx, other, "orbit", nil)
	if err != nil || added.Work.ID == w.ID {
		t.Fatalf("add the entry: %+v %v", added, err)
	}
}

// TestSuggestions: what isn't clear is suggested, best first and once; what a
// person rejected isn't again, whatever it is merged into.
func TestSuggestions(t *testing.T) {
	t.Parallel()
	f := newEntryFixture(t)
	ctx := context.Background()
	w := addOrbit(t, f)
	f.meta.AddEntry(entry("far", "A Quiet Orbit Again", safe, "A. Author"))
	f.meta.AddEntry(entry("near", "A Quiet Orbit", safe, "Somebody Else"))
	f.fake.Sources[0].Series[2].Series.Title = "Renamed since" // the source isn't asked
	calls := f.fake.Calls()
	state := func() library.EntryState {
		t.Helper()
		st, err := f.lib.EntryState(ctx, f.user, w.ID)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	ask := func(want library.SuggestResult) {
		t.Helper()
		f.exec(t, `UPDATE work_source_details SET ask_after = now()`)
		if res, err := f.lib.SuggestEntries(ctx, 10); err != nil || res != want {
			t.Fatalf("asked %+v %v, want %+v", res, err, want)
		}
	}
	ids := func(st library.EntryState) (out []string) {
		for _, c := range st.Suggestions {
			out = append(out, c.Entry.GetId())
		}
		return out
	}
	ask(library.SuggestResult{Asked: 1, Suggested: 1})
	st := state()
	if !slices.Equal(ids(st), []string{"near", "far"}) || st.Suggestions[0].Score != 1 || *st.Suggestions[0].AuthorsMatch || !*st.Suggestions[1].AuthorsMatch ||
		st.Suggestions[0].Entry.GetTitle() != "A Quiet Orbit" {
		t.Fatalf("suggested %+v", st.Suggestions)
	}
	ask(library.SuggestResult{Asked: 1}) // nothing new

	if err := f.lib.RejectEntry(ctx, f.user, w.ID, "near"); err != nil {
		t.Fatal(err)
	}
	f.meta.AddEntry(entry("next", "A Quiet Orbit", safe, "Another Person"))
	f.meta.Merge("near", "next")
	ask(library.SuggestResult{Asked: 1})
	if st := state(); !slices.Equal(ids(st), []string{"far"}) || len(st.Rejected) != 1 {
		t.Fatalf("after rejecting: %v, rejected %v", ids(st), st.Rejected)
	}
	if err := f.lib.AllowEntry(ctx, f.user, w.ID, "near"); err != nil {
		t.Fatal(err)
	}
	ask(library.SuggestResult{Asked: 1, Suggested: 1})
	if st := state(); !slices.Equal(ids(st), []string{"next", "far"}) || len(st.Rejected) != 0 {
		t.Fatalf("after allowing: %v, rejected %v", ids(st), st.Rejected)
	}
	for method, n := range f.fake.Calls() {
		switch method {
		case "GetInfo", "ListSources": // the host's own checks of the plugin
		default:
			if n != calls[method] {
				t.Errorf("the source was asked: %s", method)
			}
		}
	}
}

// TestMatchByItself: only an entry that leaves nothing to decide is taken, and
// a person can take that back for good.
func TestMatchByItself(t *testing.T) {
	t.Parallel()
	alt := func(text string) *metadatav1.Title { return &metadatav1.Title{Text: text, Language: "de"} }
	novel := entry("orbit", "A Quiet Orbit", safe, "A. Author")
	novel.Type = metadatav1.EntryType_ENTRY_TYPE_LIGHT_NOVEL
	for name, c := range map[string]struct {
		title   string   // of the source's series; else A Quiet Orbit
		authors []string // else A. Author
		alts    []string
		entry   *metav1.Entry // else one that is clear
		prepare func(t *testing.T, f *fixture)
		want    bool
	}{
		"clear": {want: true},
		"clear by an alternative title of the entry": {title: "Stille Bahn", want: true},
		"no author at the source":                    {authors: []string{}},
		"nobody's name at the source":                {authors: []string{"Unknown", " "}},
		"nobody's name on both sides":                {authors: []string{"Unknown"}, entry: entry("orbit", "A Quiet Orbit", safe, "Unknown")},
		"another author":                             {authors: []string{"Somebody Else"}},
		"only the source's alternative title":        {title: "Something Long", alts: []string{"A Quiet Orbit"}},
		"a second entry": {prepare: func(_ *testing.T, f *fixture) {
			f.meta.AddEntry(entry("second", "A Quiet Orbit", safe, "Somebody Else"))
		}},
		"another entry's alternative title": {prepare: func(_ *testing.T, f *fixture) {
			f.meta.AddEntry(entry("second", "Another Thing", safe, "Somebody Else", alt("A quiet orbit!")))
		}},
		"another entry has the source's other title": {alts: []string{"Moonlight"}, prepare: func(_ *testing.T, f *fixture) {
			f.meta.AddEntry(entry("second", "Moonlight", safe, "Somebody Else"))
		}},
		"only case and spaces differ":                 {title: "a QUIET orbit ", want: true},
		"only the punctuation differs":                {title: "A Quiet Orbit!"},
		"only the punctuation differs from the entry": {entry: entry("orbit", "A Quiet Orbit!!", safe, "A. Author")},
		"an alternative title has the punctuation": {title: "A Quiet Orbit!", want: true,
			entry: entry("orbit", "A Quiet Orbit", safe, "A. Author", alt("A Quiet Orbit!"))},
		"a number": {title: "1984", entry: entry("orbit", "1984", safe, "A. Author")},
		"a novel":  {entry: novel},
		"another work has it": {prepare: func(t *testing.T, f *fixture) {
			if _, err := f.lib.Add(context.Background(), f.viewer(t, "other", "safe"), "orbit", nil); err != nil {
				t.Fatal(err)
			}
		}},
		"above the instance's limit": {prepare: func(t *testing.T, f *fixture) {
			f.exec(t, `INSERT INTO settings (key, value) VALUES ('catalog.max_content_rating', '"safe"')`)
			f.meta.SetRating("orbit", metadatav1.ContentRating_CONTENT_RATING_SUGGESTIVE)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEntryFixture(t)
			ctx := context.Background()
			se := f.fake.Sources[0].Series[2].Series
			if c.title != "" {
				se.Title = c.title
			}
			if c.authors != nil {
				se.Authors = c.authors
			}
			se.AltTitles = c.alts
			w := addOrbit(t, f)
			if c.entry == nil {
				c.entry = entry("orbit", "A Quiet Orbit", safe, "A. Author", alt("Stille Bahn"))
			}
			f.meta.AddEntry(c.entry)
			if c.prepare != nil {
				c.prepare(t, f)
			}
			res, err := f.lib.SuggestEntries(ctx, 10)
			if err != nil || res.Asked != 1 || (res.Matched == 1) != c.want {
				t.Fatalf("%+v %v", res, err)
			}
			if now := f.work(t, w.ID); library.Unmatched(now) == c.want {
				t.Fatalf("work %+v", now)
			}
			m, err := f.lib.MatchedLater(ctx, w.ID)
			if err != nil || (m != nil) != c.want {
				t.Fatalf("match %+v %v", m, err)
			}
			if !c.want {
				return
			}
			if !m.Automatic || time.Since(m.MatchedAt) > time.Minute {
				t.Errorf("match %+v", m)
			}
			if err := f.lib.TakeBack(ctx, f.user, w.ID, false); err != nil {
				t.Fatal(err)
			}
			f.exec(t, `UPDATE work_source_details SET ask_after = now()`)
			if res, err := f.lib.SuggestEntries(ctx, 10); err != nil || res != (library.SuggestResult{Asked: 1}) || !library.Unmatched(f.work(t, w.ID)) {
				t.Errorf("after taking back: %+v %v", res, err)
			}
		})
	}
}

// TestSuggestPauses: the works asked about least recently come first, each
// after a growing pause, and a catalogue that is down is left alone.
func TestSuggestPauses(t *testing.T) {
	t.Parallel()
	f := newEntryFixture(t)
	ctx := context.Background()
	first := addOrbit(t, f)
	f.exec(t, `INSERT INTO works (title, sort_title, created_at) SELECT 'Unknown Work ' || i, 'x', now() + make_interval(secs => i) FROM generate_series(1, 9) i`)
	f.exec(t, `INSERT INTO library_entries (user_id, work_id) SELECT $1, id FROM works ON CONFLICT DO NOTHING`, f.user.UserID)
	f.exec(t, `INSERT INTO works (title, sort_title) VALUES ('Nobody follows this', 'x')`)

	f.meta.SetDown(true)
	f.meta.Calls()
	if res, err := f.lib.SuggestEntries(ctx, 100); err == nil || res.Asked != 0 {
		t.Fatalf("down: %+v %v", res, err)
	}
	if n := f.one(t, `SELECT count(*)::text FROM work_source_details WHERE asked_at IS NOT NULL`); n != "3" {
		t.Fatalf("%s works were tried while the catalogue is down", n)
	}
	if n := f.one(t, `SELECT count(*)::text FROM work_source_details WHERE asks <> 0 OR ask_after > now() + interval '61 minutes'`); n != "0" {
		t.Fatalf("%s works wait longer for it", n)
	}
	f.meta.SetDown(false)
	for _, want := range []int{4, 3, 0} { // the three that were tried wait
		if res, err := f.lib.SuggestEntries(ctx, 4); err != nil || res.Asked != want {
			t.Fatalf("asked %+v %v, want %d", res, err, want)
		}
	}
	var days []string
	for range 7 {
		f.exec(t, `UPDATE work_source_details SET ask_after = now() WHERE work_id = $1`, first.ID)
		if res, err := f.lib.SuggestEntries(ctx, 10); err != nil || res.Asked != 1 {
			t.Fatalf("%+v %v", res, err)
		}
		days = append(days, f.one(t, `SELECT round(extract(epoch FROM ask_after - now()) / 86400)::text FROM work_source_details WHERE work_id = $1`, first.ID))
	}
	if got := strings.Join(days, " "); got != "1 2 4 8 16 30 30" {
		t.Errorf("pauses %s", got)
	}
}
