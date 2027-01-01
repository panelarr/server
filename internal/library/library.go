// SPDX-License-Identifier: GPL-3.0-or-later

// Package library manages works and users' libraries. A work is one actual
// work, created from a metadata entry (or from a source's series, when a
// person adds one without) and shared by everyone; each user follows works in
// their own library. Series on sources are matched to a
// work (automatically, by searching the sources with the entry's titles,
// or by hand) and feed its chapters.
package library

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	metav1 "github.com/panelarr/meta/gen/panelarr/meta/v1"
	sourcev1 "github.com/panelarr/source-api/gen/panelarr/source/v1"

	"github.com/panelarr/server/internal/auth"
	"github.com/panelarr/server/internal/events"
	"github.com/panelarr/server/internal/limits"
	"github.com/panelarr/server/internal/meta"
	"github.com/panelarr/server/internal/plugins"
	"github.com/panelarr/server/internal/queue"
	"github.com/panelarr/server/internal/store"
	"github.com/panelarr/server/internal/store/db"
	"github.com/panelarr/server/internal/textmatch"
	"github.com/panelarr/server/internal/users"
)

// Errors callers map to responses.
var (
	ErrNotFound     = errors.New("library: not found")
	ErrNotInLibrary = errors.New("library: not in your library")
	ErrWrongWork    = errors.New("library: the series belongs to another work")
)

// Viewer is who is looking.
type Viewer struct {
	UserID      uuid.UUID
	Grants      users.Grants
	Admin       bool
	HideUnknown bool
	// MaxRating is the instance's highest content rating, or "" for none.
	// It holds for admins too, for everything outside v's library.
	MaxRating string
	// System is the server's own work, which the instance's limit doesn't
	// narrow.
	System bool
	// own and attached are set by InOwnLibrary.
	own      bool
	attached []string
}

// InOwnLibrary is v looking at a work in their library. Hiding what has no
// content rating doesn't take such a work away: neither an unrated one, nor
// the sources without a rating it is read from (attached). The user's ceiling
// and allowed sources still count.
func (v Viewer) InOwnLibrary(attached []string) Viewer {
	v.own, v.attached = true, attached
	return v
}

// ForImages is v as they ask for an image of a source, by a link this server
// signed for them: InOwnLibrary with the sources any work of their library is
// read from.
func (s *Service) ForImages(ctx context.Context, v Viewer) (Viewer, error) {
	v.own, v.attached = false, nil
	if !v.HideUnknown || v.Admin {
		return v, nil
	}
	works, err := s.st.LibraryWorks(ctx, v.UserID)
	if err != nil {
		return v, err
	}
	ids := make([]uuid.UUID, len(works))
	for i, w := range works {
		ids[i] = w.ID
	}
	attached, err := s.attachedSources(ctx, ids)
	if err != nil {
		return v, err
	}
	var all []string
	for _, sources := range attached {
		all = append(all, sources...)
	}
	return v.InOwnLibrary(all), nil
}

// ForWork is v as they look at a work: InOwnLibrary when it is in their
// library. Ask it before judging a source for a work.
func (s *Service) ForWork(ctx context.Context, v Viewer, workID uuid.UUID) (Viewer, error) {
	v.own, v.attached = false, nil
	if !v.HideUnknown {
		return v, nil
	}
	_, err := s.st.GetLibraryEntry(ctx, db.GetLibraryEntryParams{UserID: v.UserID, WorkID: workID})
	if errors.Is(err, pgx.ErrNoRows) {
		return v, nil
	}
	if err != nil {
		return v, err
	}
	attached, err := s.attachedSources(ctx, []uuid.UUID{workID})
	if err != nil {
		return v, err
	}
	return v.InOwnLibrary(attached[workID]), nil
}

func (v Viewer) meta() meta.Viewer {
	return meta.Viewer{Ceiling: v.Grants.ContentRatingCeiling, Admin: v.Admin, UserID: v.UserID, System: v.System}
}

// InstanceAllows reports whether the instance's limit lets a content rating
// show outside v's library.
func (v Viewer) InstanceAllows(rating string) bool {
	if v.System {
		return true
	}
	rank := ratingRank(rating)
	if rank < 0 {
		return !v.HideUnknown || v.own
	}
	return v.MaxRating == "" || rank <= ratingRank(v.MaxRating)
}

