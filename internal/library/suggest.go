// SPDX-License-Identifier: GPL-3.0-or-later

package library

import (
	"context"
	"errors"
	"slices"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	metav1 "github.com/panelarr/meta/gen/panelarr/meta/v1"
	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"

	"github.com/panelarr/server/internal/meta"
	"github.com/panelarr/server/internal/store/db"
	"github.com/panelarr/server/internal/textmatch"
)

// Looking for the entries of works without one. Only the catalogue is asked,
// with what the source said when the work was added: no source is.

const (
	// suggestFailures in a row end a run: the catalogue is down.
	suggestFailures = 3
	// maxPauseDays is the longest pause before the catalogue is asked about
	// a work again.
	maxPauseDays = 30
	// titleHits is how many entries are looked at to see whether another one
	// has the title too.
	titleHits = 50
)

// SuggestResult counts what a run did.
type SuggestResult struct {
	Asked, Suggested, Matched int
}

// SuggestEntries asks the catalogue about up to limit works without an entry
// that somebody follows, least recently asked first. A clear entry is taken in
// place; others are suggested. It never joins works.
func (s *Service) SuggestEntries(ctx context.Context, limit int) (SuggestResult, error) {
	var out SuggestResult
	works, err := s.st.UnmatchedToAsk(ctx, int32(min(max(limit, 0), 1000))) //nolint:gosec // bounded
	if err != nil {
		return out, err
	}
	failures := 0
	var last error
	for _, w := range works {
		matched, suggested, err := s.suggest(ctx, w)
		if errors.Is(err, meta.ErrNotConfigured) {
			return out, nil // nobody to ask
		}
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		if err != nil {
			s.log.WarnContext(ctx, "look for a work's entry", "work", w.ID, "err", err)
			last = err
			if err := s.askLater(ctx, w.ID); err != nil {
				return out, err
			}
			if failures++; failures >= suggestFailures {
				return out, last
			}
			continue
		}
		failures = 0
		out.Asked++
		if matched {
			out.Matched++
		}
		if suggested {
			out.Suggested++
		}
	}
	if out.Asked == 0 {
		return out, last
	}
	return out, nil
}

// askLater puts off a work the catalogue didn't answer about. That doesn't
// count as having asked.
func (s *Service) askLater(ctx context.Context, workID uuid.UUID) error {
	d, err := s.SourceDetails(ctx, workID)
	if err != nil {
		return err
	}
	return s.st.SetAsked(ctx, db.SetAskedParams{WorkID: workID, Asks: d.Asks, WaitHours: 1})
}

// pauseHours is how long to wait after the nth time without a match.
func pauseHours(n int32) int32 {
	days := int32(maxPauseDays)
	if n < 6 {
		days = min(days, int32(1)<<max(n-1, 0))
	}
	return 24 * days
}

func (s *Service) suggest(ctx context.Context, w db.Work) (matched, suggested bool, err error) {
	if err := s.st.EnsureSourceDetails(ctx, w.ID); err != nil {
		return false, false, err
	}
	d, err := s.SourceDetails(ctx, w.ID)
	if err != nil {
		return false, false, err
	}
	names := append([]string{d.Title}, d.AltTitles...)
	people := slices.Concat(d.Authors, d.Artists)
	cctx, cancel := context.WithTimeout(ctx, catalogueWait)
	defer cancel()
	m, err := s.MatchEntry(cctx, adminViewer, names, people)
	if err == nil {
		err = m.Missed
	}
	if err != nil {
		return false, false, err
	}
	rejected, err := s.rejectedFor(cctx, w.ID, m.Candidates)
	if err != nil {
		return false, false, err
	}
	clear, err := s.clearEntry(cctx, d, m)
	if err != nil {
		return false, false, err
	}
	if clear != nil && !slices.Contains(rejected, clear.GetId()) {
		if matched, err = s.matchByItself(ctx, w.ID, clear); err != nil || matched {
			return matched, false, err
		}
	}
	suggested, err = s.saveSuggestions(ctx, w.ID, d.Asks+1, m.Candidates, rejected)
	return false, suggested, err
}

// rejectedFor lists the entries a person said the work isn't, as they are
// called now: one may have been merged into another entry since.
func (s *Service) rejectedFor(ctx context.Context, workID uuid.UUID, cands []EntryCandidate) ([]string, error) {
	rows, err := s.st.ListSuggestions(ctx, workID)
	if err != nil || len(cands) == 0 {
		return nil, err
	}
	var out []string
	for _, r := range rows {
		if !r.Rejected {
			continue
		}
		out = append(out, r.EntryID)
		e, err := s.meta.GetEntry(ctx, r.EntryID, "", adminViewer.meta())
		if errors.Is(err, meta.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, e.GetId())
	}
	return out, nil
}

