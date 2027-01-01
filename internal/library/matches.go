// SPDX-License-Identifier: GPL-3.0-or-later

package library

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/errgroup"

	"github.com/panelarr/server/internal/expression"
	"github.com/panelarr/server/internal/limits"
	"github.com/panelarr/server/internal/store/db"
)

// maxCounting is how many libraries are counted for expressions at once. Each
// takes two connections, and the smallest pool has four.
const maxCounting = 2

// What people may ask about expressions at once. One works for a person at a
// time and a few wait, which is enough for some tabs and a phone that open a
// view together; the rest is refused (limits.ErrCrowded). Scheduled updates
// don't stand in this line: there is one of them at most, and it takes turns
// with the people at counting only.
const (
	maxLooking = 2                // people whose library is looked at
	maxAsked   = 8                // requests of one person, with those that wait
	maxWait    = 15 * time.Second // for a place
	maxLook    = 20 * time.Second // at one library; expression.MaxTime is for the last part of it
)

// Compile checks an expression that asker wrote. An error is limits.ErrCrowded,
// that of ctx or an *expression.Error. Checking has places of its own, so that
// saving doesn't wait for a library that is looked at.
func (s *Service) Compile(ctx context.Context, asker uuid.UUID, source string) (*expression.Expression, error) {
	leave, err := s.checking.Enter(ctx, asker)
	if err != nil {
		return nil, err
	}
	defer leave()
	return expression.Compile(source)
}

// Matches returns the works of v's library for which e is true, by title.
// Works v may no longer see are taken out before e runs, so neither the works
// nor an error say anything about them. An error of e is an *expression.Error,
// and limits.ErrCrowded means that v asks for too much at once or the server
// is too busy.
// Of the numbers, only Started, AutoDownload, Bookmarks, AttachedSources and
// what e names are filled in.
func (s *Service) Matches(ctx context.Context, v Viewer, e *expression.Expression) ([]expression.Work, error) {
	return s.matchesFor(ctx, v.UserID, v, e)
}

// MatchesOf is Matches for the library of any user, as in an update for
// everyone. asker is the person who waits for it; uuid.Nil: nobody, the server
// does it by itself.
func (s *Service) MatchesOf(ctx context.Context, asker, userID uuid.UUID, hideUnknown bool, e *expression.Expression) ([]expression.Work, error) {
	u, err := s.st.GetUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	return s.matchesFor(ctx, asker, ViewerOf(u, hideUnknown), e)
}

func (s *Service) matchesFor(ctx context.Context, asker uuid.UUID, v Viewer, e *expression.Expression) ([]expression.Work, error) {
	if asker == uuid.Nil {
		return s.look(ctx, v, e)
	}
	leave, err := s.looking.Enter(ctx, asker)
	if err != nil {
		return nil, err
	}
	defer leave()
	within, cancel := context.WithTimeout(ctx, maxLook)
	defer cancel()
	works, err := s.look(within, v, e)
	if err != nil && within.Err() != nil && ctx.Err() == nil {
		return nil, limits.ErrCrowded
	}
	return works, err
}

func (s *Service) look(ctx context.Context, v Viewer, e *expression.Expression) ([]expression.Work, error) {
	works, err := s.facts(ctx, v, e)
	if err != nil {
		return nil, err
	}
	return e.Filter(ctx, works, s.now())
}

