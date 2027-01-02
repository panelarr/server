// SPDX-License-Identifier: GPL-3.0-or-later

package joins

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/panelarr/server/internal/chapters"
	"github.com/panelarr/server/internal/downloads"
	"github.com/panelarr/server/internal/library"
	"github.com/panelarr/server/internal/queue"
	"github.com/panelarr/server/internal/reader"
	"github.com/panelarr/server/internal/store/db"
)

// plan is a pair with what both works have, and what a join makes of it.
type plan struct {
	pair         db.WorkJoin
	kept, joined db.Work
	series       []db.SourceSeries
	entries      []db.LibraryEntry
	chapters     []db.Chapter
	progress     []db.Progress
	points       []db.ContinuePoint
	known        []db.JoinKnownChapter
	tasks        []db.Task

	// The joined work's chapters that become one of the kept work's, and
	// the same for copies and series.
	chapterMap, copyMap, seriesMap mapping
	step                           func(string) error
}

// mapping is old IDs and the IDs they become.
type mapping struct {
	olds, news []uuid.UUID
	to         map[uuid.UUID]uuid.UUID
}

func (m *mapping) add(old, id uuid.UUID) {
	if m.to == nil {
		m.to = map[uuid.UUID]uuid.UUID{}
	}
	m.to[old] = id
	m.olds, m.news = append(m.olds, old), append(m.news, id)
}

// of is what an ID is after the join.
func (m *mapping) of(id uuid.UUID) uuid.UUID {
	if n, ok := m.to[id]; ok {
		return n
	}
	return id
}

func (p *plan) at(name string) error {
	if p.step == nil {
		return nil
	}
	return p.step(name)
}

func (p *plan) ids() []uuid.UUID { return []uuid.UUID{p.kept.ID, p.joined.ID} }

// load reads a pair, locking everything of it to join it. The order is that of
// everyone else who writes to a work: the work, import items, the user's
// reading, chapters.
func load(ctx context.Context, q *db.Queries, pair db.WorkJoin, lock bool) (*plan, error) {
	p := &plan{pair: pair}
	ids := []uuid.UUID{pair.KeptWorkID, pair.JoinedWorkID}
	if !lock {
		var err error
		if p.kept, err = q.GetWork(ctx, pair.KeptWorkID); err != nil {
			return nil, gone(err)
		}
		if p.joined, err = q.GetWork(ctx, pair.JoinedWorkID); err != nil {
			return nil, gone(err)
		}
		if err := p.current(); err != nil {
			return nil, err
		}
		for _, id := range ids {
			se, err := q.ListSourceSeries(ctx, id)
			if err != nil {
				return nil, err
			}
			p.series = append(p.series, se...)
		}
		p.entries, err = q.JoinEntries(ctx, ids)
		return p, err
	}
	works, err := q.LockJoinWorks(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, w := range works {
		if w.ID == pair.KeptWorkID {
			p.kept = w
		} else {
			p.joined = w
		}
	}
	if len(works) != 2 {
		return nil, ErrGone
	}
	if err := p.current(); err != nil {
		return nil, err
	}
	if p.tasks, err = q.LockJoinTasks(ctx, ids); err != nil {
		return nil, err
	}
	if slices.ContainsFunc(p.tasks, func(t db.Task) bool { return t.State == queue.StateRunning }) {
		return nil, ErrBusy
	}
	// A work without an entry has none that an import could be adding: an
	// empty one here would hit every import item that has no entry yet.
	entries := slices.DeleteFunc([]string{p.kept.MetaEntryID.String, p.joined.MetaEntryID.String}, func(e string) bool { return e == "" })
	if inUse, err := q.JoinBusy(ctx, db.JoinBusyParams{Ids: ids, EntryIds: entries}); err != nil {
		return nil, err
	} else if inUse {
		return nil, ErrBusy
	}
	if _, err := q.LockJoinItems(ctx, ids); err != nil {
		return nil, err
	}
	readers, err := q.JoinReaders(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, u := range readers {
		for _, id := range ids {
			if err := q.LockReading(ctx, db.LockReadingParams{UserID: u, WorkID: id}); err != nil {
				return nil, err
			}
		}
	}
	if p.series, err = q.LockJoinSeries(ctx, ids); err != nil {
		return nil, err
	}
	if p.chapters, err = q.LockJoinChapters(ctx, ids); err != nil {
		return nil, err
	}
	if p.entries, err = q.LockJoinEntries(ctx, ids); err != nil {
		return nil, err
	}
	if p.progress, err = q.LockJoinProgress(ctx, ids); err != nil {
		return nil, err
	}
	if _, err := q.LockJoinBookmarks(ctx, ids); err != nil {
		return nil, err
	}
	if _, err := q.LockJoinHidden(ctx, ids); err != nil {
		return nil, err
	}
	if p.known, err = q.JoinKnownChapters(ctx, ids); err != nil {
		return nil, err
	}
	p.points, err = q.JoinContinuePoints(ctx, ids)
	return p, err
}

// revision names what an admin decides about: the two works and their entries,
// the series each has and the reasons against joining. Counts that grow by
// themselves (chapters, files) are left out, or nothing could ever be joined.
func (p *plan) revision(reasons []string) string {
	parts := []string{p.kept.ID.String(), p.joined.ID.String(), p.kept.MetaEntryID.String, p.joined.MetaEntryID.String}
	var series []string
	for _, se := range p.series {
		if se.State == library.StateAttached {
			series = append(series, se.WorkID.String()+" "+se.SourceID+" "+se.Key)
		}
	}
	slices.Sort(series)
	parts = append(append(parts, series...), reasons...)
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:12])
}

