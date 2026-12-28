// SPDX-License-Identifier: GPL-3.0-or-later

package library_test

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	metav1 "github.com/panelarr/meta/gen/panelarr/meta/v1"
	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"

	"github.com/panelarr/server/internal/library"
)

// TestAddingAgainKeepsNothing: somebody who had the work when it was matched,
// removes it and adds it again, didn't add it since.
func TestAddingAgainKeepsNothing(t *testing.T) {
	t.Parallel()
	for name, automatic := range map[string]bool{"matched by the server": true, "matched by an admin": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEntryFixture(t)
			ctx := context.Background()
			w := addOrbit(t, f) // its only user
			f.meta.AddEntry(entry("orbit", "A Quiet Orbit", safe, "A. Author"))
			if automatic {
				if res, err := f.lib.SuggestEntries(ctx, 10); err != nil || res.Matched != 1 {
					t.Fatalf("by itself: %+v %v", res, err)
				}
			} else if set, err := f.match(t, f.admin(t), w.ID, "orbit", false); err != nil || set.State != library.EntryMatched {
				t.Fatalf("match: %+v %v", set, err)
			}
			if err := f.lib.Remove(ctx, f.user, w.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := f.lib.AddFromSource(ctx, f.user, orbit, true); err != nil {
				t.Fatal(err)
			}
			if _, err := f.lib.AddExisting(ctx, f.user, w.ID, library.AddOptions{}); err != nil {
				t.Fatal(err)
			}
			if err := f.lib.TakeBack(ctx, f.user, w.ID, false); err != nil {
				t.Fatalf("take back: %v", err)
			}
		})
	}
}

// TestForcedTakeBack: an admin may take back a match that others added the
// work since, but never one that a join followed.
func TestForcedTakeBack(t *testing.T) {
	t.Parallel()
	f := newEntryFixture(t)
	ctx := context.Background()
	admin := f.admin(t)
	w := addOrbit(t, f)
	f.meta.AddEntry(entry("orbit", "A Quiet Orbit", safe, "A. Author"))
	f.matched(t, w.ID, "orbit")
	other := f.viewer(t, "other", "safe")
	if _, err := f.lib.Add(ctx, other, "orbit", nil); err != nil {
		t.Fatal(err)
	}
	var kept *library.MatchKeptError
	for name, try := range map[string]error{
		"by an admin without force": f.lib.TakeBack(ctx, admin, w.ID, false),
		"forced by somebody else":   f.lib.TakeBack(ctx, f.user, w.ID, true),
	} {
		if !errors.As(try, &kept) || kept.Reason != library.KeptAddedSince {
			t.Fatalf("%s: %v", name, try)
		}
	}
	f.exec(t, `INSERT INTO work_joins (kept_work_id, joined_work_id, kept_entry_id, joined_entry_id, kept_title, joined_title, state, joined_at)
		VALUES ($1, gen_random_uuid(), 'orbit', 'x', '', '', 'joined', now())`, w.ID)
	if err := f.lib.TakeBack(ctx, admin, w.ID, true); !errors.As(err, &kept) || kept.Reason != library.KeptJoinedSince {
		t.Fatalf("after a join: %v", err)
	}
	f.exec(t, `DELETE FROM work_joins`)
	if err := f.lib.TakeBack(ctx, admin, w.ID, true); err != nil {
		t.Fatal(err)
	}
	if now := f.work(t, w.ID); !library.Unmatched(now) {
		t.Fatalf("work %+v", now)
	}
	// The other keeps it.
	if _, err := f.lib.Get(ctx, other, w.ID); err != nil {
		t.Fatal(err)
	}
	if n := f.one(t, `SELECT count(*)::text FROM library_entries WHERE work_id = $1`, w.ID); n != "2" {
		t.Fatalf("%s followers", n)
	}
}

