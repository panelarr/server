// SPDX-License-Identifier: GPL-3.0-or-later

package library

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	sourcev1 "github.com/panelarr/source-api/gen/panelarr/source/v1"

	"github.com/panelarr/server/internal/limits"
	"github.com/panelarr/server/internal/plugins"
	"github.com/panelarr/server/internal/store/db"
)

// Searching the sources as a user: looking for something to add, among the
// sources v may use. What a source answers is untrusted and cut like what is
// kept of it (see storable), and each call a person causes takes part in the
// source's limit. The rules are in docs/matching.md.

// ErrSourceBusy: the source's limit didn't let the call through in time.
var ErrSourceBusy = errors.New("library: the source is busy")

// BusyError is an ErrSourceBusy from the source's rate, which says when the
// next request may go.
type BusyError struct{ After time.Duration }

func (e *BusyError) Error() string { return ErrSourceBusy.Error() }
func (e *BusyError) Unwrap() error { return ErrSourceBusy }

const (
	// DefaultSearchWait is how long a person's call waits for its turn.
	DefaultSearchWait = 10 * time.Second
	// searchCallTimeout is how long a source has to answer one, so that one
	// that hangs doesn't keep its turn.
	searchCallTimeout = time.Minute

	// How much of one answer is passed on.
	maxResults  = 200
	maxChapters = 10_000
	// maxSearchKey is the longest series key the API takes back, in
	// characters.
	maxSearchKey = 2000
)

// searches is the state of people's searches.
type searches struct {
	mu          sync.Mutex
	wait        time.Duration
	callTimeout time.Duration
	// queuedTimeout replaces queuedCallTimeout.
	queuedTimeout time.Duration
	queuedSlow    time.Duration
	users         map[userSource]*userTurn
}

type userSource struct {
	user   uuid.UUID
	source string
}

// userTurn lets one user make one call to a source at a time, so that their
// calls can't take all of the source's slots, or queue up for its rate ahead
// of everyone else.
type userTurn struct {
	held chan struct{}
	refs int
}

// SetSearchWait changes how long a person's call waits for its turn.
func (s *Service) SetSearchWait(d time.Duration) {
	s.searches.mu.Lock()
	defer s.searches.mu.Unlock()
	s.searches.wait = d
}

// SetSearchCallTimeout changes how long a source has to answer a person's
// call.
func (s *Service) SetSearchCallTimeout(d time.Duration) {
	s.searches.mu.Lock()
	defer s.searches.mu.Unlock()
	s.searches.callTimeout = d
}

// SetQueuedCallTimeout changes how long a source has to answer queued work.
func (s *Service) SetQueuedCallTimeout(d time.Duration) {
	s.searches.mu.Lock()
	defer s.searches.mu.Unlock()
	s.searches.queuedTimeout = d
}

// SetQueuedSlowAfter changes how long a queued read may take before its
// failure counts as no answer.
func (s *Service) SetQueuedSlowAfter(d time.Duration) {
	s.searches.mu.Lock()
	defer s.searches.mu.Unlock()
	s.searches.queuedSlow = d
}

func (q *searches) queuedSlowFor() time.Duration {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.queuedSlow > 0 {
		return q.queuedSlow
	}
	return queuedSlowAfter
}

func (q *searches) queuedAnswerWithin() time.Duration {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.queuedTimeout > 0 {
		return q.queuedTimeout
	}
	return queuedCallTimeout
}

func (q *searches) answerWithin() time.Duration {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.callTimeout > 0 {
		return q.callTimeout
	}
	return searchCallTimeout
}

func (q *searches) enter(k userSource) (*userTurn, time.Duration) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.users == nil {
		q.users = map[userSource]*userTurn{}
	}
	t := q.users[k]
	if t == nil {
		t = &userTurn{held: make(chan struct{}, 1)}
		q.users[k] = t
	}
	t.refs++
	if q.wait > 0 {
		return t, q.wait
	}
	return t, DefaultSearchWait
}

func (q *searches) leave(k userSource, t *userTurn) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if t.refs--; t.refs == 0 {
		delete(q.users, k)
	}
}