// current checks that the works still have the entries the pair was found
// with: a refresh may have changed them. Works kept apart stay so whatever
// becomes of their entries.
func (p *plan) current() error {
	if p.pair.State == StateApart {
		return nil
	}
	// Only the joined work may be one without an entry ("").
	if !p.kept.MetaEntryID.Valid || p.kept.MetaEntryID.String != p.pair.KeptEntryID || p.joined.MetaEntryID.String != p.pair.JoinedEntryID {
		return ErrGone
	}
	return nil
}

func attached(series []db.SourceSeries, work uuid.UUID) (sources []string) {
	for _, se := range series {
		if se.State == library.StateAttached && (work == uuid.Nil || se.WorkID == work) {
			sources = append(sources, se.SourceID)
		}
	}
	return sources
}

// reasons says why the pair shouldn't be joined without an admin's word.
func (p *plan) reasons(ctx context.Context, q *db.Queries, hideUnknown bool) ([]string, error) {
	out := []string{}
	add := func(r string) {
		if !slices.Contains(out, r) {
			out = append(out, r)
		}
	}
	for _, j := range p.series {
		if j.WorkID != p.joined.ID {
			continue
		}
		for _, k := range p.series {
			if k.WorkID != p.kept.ID || k.SourceID != j.SourceID {
				continue
			}
			ka, ja := k.State == library.StateAttached, j.State == library.StateAttached
			switch {
			case ka && ja && k.Key != j.Key:
				add(ReasonDifferentSeries)
			case k.Key == j.Key && (ka && j.State == library.StateRejected || ja && k.State == library.StateRejected):
				add(ReasonRejectedSeries)
			}
		}
	}
	if third, err := q.ApartFromThird(ctx, p.ids()); err != nil {
		return nil, err
	} else if third {
		add(ReasonApartFromThird)
	}
	followers := make([]uuid.UUID, len(p.entries))
	for i, e := range p.entries {
		followers[i] = e.UserID
	}
	us, err := q.UsersByID(ctx, followers)
	if err != nil {
		return nil, err
	}
	all := attached(p.series, uuid.Nil)
	for _, u := range us {
		// Both works are theirs, and so is the joined one.
		v := viewerOf(u, hideUnknown).InOwnLibrary(nil)
		if v.Visible(p.kept, all) {
			continue
		}
		for _, e := range p.entries {
			if e.UserID != u.ID {
				continue
			}
			w := p.kept
			if e.WorkID == p.joined.ID {
				w = p.joined
			}
			if v.Visible(w, attached(p.series, w.ID)) {
				add(ReasonHidesWork)
			}
		}
	}
	slices.Sort(out)
	return out, nil
}

