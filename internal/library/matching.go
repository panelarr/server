// SPDX-License-Identifier: GPL-3.0-or-later

package library

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	metav1 "github.com/panelarr/meta/gen/panelarr/meta/v1"
	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"
	sourcev1 "github.com/panelarr/source-api/gen/panelarr/source/v1"
	"github.com/panelarr/source-api/sdk/plugin"

	"github.com/panelarr/server/internal/limits"
	"github.com/panelarr/server/internal/plugins"
	"github.com/panelarr/server/internal/queue"
	"github.com/panelarr/server/internal/store/db"
	"github.com/panelarr/server/internal/textmatch"
)

// Task kinds.
const (
	KindMatchWork   = "match.work"
	KindMatchSource = "match.source"
)

// Priorities of matching. A work a person added goes ahead of downloads
// (priority 0); works added in bulk, by an import, wait behind them, so
// that a thousand adds don't hold up anyone's own actions. The source
// searches and the chapter check after a match keep to the same side.
const (
	matchPriority     = 10
	bulkMatchPriority = -6
)

// Series states and origins.
const (
	StateAttached  = "attached"
	StateCandidate = "candidate"
	StateRejected  = "rejected"

	OriginAuto   = "auto"
	OriginManual = "manual"
	OriginURL    = "url"
	// OriginImport: attached by an import of another app's library.
	OriginImport = "import"
)

// Match statuses per work and source.
const (
	MatchPending    = "pending"
	MatchMatched    = "matched"
	MatchCandidates = "candidates"
	MatchNone       = "no_match"
	MatchFailed     = "failed"
)

// MatchSettings tune matching. They are an instance setting ("matching"),
// with these defaults.
type MatchSettings struct {
	// MaxQueries caps the searches per source (main title, then
	// alternatives).
	MaxQueries int `json:"max_queries"`
	// CandidateScore is the title similarity a result needs to count as a
	// candidate.
	CandidateScore float64 `json:"candidate_score"`
	// MaxCandidates kept per source.
	MaxCandidates int `json:"max_candidates"`
	// Details is how many top results get their full details (people,
	// chapter count) fetched.
	Details int `json:"details"`
}

// DefaultMatchSettings are used unless the instance setting says otherwise.
var DefaultMatchSettings = MatchSettings{MaxQueries: 5, CandidateScore: 0.6, MaxCandidates: 5, Details: 3}

const settingMatching = "matching"

func (s *Service) matchSettings(ctx context.Context) MatchSettings {
	m := DefaultMatchSettings
	raw, err := s.st.GetSetting(ctx, settingMatching)
	if err == nil {
		_ = json.Unmarshal(raw, &m)
	} else if !errors.Is(err, pgx.ErrNoRows) && ctx.Err() == nil {
		s.log.WarnContext(ctx, "read setting", "key", settingMatching, "err", err)
	}
	return m
}

type matchWorkPayload struct {
	WorkID uuid.UUID `json:"work_id"`
	// Force searches sources that have an attached series too.
	Force bool `json:"force,omitempty"`
}

type matchSourcePayload struct {
	WorkID   uuid.UUID `json:"work_id"`
	SourceID string    `json:"source_id"`
	// Retry names the run that asks again where matching failed (retry.go):
	// the time it began.
	Retry string `json:"retry,omitempty"`
}

// Rematch queues matching of a work against every usable source.
func (s *Service) Rematch(ctx context.Context, workID, by uuid.UUID, force bool) (db.Task, error) {
	return s.rematch(ctx, workID, by, force, matchPriority)
}

func (s *Service) rematch(ctx context.Context, workID, by uuid.UUID, force bool, priority int32) (db.Task, error) {
	if _, err := s.st.GetWork(ctx, workID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return db.Task{}, ErrNotFound
		}
		return db.Task{}, err
	}
	t, _, err := s.queue.Enqueue(ctx, queue.NewTask{
		Kind: KindMatchWork, Payload: matchWorkPayload{WorkID: workID, Force: force},
		DedupeKey: "match:" + workID.String(), CreatedBy: by, Priority: priority,
		// A running one has read the sources, and whether to force, already.
		Again: true,
	})
	return t, err
}

// current is the work an ID stands for: another one when it was joined.
func (s *Service) current(ctx context.Context, id uuid.UUID) (uuid.UUID, error) {
	into, err := s.st.ResolveWork(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return id, nil
	}
	return into, err
}