// clearEntry returns the entry that a work may take without asking anybody, or
// nil. It has the source's own title, but for upper and lower case and spaces,
// and a shared author, both by name, and no other entry goes by one of the
// source's titles, not even as an alternative or with other punctuation.
func (s *Service) clearEntry(ctx context.Context, d db.WorkSourceDetail, m EntryMatch) (*metav1.Entry, error) {
	if m.Strong == nil || m.Strong.Full == nil || m.Missed != nil {
		return nil, nil
	}
	e := m.Strong.Full
	if len(m.Exact) != 1 || m.Exact[0].Entry.GetId() != e.GetId() || !telling(d.Title) {
		return nil, nil
	}
	// Not EntryTitles: it keeps one of the titles that differ in punctuation.
	same := textmatch.SameTitle(e.GetTitle(), d.Title) ||
		slices.ContainsFunc(e.GetTitles(), func(t *metadatav1.Title) bool { return textmatch.SameTitle(t.GetText(), d.Title) })
	if !same {
		return nil, nil
	}
	title := textmatch.Normalize(d.Title)
	// A book of the same name by the same author isn't what the source has.
	switch meta.TypeName(e.GetType()) {
	case "novel", "light_novel", "web_novel", "visual_novel", "fanfic", "artbook", "guidebook", "magazine":
		return nil, nil
	}
	hits, err := s.searchFor(ctx, adminViewer, meta.Query{Text: searchText(d.Title), PageSize: titleHits})
	if err != nil {
		return nil, err
	}
	if len(hits) >= titleHits {
		return nil, nil // too common to have seen them all
	}
	for _, h := range hits {
		if h.GetEntry().GetId() == e.GetId() {
			continue
		}
		if textmatch.Normalize(h.GetEntry().GetTitle()) == title || h.GetMatchedField() != "person" && textmatch.Normalize(h.GetMatched()) == title {
			return nil, nil
		}
	}
	return e, nil
}

// telling reports whether a title is more than a number or a letter or two,
// which many works go by.
func telling(title string) bool {
	n := textmatch.Normalize(title)
	letters := 0
	for _, r := range n {
		if unicode.IsLetter(r) {
			letters++
		}
	}
	return letters > 1 && utf8.RuneCountInString(n) > 2
}

// matchByItself lets a work take an entry in place, unless anything is for a
// person to decide: another work has the entry, somebody would lose sight of
// the work, the entry was rejected or something waits already.
func (s *Service) matchByItself(ctx context.Context, workID uuid.UUID, e *metav1.Entry) (bool, error) {
	hide, highest := s.meta.HideUnknown(ctx), s.meta.MaxRating(ctx)
	rating := meta.RatingName(e.GetContentRating())
	if !(Viewer{HideUnknown: hide, MaxRating: highest}).InstanceAllows(rating) {
		return false, nil
	}
	done := false
	err := s.st.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		w, err := q.LockWorkRow(ctx, workID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil || !Unmatched(w) {
			return err
		}
		if _, err := q.WorkOfEntry(ctx, e.GetId()); !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if open, err := openRequest(ctx, q, workID); err != nil || open.any() {
			return err
		}
		known, err := q.ListSuggestions(ctx, workID)
		if err != nil || slices.ContainsFunc(known, func(k db.WorkEntrySuggestion) bool { return k.Rejected && k.EntryID == e.GetId() }) {
			return err
		}
		if hides, err := hidesFrom(ctx, q, w, rating, hide); err != nil || hides {
			return err
		}
		series, err := q.AttachedSourceSeries(ctx, workID)
		if err != nil {
			return err
		}
		if err := s.takeEntry(ctx, q, w, e, uuid.Nil, series); err != nil {
			return err
		}
		done = true
		return nil
	})
	if isUniqueViolation(err) {
		return false, nil // somebody added the entry just now
	}
	if err != nil || !done {
		return false, err
	}
	s.log.InfoContext(ctx, "work matched to an entry by itself", "component", "audit", "work", workID, "entry", e.GetId())
	s.entryChanged(ctx, true, uuid.Nil, workID)
	return true, nil
}

// saveSuggestions replaces what is suggested for a work and says when to ask
// next. It reports whether there is something new to look at.
func (s *Service) saveSuggestions(ctx context.Context, workID uuid.UUID, asks int32, cands []EntryCandidate, rejected []string) (bool, error) {
	added, changed := false, false
	err := s.st.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		added, changed = false, false
		w, err := q.LockWorkRow(ctx, workID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil || !Unmatched(w) {
			return err
		}
		known, err := q.ListSuggestions(ctx, workID)
		if err != nil {
			return err
		}
		had := map[string]bool{}
		for _, k := range known {
			if k.Rejected {
				rejected = append(rejected, k.EntryID)
			} else {
				had[k.EntryID] = true
			}
		}
		keep := []string{}
		for _, c := range cands {
			id := c.Entry.GetId()
			if slices.Contains(rejected, id) {
				continue
			}
			// Neither what an admin keeps apart from the entry's work.
			if other, err := q.WorkOfEntry(ctx, id); err == nil {
				if apart, err := q.KeptApart(ctx, db.KeptApartParams{A: workID, B: other.ID}); err != nil {
					return err
				} else if apart {
					continue
				}
			} else if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			p := db.PutSuggestionParams{
				WorkID: workID, EntryID: id, Entry: summaryJSON(c.Entry), ContentRating: meta.RatingName(c.Entry.GetContentRating()),
				Score: float32(c.Score), MatchedTitle: c.MatchedTitle,
			}
			if c.AuthorsMatch != nil {
				p.AuthorsMatch = pgtype.Bool{Bool: *c.AuthorsMatch, Valid: true}
			}
			if err := q.PutSuggestion(ctx, p); err != nil {
				return err
			}
			keep = append(keep, id)
			added = added || !had[id]
		}
		changed = added || len(keep) != len(had)
		if err := q.DropSuggestions(ctx, db.DropSuggestionsParams{WorkID: workID, Keep: keep}); err != nil {
			return err
		}
		return q.SetAsked(ctx, db.SetAskedParams{WorkID: workID, Asks: asks, WaitHours: pauseHours(asks)})
	})
	if err != nil {
		return false, err
	}
	if changed {
		s.entryChanged(ctx, false, uuid.Nil, workID)
	}
	return added, nil
}