// join moves everything of the joined work to the kept one.
func (p *plan) join(ctx context.Context, q *db.Queries) error {
	copies, err := p.pairSeries(ctx, q)
	if err != nil {
		return err
	}
	p.pairChapters(copies)
	entries, known := p.combinedEntries()
	steps := []struct {
		name string
		run  func(context.Context, *db.Queries) error
	}{
		{"record", p.record},
		{"series", p.joinSeries},
		{"chapters", p.joinChapters},
		{"library", func(ctx context.Context, q *db.Queries) error { return p.joinLibrary(ctx, q, entries, known) }},
		{"settings", p.joinSettings},
		{"tasks", p.joinTasks},
		{"continue", p.keepContinue},
		{"finish", p.finish},
	}
	for _, st := range steps {
		if err := p.at(st.name); err != nil {
			return err
		}
		if err := st.run(ctx, q); err != nil {
			return fmt.Errorf("%s: %w", st.name, err)
		}
	}
	return nil
}

// pairSeries finds the series both have, and their copies.
func (p *plan) pairSeries(ctx context.Context, q *db.Queries) ([]db.JoinCopiesRow, error) {
	var copies []db.JoinCopiesRow
	for _, j := range p.series {
		if j.WorkID != p.joined.ID {
			continue
		}
		for _, k := range p.series {
			if k.WorkID != p.kept.ID || k.SourceID != j.SourceID || k.Key != j.Key {
				continue
			}
			p.seriesMap.add(j.ID, k.ID)
			rows, err := q.JoinCopies(ctx, db.JoinCopiesParams{JoinedSeries: j.ID, KeptSeries: k.ID})
			if err != nil {
				return nil, err
			}
			for _, r := range rows {
				p.copyMap.add(r.JoinedID, r.KeptID)
			}
			copies = append(copies, rows...)
		}
	}
	return copies, nil
}

// pairChapters finds the chapters both have: by number, and those without one
// when they stand for the same copy.
func (p *plan) pairChapters(copies []db.JoinCopiesRow) {
	byNumber := map[float64]uuid.UUID{}
	extras := map[uuid.UUID]bool{}
	byKey := map[string]uuid.UUID{}
	for _, c := range p.chapters {
		if c.WorkID != p.kept.ID {
			continue
		}
		if c.Number != nil {
			byNumber[*c.Number] = c.ID
		} else {
			extras[c.ID], byKey[c.ExtraKey] = true, c.ID
		}
	}
	// The kept chapter each of the joined ones shares a copy with.
	shared := map[uuid.UUID]uuid.UUID{}
	for _, r := range copies {
		if r.KeptChapter.Valid && r.JoinedChapter.Valid && extras[r.KeptChapter.UUID] {
			if _, ok := shared[r.JoinedChapter.UUID]; !ok {
				shared[r.JoinedChapter.UUID] = r.KeptChapter.UUID
			}
		}
	}
	keyOf := map[string]string{} // the key a joined extra has after the join
	for i, old := range p.copyMap.olds {
		keyOf["v:"+old.String()] = "v:" + p.copyMap.news[i].String()
	}
	taken := map[uuid.UUID]bool{}
	// First those whose key the kept work has: they can't move beside it.
	for _, c := range p.chapters {
		if c.WorkID != p.joined.ID {
			continue
		}
		if c.Number != nil {
			if id, ok := byNumber[*c.Number]; ok {
				p.chapterMap.add(c.ID, id)
			}
			continue
		}
		if id, ok := byKey[keyOf[c.ExtraKey]]; ok && !taken[id] {
			taken[id] = true
			p.chapterMap.add(c.ID, id)
		}
	}
	for _, c := range p.chapters {
		if c.WorkID != p.joined.ID || c.Number != nil {
			continue
		}
		if _, ok := p.chapterMap.to[c.ID]; ok {
			continue
		}
		if id, ok := shared[c.ID]; ok && !taken[id] {
			taken[id] = true
			p.chapterMap.add(c.ID, id)
		}
	}
}