// handleMatchWork fans a work's matching out into one task per source, so
// each source's limits apply.
func (s *Service) handleMatchWork(ctx context.Context, t *queue.Task) (any, error) {
	var p matchWorkPayload
	if err := t.Decode(&p); err != nil {
		return nil, queue.Permanent(err)
	}
	id, err := s.current(ctx, p.WorkID)
	if err != nil {
		return nil, err
	}
	p.WorkID = id
	srcs, err := s.host.Sources(ctx, adminViewer.plugins(), false)
	if err != nil {
		return nil, err
	}
	attached, err := s.attachedSources(ctx, []uuid.UUID{p.WorkID})
	if err != nil {
		return nil, err
	}
	queued := 0
	for _, src := range srcs {
		if !slices.Contains(src.Capabilities, "search") {
			continue
		}
		if !p.Force && slices.Contains(attached[p.WorkID], src.ID) {
			continue
		}
		if err := s.st.UpsertWorkSourceMatch(ctx, db.UpsertWorkSourceMatchParams{
			WorkID: p.WorkID, SourceID: src.ID, Status: MatchPending, Queries: []string{},
		}); err != nil {
			return nil, err
		}
		var by uuid.UUID
		if t.CreatedBy.Valid {
			by = t.CreatedBy.UUID
		}
		if _, _, err := s.queue.Enqueue(ctx, queue.NewTask{
			Kind: KindMatchSource, Payload: matchSourcePayload{WorkID: p.WorkID, SourceID: src.ID},
			DedupeKey: matchSourceKey(p.WorkID, src.ID), LimitKey: "source:" + src.ID, CreatedBy: by, Priority: s.priorityNow(ctx, t),
			// A running one may have recorded its answer already, and the
			// work now waits for another.
			Again: true,
		}); err != nil {
			return nil, err
		}
		queued++
	}
	s.notify(ctx, p.WorkID)
	return map[string]int{"sources": queued}, nil
}

// entryTitles lists an entry's titles to search with: the main title, then
// titles in the source's language, then romanized ones, then English, then
// the rest; normalized duplicates dropped.
func entryTitles(e *metav1.Entry, sourceLang string) []string {
	type cand struct {
		text string
		rank int
	}
	lang := strings.ToLower(strings.SplitN(sourceLang, "-", 2)[0])
	var cs []cand
	cs = append(cs, cand{e.GetTitle(), 0})
	for _, t := range e.GetTitles() {
		l := strings.ToLower(t.GetLanguage())
		base := strings.SplitN(l, "-", 2)[0]
		rank := 5
		switch {
		case t.GetIsPrimary() && lang != "" && base == lang:
			rank = 1
		case lang != "" && base == lang:
			rank = 2
		case strings.HasSuffix(l, "-latn") || t.GetKind() == metadatav1.TitleKind_TITLE_KIND_ROMANIZED:
			rank = 3
		case base == "en":
			rank = 4
		}
		cs = append(cs, cand{t.GetText(), rank})
	}
	slices.SortStableFunc(cs, func(a, b cand) int { return a.rank - b.rank })
	texts := make([]string, len(cs))
	for i, c := range cs {
		texts[i] = c.text
	}
	return distinct(texts)
}

// distinct drops titles that are empty or, normalized, the same as one
// before them.
func distinct(titles []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, t := range titles {
		k := textmatch.Normalize(t)
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, t)
	}
	return out
}

// EntryTitles lists an entry's titles, the main one first, without
// normalized duplicates.
func EntryTitles(e *metav1.Entry) []string { return entryTitles(e, "") }

// EntryPeople lists an entry's creators with their other names.
func EntryPeople(e *metav1.Entry) []string { return entryPeople(e) }

// entryPeople lists an entry's creators (not voice actors and the like).
func entryPeople(e *metav1.Entry) []string {
	var out []string
	for _, c := range e.GetCredits() {
		switch c.GetRole() {
		case metadatav1.PersonRole_PERSON_ROLE_AUTHOR, metadatav1.PersonRole_PERSON_ROLE_ARTIST,
			metadatav1.PersonRole_PERSON_ROLE_WRITER, metadatav1.PersonRole_PERSON_ROLE_ILLUSTRATOR,
			metadatav1.PersonRole_PERSON_ROLE_ORIGINAL_CREATOR:
			p := c.GetPerson()
			out = append(out, p.GetName())
			if p.GetNameOriginal() != "" {
				out = append(out, p.GetNameOriginal())
			}
			out = append(out, p.GetAliases()...)
		}
	}
	return out
}

// workNames are what a work is looked for by.
type workNames struct {
	main           string
	titles, people []string
}