// inTurn runs f when v's call to the source has its turn: after v's earlier
// call to it, and with one of the source's slots. f calls pace before each
// request to the source, which keeps the source's rate. Neither wait is
// longer than the search wait; after it the answer is ErrSourceBusy.
func (s *Service) inTurn(ctx context.Context, v Viewer, sourceID string, f func(ctx context.Context, pace func() error) error) error {
	k := userSource{v.UserID, sourceID}
	t, wait := s.searches.enter(k)
	defer s.searches.leave(k, t)
	busy := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return ErrSourceBusy
	}
	slot, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	select {
	case t.held <- struct{}{}:
		defer func() { <-t.held }()
	case <-slot.Done():
		return busy()
	}
	key := s.limits.For("source:" + sourceID)
	if key.Acquire(slot, limits.Person) != nil {
		return busy()
	}
	defer key.Release()
	// The first request shares the wait for the slot; a later one has a
	// wait of its own, however long the source took to answer before it.
	next := slot
	return f(ctx, func() error {
		pctx := next
		if pctx == nil {
			var cancel context.CancelFunc
			pctx, cancel = context.WithTimeout(ctx, wait)
			defer cancel()
		}
		next = nil
		if key.Wait(pctx, limits.Person) != nil {
			if err := busy(); !errors.Is(err, ErrSourceBusy) {
				return err
			}
			return &BusyError{After: key.Delay()}
		}
		return nil
	})
}

// searchable reports whether v may search the source and read its series: a
// source they may use that is turned on and can search. Where the instance
// hides unrated works, only sources rated safe, as what a source returns
// carries no rating.
func (v Viewer) searchable(src plugins.Source) bool {
	return v.plugins().Visible(src) && (!v.HideUnknown || src.ContentRating == "safe") &&
		slices.Contains(src.Capabilities, "search")
}

// SearchableSources lists the sources v may search.
func (s *Service) SearchableSources(ctx context.Context, v Viewer) ([]plugins.Source, error) {
	all, err := s.host.Sources(ctx, v.plugins(), false)
	if err != nil {
		return nil, err
	}
	out := make([]plugins.Source, 0, len(all))
	for _, src := range all {
		if v.searchable(src) {
			out = append(out, src)
		}
	}
	return out, nil
}

// searchSource answers plugins.ErrNotFound unless v may search the source.
// It is checked before waiting for a turn, so a source v may not search never
// answers that it is busy.
func (s *Service) searchSource(ctx context.Context, v Viewer, sourceID string) error {
	src, err := s.host.Source(ctx, sourceID, v.plugins())
	if err != nil {
		return err
	}
	if !v.searchable(src) {
		return plugins.ErrNotFound
	}
	return nil
}

// WorkMark says that a series on a source is already a work here.
type WorkMark struct {
	WorkID    uuid.UUID
	InLibrary bool
}

// FoundPage is a page of a source's search results, marked by series key.
type FoundPage struct {
	plugins.Page
	Marks map[string]WorkMark
}

// FoundSeries is one series of a source with its chapters.
type FoundSeries struct {
	Series   *sourcev1.Series
	Chapters []*sourcev1.Chapter
	Mark     *WorkMark
}

// FindOnSource searches one source v may search.
func (s *Service) FindOnSource(ctx context.Context, v Viewer, sourceID, query string, page uint32) (FoundPage, error) {
	if err := s.searchSource(ctx, v, sourceID); err != nil {
		return FoundPage{}, err
	}
	var found plugins.Page
	err := s.inTurn(ctx, v, sourceID, func(ctx context.Context, pace func() error) error {
		if err := pace(); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(ctx, s.searches.answerWithin())
		defer cancel()
		var err error
		found, err = s.host.Search(ctx, v.plugins(), sourceID, query, page, nil)
		return err
	})
	if err != nil {
		return FoundPage{}, err
	}
	s.searchWorked(sourceID)
	out := FoundPage{Page: plugins.Page{HasNextPage: found.HasNextPage}}
	var keys []string
	for _, se := range found.Series {
		if len(out.Series) == maxResults {
			break
		}
		// A series without a key, or with one too long to ask for, can't be
		// read or added; one with a NUL can't be stored. A key listed twice
		// is one series.
		k := se.GetKey()
		if k == "" || utf8.RuneCountInString(k) > maxSearchKey || strings.ContainsRune(k, 0) || slices.Contains(keys, k) {
			continue
		}
		out.Series = append(out.Series, storable(se))
		keys = append(keys, se.GetKey())
	}
	out.Marks, err = s.marks(ctx, v, sourceID, keys)
	return out, err
}