// Meta is v as the metadata service sees them.
func (v Viewer) Meta() meta.Viewer { return v.meta() }

// Plugins is v as the plugin host sees them.
func (v Viewer) Plugins() plugins.Viewer { return v.plugins() }

func (v Viewer) plugins() plugins.Viewer {
	return plugins.Viewer{Grants: v.Grants, Admin: v.Admin, HideUnknown: v.HideUnknown, Attached: v.attached}
}

// ViewerOf is a user as the library sees them, for looking at what is in
// their library: without the instance's highest rating, which doesn't narrow
// that.
func ViewerOf(u db.User, hideUnknown bool) Viewer {
	return Viewer{UserID: u.ID, Grants: users.Effective(u), Admin: u.Role == auth.RoleAdmin, HideUnknown: hideUnknown}
}

// adminViewer sees everything; background work (matching) uses it.
var adminViewer = Viewer{Admin: true, System: true, Grants: users.AdminGrants()}

// Service manages works and libraries.
type Service struct {
	st     *store.Store
	meta   *meta.Service
	host   *plugins.Host
	queue  *queue.Queue
	limits *limits.Registry
	hub    *events.Hub
	log    *slog.Logger
	now    func() time.Time
	hooks  ChapterHooks
	// onMerged is told about works that are one with another work.
	onMerged func(ctx context.Context, w db.Work, entry string) error
	searches searches
	joiner   Joiner
	// counting holds a place for each library that is counted (inSnapshot).
	counting chan struct{}
	// checking and looking share what expressions cost between people.
	checking, looking *limits.People
}

// ChapterHooks lets the chapters service follow a work's series.
type ChapterHooks interface {
	// SeriesAttached: a series was attached to a work; load its chapters,
	// behind people's own actions when it was added in bulk.
	SeriesAttached(ctx context.Context, se db.SourceSeries, bulk bool)
	// WorkChanged: a work's series changed (detached, priorities); rebuild
	// its chapters.
	WorkChanged(ctx context.Context, workID uuid.UUID)
}

type noHooks struct{}

func (noHooks) SeriesAttached(context.Context, db.SourceSeries, bool) {}
func (noHooks) WorkChanged(context.Context, uuid.UUID)                {}

// SetChapterHooks connects the chapters service.
func (s *Service) SetChapterHooks(h ChapterHooks) { s.hooks = h }

// NewService returns the library service and registers its task kinds on
// q.
func NewService(st *store.Store, m *meta.Service, host *plugins.Host, q *queue.Queue, lim *limits.Registry, hub *events.Hub, log *slog.Logger) *Service {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if lim == nil {
		lim = limits.NewRegistry()
	}
	s := &Service{st: st, meta: m, host: host, queue: q, limits: lim, hub: hub, log: log, now: time.Now, hooks: noHooks{}, counting: make(chan struct{}, maxCounting),
		checking: limits.NewPeople(maxLooking, maxAsked, maxWait), looking: limits.NewPeople(maxLooking, maxAsked, maxWait)}
	q.Register(KindMatchWork, queue.Kind{Handler: s.handleMatchWork, Concurrency: 2, MaxAttempts: 3})
	q.Register(KindMatchSource, queue.Kind{Handler: s.handleMatchSource, Concurrency: 8, MaxAttempts: 4})
	return s
}

// Rating ranks on the users' ceiling scale; -1 is unknown.
func ratingRank(r string) int { return slices.Index(users.ContentRatings, r) }

// AllowsRating reports whether a content rating (a work's, or a catalogue
// entry's by its API name) is within v's ceiling; unknown ratings are
// allowed unless the instance hides them (see InOwnLibrary).
func (v Viewer) AllowsRating(rating string) bool {
	if v.Admin {
		return true
	}
	rank := ratingRank(rating)
	if rank < 0 {
		return !v.HideUnknown || v.own
	}
	return rank <= ratingRank(v.Grants.ContentRatingCeiling)
}

