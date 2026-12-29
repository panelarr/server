// SPDX-License-Identifier: GPL-3.0-or-later

package library

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	sourcev1 "github.com/panelarr/source-api/gen/panelarr/source/v1"

	"github.com/panelarr/server/internal/events"
	"github.com/panelarr/server/internal/limits"
	"github.com/panelarr/server/internal/meta"
	"github.com/panelarr/server/internal/plugins"
	"github.com/panelarr/server/internal/store/db"
	"github.com/panelarr/server/internal/textmatch"
)

// Works without a metadata entry ("unmatched"): a person added a series the
// catalogue doesn't know, or not clearly. Such a work has what its source
// says about it and no content rating, so it shows wherever any other work
// without a rating does. The rules are in docs/matching.md.

// ErrSeriesRefused: v can't have the series as a work without an entry. It
// doesn't say why, which could tell of a work v may not see.
var ErrSeriesRefused = errors.New("library: the series can't be added")

// catalogueWait is how long the catalogue has to answer before a series is
// added without having been looked for in it.
const catalogueWait = 15 * time.Second

// Unmatched reports whether a work has no metadata entry.
func Unmatched(w db.Work) bool { return !w.MetaEntryID.Valid }

// SourceDetails is what the source said about an unmatched work; empty when
// nothing is stored.
func (s *Service) SourceDetails(ctx context.Context, workID uuid.UUID) (db.WorkSourceDetail, error) {
	d, err := s.st.GetWorkSourceDetails(ctx, workID)
	if errors.Is(err, pgx.ErrNoRows) {
		return db.WorkSourceDetail{WorkID: workID}, nil
	}
	return d, err
}

// CoverImage fetches an unmatched work's cover through its source, for
// whoever may see the work.
func (s *Service) CoverImage(ctx context.Context, sourceID, ref string) (contentType string, data []byte, err error) {
	return s.host.Image(ctx, adminViewer.plugins(), sourceID, ref)
}

// CoverTurn waits until a cover may be fetched through a source, within the
// source's image limits and after the pages people read. done gives the turn
// back. ErrSourceBusy when it doesn't come before ctx's deadline.
func (s *Service) CoverTurn(ctx context.Context, sourceID string) (done func(), err error) {
	// A source that can't be used says so now, not after a wait.
	if _, err := s.host.Source(ctx, sourceID, adminViewer.plugins()); err != nil {
		return nil, err
	}
	name := plugins.ImageKey(sourceID)
	if _, ok := s.limits.Limit(name); !ok {
		return func() {}, nil // its plugin hasn't said what they are yet
	}
	busy := func(err error) error {
		if errors.Is(err, context.Canceled) {
			return err
		}
		return ErrSourceBusy
	}
	// The rate first, then the slot: a cover that holds a slot while it waits
	// for the rate would keep a page from it. One cover at a time does both, or
	// many could have their turn at the rate, wait for a slot, and then go at
	// once.
	front := "cover:" + sourceID
	s.limits.Set(front, limits.Limit{Concurrency: 1})
	first := s.limits.For(front)
	key := s.limits.For(name)
	// A cover whose turn at the rate can't come after those of the covers in
	// front of it is told now, not when its wait ends.
	inTime := func(covers int) bool { return !key.TooLate(ctx, covers) }
	if err := first.AcquireIf(ctx, limits.Background, inTime); err != nil {
		return nil, busy(err)
	}
	defer first.Release()
	if err := key.Wait(ctx, limits.Background); err != nil {
		return nil, busy(err)
	}
	if err := key.Acquire(ctx, limits.Background); err != nil {
		return nil, busy(err)
	}
	return key.Release, nil
}

// addWithoutEntry is AddFromSource for a person who wants the series also
// without an entry. A clear entry is still used.
func (s *Service) addWithoutEntry(ctx context.Context, v Viewer, ref SourceRef, se *sourcev1.Series, names, people []string) (FromSource, error) {
	cctx, cancel := context.WithTimeout(ctx, catalogueWait)
	defer cancel()
	hidden := false
	m, err := s.MatchEntry(cctx, v, names, people)
	if err == nil && m.Strong == nil {
		hidden, err = s.hasHiddenEntry(cctx, v, names, people)
	}
	switch {
	case ctx.Err() != nil:
		return FromSource{}, ctx.Err()
	case err != nil:
		// The person asked for it without metadata: no reason to wait.
		s.log.WarnContext(ctx, "add from a source: the catalogue couldn't be asked", "source", ref.SourceID, "err", err)
	case m.Strong != nil:
		added, err := s.addRead(ctx, v, m.Strong.Entry.GetId(), ref.SourceID, se)
		if err != nil {
			return FromSource{}, err
		}
		return FromSource{Added: &added}, nil
	}
	added, err := s.addUnmatched(ctx, v, ref.SourceID, se, !hidden)
	if err != nil {
		return FromSource{}, err
	}
	return FromSource{Added: &added}, nil
}