func (p *plan) record(ctx context.Context, q *db.Queries) error {
	kept, joined, id := p.kept.ID, p.joined.ID, p.pair.ID
	if err := q.RecordJoinWork(ctx, db.RecordJoinWorkParams{JoinID: id, Kept: kept, Joined: joined}); err != nil {
		return err
	}
	if err := q.RecordJoinUsers(ctx, db.RecordJoinUsersParams{JoinID: id, Kept: kept, Joined: joined, Twins: ids(p.chapterMap.news)}); err != nil {
		return err
	}
	return q.RecordJoinShared(ctx, db.RecordJoinSharedParams{
		JoinID: id, Kept: kept, Joined: joined,
		MergedChapters: slices.Concat(ids(p.chapterMap.olds), p.chapterMap.news), MergedCopies: ids(p.copyMap.olds),
	})
}

// ids is never nil, which SQL would take for NULL.
func ids(in []uuid.UUID) []uuid.UUID {
	if in == nil {
		return []uuid.UUID{}
	}
	return in
}

func byHand(se db.SourceSeries) bool { return se.Origin != library.OriginAuto }

func (p *plan) joinSeries(ctx context.Context, q *db.Queries) error {
	kept, joined := p.kept.ID, p.joined.ID
	// The copies both have first, while each work still has its own.
	if len(p.copyMap.olds) > 0 {
		olds, news := p.copyMap.olds, p.copyMap.news
		if err := q.RepointChapterCopies(ctx, db.RepointChapterCopiesParams{OldIds: olds, NewIds: news, Joined: joined}); err != nil {
			return err
		}
		if err := q.RepointFileCopies(ctx, db.RepointFileCopiesParams{OldIds: olds, NewIds: news, Joined: joined}); err != nil {
			return err
		}
		if err := q.CombineCopies(ctx, db.CombineCopiesParams{OldIds: olds, NewIds: news}); err != nil {
			return err
		}
		if err := q.RepointCopyAliases(ctx, db.RepointCopyAliasesParams{OldIds: olds, NewIds: news}); err != nil {
			return err
		}
		if err := q.AddCopyAliases(ctx, db.AddCopyAliasesParams{OldIds: olds, NewIds: news}); err != nil {
			return err
		}
		if err := q.DeleteCopies(ctx, olds); err != nil {
			return err
		}
	}
	// One series per source is attached: the kept work's, unless only the
	// other was chosen by hand.
	state := map[uuid.UUID]string{}
	for _, se := range p.series {
		state[se.ID] = se.State
	}
	for _, j := range p.series {
		if j.WorkID != joined || j.State != library.StateAttached {
			continue
		}
		for _, k := range p.series {
			if k.WorkID != kept || k.SourceID != j.SourceID || k.Key == j.Key || k.State != library.StateAttached {
				continue
			}
			if byHand(j) && !byHand(k) {
				state[k.ID] = library.StateCandidate
				if err := q.MoveSeries(ctx, db.MoveSeriesParams{ID: k.ID, Kept: kept, State: library.StateCandidate}); err != nil {
					return err
				}
			} else {
				state[j.ID] = library.StateCandidate
			}
		}
	}
	for _, j := range p.series {
		if j.WorkID != joined {
			continue
		}
		into, ok := p.seriesMap.to[j.ID]
		if !ok {
			if err := q.MoveSeries(ctx, db.MoveSeriesParams{ID: j.ID, Kept: kept, State: state[j.ID]}); err != nil {
				return err
			}
			continue
		}
		k := p.series[slices.IndexFunc(p.series, func(se db.SourceSeries) bool { return se.ID == into })]
		set := db.SetJoinedSeriesParams{KeptID: k.ID, JoinedID: j.ID, State: state[k.ID], Origin: k.Origin, Priority: k.Priority}
		switch {
		case state[k.ID] == library.StateAttached || state[j.ID] == library.StateAttached:
			set.State = library.StateAttached
		case k.State == library.StateRejected || j.State == library.StateRejected:
			set.State = library.StateRejected
		}
		if !byHand(k) {
			set.Origin = j.Origin
		}
		if k.Priority == 0 {
			set.Priority = j.Priority
		}
		if err := q.SetJoinedSeries(ctx, set); err != nil {
			return err
		}
		if err := q.MoveCopies(ctx, db.MoveCopiesParams{KeptSeries: k.ID, JoinedSeries: j.ID}); err != nil {
			return err
		}
		if err := q.DeleteSeries(ctx, j.ID); err != nil {
			return err
		}
	}
	if err := q.CombineMatches(ctx, db.CombineMatchesParams{Kept: kept, Joined: joined}); err != nil {
		return err
	}
	if err := q.DropJoinedMatches(ctx, joined); err != nil {
		return err
	}
	return q.MatchAttached(ctx, kept)
}

