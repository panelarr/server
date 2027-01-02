// SPDX-License-Identifier: GPL-3.0-or-later

package library

import (
	"context"
	"errors"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	metav1 "github.com/panelarr/meta/gen/panelarr/meta/v1"
	sourcev1 "github.com/panelarr/source-api/gen/panelarr/source/v1"

	"github.com/panelarr/server/internal/meta"
	"github.com/panelarr/server/internal/plugins"
	"github.com/panelarr/server/internal/store/db"
	"github.com/panelarr/server/internal/textmatch"
)

// workSeries returns a series of a work that v may see, or ErrNotFound.
func (s *Service) workSeries(ctx context.Context, v Viewer, workID, seriesID uuid.UUID) (db.SourceSeries, error) {
	if _, err := s.Get(ctx, v, workID); err != nil {
		return db.SourceSeries{}, err
	}
	se, err := s.st.GetSourceSeries(ctx, seriesID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && se.WorkID != workID) {
		return db.SourceSeries{}, ErrNotFound
	}
	if err != nil {
		return db.SourceSeries{}, err
	}
	v, err = s.ForWork(ctx, v, workID)
	if err != nil {
		return db.SourceSeries{}, err
	}
	if _, err := s.host.Source(ctx, se.SourceID, v.plugins()); err != nil {
		return db.SourceSeries{}, ErrNotFound
	}
	return se, nil
}

// Attach makes a candidate (or a rejected series) the work's series on its
// source; the one attached before becomes a candidate.
func (s *Service) Attach(ctx context.Context, v Viewer, workID, seriesID uuid.UUID) (db.SourceSeries, error) {
	se, err := s.workSeries(ctx, v, workID, seriesID)
	if err != nil {
		return db.SourceSeries{}, err
	}
	var out db.SourceSeries
	err = s.st.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		// The work's lock first, as every writer of its series takes it.
		if err := q.LockWork(ctx, workID); err != nil {
			return err
		}
		if err := q.DemoteAttached(ctx, db.DemoteAttachedParams{WorkID: workID, SourceID: se.SourceID}); err != nil {
			return err
		}
		out, err = q.SetSourceSeriesState(ctx, db.SetSourceSeriesStateParams{ID: se.ID, State: StateAttached, Origin: OriginManual})
		if err != nil {
			return err
		}
		return q.UpsertWorkSourceMatch(ctx, db.UpsertWorkSourceMatchParams{
			WorkID: workID, SourceID: se.SourceID, Status: MatchMatched, Message: "attached by hand", Queries: []string{},
		})
	})
	if err != nil {
		return db.SourceSeries{}, err
	}
	s.log.InfoContext(ctx, "series attached", "component", "audit", "actor", v.UserID, "work", workID, "series", seriesID)
	s.hooks.SeriesAttached(ctx, out, false)
	s.hooks.WorkChanged(ctx, workID)
	s.notify(workID)
	return out, nil
}

// Detach rejects a series for the work: matching won't attach it again.
func (s *Service) Detach(ctx context.Context, v Viewer, workID, seriesID uuid.UUID) (db.SourceSeries, error) {
	if _, err := s.workSeries(ctx, v, workID, seriesID); err != nil {
		return db.SourceSeries{}, err
	}
	var out db.SourceSeries
	err := s.st.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		// Under the work's lock and in one piece: with a join in between, the
		// series would be rejected and the work still count as matched.
		if err := q.LockWork(ctx, workID); err != nil {
			return err
		}
		now, err := q.GetSourceSeries(ctx, seriesID)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && now.WorkID != workID) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		out, err = q.SetSourceSeriesState(ctx, db.SetSourceSeriesStateParams{ID: now.ID, State: StateRejected, Origin: now.Origin})
		if err != nil || now.State != StateAttached {
			return err
		}
		return q.UpsertWorkSourceMatch(ctx, db.UpsertWorkSourceMatchParams{
			WorkID: workID, SourceID: now.SourceID, Status: MatchCandidates, Message: "detached by hand", Queries: []string{},
		})
	})
	if err != nil {
		return db.SourceSeries{}, err
	}
	s.log.InfoContext(ctx, "series detached", "component", "audit", "actor", v.UserID, "work", workID, "series", seriesID)
	s.hooks.WorkChanged(ctx, workID)
	s.notify(workID)
	return out, nil
}