// hasHiddenEntry reports whether the series clearly is an entry that v may
// not see. Without this, adding it without metadata would be a way around
// the entry's content rating.
func (s *Service) hasHiddenEntry(ctx context.Context, v Viewer, names, people []string) (bool, error) {
	if highest := "pornographic"; v.AllowsRating(highest) && v.InstanceAllows(highest) {
		return false, nil
	}
	m, err := s.MatchEntry(ctx, adminViewer, names, people)
	if err != nil {
		return false, err
	}
	for _, c := range m.Candidates {
		if c.Score < 1 || c.AuthorsMatch == nil || !*c.AuthorsMatch {
			continue
		}
		if _, err := s.meta.GetEntry(ctx, c.Entry.GetId(), "", v.meta()); errors.Is(err, meta.ErrNotFound) {
			return true, nil
		} else if err != nil {
			return false, err
		}
	}
	return false, nil
}

// addUnmatched puts a source's series into v's library: the work that has it
// attached, else, if v may create one, a new work without an entry.
func (s *Service) addUnmatched(ctx context.Context, v Viewer, sourceID string, se *sourcev1.Series, mayCreate bool) (Added, error) {
	// Nobody may add an unrated work where the instance hides those.
	mayCreate = mayCreate && v.AllowsRating("unknown") && v.InstanceAllows("unknown")
	var (
		have   []db.Work
		out    Added
		series db.SourceSeries
	)
	err := s.st.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		if err := q.LockSeriesAdd(ctx, db.LockSeriesAddParams{SourceID: sourceID, Key: se.GetKey()}); err != nil {
			return err
		}
		var err error
		have, err = q.WorksOfSeries(ctx, db.WorksOfSeriesParams{UserID: v.UserID, SourceID: sourceID, Key: se.GetKey()})
		if err != nil || len(have) > 0 {
			return err
		}
		if !mayCreate {
			return ErrSeriesRefused
		}
		out, series, err = createUnmatched(ctx, q, v.UserID, sourceID, se)
		return err
	})
	if err != nil {
		return Added{}, err
	}
	if len(have) > 0 {
		for _, w := range have {
			added, err := s.AddExisting(ctx, v, w.ID, AddOptions{})
			if errors.Is(err, ErrNotFound) {
				continue // v may not see this one
			}
			return added, err
		}
		return Added{}, ErrSeriesRefused
	}
	s.log.InfoContext(ctx, "work added without metadata", "component", "audit", "actor", v.UserID, "work", out.Work.ID, "source", sourceID)
	if out.New {
		s.hub.Publish("library.changed", map[string]any{"work_id": out.Work.ID}, events.Audience{Users: []uuid.UUID{v.UserID}})
	}
	s.hooks.SeriesAttached(ctx, series, false)
	s.hooks.WorkChanged(ctx, out.Work.ID)
	s.notify(ctx, out.Work.ID)
	return out, nil
}

// createUnmatched creates the work with its series attached, in the user's
// library. In one transaction: a work without an entry always starts with the
// series it is known by. A work that lost this series with its source gets it
// back instead.
func createUnmatched(ctx context.Context, q *db.Queries, userID uuid.UUID, sourceID string, se *sourcev1.Series) (Added, db.SourceSeries, error) {
	fail := func(err error) (Added, db.SourceSeries, error) { return Added{}, db.SourceSeries{}, err }
	se = storable(se)
	if se.GetTitle() == "" {
		se.Title = cut(se.GetKey(), maxTitle)
	}
	w, err := strandedWork(ctx, q, sourceID, se.GetKey())
	if errors.Is(err, pgx.ErrNoRows) {
		w, err = insertUnmatched(ctx, q, sourceID, se)
	}
	if err != nil {
		return fail(err)
	}
	series, err := q.UpsertSourceSeries(ctx, db.UpsertSourceSeriesParams{
		WorkID: w.ID, SourceID: sourceID, Key: se.GetKey(), Title: se.GetTitle(), Url: se.GetUrl(), CoverRef: se.GetCoverUrl(),
		State: StateAttached, Origin: OriginManual, Score: 1, Evidence: Evidence{MatchedTitle: se.GetTitle(), TitleScore: 1}.json(),
	})
	if err != nil {
		return fail(err)
	}
	// The upsert keeps the state of a row that exists, such as one that was
	// detached by hand.
	if series, err = q.SetSourceSeriesState(ctx, db.SetSourceSeriesStateParams{ID: series.ID, State: StateAttached, Origin: OriginManual}); err != nil {
		return fail(err)
	}
	if err := q.UpsertWorkSourceMatch(ctx, db.UpsertWorkSourceMatchParams{
		WorkID: w.ID, SourceID: sourceID, Status: MatchMatched, Message: "added from this source", Queries: []string{},
	}); err != nil {
		return fail(err)
	}
	out := Added{Work: w, New: true}
	le, err := q.AddLibraryEntry(ctx, db.AddLibraryEntryParams{UserID: userID, WorkID: w.ID})
	if errors.Is(err, pgx.ErrNoRows) {
		out.New = false
		le, err = q.GetLibraryEntry(ctx, db.GetLibraryEntryParams{UserID: userID, WorkID: w.ID})
	}
	if err != nil {
		return fail(err)
	}
	out.AddedAt = le.AddedAt
	return out, series, nil
}