// Visible reports whether v may see a work: within their ceiling, and
// either not matched to any source yet or matched to one they may use.
func (v Viewer) Visible(w db.Work, attachedSources []string) bool {
	if v.Admin {
		return true
	}
	if !v.AllowsRating(w.ContentRating) {
		return false
	}
	if len(attachedSources) == 0 {
		return true
	}
	for _, s := range attachedSources {
		if v.Grants.AllSources || slices.Contains(v.Grants.AllowedSources, s) {
			return true
		}
	}
	return false
}

func workParams(e *metav1.Entry) db.UpsertWorkParams {
	p := db.UpsertWorkParams{
		MetaEntryID: e.GetId(), Title: e.GetTitle(), SortTitle: textmatch.Normalize(e.GetTitle()),
		Type: meta.TypeName(e.GetType()), Status: meta.StatusName(e.GetStatus()),
		ContentRating: meta.RatingName(e.GetContentRating()), OriginalLanguage: e.GetOriginalLanguage(),
	}
	if y := e.GetDates().GetStart().GetYear(); y > 0 {
		p.Year = &y
	}
	if c := meta.CoverOf(e.GetImages()); c != nil {
		p.CoverUrl = c.GetUrl()
	}
	return p
}

// SourceRef names a series on a source.
type SourceRef struct {
	SourceID string
	Key      string
}

// Added is the outcome of adding a work to a library.
type Added struct {
	Work    db.Work
	AddedAt time.Time
	// New is false when the work was in the library already.
	New bool
}

// AddOptions tune Add.
type AddOptions struct {
	// AddedAt is the entry's added date when Add creates it (an import
	// keeps the date from the other app); now when nil. An entry that
	// exists keeps its date.
	AddedAt *time.Time
	// Bulk: the work is one of many added at once (an import), so its
	// matching and first chapter check wait behind downloads and behind
	// what people ask for themselves.
	Bulk bool
}

// Add puts the work of a metadata entry into v's library, creating the
// work when nobody has it yet and starting its source matching. With
// attach, that series is attached to the work first.
func (s *Service) Add(ctx context.Context, v Viewer, entryID string, attach *SourceRef) (Added, error) {
	return s.AddWith(ctx, v, entryID, attach, AddOptions{})
}

// AddWith is Add with options.
func (s *Service) AddWith(ctx context.Context, v Viewer, entryID string, attach *SourceRef, opts AddOptions) (Added, error) {
	var from *toAttach
	if attach != nil {
		ref := *attach
		// Read once, however often the add runs.
		from = &toAttach{ref.SourceID, sync.OnceValues(func() (*sourcev1.Series, error) { return s.PersonSeries(ctx, v, ref) })}
	}
	return again(func() (Added, error) { return s.addEntry(ctx, v, entryID, from, opts) })
}

// addRead is Add with a series that was read from its source already.
func (s *Service) addRead(ctx context.Context, v Viewer, entryID, sourceID string, se *sourcev1.Series) (Added, error) {
	from := &toAttach{sourceID, func() (*sourcev1.Series, error) { return se, nil }}
	return again(func() (Added, error) { return s.addEntry(ctx, v, entryID, from, AddOptions{}) })
}

// toAttach is a series to attach to a work that is being added.
type toAttach struct {
	sourceID string
	read     func() (*sourcev1.Series, error)
}

// again runs an add that met its work changing over: it lost its entry again
// (TakeBack) or was joined into another one between reading and adding it.
func again(add func() (Added, error)) (Added, error) {
	for range 3 {
		if out, err := add(); !errors.Is(err, errWorkMoved) {
			return out, err
		}
	}
	return add()
}