// namesOf are a work's titles, those in lang first, and its creators: from
// its metadata entry as v sees it or, without one, as its source told them.
func (s *Service) namesOf(ctx context.Context, w db.Work, lang string, v Viewer) (workNames, error) {
	if Unmatched(w) {
		d, err := s.SourceDetails(ctx, w.ID)
		if err != nil {
			return workNames{}, err
		}
		return workNames{
			main: w.Title, titles: distinct(append([]string{w.Title}, d.AltTitles...)),
			people: textmatch.RealNames(slices.Concat(d.Authors, d.Artists)),
		}, nil
	}
	e, err := s.meta.GetEntry(ctx, w.MetaEntryID.String, "", v.meta())
	if err != nil {
		return workNames{}, err
	}
	return workNames{main: e.GetTitle(), titles: entryTitles(e, lang), people: textmatch.RealNames(entryPeople(e))}, nil
}

type candidate struct {
	series   *sourcev1.Series
	query    string
	score    float64
	matched  string
	evidence Evidence
}

// priorityNow is a running task's priority as it is now: a person may have
// asked for the work since it was claimed.
func (s *Service) priorityNow(ctx context.Context, t *queue.Task) int32 {
	cur, err := s.st.GetTask(ctx, t.ID)
	if err != nil {
		return t.Priority
	}
	return cur.Priority
}