// facts reads what e asks about the works v may see.
func (s *Service) facts(ctx context.Context, v Viewer, e *expression.Expression) ([]expression.Work, error) {
	var (
		rows       []db.LibraryFactsRow
		sources    []db.AttachedSourceIDsByWorkRow
		reading    []db.LibraryReadingRow
		available  []db.LibraryAvailableRow
		gone       []db.LibraryReadingGoneRow
		released   []db.LibraryReleasedRow
		downloaded []db.LibraryDownloadedRow
	)
	chapters := e.Uses("chapters", "unread", "new_chapters", "updated_within")
	err := s.inSnapshot(ctx, func(ctx context.Context, q *db.Queries) (err error) {
		if rows, err = q.LibraryFacts(ctx, v.UserID); err != nil {
			return err
		}
		ids := make([]uuid.UUID, len(rows))
		for i, r := range rows {
			ids[i] = r.Work.ID
		}
		if sources, err = q.AttachedSourceIDsByWork(ctx, ids); err != nil {
			return err
		}
		if chapters {
			if available, err = q.LibraryAvailable(ctx, v.UserID); err != nil {
				return err
			}
		}
		if e.Uses("downloaded") {
			downloaded, err = q.LibraryDownloaded(ctx, v.UserID)
		}
		return err
	}, func(ctx context.Context, q *db.Queries) (err error) {
		if chapters {
			gone, err = q.LibraryReadingGone(ctx, v.UserID)
		} else {
			reading, err = q.LibraryReading(ctx, v.UserID)
		}
		if err == nil && e.Uses("released_within") {
			released, err = q.LibraryReleased(ctx, v.UserID)
		}
		return err
	})
	if err != nil {
		return nil, err
	}

	attached := map[uuid.UUID][]string{}
	for _, r := range sources {
		attached[r.WorkID] = append(attached[r.WorkID], r.SourceID)
	}
	works := make([]expression.Work, 0, len(rows))
	place := make(map[uuid.UUID]int, len(rows))
	for _, r := range rows {
		w, from := r.Work, attached[r.Work.ID]
		if !v.InOwnLibrary(from).Visible(w, from) {
			continue
		}
		f := expression.Work{
			ID: w.ID, Title: w.Title, Type: w.Type, Status: w.Status, ContentRating: w.ContentRating,
			Bookmarks: int(r.Bookmarks), AttachedSources: len(from), AutoDownload: r.AutoDownload, AddedAt: r.AddedAt,
		}
		if w.Year != nil {
			f.Year = int(*w.Year)
		}
		place[w.ID] = len(works)
		works = append(works, f)
	}
	// of returns a work of the list, or one that is thrown away for what was
	// counted about works v may not see or has taken out of their library.
	of := func(id uuid.UUID) *expression.Work {
		if i, ok := place[id]; ok {
			return &works[i]
		}
		return &expression.Work{}
	}
	for _, r := range reading {
		w := of(r.WorkID)
		w.Started, w.LastReadAt = true, known(r.LastReadAt)
	}
	for _, r := range available {
		w := of(r.WorkID)
		w.Chapters, w.Unread, w.NewChapters, w.LastUpdatedAt = int(r.Chapters), int(r.Chapters), int(r.NewChapters), known(r.LastUpdatedAt)
	}
	// A finished chapter that no source lists isn't unread and isn't counted,
	// but still says when the work was updated.
	for _, r := range gone {
		w := of(r.WorkID)
		w.Started, w.LastReadAt = true, known(r.LastReadAt)
		w.Unread -= int(r.Finished - r.Gone)
		if at := known(r.LastUpdatedAt); at != nil && (w.LastUpdatedAt == nil || at.After(*w.LastUpdatedAt)) {
			w.LastUpdatedAt = at
		}
	}
	for _, r := range released {
		of(r.WorkID).LatestChapterAt = known(r.LatestChapterAt)
	}
	for _, r := range downloaded {
		of(r.WorkID).Downloaded = int(r.Downloaded)
	}
	return works, nil
}

// inSnapshot runs two groups of queries at once that see the same state of the
// database: the counts are taken apart and have to fit together. Counting a
// large library is much work, so only a few do so at a time; that also leaves
// connections to everyone else.
func (s *Service) inSnapshot(ctx context.Context, first, second func(context.Context, *db.Queries) error) error {
	select {
	case s.counting <- struct{}{}:
		defer func() { <-s.counting }()
	case <-ctx.Done():
		return ctx.Err()
	}
	begin := func(ctx context.Context) (pgx.Tx, error) {
		return s.st.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	}
	end := func(tx pgx.Tx) { _ = tx.Rollback(context.WithoutCancel(ctx)) }
	a, err := begin(ctx)
	if err != nil {
		return err
	}
	defer end(a)
	var snapshot string
	if err := a.QueryRow(ctx, "SELECT pg_export_snapshot()").Scan(&snapshot); err != nil {
		return err
	}
	b, err := begin(ctx)
	if err != nil {
		return err
	}
	defer end(b)
	// It takes no parameter.
	if _, err := b.Exec(ctx, "SET TRANSACTION SNAPSHOT '"+strings.ReplaceAll(snapshot, "'", "''")+"'"); err != nil {
		return err
	}
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error { return first(gctx, db.New(a)) })
	g.Go(func() error { return second(gctx, db.New(b)) })
	return g.Wait()
}

// known is t, or nil for the epoch, which stands for a time nobody knows.
func known(t time.Time) *time.Time {
	if t.Unix() == 0 {
		return nil
	}
	return &t
}