func (s *Service) addEntry(ctx context.Context, v Viewer, entryID string, attach *toAttach, opts AddOptions) (Added, error) {
	e, err := s.meta.GetEntry(ctx, entryID, "", v.meta())
	if err != nil {
		return Added{}, err
	}
	// Before anything is written: a source that is busy or fails leaves
	// nothing half added.
	var se *sourcev1.Series
	if attach != nil {
		if se, err = attach.read(); err != nil {
			return Added{}, err
		}
	}
	row, err := s.st.UpsertWork(ctx, workParams(e))
	if err != nil {
		return Added{}, err
	}
	w := workOf(row)
	if attach != nil {
		if _, err := s.Get(ctx, v, w.ID); err != nil {
			return Added{}, err
		}
		ev := Evidence{MatchedTitle: se.GetTitle(), TitleScore: 1}
		if _, err := s.attachSeries(ctx, v, w.ID, attach.sourceID, se, OriginManual, ev); err != nil {
			return Added{}, err
		}
	}
	out, err := s.putInLibrary(ctx, v, w, opts)
	if err != nil {
		return Added{}, err
	}
	if row.Inserted {
		priority := int32(matchPriority)
		if opts.Bulk {
			priority = bulkMatchPriority
		}
		if _, err := s.rematch(ctx, w.ID, v.UserID, false, priority); err != nil {
			s.log.WarnContext(ctx, "start matching", "work", w.ID, "err", err)
		}
	} else if !opts.Bulk {
		// Added by hand while it may still wait from an import.
		if err := s.bringForward(ctx, v, w); err != nil {
			s.log.WarnContext(ctx, "bring a work forward", "work", w.ID, "err", err)
		}
	}
	return out, nil
}

// AddExisting puts a work that exists into v's library again: a work v may
// see, with or without a metadata entry. Nobody is asked about it.
func (s *Service) AddExisting(ctx context.Context, v Viewer, workID uuid.UUID, opts AddOptions) (Added, error) {
	return again(func() (Added, error) { return s.addExisting(ctx, v, workID, opts) })
}

func (s *Service) addExisting(ctx context.Context, v Viewer, workID uuid.UUID, opts AddOptions) (Added, error) {
	w, err := s.Get(ctx, v, workID)
	if err != nil {
		return Added{}, err
	}
	out, err := s.putInLibrary(ctx, v, w.Work, opts)
	if err != nil {
		return Added{}, err
	}
	if !opts.Bulk {
		if err := s.bringForward(ctx, v, w.Work); err != nil {
			s.log.WarnContext(ctx, "bring a work forward", "work", w.ID, "err", err)
		}
	}
	return out, nil
}

// errWorkMoved: the work doesn't have the entry it was read with any more, or
// is gone.
var errWorkMoved = fmt.Errorf("%w: it changed meanwhile", ErrNotFound)

// putInLibrary adds a work to v's library, unless it is there already.
func (s *Service) putInLibrary(ctx context.Context, v Viewer, w db.Work, opts AddOptions) (Added, error) {
	out := Added{Work: w}
	err := s.st.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		// So that a match isn't taken back under somebody who adds the
		// work because of it.
		now, err := q.ShareWorkRow(ctx, w.ID)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && now.MetaEntryID != w.MetaEntryID {
			return errWorkMoved
		}
		if err != nil {
			return err
		}
		le, err := q.AddLibraryEntry(ctx, db.AddLibraryEntryParams{UserID: v.UserID, WorkID: w.ID, AddedAt: opts.AddedAt})
		if errors.Is(err, pgx.ErrNoRows) {
			cur, err := q.GetLibraryEntry(ctx, db.GetLibraryEntryParams{UserID: v.UserID, WorkID: w.ID})
			out.New, out.AddedAt = false, cur.AddedAt
			return err
		}
		if err != nil {
			return err
		}
		out.New, out.AddedAt = true, le.AddedAt
		return q.MarkAddedSince(ctx, db.MarkAddedSinceParams{WorkID: w.ID, UserID: v.UserID})
	})
	if err != nil {
		return Added{}, err
	}
	if out.New {
		s.hub.Publish("library.changed", map[string]any{"work_id": w.ID}, events.Audience{Users: []uuid.UUID{v.UserID}})
	}
	return out, nil
}

// bringForward raises the matching and first checks a work still waits for
// to a person's priority, when v can see the work.
func (s *Service) bringForward(ctx context.Context, v Viewer, w db.Work) error {
	v, err := s.ForWork(ctx, v, w.ID)
	if err != nil {
		return err
	}
	attached, err := s.attachedSources(ctx, []uuid.UUID{w.ID})
	if err != nil || !v.Visible(w, attached[w.ID]) {
		return err
	}
	_, err = s.st.HurryWorkStart(ctx, w.ID)
	return err
}