// handleMatchSource searches one source for a work.
func (s *Service) handleMatchSource(ctx context.Context, t *queue.Task) (any, error) {
	var p matchSourcePayload
	if err := t.Decode(&p); err != nil {
		return nil, queue.Permanent(err)
	}
	src, err := s.host.Source(ctx, p.SourceID, adminViewer.plugins())
	if errors.Is(err, plugins.ErrNotFound) {
		if p.Retry != "" {
			return map[string]any{"status": retrySkipped}, nil // turned off meanwhile
		}
		return nil, queue.Permanent(errors.New(queue.ReasonSourceGone))
	}
	if err != nil {
		return nil, err
	}
	if p.WorkID, err = s.current(ctx, p.WorkID); err != nil {
		return nil, err
	}
	w, err := s.st.GetWork(ctx, p.WorkID)
	if errors.Is(err, pgx.ErrNoRows) {
		if p.Retry != "" {
			return map[string]any{"status": retrySkipped}, nil // deleted meanwhile
		}
		return nil, queue.Permanent(ErrNotFound)
	}
	if err != nil {
		return nil, err
	}
	if p.Retry != "" {
		outcome, err := s.retryOutcome(ctx, p)
		if err != nil {
			return nil, err
		}
		if outcome != "" {
			return map[string]any{"status": outcome}, nil
		}
	}
	names, err := s.namesOf(ctx, w, src.Lang, adminViewer)
	if err != nil {
		return nil, err // meta down: retry later
	}
	cfg := s.matchSettings(ctx)
	titles, people := names.titles, names.people
	key := s.limits.For("source:" + src.ID)

	var (
		queries []string
		found   = map[string]*candidate{}
	)
	fail := func(err error) (any, error) {
		t.Answer(plugins.AnswerOf(err))
		msg := err.Error()
		var pe *plugin.Error
		if errors.As(err, &pe) {
			msg = pe.Message
			if pe.Reason != "" {
				msg = string(pe.Reason) + ": " + pe.Message
			}
		}
		var serr error
		if p.Retry != "" {
			serr = s.st.FailRetriedMatch(ctx, db.FailRetriedMatchParams{
				WorkID: p.WorkID, SourceID: src.ID, Message: msg, Queries: nonNil(queries),
			})
		} else {
			serr = s.st.UpsertWorkSourceMatch(ctx, db.UpsertWorkSourceMatchParams{
				WorkID: p.WorkID, SourceID: src.ID, Status: MatchFailed, Message: msg, Queries: nonNil(queries),
			})
		}
		if serr != nil {
			return nil, serr
		}
		s.notify(ctx, p.WorkID)
		return nil, plugins.TaskError(err)
	}
	for i, q := range titles {
		if i >= cfg.MaxQueries {
			break
		}
		if err := key.Wait(ctx, limits.Background); err != nil {
			return nil, err
		}
		page, err := s.host.Search(ctx, adminViewer.plugins(), src.ID, q, 1, nil)
		if err != nil {
			return fail(err)
		}
		queries = append(queries, q)
		hit := false
		for _, se := range page.Series {
			names := append([]string{se.GetTitle()}, se.GetAltTitles()...)
			score, matched, _ := textmatch.Best(names, titles)
			if score < cfg.CandidateScore {
				continue
			}
			hit = true
			if c, ok := found[se.GetKey()]; !ok || score > c.score {
				found[se.GetKey()] = &candidate{series: se, query: q, score: score, matched: matched}
			}
		}
		t.SetProgress(queue.Progress{Phase: "searching", Done: int64(i + 1), Total: int64(min(len(titles), cfg.MaxQueries)), Unit: "queries"})
		if hit {
			break // found candidates: no need for more titles
		}
	}

	cands := make([]*candidate, 0, len(found))
	for _, c := range found {
		cands = append(cands, c)
	}
	slices.SortFunc(cands, func(a, b *candidate) int {
		if a.score != b.score {
			if a.score > b.score {
				return -1
			}
			return 1
		}
		return strings.Compare(a.series.GetKey(), b.series.GetKey())
	})
	if len(cands) > cfg.MaxCandidates {
		cands = cands[:cfg.MaxCandidates]
	}

	// Full details of the best few: people (and alternative titles) and
	// how many chapters there are.
	for i, c := range cands {
		c.evidence = Evidence{EntryTitle: names.main, MatchedTitle: c.matched, Query: c.query, TitleScore: round(c.score)}
		if i >= cfg.Details {
			continue
		}
		if err := key.Wait(ctx, limits.Background); err != nil {
			return nil, err
		}
		full, err := s.host.Series(ctx, adminViewer.plugins(), src.ID, c.series.GetKey())
		if err != nil {
			return fail(err)
		}
		c.series = mergeSeries(c.series, full)
		names := append([]string{full.GetTitle()}, full.GetAltTitles()...)
		if score, matched, _ := textmatch.Best(names, titles); score > c.score {
			c.score, c.evidence.TitleScore, c.evidence.MatchedTitle = score, round(score), matched
		}
		srcPeople := append(slices.Clone(full.GetAuthors()), full.GetArtists()...)
		c.evidence.SourceAuthors = srcPeople
		if real := textmatch.RealNames(srcPeople); len(real) > 0 && len(people) > 0 {
			overlap := textmatch.PeopleOverlap(people, real)
			c.evidence.AuthorsMatch = &overlap
		}
		if err := key.Wait(ctx, limits.Background); err != nil {
			return nil, err
		}
		if chs, err := s.host.Chapters(ctx, adminViewer.plugins(), src.ID, c.series.GetKey()); err == nil {
			n := len(chs)
			c.evidence.ChapterCount = &n
		}
	}

	if len(queries) > 0 {
		t.Answer(queue.Answered)
	}

	// Strong: the exact title and a shared author. Auto-attach only when
	// exactly one result is strong (two strong results need a person).
	var strong []*candidate
	for _, c := range cands {
		if c.score >= 1 && c.evidence.AuthorsMatch != nil && *c.evidence.AuthorsMatch {
			strong = append(strong, c)
		}
	}
	// How it stands on the source, written with the candidates.
	record := func(q *db.Queries, status string, attached *db.SourceSeries) error {
		msg := fmt.Sprintf("%d candidates", len(cands))
		if len(cands) == 0 && status == MatchCandidates {
			// The search found none; one chosen by hand stays.
			msg = "nothing new found"
		}
		if attached != nil {
			msg = "attached " + attached.Title
		}
		return q.UpsertWorkSourceMatch(ctx, db.UpsertWorkSourceMatchParams{
			WorkID: p.WorkID, SourceID: src.ID, Status: status, Message: msg, Queries: nonNil(queries),
		})
	}
	status, attached, err := s.saveMatches(ctx, w, src.ID, cands, strong, p.Retry != "", record)
	if errors.Is(err, errWorkMoved) {
		// The work was matched to an entry, or that was taken back, while the
		// source was asked with its old names.
		now, err := s.st.GetWork(ctx, p.WorkID)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && Unmatched(now) {
			return map[string]any{"status": "work changed"}, nil
		}
		if err != nil {
			return nil, err
		}
		return s.handleMatchSource(ctx, t)
	}
	if errors.Is(err, errMatchedMeanwhile) {
		return map[string]any{"status": retrySkipped}, nil
	}
	if err != nil {
		return nil, err
	}
	if attached != nil {
		s.hooks.SeriesAttached(ctx, *attached, s.priorityNow(ctx, t) < 0)
	}
	s.notify(ctx, p.WorkID)
	return map[string]any{"status": status, "candidates": len(cands)}, nil
}