// TestHeldRevisionSaysNothing: who is only told that an admin decides gets the
// same revision whatever the reason is.
func TestHeldRevisionSaysNothing(t *testing.T) {
	t.Parallel()
	f := newEntryFixture(t)
	ctx := context.Background()
	fixer, admin := f.viewer(t, "fixer", "pornographic"), f.admin(t)
	w := addOrbit(t, f) // its follower may see suggestive
	f.meta.AddEntry(entry("adult", "A Quiet Orbit", erotic, "A. Author"))
	look := func(v library.Viewer) library.EntryPlan {
		t.Helper()
		p, err := f.lib.PreviewEntry(ctx, v, w.ID, "adult")
		if err != nil || p.Outcome != library.OutcomeHeld {
			t.Fatalf("preview %+v %v", p, err)
		}
		return p
	}
	before, adminBefore := look(fixer).Revision, look(admin).Revision
	// Now it is also held as a pair with the work that has the entry.
	if _, err := f.lib.Add(ctx, fixer, "adult", nil); err != nil {
		t.Fatal(err)
	}
	if got := look(fixer).Revision; got != before {
		t.Errorf("the revision tells the causes apart: %s, %s", before, got)
	}
	if got := look(admin).Revision; got == adminBefore {
		t.Error("an admin's revision misses the other work")
	}
}

// TestPreviewMeetsAChange: the work is matched or joined while the preview
// asks the catalogue.
func TestPreviewMeetsAChange(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		change string
		want   error
	}{
		"matched": {`UPDATE works SET meta_entry_id = 'orbit' WHERE id = $1`, library.ErrHasEntry},
		"joined":  {`DELETE FROM works WHERE id = $1`, library.ErrNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEntryFixture(t)
			ctx := context.Background()
			w := addOrbit(t, f)
			f.meta.AddEntry(entry("orbit", "A Quiet Orbit", safe, "A. Author"))
			var done atomic.Bool
			f.meta.Before(func(req any) {
				if _, ok := req.(*metav1.GetEntryRequest); ok && done.CompareAndSwap(false, true) {
					if _, err := f.st.Pool.Exec(ctx, c.change, w.ID); err != nil {
						t.Error(err)
					}
				}
			})
			if p, err := f.lib.PreviewEntry(ctx, f.user, w.ID, "orbit"); !errors.Is(err, c.want) {
				t.Fatalf("preview %+v %v, want %v", p, err, c.want)
			}
		})
	}
}

// pairOf lists a work without an entry with the work that has "orbit", as
// matching it does.
func (f *fixture) pairOf(t *testing.T, kept, joined uuid.UUID) uuid.UUID {
	t.Helper()
	id, err := uuid.Parse(f.one(t, `INSERT INTO work_joins (kept_work_id, joined_work_id, kept_entry_id, joined_entry_id, kept_title, joined_title, state)
		VALUES ($1, $2, 'orbit', '', '', '', 'found') RETURNING id::text`, kept, joined))
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// TestKeptApartStaysRejected: the catalogue merges the other work's entry into
// a new one before that work is refreshed. The new entry isn't taken by the
// work an admin keeps apart from it.
func TestKeptApartStaysRejected(t *testing.T) {
	t.Parallel()
	f, jn := newJoinsFixture(t)
	ctx := context.Background()
	admin := f.admin(t)
	w := addOrbit(t, f)
	f.meta.AddEntry(entry("orbit", "A Quiet Orbit", safe, "A. Author"))
	other, err := f.lib.Add(ctx, f.viewer(t, "other", "safe"), "orbit", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := jn.KeepApart(ctx, admin.UserID, f.pairOf(t, other.Work.ID, w.ID)); err != nil {
		t.Fatal(err)
	}
	f.meta.AddEntry(entry("newer", "A Quiet Orbit", safe, "A. Author"))
	f.meta.Merge("orbit", "newer")
	if res, err := f.lib.SuggestEntries(ctx, 10); err != nil || res.Asked != 1 || res.Matched != 0 {
		t.Fatalf("by itself: %+v %v", res, err)
	}
	if now := f.work(t, w.ID); !library.Unmatched(now) {
		t.Fatalf("work %+v", now)
	}
}

// TestMatchByItselfLooksWide: another entry with the title counts although the
// first search doesn't return it, and a title with more results than are
// looked at is too common.
func TestMatchByItselfLooksWide(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		fillers int
		alias   bool // one more entry goes by the title
		want    bool
	}{
		"few others":                 {fillers: 20, want: true},
		"another beyond the first":   {fillers: 20, alias: true},
		"almost as many as are seen": {fillers: 48, want: true},
		"as many as are seen":        {fillers: 49},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEntryFixture(t)
			ctx := context.Background()
			addOrbit(t, f)
			f.meta.AddEntry(entry("orbit", "A Quiet Orbit", safe, "A. Author"))
			for i := range c.fillers {
				f.meta.AddEntry(entry("filler"+strconv.Itoa(i), "A Quiet Orbit, side story number "+strconv.Itoa(i), safe, "Somebody Else"))
			}
			if c.alias {
				f.meta.AddEntry(entry("alias", "Another Thing", safe, "Somebody Else", &metadatav1.Title{Text: "A Quiet Orbit", Language: "de"}))
			}
			if res, err := f.lib.SuggestEntries(ctx, 10); err != nil || (res.Matched == 1) != c.want {
				t.Fatalf("%+v %v", res, err)
			}
		})
	}
}