func (p *plan) joinChapters(ctx context.Context, q *db.Queries) error {
	kept, joined := p.kept.ID, p.joined.ID
	if len(p.copyMap.olds) > 0 {
		// Those that share a key with a kept chapter are deleted below; the
		// key only has to be right for the ones that move.
		var olds, news []uuid.UUID
		for i, old := range p.copyMap.olds {
			if !slices.ContainsFunc(p.chapters, func(c db.Chapter) bool {
				return c.WorkID == joined && c.ExtraKey == "v:"+old.String() && p.chapterMap.of(c.ID) != c.ID
			}) {
				olds, news = append(olds, old), append(news, p.copyMap.news[i])
			}
		}
		if err := q.SetExtraKeys(ctx, db.SetExtraKeysParams{OldIds: ids(olds), NewIds: ids(news), Joined: joined}); err != nil {
			return err
		}
	}
	if olds, news := p.chapterMap.olds, p.chapterMap.news; len(olds) > 0 {
		for _, f := range []func() error{
			func() error { return q.CombineChapters(ctx, db.CombineChaptersParams{OldIds: olds, NewIds: news}) },
			func() error {
				return q.RepointCopiesOfChapters(ctx, db.RepointCopiesOfChaptersParams{OldIds: olds, NewIds: news})
			},
			func() error { return q.CombineFiles(ctx, db.CombineFilesParams{OldIds: olds, NewIds: news}) },
			func() error {
				return q.CombineProgress(ctx, db.CombineProgressParams{OldIds: olds, NewIds: news, Kept: kept})
			},
			func() error {
				return q.CombineBookmarks(ctx, db.CombineBookmarksParams{OldIds: olds, NewIds: news, Kept: kept})
			},
			func() error {
				return q.DropCombinedProgress(ctx, db.DropCombinedProgressParams{Joined: joined, Ids: olds})
			},
			func() error {
				return q.DropCombinedBookmarks(ctx, db.DropCombinedBookmarksParams{Joined: joined, Ids: olds})
			},
			func() error {
				return q.RepointChapterAliases(ctx, db.RepointChapterAliasesParams{OldIds: olds, NewIds: news})
			},
			func() error { return q.AddChapterAliases(ctx, db.AddChapterAliasesParams{OldIds: olds, NewIds: news}) },
			func() error { return q.LockOldDownloads(ctx, olds) },
			func() error {
				return q.RepointOldDownloads(ctx, db.RepointOldDownloadsParams{OldIds: olds, NewIds: news})
			},
			// Worked out again in keepContinue.
			func() error { return q.DropJoinedContinuePoints(ctx, joined) },
		} {
			if err := f(); err != nil {
				return err
			}
		}
		n, err := q.DeleteCombinedChapters(ctx, db.DeleteCombinedChaptersParams{Joined: joined, Ids: olds})
		if err != nil {
			return err
		}
		if int(n) != len(olds) {
			return fmt.Errorf("combined %d chapters but deleted %d", len(olds), n)
		}
	} else if err := q.DropJoinedContinuePoints(ctx, joined); err != nil {
		return err
	}
	if err := q.MoveChapters(ctx, db.MoveChaptersParams{Kept: kept, Joined: joined}); err != nil {
		return err
	}
	if err := q.MoveProgress(ctx, db.MoveProgressParams{Kept: kept, Joined: joined}); err != nil {
		return err
	}
	return q.MoveBookmarks(ctx, db.MoveBookmarksParams{Kept: kept, Joined: joined})
}