// ReadOnSource reads one series, with its chapters, of a source v may search.
func (s *Service) ReadOnSource(ctx context.Context, v Viewer, sourceID, key string) (FoundSeries, error) {
	if err := s.searchSource(ctx, v, sourceID); err != nil {
		return FoundSeries{}, err
	}
	var (
		se  *sourcev1.Series
		chs []*sourcev1.Chapter
	)
	err := s.inTurn(ctx, v, sourceID, func(ctx context.Context, pace func() error) error {
		call := func(f func(ctx context.Context) error) error {
			if err := pace(); err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(ctx, s.searches.answerWithin())
			defer cancel()
			return f(ctx)
		}
		if err := call(func(ctx context.Context) (err error) {
			se, err = s.host.Series(ctx, v.plugins(), sourceID, key)
			return err
		}); err != nil {
			return err
		}
		return call(func(ctx context.Context) (err error) {
			chs, err = s.host.Chapters(ctx, v.plugins(), sourceID, key)
			return err
		})
	})
	if err != nil {
		return FoundSeries{}, err
	}
	// The key asked for is the one the series is read and added by.
	out := FoundSeries{Series: storable(se)}
	out.Series.Key = key
	chs = chs[:min(len(chs), maxChapters)]
	out.Chapters = make([]*sourcev1.Chapter, len(chs))
	for i, c := range chs {
		out.Chapters[i] = cutChapter(c)
	}
	marks, err := s.marks(ctx, v, sourceID, []string{key})
	if err != nil {
		return FoundSeries{}, err
	}
	if m, ok := marks[key]; ok {
		out.Mark = &m
	}
	return out, nil
}

// cutChapter is what a source said about a chapter, cut like a series.
func cutChapter(c *sourcev1.Chapter) *sourcev1.Chapter {
	clean := func(s string) string { return strings.ReplaceAll(s, "\x00", "") }
	text := func(s string, n int) string { return cut(strings.TrimSpace(clean(s)), n) }
	return &sourcev1.Chapter{
		Key: c.GetKey(), Name: text(c.GetName(), maxTitle), Number: c.Number, Volume: text(c.GetVolume(), maxName),
		Scanlator: text(c.GetScanlator(), maxName), Lang: text(c.GetLang(), maxName), UploadedAt: c.GetUploadedAt(),
		Url: clean(c.GetUrl()),
	}
}

// marks says which of a source's series are works here that v may see: in
// their library, or else one they may add from it. A work v may not see
// leaves no mark, as if it didn't exist.
func (s *Service) marks(ctx context.Context, v Viewer, sourceID string, keys []string) (map[string]WorkMark, error) {
	out := map[string]WorkMark{}
	if len(keys) == 0 {
		return out, nil
	}
	rows, err := s.st.WorksOfSeriesKeys(ctx, db.WorksOfSeriesKeysParams{UserID: v.UserID, SourceID: sourceID, Keys: keys})
	if err != nil {
		return nil, err
	}
	ids := make([]uuid.UUID, len(rows))
	for i, r := range rows {
		ids[i] = r.Work.ID
	}
	attached, err := s.attachedSources(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if _, ok := out[r.Key]; ok {
			continue // the query's first visible work of a series wins
		}
		// As Get decides what v may see.
		wv := v
		if r.InLibrary && v.HideUnknown {
			wv = v.InOwnLibrary(attached[r.Work.ID])
		}
		if wv.Visible(r.Work, attached[r.Work.ID]) && (r.InLibrary || wv.InstanceAllows(r.Work.ContentRating)) {
			out[r.Key] = WorkMark{WorkID: r.Work.ID, InLibrary: r.InLibrary}
		}
	}
	return out, nil
}