func workOf(r db.UpsertWorkRow) db.Work {
	return db.Work{
		ID: r.ID, MetaEntryID: r.MetaEntryID, Title: r.Title, SortTitle: r.SortTitle, Type: r.Type, Status: r.Status,
		ContentRating: r.ContentRating, Year: r.Year, OriginalLanguage: r.OriginalLanguage, CoverUrl: r.CoverUrl,
		MetaSyncedAt: r.MetaSyncedAt, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}
}

// Remove takes a work out of v's library. Files are never deleted here.
func (s *Service) Remove(ctx context.Context, v Viewer, workID uuid.UUID) error {
	n, err := s.st.RemoveLibraryEntry(ctx, db.RemoveLibraryEntryParams{UserID: v.UserID, WorkID: workID})
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotInLibrary
	}
	s.hub.Publish("library.changed", map[string]any{"work_id": workID}, events.Audience{Users: []uuid.UUID{v.UserID}})
	return nil
}

// attachedSources maps works to the sources attached to them.
func (s *Service) attachedSources(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID][]string, error) {
	rows, err := s.st.AttachedSourceIDsByWork(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := map[uuid.UUID][]string{}
	for _, r := range rows {
		out[r.WorkID] = append(out[r.WorkID], r.SourceID)
	}
	return out, nil
}

// Entry is a work in a user's library.
type Entry struct {
	Work         db.Work
	AddedAt      time.Time
	Attached     int
	AutoDownload bool
}

// LibraryPage is one page of a library.
type LibraryPage struct {
	Entries []Entry
	// Next is the cursor of the next page; nil on the last.
	Next *Cursor
}

// Cursor continues a library listing.
type Cursor struct {
	SortTitle string
	ID        uuid.UUID
}

// List returns a page of v's library by title, hiding works v may no
// longer see (their ceiling or allowed sources changed).
func (s *Service) List(ctx context.Context, v Viewer, query string, after *Cursor, limit int) (LibraryPage, error) {
	var out LibraryPage
	cur := after
	for len(out.Entries) < limit {
		p := db.ListLibraryParams{UserID: v.UserID, Lim: int32(limit + 1)} //nolint:gosec // bounded
		if query != "" {
			p.Query.String, p.Query.Valid = query, true
		}
		if cur != nil {
			p.AfterTitle.String, p.AfterTitle.Valid = cur.SortTitle, true
			p.AfterID = uuid.NullUUID{UUID: cur.ID, Valid: true}
		}
		rows, err := s.st.ListLibrary(ctx, p)
		if err != nil {
			return LibraryPage{}, err
		}
		ids := make([]uuid.UUID, len(rows))
		for i, r := range rows {
			ids[i] = r.Work.ID
		}
		attached, err := s.attachedSources(ctx, ids)
		if err != nil {
			return LibraryPage{}, err
		}
		for _, r := range rows {
			cur = &Cursor{SortTitle: r.Work.SortTitle, ID: r.Work.ID}
			if !v.InOwnLibrary(attached[r.Work.ID]).Visible(r.Work, attached[r.Work.ID]) {
				continue
			}
			if len(out.Entries) == limit {
				out.Next = &Cursor{SortTitle: out.Entries[limit-1].Work.SortTitle, ID: out.Entries[limit-1].Work.ID}
				return out, nil
			}
			out.Entries = append(out.Entries, Entry{Work: r.Work, AddedAt: r.AddedAt, Attached: len(attached[r.Work.ID]), AutoDownload: r.AutoDownload})
		}
		if len(rows) <= limit {
			return out, nil
		}
	}
	return out, nil
}

// VisibleWorks returns the works of v's library v may still see.
func (s *Service) VisibleWorks(ctx context.Context, v Viewer) ([]uuid.UUID, error) {
	works, err := s.st.LibraryWorks(ctx, v.UserID)
	if err != nil {
		return nil, err
	}
	ids := make([]uuid.UUID, len(works))
	for i, w := range works {
		ids[i] = w.ID
	}
	attached, err := s.attachedSources(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := ids[:0]
	for _, w := range works {
		if v.InOwnLibrary(attached[w.ID]).Visible(w, attached[w.ID]) {
			out = append(out, w.ID)
		}
	}
	return out, nil
}

// Work is a work with what a viewer sees of it.
type Work struct {
	db.Work
	InLibrary bool
	AddedAt   *time.Time
	Sources   []WorkSource
}

// WorkSource is how a work stands on one source.
type WorkSource struct {
	Source     plugins.Source
	Status     string
	Message    string
	Queries    []string
	CheckedAt  *time.Time
	Attached   *db.SourceSeries
	Candidates []db.SourceSeries
}

// Get returns a work as v sees it, with its matching state per source v
// may use.
func (s *Service) Get(ctx context.Context, v Viewer, id uuid.UUID) (Work, error) {
	w, err := s.st.GetWork(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Work{}, ErrNotFound
	}
	if err != nil {
		return Work{}, err
	}
	attached, err := s.attachedSources(ctx, []uuid.UUID{id})
	if err != nil {
		return Work{}, err
	}
	if v, err = s.ForWork(ctx, v, id); err != nil {
		return Work{}, err
	}
	if !v.Visible(w, attached[id]) {
		return Work{}, ErrNotFound
	}
	out := Work{Work: w}
	if le, err := s.st.GetLibraryEntry(ctx, db.GetLibraryEntryParams{UserID: v.UserID, WorkID: id}); err == nil {
		out.InLibrary, out.AddedAt = true, &le.AddedAt
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return Work{}, err
	} else if !v.InstanceAllows(w.ContentRating) {
		return Work{}, ErrNotFound
	}
	srcs, err := s.host.Sources(ctx, v.plugins(), false)
	if err != nil {
		return Work{}, err
	}
	matches, err := s.st.ListWorkSourceMatches(ctx, id)
	if err != nil {
		return Work{}, err
	}
	series, err := s.st.ListSourceSeries(ctx, id)
	if err != nil {
		return Work{}, err
	}
	for _, src := range srcs {
		ws := WorkSource{Source: src, Status: "unchecked"}
		for _, m := range matches {
			if m.SourceID == src.ID {
				ws.Status, ws.Message, ws.Queries = m.Status, m.Message, m.Queries
				at := m.CheckedAt
				ws.CheckedAt = &at
			}
		}
		for _, se := range series {
			if se.SourceID != src.ID {
				continue
			}
			switch se.State {
			case StateAttached:
				se := se
				ws.Attached = &se
			case StateCandidate:
				ws.Candidates = append(ws.Candidates, se)
			}
		}
		out.Sources = append(out.Sources, ws)
	}
	return out, nil
}

// notify tells admins and everyone with the work in their library that it
// changed.
func (s *Service) notify(ctx context.Context, workID uuid.UUID) {
	ids, err := s.st.LibraryUserIDs(ctx, workID)
	if err != nil {
		s.log.WarnContext(ctx, "library users", "work", workID, "err", err)
	}
	s.hub.Publish("work.updated", map[string]any{"work_id": workID}, events.Audience{Admins: true, Users: ids})
}

// Evidence is why a series was matched to a work.
type Evidence struct {
	EntryTitle    string   `json:"entry_title,omitempty"`
	MatchedTitle  string   `json:"matched_title,omitempty"`
	Query         string   `json:"query,omitempty"`
	TitleScore    float64  `json:"title_score"`
	AuthorsMatch  *bool    `json:"authors_match,omitempty"`
	SourceAuthors []string `json:"source_authors,omitempty"`
	ChapterCount  *int     `json:"chapter_count,omitempty"`
	// BestEffort: the source's plugin only guessed the series (e.g. from
	// searching the site for a pasted URL), so a person should check it.
	BestEffort bool `json:"best_effort,omitempty"`
}

func (e Evidence) json() []byte {
	b, _ := json.Marshal(e)
	return b
}

// EvidenceOf decodes a series' evidence.
func EvidenceOf(se db.SourceSeries) Evidence {
	var e Evidence
	_ = json.Unmarshal(se.Evidence, &e)
	return e
}

// RefreshFromMeta copies the latest display fields (title, cover, status,
// rating, …) of up to limit followed works from the metadata service,
// least recently refreshed first; works without an entry are left as their
// source described them. When the service merged an entry into
// another, the work follows the new entry, unless another work already
// has it: then both stay and the pair is recorded (see OnMerged), for an
// admin to join.
func (s *Service) RefreshFromMeta(ctx context.Context, limit int) (updated, conflicts int, err error) {
	works, err := s.st.FollowedWorksBySync(ctx, int32(limit)) //nolint:gosec // bounded
	if err != nil {
		return 0, 0, err
	}
	for _, w := range works {
		e, err := s.meta.GetEntry(ctx, w.MetaEntryID.String, "", adminViewer.meta())
		if err != nil {
			if errors.Is(err, meta.ErrNotFound) {
				s.log.WarnContext(ctx, "work's entry is gone from the catalogue", "work", w.ID, "entry", w.MetaEntryID.String)
				continue
			}
			return updated, conflicts, err
		}
		move, err := s.follow(ctx, w, e)
		if err != nil {
			return updated, conflicts, err
		}
		if move.Taken {
			conflicts++
			s.log.WarnContext(ctx, "work's entry was merged into another work's entry", "work", w.ID, "entry", w.MetaEntryID.String, "merged_into", move.Entry)
			if s.onMerged != nil {
				if err := s.onMerged(ctx, w, move.Entry); err != nil {
					return updated, conflicts, err
				}
			}
		}
		updated++
	}
	return updated, conflicts, nil
}

// OnMerged sets what is told about a work whose entry was merged into another
// work's. Call before use.
func (s *Service) OnMerged(f func(ctx context.Context, w db.Work, entry string) error) {
	s.onMerged = f
}

// EntryMove is what became of a work's catalogue entry.
type EntryMove struct {
	// Entry is the entry the work's one stands for now.
	Entry string
	// Taken: another work has that entry, so the two are one.
	Taken bool
	// Gone: the catalogue doesn't have the entry any more.
	Gone bool
}

// CheckEntry asks the catalogue about a work's entry, which it must have. A work whose entry was
// merged into one no work has takes that one.
func (s *Service) CheckEntry(ctx context.Context, w db.Work) (EntryMove, error) {
	e, err := s.meta.GetEntry(ctx, w.MetaEntryID.String, "", adminViewer.meta())
	if errors.Is(err, meta.ErrNotFound) {
		return EntryMove{Entry: w.MetaEntryID.String, Gone: true}, nil
	}
	if err != nil {
		return EntryMove{}, err
	}
	if e.GetId() == w.MetaEntryID.String {
		return EntryMove{Entry: w.MetaEntryID.String}, nil
	}
	return s.follow(ctx, w, e)
}

// follow stores the display fields of e, the work's entry as it is now.
func (s *Service) follow(ctx context.Context, w db.Work, e *metav1.Entry) (EntryMove, error) {
	up := displayOf(w, e)
	move := EntryMove{Entry: up.MetaEntryID}
	_, err := s.st.UpdateWorkDisplay(ctx, up)
	if isUniqueViolation(err) {
		move.Taken = true
		up.MetaEntryID = w.MetaEntryID.String
		_, err = s.st.UpdateWorkDisplay(ctx, up)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		// Gone, or its match was taken back since it was read: it isn't this
		// entry any more.
		return EntryMove{Entry: w.MetaEntryID.String}, nil
	}
	if err != nil {
		return EntryMove{}, err
	}
	if !move.Taken && move.Entry != w.MetaEntryID.String {
		err = s.st.RenameJoinEntry(ctx, db.RenameJoinEntryParams{WorkID: w.ID, EntryID: move.Entry})
	}
	return move, err
}

// displayOf is what a work, as it was read, shows of an entry.
func displayOf(w db.Work, e *metav1.Entry) db.UpdateWorkDisplayParams {
	p := workParams(e)
	return db.UpdateWorkDisplayParams{
		ID: w.ID, Was: w.MetaEntryID, MetaEntryID: p.MetaEntryID, Title: p.Title, SortTitle: p.SortTitle, Type: p.Type, Status: p.Status,
		ContentRating: p.ContentRating, Year: p.Year, OriginalLanguage: p.OriginalLanguage, CoverUrl: p.CoverUrl,
	}
}

func isUniqueViolation(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23505"
}