// strandedWork locks and returns the work that lost this series, or
// pgx.ErrNoRows. What the query finds is from before it waited for the lock:
// somebody may have attached another series meanwhile, so it asks again.
func strandedWork(ctx context.Context, q *db.Queries, sourceID, key string) (db.Work, error) {
	p := db.StrandedWorkOfSeriesParams{SourceID: sourceID, Key: key}
	for {
		w, err := q.StrandedWorkOfSeries(ctx, p)
		if err != nil {
			return db.Work{}, err
		}
		if now, err := q.StrandedWorkOfSeries(ctx, p); err != nil || now.ID == w.ID {
			return now, err
		}
	}
}

func insertUnmatched(ctx context.Context, q *db.Queries, sourceID string, se *sourcev1.Series) (db.Work, error) {
	status := workStatus(se.GetStatus())
	w, err := q.InsertUnmatchedWork(ctx, db.InsertUnmatchedWorkParams{
		Title: se.GetTitle(), SortTitle: cut(textmatch.Normalize(se.GetTitle()), maxTitle), Status: status, CoverUrl: se.GetCoverUrl(),
	})
	if err != nil {
		return db.Work{}, err
	}
	return w, q.InsertWorkSourceDetails(ctx, db.InsertWorkSourceDetailsParams{
		WorkID: w.ID, SourceID: sourceID, Key: se.GetKey(), Title: se.GetTitle(), AltTitles: se.GetAltTitles(),
		Authors: se.GetAuthors(), Artists: se.GetArtists(), Genres: se.GetGenres(),
		Description: se.GetDescription(), Status: status, CoverRef: se.GetCoverUrl(),
	})
}

// How much of what a source says is kept, in characters and list entries.
// A title is also indexed, and all of it goes into every download's
// ComicInfo.
const (
	maxTitle       = 500
	maxTitles      = 50
	maxName        = 200
	maxNames       = 50
	maxGenres      = 100
	maxDescription = 20_000
)

// storable is what a source said, cut to size, trimmed, and without NUL
// characters, which PostgreSQL can't store.
func storable(se *sourcev1.Series) *sourcev1.Series {
	clean := func(s string) string { return strings.ReplaceAll(s, "\x00", "") }
	text := func(s string, n int) string { return cut(strings.TrimSpace(clean(s)), n) }
	list := func(in []string, entries, n int) []string {
		out := []string{}
		for _, s := range in {
			if len(out) == entries {
				break
			}
			if s = text(s, n); s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return &sourcev1.Series{
		Key: se.GetKey(), Title: text(se.GetTitle(), maxTitle), AltTitles: list(se.GetAltTitles(), maxTitles, maxTitle),
		Authors: list(se.GetAuthors(), maxNames, maxName), Artists: list(se.GetArtists(), maxNames, maxName),
		Genres: list(se.GetGenres(), maxGenres, maxName), Description: text(se.GetDescription(), maxDescription),
		Status: se.GetStatus(), CoverUrl: clean(se.GetCoverUrl()), Url: clean(se.GetUrl()),
	}
}

// cut is the first n characters of s.
func cut(s string, n int) string {
	i := 0
	for at := range s {
		if i == n {
			return strings.TrimSpace(s[:at])
		}
		i++
	}
	return s
}

// workStatus is a source's status in the words entries use, so that a
// library filtered by status finds the work; "" when it has none for it.
func workStatus(st sourcev1.SeriesStatus) string {
	switch st {
	case sourcev1.SeriesStatus_SERIES_STATUS_ONGOING:
		return "releasing"
	case sourcev1.SeriesStatus_SERIES_STATUS_COMPLETED, sourcev1.SeriesStatus_SERIES_STATUS_PUBLISHING_FINISHED:
		return "completed"
	case sourcev1.SeriesStatus_SERIES_STATUS_ON_HIATUS:
		return "hiatus"
	case sourcev1.SeriesStatus_SERIES_STATUS_CANCELLED:
		return "cancelled"
	}
	return ""
}