// TestSuggestMeetsAnAnswerPartlyMissing: an entry that couldn't be read may be
// the one that makes it unclear, so nothing is taken or suggested.
func TestSuggestMeetsAnAnswerPartlyMissing(t *testing.T) {
	t.Parallel()
	f := newEntryFixture(t)
	ctx := context.Background()
	w := addOrbit(t, f)
	f.meta.AddEntry(entry("orbit", "A Quiet Orbit", safe, "A. Author"))
	f.meta.AddEntry(entry("second", "A Quiet Orbit Again", safe, "Somebody Else"))
	f.meta.FailEntry("second", connect.CodeInternal)
	res, err := f.lib.SuggestEntries(ctx, 10)
	if err == nil || res != (library.SuggestResult{}) || !library.Unmatched(f.work(t, w.ID)) {
		t.Fatalf("%+v %v", res, err)
	}
	if n := f.one(t, `SELECT count(*)::text FROM work_entry_suggestions`); n != "0" {
		t.Errorf("%s suggestions", n)
	}
}

// TestSuggestMeetsAPerson: what a person decides while the job is asking the
// catalogue holds.
func TestSuggestMeetsAPerson(t *testing.T) {
	t.Parallel()
	for name, decide := range map[string]string{
		"rejects the entry": `INSERT INTO work_entry_suggestions (work_id, entry_id, rejected) VALUES ($1, 'orbit', true)`,
		"asks for another":  `INSERT INTO work_entry_requests (work_id, entry_id) VALUES ($1, 'else')`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEntryFixture(t)
			ctx := context.Background()
			w := addOrbit(t, f)
			f.meta.AddEntry(entry("orbit", "A Quiet Orbit", safe, "A. Author"))
			var done atomic.Bool
			f.meta.Before(func(req any) {
				// The last thing asked before the entry is taken.
				if r, ok := req.(*metav1.SearchRequest); ok && r.GetPageSize() == 50 && done.CompareAndSwap(false, true) {
					if _, err := f.st.Pool.Exec(ctx, decide, w.ID); err != nil {
						t.Error(err)
					}
				}
			})
			if res, err := f.lib.SuggestEntries(ctx, 10); err != nil || res.Matched != 0 || res.Suggested != 0 && strings.HasPrefix(name, "rejects") {
				t.Fatalf("%+v %v", res, err)
			}
			if !done.Load() || !library.Unmatched(f.work(t, w.ID)) {
				t.Fatalf("asked %v, work %+v", done.Load(), f.work(t, w.ID))
			}
		})
	}
}