// side is a chapter as one of the works has it.
type side struct {
	id, work  uuid.UUID
	created   time.Time
	appeared  *time.Time
	available bool
}

// combinedEntries works out every follower's entry, and the chapters that are
// no news to them. Somebody who followed both may have looked at one after the
// other; the earlier "last looked" counts, and whatever was seen since is
// marked, so that what was still new or an update stays one.
func (p *plan) combinedEntries() ([]db.PutJoinedEntryParams, db.AddJoinKnownChaptersParams) {
	merged := map[uuid.UUID][]side{}
	var chapterIDs []uuid.UUID // of merged, in a fixed order
	for _, c := range p.chapters {
		id := p.chapterMap.of(c.ID)
		if merged[id] == nil {
			chapterIDs = append(chapterIDs, id)
		}
		merged[id] = append(merged[id], side{id: c.ID, work: c.WorkID, created: c.CreatedAt, appeared: c.AppearedAt, available: c.Available})
	}
	type mark struct{ user, chapter uuid.UUID }
	old := map[mark]db.JoinKnownChapter{}
	for _, k := range p.known {
		old[mark{k.UserID, k.ChapterID}] = k
	}
	mine := map[uuid.UUID]map[uuid.UUID]db.LibraryEntry{}
	var order []uuid.UUID
	for _, e := range p.entries {
		if mine[e.UserID] == nil {
			mine[e.UserID] = map[uuid.UUID]db.LibraryEntry{}
			order = append(order, e.UserID)
		}
		mine[e.UserID][e.WorkID] = e
	}
	out := make([]db.PutJoinedEntryParams, 0, len(order))
	known := db.AddJoinKnownChaptersParams{UserIds: []uuid.UUID{}, ChapterIds: []uuid.UUID{}, NotNew: []bool{}, NotUpdate: []bool{}}
	for _, user := range order {
		var e *db.PutJoinedEntryParams
		for _, entry := range mine[user] {
			if e == nil {
				e = &db.PutJoinedEntryParams{UserID: user, WorkID: p.kept.ID, AddedAt: entry.AddedAt, SeenAt: entry.SeenAt, AutoDownload: entry.AutoDownload}
				continue
			}
			if entry.AddedAt.Before(e.AddedAt) {
				e.AddedAt = entry.AddedAt
			}
			if entry.SeenAt.Before(e.SeenAt) {
				e.SeenAt = entry.SeenAt
			}
			e.AutoDownload = e.AutoDownload || entry.AutoDownload
		}
		for _, id := range chapterIDs {
			sides := merged[id]
			created, appeared := sides[0].created, sides[0].appeared
			var followed, listed []side
			for _, c := range sides {
				if c.created.Before(created) {
					created = c.created
				}
				if appeared == nil || (c.appeared != nil && c.appeared.Before(*appeared)) {
					appeared = c.appeared
				}
				if _, ok := mine[user][c.work]; ok {
					followed = append(followed, c)
					if c.available {
						listed = append(listed, c)
					}
				}
			}
			// What the user could see counts, where there is any.
			if len(listed) > 0 {
				followed = listed
			}
			// New only when it was new on every side they had it; an update
			// when it was one on any, as it is in their feed then.
			isNew, isUpdate := len(followed) > 0, false
			for _, c := range followed {
				entry, was := mine[user][c.work], old[mark{user, c.id}]
				isNew = isNew && c.created.After(entry.SeenAt) && !was.NotNew
				isUpdate = isUpdate || c.appeared != nil && c.appeared.After(entry.AddedAt) && !was.NotUpdate
			}
			after := func(at time.Time) bool { return created.After(at) || appeared != nil && appeared.After(at) }
			notNew := !isNew && after(e.SeenAt)
			notUpdate := !isUpdate && appeared != nil && appeared.After(e.AddedAt)
			if notNew || notUpdate {
				known.UserIds, known.ChapterIds = append(known.UserIds, user), append(known.ChapterIds, id)
				known.NotNew, known.NotUpdate = append(known.NotNew, notNew), append(known.NotUpdate, notUpdate)
			}
		}
		out = append(out, *e)
	}
	return out, known
}

