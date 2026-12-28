// SPDX-License-Identifier: GPL-3.0-or-later

package library_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/panelarr/server/internal/library"
	"github.com/panelarr/server/internal/store/db"
)

// TestApartPreviewTellsNoReasons: somebody who sees two works that are kept
// apart, but is no admin, gets the same revision whatever speaks against
// joining them.
func TestApartPreviewTellsNoReasons(t *testing.T) {
	t.Parallel()
	f := newEntryFixture(t)
	ctx := context.Background()
	w := addOrbit(t, f)
	f.meta.AddEntry(entry("orbit", "A Quiet Orbit", safe, "A. Author"))
	other, err := f.lib.Add(ctx, f.user, "orbit", nil)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(t, `INSERT INTO work_joins (kept_work_id, joined_work_id, kept_entry_id, joined_entry_id, kept_title, joined_title, state)
		VALUES ($1, $2, 'orbit', '', '', '', 'apart')`, other.Work.ID, w.ID)
	admin := f.admin(t)
	preview := func(v library.Viewer) library.EntryPlan {
		t.Helper()
		p, err := f.lib.PreviewEntry(ctx, v, w.ID, "orbit")
		if err != nil || p.Outcome != library.OutcomeApart || p.Other == nil {
			t.Fatalf("preview: %+v %v", p, err)
		}
		return p
	}
	before, reasons := preview(f.user), preview(admin).Reasons
	// One more reason: one of the two is kept apart from a third work.
	f.exec(t, `INSERT INTO work_joins (kept_work_id, joined_work_id, kept_entry_id, joined_entry_id, kept_title, joined_title, state)
		VALUES ($1, gen_random_uuid(), 'orbit', 'x', '', '', 'apart')`, other.Work.ID)
	if now := preview(admin).Reasons; slices.Equal(reasons, now) {
		t.Fatalf("the reasons didn't change: %v", now)
	}
	if after := preview(f.user); after.Revision != before.Revision || len(after.Reasons) != 0 {
		t.Errorf("revision %s, then %s, reasons %v", before.Revision, after.Revision, after.Reasons)
	}
}

// changingJoiner changes something just before the works are looked at.
type changingJoiner struct {
	library.Joiner
	change func()
}

func (j changingJoiner) LookAt(ctx context.Context, q *db.Queries, kept, joined db.Work, hideUnknown bool) (library.JoinLook, error) {
	j.change()
	return j.Joiner.LookAt(ctx, q, kept, joined, hideUnknown)
}

// TestPreviewOtherWorkChanges: the work that has the entry gets another one
// while the preview looks at the two.
func TestPreviewOtherWorkChanges(t *testing.T) {
	t.Parallel()
	f, jn := newJoinsFixture(t)
	ctx := context.Background()
	w := addOrbit(t, f)
	f.meta.AddEntry(entry("orbit", "A Quiet Orbit", safe, "A. Author"))
	other, err := f.lib.Add(ctx, f.user, "orbit", nil)
	if err != nil {
		t.Fatal(err)
	}
	f.lib.SetJoiner(changingJoiner{jn, func() {
		f.exec(t, "UPDATE works SET meta_entry_id = 'elsewhere' WHERE id = $1", other.Work.ID)
	}})
	if p, err := f.lib.PreviewEntry(ctx, f.user, w.ID, "orbit"); !errors.Is(err, library.ErrMatchChanged) {
		t.Errorf("preview: %+v %v", p, err)
	}
}

// TestSearchKeepsHandChoices: a candidate with a priority, or with a chapter
// pinned to its copy, stays when a search doesn't find it again, and the
// source then doesn't say that it has no match.
func TestSearchKeepsHandChoices(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		choose       []string
		keys, status string
	}{
		"nothing chosen": {nil, "", library.MatchNone},
		"a priority":     {[]string{`UPDATE source_series SET priority = 5 WHERE work_id = $1 AND key = '/found'`}, "/found", library.MatchCandidates},
		"a pinned chapter": {[]string{
			`WITH c AS (INSERT INTO chapters (work_id, number) VALUES ($1, 100) RETURNING id)
			INSERT INTO source_chapters (source_series_id, key, name, chapter_id)
			SELECT s.id, '/100', '100', c.id FROM source_series s, c WHERE s.work_id = $1 AND s.key = '/found'`,
			`UPDATE chapters h SET pinned_variant_id = v.id FROM source_chapters v
			WHERE v.chapter_id = h.id AND h.work_id = $1 AND v.key = '/100'`,
		}, "/found", library.MatchCandidates},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newEntryFixture(t)
			ctx := context.Background()
			w := addOrbit(t, f)
			f.exec(t, `INSERT INTO source_series (work_id, source_id, key, title, state, origin) VALUES ($1, 'fake:2001', '/found', 'Found', 'candidate', 'auto')`, w.ID)
			for _, sql := range c.choose {
				f.exec(t, sql, w.ID)
			}
			status, err := library.SaveMatchesOf(ctx, f.lib, f.work(t, w.ID), "fake:2001")
			if err != nil {
				t.Fatal(err)
			}
			keys := f.one(t, `SELECT coalesce(string_agg(key, ' '), '') FROM source_series WHERE work_id = $1 AND source_id = 'fake:2001'`, w.ID)
			if keys != c.keys || status != c.status {
				t.Errorf("series %q with %s, want %q with %s", keys, status, c.keys, c.status)
			}
		})
	}
}

// TestTakeBackKeepsPriority: a candidate the entry's titles found stays when
// somebody gave it a priority, also without any chapter.
func TestTakeBackKeepsPriority(t *testing.T) {
	t.Parallel()
	f := newEntryFixture(t)
	ctx := context.Background()
	w := addOrbit(t, f)
	f.meta.AddEntry(entry("orbit", "Something Else", safe, "Nobody Here"))
	f.matched(t, w.ID, "orbit")
	waitMatched(t, f, w.ID)
	f.exec(t, `INSERT INTO source_series (work_id, source_id, key, title, state, origin, priority)
		VALUES ($1, 'fake:2001', '/ranked', 'Ranked', 'candidate', 'auto', 3), ($1, 'fake:2001', '/plain', 'Plain', 'candidate', 'auto', 0)`, w.ID)
	if err := f.lib.TakeBack(ctx, f.user, w.ID, false); err != nil {
		t.Fatal(err)
	}
	if keys := f.one(t, `SELECT coalesce(string_agg(key, ' '), '') FROM source_series WHERE work_id = $1 AND key IN ('/ranked', '/plain')`, w.ID); keys != "/ranked" {
		t.Errorf("series %q", keys)
	}
}