// errMatchedMeanwhile: a task asking again found the work matched since.
var errMatchedMeanwhile = errors.New("library: matched meanwhile")

// saveMatches replaces a source's candidates for a work and attaches the
// single strong one, unless a series is attached already or the strong
// one was rejected before.
// errWorkMoved when the work doesn't have the entry it was read with any more.
// With retry, errMatchedMeanwhile and nothing changed when the work doesn't
// need asking again any more. record, when set, stores the outcome in the
// same transaction.
func (s *Service) saveMatches(ctx context.Context, w db.Work, sourceID string, cands, strong []*candidate, retry bool, record recordMatch) (status string, attached *db.SourceSeries, err error) {
	return s.saveMatchesPaused(ctx, w, sourceID, cands, strong, retry, record, nil)
}

type recordMatch func(q *db.Queries, status string, attached *db.SourceSeries) error

// saveMatchesPaused is saveMatches; tests pass pause to run something
// between dropping the old candidates and saving the new ones.
func (s *Service) saveMatchesPaused(ctx context.Context, w db.Work, sourceID string, cands, strong []*candidate, retry bool, record recordMatch, pause func()) (status string, attached *db.SourceSeries, err error) {
	workID := w.ID
	err = s.st.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		// The work's lock first, as every writer of its series takes it:
		// without it, attaching one of these candidates by hand meanwhile
		// could deadlock with this (the attach holds the work and waits on
		// a dropped candidate; the insert below waits on the work).
		now, err := q.LockWorkRow(ctx, workID)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && now.MetaEntryID != w.MetaEntryID {
			return errWorkMoved
		}
		if err != nil {
			return err
		}
		if retry {
			st, err := q.RetryState(ctx, db.RetryStateParams{WorkID: workID, SourceID: sourceID})
			if errors.Is(err, pgx.ErrNoRows) || err == nil && st.Status != MatchPending && (st.Status != MatchFailed || st.Attached) {
				return errMatchedMeanwhile
			}
			if err != nil {
				return err
			}
		}
		if err := q.DropCandidates(ctx, db.DropCandidatesParams{WorkID: workID, SourceID: sourceID}); err != nil {
			return err
		}
		if pause != nil {
			pause()
		}
		current, err := q.AttachedSourceSeries(ctx, workID)
		if err != nil {
			return err
		}
		hasAttached := slices.ContainsFunc(current, func(se db.SourceSeries) bool { return se.SourceID == sourceID })
		for _, c := range cands {
			row, err := q.UpsertSourceSeries(ctx, db.UpsertSourceSeriesParams{
				WorkID: workID, SourceID: sourceID, Key: c.series.GetKey(), Title: c.series.GetTitle(),
				Url: c.series.GetUrl(), CoverRef: c.series.GetCoverUrl(), State: StateCandidate, Origin: OriginAuto,
				Score: float32(c.score), Evidence: c.evidence.json(),
			})
			if err != nil {
				return err
			}
			if len(strong) == 1 && strong[0] == c && !hasAttached && row.State == StateCandidate {
				row, err = q.SetSourceSeriesState(ctx, db.SetSourceSeriesStateParams{ID: row.ID, State: StateAttached, Origin: OriginAuto})
				if err != nil {
					return err
				}
				hasAttached, attached = true, &row
			}
		}
		switch {
		case hasAttached:
			status = MatchMatched
		case len(cands) > 0:
			status = MatchCandidates
		default:
			// A candidate with a choice made by hand stays although the
			// search didn't find it.
			all, err := q.ListSourceSeries(ctx, workID)
			if err != nil {
				return err
			}
			status = MatchNone
			if slices.ContainsFunc(all, func(se db.SourceSeries) bool { return se.SourceID == sourceID && se.State == StateCandidate }) {
				status = MatchCandidates
			}
		}
		if record != nil {
			return record(q, status, attached)
		}
		return nil
	})
	return status, attached, err
}

// mergeSeries keeps listing fields the details lack.
func mergeSeries(listed, full *sourcev1.Series) *sourcev1.Series {
	if full == nil {
		return listed
	}
	if full.GetKey() == "" {
		full.Key = listed.GetKey()
	}
	if full.GetCoverUrl() == "" {
		full.CoverUrl = listed.GetCoverUrl()
	}
	if full.GetUrl() == "" {
		full.Url = listed.GetUrl()
	}
	return full
}

func round(f float64) float64 { return float64(int(f*1000+0.5)) / 1000 }

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