func (p *plan) joinLibrary(ctx context.Context, q *db.Queries, entries []db.PutJoinedEntryParams, known db.AddJoinKnownChaptersParams) error {
	for _, e := range entries {
		if err := q.PutJoinedEntry(ctx, e); err != nil {
			return err
		}
	}
	if err := q.DropJoinedEntries(ctx, p.joined.ID); err != nil {
		return err
	}
	// The chapters are all the kept work's by now.
	if err := q.DropJoinKnownChapters(ctx, p.kept.ID); err != nil {
		return err
	}
	if err := q.AddJoinKnownChapters(ctx, known); err != nil {
		return err
	}
	if err := q.CombineHidden(ctx, db.CombineHiddenParams{Kept: p.kept.ID, Joined: p.joined.ID}); err != nil {
		return err
	}
	return q.DropJoinedHidden(ctx, p.joined.ID)
}

func (p *plan) joinSettings(ctx context.Context, q *db.Queries) error {
	if err := q.CombineReaderSettings(ctx, db.CombineReaderSettingsParams{Kept: p.kept.ID, Joined: p.joined.ID}); err != nil {
		return err
	}
	if err := q.DropJoinedReaderSettings(ctx, p.joined.ID); err != nil {
		return err
	}
	return q.MoveImportItems(ctx, db.MoveImportItemsParams{Kept: p.kept.ID, KeptEntry: p.kept.MetaEntryID.String, Joined: p.joined.ID})
}

// joinTasks points the waiting tasks at what stays, or cancels them where the
// same is queued already.
func (p *plan) joinTasks(ctx context.Context, q *db.Queries) error {
	for _, t := range p.tasks {
		var ref struct {
			WorkID    uuid.UUID `json:"work_id"`
			SourceID  string    `json:"source_id"`
			SeriesID  uuid.UUID `json:"series_id"`
			ChapterID uuid.UUID `json:"chapter_id"`
		}
		if err := json.Unmarshal(t.Payload, &ref); err != nil {
			return err
		}
		key, change := "", map[string]any{}
		switch t.Kind {
		case library.KindMatchWork, library.KindMatchSource:
			if ref.WorkID != p.joined.ID {
				continue
			}
			key, change["work_id"] = "match:"+p.kept.ID.String(), p.kept.ID
			if t.Kind == library.KindMatchSource {
				key += ":" + ref.SourceID
			}
		case chapters.KindUpdateSeries:
			into, ok := p.seriesMap.to[ref.SeriesID]
			if !ok {
				continue
			}
			key, change["series_id"] = "update:"+into.String(), into
		case downloads.KindDownload:
			into, ok := p.chapterMap.to[ref.ChapterID]
			if !ok {
				continue
			}
			key, change["chapter_id"] = "download:"+into.String(), into
		default: // import.place: the rebuild after the join queues it again
			if ref.WorkID != p.joined.ID {
				continue
			}
		}
		if key != "" {
			raw, err := json.Marshal(change)
			if err != nil {
				return err
			}
			n, err := q.RepointTask(ctx, db.RepointTaskParams{ID: t.ID, DedupeKey: key, Payload: raw})
			if err != nil {
				return err
			}
			if n > 0 {
				continue
			}
		}
		if _, err := q.CancelQueuedTask(ctx, t.ID); err != nil {
			return err
		}
	}
	return nil
}