// SetPriority sets a series' priority for choosing chapter variants.
func (s *Service) SetPriority(ctx context.Context, v Viewer, workID, seriesID uuid.UUID, priority int32) (db.SourceSeries, error) {
	if _, err := s.workSeries(ctx, v, workID, seriesID); err != nil {
		return db.SourceSeries{}, err
	}
	n, err := s.st.SetSourcePriority(ctx, db.SetSourcePriorityParams{ID: seriesID, WorkID: workID, Priority: priority})
	if err != nil {
		return db.SourceSeries{}, err
	}
	// The series was on the work a moment ago: a join moved it meanwhile, and
	// the request has to run again.
	if n == 0 {
		return db.SourceSeries{}, ErrNotFound
	}
	s.hooks.WorkChanged(ctx, workID)
	s.notify(workID)
	return s.st.GetSourceSeries(ctx, seriesID)
}

// AttachRef attaches a series given by source and key (e.g. picked while
// browsing).
func (s *Service) AttachRef(ctx context.Context, v Viewer, workID uuid.UUID, ref SourceRef, origin string) (db.SourceSeries, error) {
	if _, err := s.Get(ctx, v, workID); err != nil {
		return db.SourceSeries{}, err
	}
	se, err := s.PersonSeries(ctx, v, ref)
	if err != nil {
		return db.SourceSeries{}, err
	}
	return s.attachSeries(ctx, v, workID, ref.SourceID, se, origin, Evidence{MatchedTitle: se.GetTitle(), TitleScore: 1})
}

// AttachURL attaches the series a pasted URL points to. When the plugin
// only guessed it (best effort, e.g. the only result of searching the site
// for the URL), the evidence says so and scores the guess by how well its
// titles match the work's instead of claiming a certain match.
func (s *Service) AttachURL(ctx context.Context, v Viewer, workID uuid.UUID, rawURL string) (db.SourceSeries, error) {
	w, err := s.Get(ctx, v, workID)
	if err != nil {
		return db.SourceSeries{}, err
	}
	r, err := s.host.ResolveURL(ctx, v.plugins(), rawURL)
	if err != nil {
		return db.SourceSeries{}, err
	}
	ev := Evidence{MatchedTitle: r.Series.GetTitle(), TitleScore: 1}
	if r.BestEffort {
		// Against all of the work's titles when the catalogue answers (a
		// site may use the original-language one), else its main title.
		titles := []string{w.Title}
		if n, err := s.namesOf(ctx, w.Work, "", v); err == nil {
			titles = n.titles
		}
		names := append([]string{r.Series.GetTitle()}, r.Series.GetAltTitles()...)
		score, matched, entryTitle := textmatch.Best(names, titles)
		if entryTitle == "" {
			matched, entryTitle = r.Series.GetTitle(), w.Title
		}
		ev = Evidence{EntryTitle: entryTitle, MatchedTitle: matched, Query: rawURL, TitleScore: round(score), BestEffort: true}
		s.log.InfoContext(ctx, "url resolved by best effort", "work", workID, "source", r.Source.ID, "title_score", ev.TitleScore)
	}
	return s.attachSeries(ctx, v, workID, r.Source.ID, r.Series, OriginURL, ev)
}