// TestTakeBackCleansUp: what only came of the entry's titles goes: candidates,
// how matching stands on the sources, searches still to run and open pairs.
func TestTakeBackCleansUp(t *testing.T) {
	t.Parallel()
	f := newEntryFixture(t)
	ctx := context.Background()
	w := addOrbit(t, f)
	f.meta.AddEntry(entry("orbit", "Something Else", safe, "Nobody Here"))
	f.matched(t, w.ID, "orbit")
	waitMatched(t, f, w.ID)
	// Sources no search runs on, with what searches by the entry's titles
	// leave: "new" has a candidate from one, "none" only a status, and "old" a
	// candidate from before the match whose status is from after it.
	for _, id := range []string{"new", "none", "old"} {
		f.exec(t, `INSERT INTO sources (id, plugin_id, source_id, name) SELECT $1::text, plugin_id, $1::text, $1::text FROM sources LIMIT 1`, id)
		f.exec(t, `INSERT INTO work_source_matches (work_id, source_id, status, message, queries, checked_at) VALUES ($1, $2, 'matched', 'x', '{}', now())`, w.ID, id)
	}
	f.exec(t, `INSERT INTO source_series (work_id, source_id, key, title, state, origin) VALUES ($1, 'new', 'new', 'New', 'candidate', 'auto')`, w.ID)
	f.exec(t, `INSERT INTO source_series (work_id, source_id, key, title, state, origin, created_at)
		VALUES ($1, 'old', 'old', 'Old', 'candidate', 'auto', now() - interval '1 hour')`, w.ID)
	for _, key := range []string{"match:" + w.ID.String(), "match:" + w.ID.String() + ":fake:2001"} {
		kind := library.KindMatchWork
		if key != "match:"+w.ID.String() {
			kind = "match.source"
		}
		f.exec(t, `INSERT INTO tasks (kind, payload, dedupe_key, state, run_after) VALUES ($1, '{}', $2, 'queued', now() + interval '1 hour')
			ON CONFLICT DO NOTHING`, kind, key)
	}
	f.exec(t, `INSERT INTO work_joins (kept_work_id, joined_work_id, kept_entry_id, joined_entry_id, kept_title, joined_title, state)
		VALUES ($1, gen_random_uuid(), 'orbit', 'x', '', '', 'found')`, w.ID)

	if err := f.lib.TakeBack(ctx, f.user, w.ID, false); err != nil {
		t.Fatal(err)
	}
	for what, c := range map[string]struct{ sql, want string }{
		"candidates":   {`SELECT coalesce(string_agg(key, ' ' ORDER BY key), '') FROM source_series WHERE work_id = $1 AND source_id IN ('old', 'new')`, "old"},
		"statuses":     {`SELECT coalesce(string_agg(source_id || ' ' || status || message, ', ' ORDER BY source_id), '') FROM work_source_matches WHERE work_id = $1 AND source_id IN ('new', 'none', 'old')`, "old candidates"},
		"queued tasks": {`SELECT count(*)::text FROM tasks WHERE state = 'queued' AND starts_with(dedupe_key, 'match:' || $1::uuid)`, "0"},
		"open pairs":   {`SELECT count(*)::text FROM work_joins WHERE kept_work_id = $1`, "0"},
	} {
		if got := f.one(t, c.sql, w.ID); got != c.want {
			t.Errorf("%s: %q, want %q", what, got, c.want)
		}
	}
}

// TestWaitingPairKeepsTheLimit: a pair that an admin allowed again waits
// without a request. Its entry is still not shown above the user's limit.
func TestWaitingPairKeepsTheLimit(t *testing.T) {
	t.Parallel()
	f := newEntryFixture(t)
	ctx := context.Background()
	w := addOrbit(t, f)
	f.meta.AddEntry(entry("orbit", "A Quiet Orbit", erotic, "A. Author"))
	other, err := f.lib.Add(ctx, f.viewer(t, "other", "pornographic"), "orbit", nil)
	if err != nil {
		t.Fatal(err)
	}
	f.pairOf(t, other.Work.ID, w.ID)
	if st, err := f.lib.EntryState(ctx, f.user, w.ID); err != nil || st.Waiting == nil || st.Waiting.Entry != nil || st.Waiting.Into != nil {
		t.Fatalf("state %+v %v", st.Waiting, err)
	}
	st, err := f.lib.EntryState(ctx, f.admin(t), w.ID)
	if err != nil || st.Waiting == nil || st.Waiting.Entry.GetId() != "orbit" || st.Waiting.Into == nil {
		t.Fatalf("an admin's state %+v %v", st.Waiting, err)
	}
}