// keepContinue makes sure "Continue" doesn't move back for anyone: of where
// either side would go on from, the further one counts.
func (p *plan) keepContinue(ctx context.Context, q *db.Queries) error {
	rows, err := q.ReadingOrder(ctx, p.kept.ID)
	if err != nil {
		return err
	}
	order := make([]reader.ReadingChapter, len(rows))
	pos := make(map[uuid.UUID]int, len(rows))
	for i, c := range rows {
		order[i], pos[c.ID] = reader.ReadingChapter{ID: c.ID, Available: c.Available}, i
	}
	type key struct{ user, work uuid.UUID }
	before := map[key][]db.Progress{}
	readers := []uuid.UUID{}
	for _, r := range p.progress {
		if !slices.Contains(readers, r.UserID) {
			readers = append(readers, r.UserID)
		}
		k := key{r.UserID, r.WorkID}
		r.ChapterID = p.chapterMap.of(r.ChapterID)
		before[k] = append(before[k], r)
	}
	for _, user := range readers {
		now, err := q.WorkProgress(ctx, db.WorkProgressParams{UserID: user, WorkID: p.kept.ID})
		if err != nil {
			return err
		}
		at := func(point *db.ContinuePoint) int {
			if id := reader.ContinueAt(order, now, point); id != nil {
				return pos[*id]
			}
			return len(order) // everything is read
		}
		best := at(nil)
		var from *uuid.UUID
		for _, work := range p.ids() {
			var point *db.ContinuePoint
			for i := range p.points {
				if pt := p.points[i]; pt.UserID == user && pt.WorkID == work {
					pt.ChapterID = p.chapterMap.of(pt.ChapterID)
					point = &pt
				}
			}
			last := reader.LastRead(order, before[key{user, work}], point)
			if last == nil {
				continue
			}
			// A point from now on counts until the user reads something.
			if n := at(&db.ContinuePoint{ChapterID: last.ChapterID, SetAt: time.Now().Add(time.Hour)}); n > best {
				best, from = n, &last.ChapterID
			}
		}
		if from == nil {
			if err := q.DropContinuePoint(ctx, db.DropContinuePointParams{UserID: user, WorkID: p.kept.ID}); err != nil {
				return err
			}
			continue
		}
		if err := q.SetContinuePoint(ctx, db.SetContinuePointParams{UserID: user, WorkID: p.kept.ID, ChapterID: *from}); err != nil {
			return err
		}
	}
	return nil
}

// finish leaves the old ID behind and deletes the joined work, once nothing is
// left on it.
func (p *plan) finish(ctx context.Context, q *db.Queries) error {
	kept, joined := p.kept, p.joined.ID
	if err := q.RepointWorkAliases(ctx, db.RepointWorkAliasesParams{Kept: kept.ID, Joined: joined}); err != nil {
		return err
	}
	if err := q.AddWorkAlias(ctx, db.AddWorkAliasParams{OldID: joined, WorkID: kept.ID}); err != nil {
		return err
	}
	if err := q.DropReversedJoin(ctx, db.DropReversedJoinParams{Kept: kept.ID, Joined: joined}); err != nil {
		return err
	}
	if err := q.ExpectJoin(ctx, db.ExpectJoinParams{TaskID: p.pair.TaskID, ID: p.pair.ID, Kept: kept.ID, Joined: joined}); err != nil {
		return err
	}
	if err := q.FollowJoin(ctx, db.FollowJoinParams{Kept: kept.ID, KeptEntry: kept.MetaEntryID.String, KeptTitle: kept.Title, Joined: joined}); err != nil {
		return err
	}
	if err := q.DropDoubleApart(ctx, db.DropDoubleApartParams{Kept: kept.ID, Joined: joined}); err != nil {
		return err
	}
	if err := q.FollowApart(ctx, db.FollowApartParams{Kept: kept.ID, KeptEntry: kept.MetaEntryID.String, KeptTitle: kept.Title, Joined: joined}); err != nil {
		return err
	}
	if err := q.DropApartJoins(ctx, kept.ID); err != nil {
		return err
	}
	left, err := q.JoinLeftovers(ctx, joined)
	if err != nil {
		return err
	}
	if left > 0 {
		return fmt.Errorf("%d rows are still on the joined work", left)
	}
	n, err := q.DeleteWork(ctx, joined)
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("the joined work wasn't deleted")
	}
	return nil
}