// attachSeries makes se the work's attached series on the source; ev says
// why, and its title score is the series' score.
func (s *Service) attachSeries(ctx context.Context, v Viewer, workID uuid.UUID, sourceID string, se *sourcev1.Series, origin string, ev Evidence) (db.SourceSeries, error) {
	var out db.SourceSeries
	err := s.st.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		// The work's lock first, as every writer of its series and
		// chapters takes it: without it, a chapter check of the work
		// running meanwhile could deadlock with this.
		if err := q.LockWork(ctx, workID); err != nil {
			return err
		}
		if err := q.DemoteAttached(ctx, db.DemoteAttachedParams{WorkID: workID, SourceID: sourceID}); err != nil {
			return err
		}
		row, err := q.UpsertSourceSeries(ctx, db.UpsertSourceSeriesParams{
			WorkID: workID, SourceID: sourceID, Key: se.GetKey(), Title: se.GetTitle(), Url: se.GetUrl(), CoverRef: se.GetCoverUrl(),
			State: StateAttached, Origin: origin, Score: float32(ev.TitleScore), Evidence: ev.json(),
		})
		if err != nil {
			return err
		}
		if out, err = q.SetSourceSeriesState(ctx, db.SetSourceSeriesStateParams{ID: row.ID, State: StateAttached, Origin: origin}); err != nil {
			return err
		}
		return q.UpsertWorkSourceMatch(ctx, db.UpsertWorkSourceMatchParams{
			WorkID: workID, SourceID: sourceID, Status: MatchMatched, Message: "attached by hand", Queries: []string{},
		})
	})
	if err != nil {
		return db.SourceSeries{}, err
	}
	s.log.InfoContext(ctx, "series attached", "component", "audit", "actor", v.UserID, "work", workID, "source", sourceID)
	s.hooks.SeriesAttached(ctx, out, false)
	s.hooks.WorkChanged(ctx, workID)
	s.notify(workID)
	return out, nil
}

// EntryCandidate is a catalogue entry that may be a source's series.
type EntryCandidate struct {
	Entry        *metav1.EntrySummary
	Score        float64
	MatchedTitle string
	AuthorsMatch *bool
	// Full is the whole entry, when it was read (for the first hits).
	Full *metav1.Entry
}

// FromSource is the outcome of adding a series found on a source.
type FromSource struct {
	// Added is set when the series' catalogue entry was clear: the work is
	// in the library with the series attached.
	Added *Added
	// Candidates otherwise: the caller picks one and adds it with the
	// series attached.
	Candidates []EntryCandidate
}

// AddFromSource finds the catalogue entry of a series seen on a source and,
// when it is clear (the exact title and a shared author, one such entry),
// adds that work with the series attached. When it isn't clear, or the
// catalogue doesn't answer, withoutEntry adds the series as a work without an
// entry (see addUnmatched) instead of offering entries.
func (s *Service) AddFromSource(ctx context.Context, v Viewer, ref SourceRef, withoutEntry bool) (FromSource, error) {
	// Read once: what is added below doesn't ask the source again.
	se, err := s.PersonSeries(ctx, v, ref)
	if err != nil {
		return FromSource{}, err
	}
	names := append([]string{se.GetTitle()}, se.GetAltTitles()...)
	people := append(slices.Clone(se.GetAuthors()), se.GetArtists()...)
	if withoutEntry {
		return s.addWithoutEntry(ctx, v, ref, se, names, people)
	}
	m, err := s.MatchEntry(ctx, v, names, people)
	if err != nil {
		return FromSource{}, err
	}
	if m.Strong != nil {
		added, err := s.addRead(ctx, v, m.Strong.Entry.GetId(), ref.SourceID, se)
		if err != nil {
			return FromSource{}, err
		}
		return FromSource{Added: &added}, nil
	}
	return FromSource{Candidates: m.Candidates}, nil
}

// CandidateOf is an entry as a candidate for a series known by names and
// people.
func CandidateOf(e *metav1.Entry, names, people []string) EntryCandidate {
	c := EntryCandidate{Full: e, Entry: &metav1.EntrySummary{
		Id: e.GetId(), Title: e.GetTitle(), Type: e.GetType(), Status: e.GetStatus(), ContentRating: e.GetContentRating(),
		OriginalLanguage: e.GetOriginalLanguage(), Year: e.GetDates().GetStart().GetYear(), Cover: meta.CoverOf(e.GetImages()),
	}}
	c.Score, _, c.MatchedTitle = textmatch.Best(names, entryTitles(e, ""))
	c.Score = round(c.Score)
	if ep, ps := textmatch.RealNames(entryPeople(e)), textmatch.RealNames(people); len(ep) > 0 && len(ps) > 0 {
		m := textmatch.PeopleOverlap(ep, ps)
		c.AuthorsMatch = &m
	}
	return c
}

// EntryMatch is what the catalogue has for a series.
type EntryMatch struct {
	// Strong is the one entry with the exact title and a shared author,
	// when there is exactly one such entry.
	Strong *EntryCandidate
	// Candidates are the entries whose titles are close enough, best
	// first, at most five.
	Candidates []EntryCandidate
	// Exact are all entries found that have one of the names as a title,
	// whoever their people are. One without Full was too far down to be
	// read.
	Exact []EntryCandidate
	// Missed is why an entry's details couldn't be read, if that happened:
	// Strong and Exact may then lack an entry.
	Missed error
}

// maxSearchBytes is the longest text the metadata service searches for.
const maxSearchBytes = 500

// searchText cuts a title to what the catalogue can be searched for, at a
// whole character. Titles are compared in full.
func searchText(s string) string {
	if len(s) <= maxSearchBytes {
		return s
	}
	end := maxSearchBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}

// searchFor searches the catalogue as v, and finds the works of their library
// that the instance's limit keeps out of it too: they stay theirs, so a series
// of one can still be added to it.
func (s *Service) searchFor(ctx context.Context, v Viewer, q meta.Query) ([]*metav1.SearchHit, error) {
	res, err := s.meta.Search(ctx, q, v.meta())
	if err != nil || v.System || (v.MaxRating == "" && !v.HideUnknown) {
		return res.GetHits(), err
	}
	all := v.meta()
	all.System = true
	past, err := s.meta.Search(ctx, q, all)
	if err != nil {
		return nil, err
	}
	hits := res.GetHits()
	found := map[string]bool{}
	for _, h := range hits {
		found[h.GetEntry().GetId()] = true
	}
	var ids []string
	for _, h := range past.GetHits() {
		if !found[h.GetEntry().GetId()] && v.InOwnLibrary(nil).AllowsRating(meta.RatingName(h.GetEntry().GetContentRating())) {
			ids = append(ids, h.GetEntry().GetId())
		}
	}
	if len(ids) == 0 {
		return hits, nil
	}
	have, err := s.st.LibraryEntriesOf(ctx, db.LibraryEntriesOfParams{UserID: v.UserID, EntryIds: ids})
	if err != nil {
		return nil, err
	}
	for _, h := range past.GetHits() {
		if slices.Contains(have, h.GetEntry().GetId()) && slices.Contains(ids, h.GetEntry().GetId()) {
			hits = append(hits, h)
		}
	}
	return hits, nil
}

// MatchEntry searches the catalogue, as v, for a series known by names
// (its title first, then alternatives; the first three are searched) and
// people (its authors and artists). Nothing is guessed: Strong is set only
// for a single entry with the exact title and a shared author.
func (s *Service) MatchEntry(ctx context.Context, v Viewer, names, people []string) (EntryMatch, error) {
	people = textmatch.RealNames(people)
	seen := map[string]*EntryCandidate{}
	var order []string
	wanted := map[string]bool{}
	for _, n := range names {
		if k := textmatch.Normalize(n); k != "" {
			wanted[k] = true
		}
	}
	exact := map[string]string{} // the title found, by entry
	out := EntryMatch{}
	for i, q := range names {
		if i >= 3 {
			break
		}
		if strings.TrimSpace(q) == "" {
			continue
		}
		hits, err := s.searchFor(ctx, v, meta.Query{Text: searchText(q), PageSize: 10})
		if err != nil {
			return EntryMatch{}, err
		}
		for _, h := range hits {
			id := h.GetEntry().GetId()
			if h.GetMatchedField() != "person" && wanted[textmatch.Normalize(h.GetMatched())] {
				exact[id] = h.GetMatched()
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = &EntryCandidate{Entry: h.GetEntry()}
			order = append(order, id)
		}
	}
	var cands []*EntryCandidate
	for i, id := range order {
		c := seen[id]
		titles := []string{c.Entry.GetTitle()}
		// Full titles and people for the first few; no more once one was too
		// slow, or a person would wait for each in turn.
		if i < 5 && !errors.Is(out.Missed, meta.ErrSlow) {
			if e, err := s.meta.GetEntry(ctx, id, "", v.meta()); err == nil {
				c.Full = e
				titles = entryTitles(e, "")
				if ep := textmatch.RealNames(entryPeople(e)); len(ep) > 0 && len(people) > 0 {
					m := textmatch.PeopleOverlap(ep, people)
					c.AuthorsMatch = &m
				}
			} else if !errors.Is(err, meta.ErrNotFound) {
				out.Missed = err
			}
		}
		c.Score, _, c.MatchedTitle = textmatch.Best(names, titles)
		c.Score = round(c.Score)
		if c.Score >= DefaultMatchSettings.CandidateScore {
			cands = append(cands, c)
		}
		if t, ok := exact[id]; c.Score >= 1 || ok {
			x := *c
			if x.Score < 1 {
				x.Score, x.MatchedTitle = 1, t
			}
			out.Exact = append(out.Exact, x)
		}
	}
	slices.SortStableFunc(cands, func(a, b *EntryCandidate) int {
		switch {
		case a.Score > b.Score:
			return -1
		case a.Score < b.Score:
			return 1
		}
		return 0
	})
	var strong []*EntryCandidate
	for _, c := range cands {
		if c.Score >= 1 && c.AuthorsMatch != nil && *c.AuthorsMatch {
			strong = append(strong, c)
		}
	}
	if len(strong) == 1 {
		out.Strong = strong[0]
	}
	for i, c := range cands {
		if i >= 5 {
			break
		}
		out.Candidates = append(out.Candidates, *c)
	}
	return out, nil
}

// SourceSearch is a search of one source for a work, with the series the
// work already knows on it, by key.
type SourceSearch struct {
	plugins.Page
	Known map[string]db.SourceSeries
}

// SearchSource searches one source v may use for the work, to fix its
// match by hand. ErrNotFound when v can't see the work or use the source.
func (s *Service) SearchSource(ctx context.Context, v Viewer, workID uuid.UUID, sourceID, query string, page uint32, filters []*sourcev1.FilterValue) (SourceSearch, error) {
	if _, err := s.Get(ctx, v, workID); err != nil {
		return SourceSearch{}, err
	}
	need := "search"
	if query == "" {
		need = "filters" // a search by filters alone (see plugins.Host.Search)
	}
	var p plugins.Page
	err := s.CallSource(ctx, v.UserID, v.plugins(), sourceID, need, func(ctx context.Context) (err error) {
		p, err = s.host.Search(ctx, v.plugins(), sourceID, query, page, filters)
		return err
	})
	if err != nil {
		return SourceSearch{}, err
	}
	series, err := s.st.ListSourceSeries(ctx, workID)
	if err != nil {
		return SourceSearch{}, err
	}
	out := SourceSearch{Page: p, Known: map[string]db.SourceSeries{}}
	for _, se := range series {
		if se.SourceID == sourceID {
			out.Known[se.Key] = se
		}
	}
	return out, nil
}
