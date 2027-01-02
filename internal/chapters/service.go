// SPDX-License-Identifier: GPL-3.0-or-later

package chapters

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math/rand/v2"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/panelarr/source-api/sdk/plugin"

	"github.com/panelarr/server/internal/events"
	"github.com/panelarr/server/internal/limits"
	"github.com/panelarr/server/internal/plugins"
	"github.com/panelarr/server/internal/queue"
	"github.com/panelarr/server/internal/store"
	"github.com/panelarr/server/internal/store/db"
	"github.com/panelarr/server/internal/users"
)

// KindUpdateSeries checks one attached series for chapters.
const KindUpdateSeries = "update.series"

// Why a check had nothing to ask (the "skipped" of its result).
const (
	SkippedNotAttached       = "not attached"
	SkippedSourceUnavailable = "source unavailable"
)

// UpdateAttempts is how often a chapter check is tried before it fails.
const UpdateAttempts = 4

// updateConcurrency leaves some of the queue's 8 workers to downloads and the
// rest while a large library is checked.
const updateConcurrency = 6

// Errors callers map to responses.
var (
	ErrNotFound       = errors.New("chapters: not found")
	ErrNotThisChapter = errors.New("chapters: the variant isn't a copy of this chapter")
)

// errWorkJoined: the series moved to another work while it was checked.
var errWorkJoined = errors.New("chapters: the work was joined into another one meanwhile")

const settingLanguages = "chapters.languages"

// adminView sees every source (background work).
var adminView = plugins.Viewer{Admin: true, Grants: users.AdminGrants()}

// Service keeps the works' chapters.
type Service struct {
	st     *store.Store
	host   *plugins.Host
	queue  *queue.Queue
	limits *limits.Registry
	hub    *events.Hub
	log    *slog.Logger
	onNew  func(ctx context.Context, workID uuid.UUID, chapterIDs []uuid.UUID)
	// unified run after a work's chapters were rebuilt.
	unified []func(ctx context.Context, workID uuid.UUID)
	// announce sends events about a work to those who may see it.
	announce func(workID uuid.UUID, notices ...events.Notice)
}

// SetAnnouncer sets how events about a work reach those who may see it; until
// then they are sent to nobody.
func (s *Service) SetAnnouncer(f func(workID uuid.UUID, notices ...events.Notice)) {
	s.announce = f
}

// OnUnified adds what happens after a work's chapters were rebuilt (from
// a chapter check, or after its series changed), e.g. placing imported
// reading that waited for them. It must be quick: queue work instead.
func (s *Service) OnUnified(f func(ctx context.Context, workID uuid.UUID)) {
	s.unified = append(s.unified, f)
}

// OnNewChapters sets what happens when a work gains chapters (e.g.
// automatic downloads).
func (s *Service) OnNewChapters(f func(ctx context.Context, workID uuid.UUID, chapterIDs []uuid.UUID)) {
	s.onNew = f
}

// NewService returns the service and registers its task kind on q.
func NewService(st *store.Store, host *plugins.Host, q *queue.Queue, lim *limits.Registry, hub *events.Hub, log *slog.Logger) *Service {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if lim == nil {
		lim = limits.NewRegistry()
	}
	s := &Service{st: st, host: host, queue: q, limits: lim, hub: hub, log: log,
		announce: func(uuid.UUID, ...events.Notice) {}}
	q.Register(KindUpdateSeries, queue.Kind{Handler: s.handleUpdateSeries, Concurrency: updateConcurrency, MaxAttempts: UpdateAttempts, LogAttrs: updateLogAttrs})
	return s
}

type updatePayload struct {
	SeriesID uuid.UUID `json:"series_id"`
	SourceID string    `json:"source_id"`
	// First: queued because the series was just attached. What waits for a
	// work's chapters, and a person asking for the work, look for it.
	First bool `json:"first,omitempty"`
}

// updateLogAttrs names the series and source of a chapter check in the
// "task failed" log line. Tasks queued before the payload had a source ID
// leave it out.
func updateLogAttrs(raw []byte) []any {
	var p updatePayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil
	}
	attrs := []any{"series_id", p.SeriesID.String()}
	if p.SourceID != "" {
		attrs = append(attrs, "source_id", p.SourceID)
	}
	return attrs
}

// QueueUpdate queues a chapter check of an attached series. One that is
// queued or running already counts for it.
func (s *Service) QueueUpdate(ctx context.Context, se db.SourceSeries, by uuid.UUID, priority int32, runAfter time.Time) (db.Task, error) {
	return s.queueUpdate(ctx, updatePayload{SeriesID: se.ID, SourceID: se.SourceID}, se, by, priority, runAfter, false)
}

func (s *Service) queueUpdate(ctx context.Context, p updatePayload, se db.SourceSeries, by uuid.UUID, priority int32, runAfter time.Time, again bool) (db.Task, error) {
	t, _, err := s.queue.Enqueue(ctx, queue.NewTask{
		Kind: KindUpdateSeries, Payload: p, DedupeKey: "update:" + se.ID.String(),
		LimitKey: "source:" + se.SourceID, CreatedBy: by, Priority: priority, RunAfter: runAfter, Again: again,
	})
	return t, err
}

// The priorities of a newly attached series' first check: ahead of
// downloads (priority 0), or behind them for a work added in bulk.
const (
	firstCheckPriority     = 15
	bulkFirstCheckPriority = -5
)

// SeriesAttached checks a newly attached series' chapters soon.
func (s *Service) SeriesAttached(ctx context.Context, se db.SourceSeries, bulk bool) {
	priority := int32(firstCheckPriority)
	if bulk {
		priority = bulkFirstCheckPriority
	}
	first := updatePayload{SeriesID: se.ID, SourceID: se.SourceID, First: true}
	if _, err := s.queueUpdate(ctx, first, se, uuid.Nil, priority, time.Time{}, true); err != nil {
		s.log.WarnContext(ctx, "queue chapter check", "series", se.ID, "err", err)
	}
}

// WorkChanged rebuilds a work's chapters after its series changed.
func (s *Service) WorkChanged(ctx context.Context, workID uuid.UUID) {
	if _, err := s.Unify(ctx, workID); err != nil {
		s.log.WarnContext(ctx, "unify chapters", "work", workID, "err", err)
	}
}

// SourcesChanged chooses the chapter copies again of every work with a
// series on these sources, after they became usable or stopped being
// usable: copies on an unusable source give way, and come back with it. Work
// that rests there goes on: a source that is off isn't asked, and one that was
// turned on is tried afresh.
func (s *Service) SourcesChanged(ctx context.Context, sourceIDs []string) {
	for _, id := range sourceIDs {
		s.queue.EndRests("source:" + id)
	}
	works, err := s.st.WorksOnSources(ctx, sourceIDs)
	if err != nil {
		s.log.WarnContext(ctx, "works on changed sources", "sources", sourceIDs, "err", err)
		return
	}
	for _, id := range works {
		s.WorkChanged(ctx, id)
	}
}

// UnifyAll rebuilds every work's chapters from the chapters stored, without
// asking any source: after a change to how chapter names are read. It
// returns how many works it went through.
func (s *Service) UnifyAll(ctx context.Context) (int, error) {
	works, err := s.st.WorksWithAttachedSeries(ctx)
	if err != nil {
		return 0, err
	}
	for i, id := range works {
		if err := ctx.Err(); err != nil {
			return i, err
		}
		if _, err := s.Unify(ctx, id); err != nil {
			return i, err
		}
	}
	return len(works), nil
}

// Asked is what asking for a work's chapter check did.
type Asked struct {
	// Queued counts the checks asked for, one per attached series. A series
	// being checked right now is checked once more afterwards.
	Queued int
	// Matching: the work is still being matched with sources; what that
	// attaches is checked next.
	Matching bool
}

// Refresh is a person asking for one work: it queues chapter checks of the
// attached series, and brings forward the matching and first checks that
// still wait, e.g. behind downloads after an import.
func (s *Service) Refresh(ctx context.Context, workID, by uuid.UUID) (Asked, error) {
	n, err := s.checkSeries(ctx, workID, by)
	if err != nil {
		return Asked{}, err
	}
	kinds, err := s.st.HurryWorkStart(ctx, workID)
	if err != nil {
		return Asked{}, err
	}
	matching := slices.ContainsFunc(kinds, func(k string) bool { return k != KindUpdateSeries })
	return Asked{Queued: n, Matching: matching}, nil
}

// checkSeries queues chapter checks of every attached series of a work,
// ahead of scheduled ones. A person asks, so a check that is running
// doesn't count: it may have read the source's list already.
func (s *Service) checkSeries(ctx context.Context, workID, by uuid.UUID) (int, error) {
	series, err := s.st.AttachedSourceSeries(ctx, workID)
	if err != nil {
		return 0, err
	}
	for _, se := range series {
		p := updatePayload{SeriesID: se.ID, SourceID: se.SourceID}
		if _, err := s.queueUpdate(ctx, p, se, by, 20, time.Time{}, true); err != nil {
			return 0, err
		}
	}
	return len(series), nil
}

// ScheduleAll queues chapter checks of every attached series of works
// someone follows, spread over spread so sources aren't hit at once. No run
// follows them: the server's own updates are the updates package's.
func (s *Service) ScheduleAll(ctx context.Context, spread time.Duration) (int, error) {
	series, err := s.st.AttachedSeriesOfFollowedWorks(ctx)
	if err != nil {
		return 0, err
	}
	for _, se := range series {
		var delay time.Duration
		if spread > 0 {
			delay = time.Duration(rand.Int64N(int64(spread))) //nolint:gosec // jitter, not security
		}
		if _, err := s.QueueUpdate(ctx, se, uuid.Nil, 0, time.Now().Add(delay)); err != nil {
			return 0, err
		}
	}
	return len(series), nil
}

func (s *Service) handleUpdateSeries(ctx context.Context, t *queue.Task) (any, error) {
	var p updatePayload
	if err := t.Decode(&p); err != nil {
		return nil, queue.Permanent(err)
	}
	se, err := s.st.GetSourceSeries(ctx, p.SeriesID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil // the work or series is gone
	}
	if err != nil {
		return nil, err
	}
	if se.State != "attached" {
		return map[string]string{"skipped": SkippedNotAttached}, nil
	}
	if err := s.limits.For("source:"+se.SourceID).Wait(ctx, limits.Background); err != nil {
		return nil, err
	}
	list, err := s.host.ListChapters(ctx, adminView, se.SourceID, se.Key, true)
	t.Answer(plugins.AnswerOf(err))
	if err != nil {
		if serr := s.st.SetSeriesChecked(ctx, db.SetSeriesCheckedParams{ID: se.ID, CheckError: errorText(err)}); serr != nil {
			return nil, serr
		}
		if errors.Is(err, plugins.ErrNotFound) {
			// The source is off or no longer listed: nothing to check
			// until it's back (its chapters stay as they were).
			return map[string]string{"skipped": SkippedSourceUnavailable}, nil
		}
		return nil, plugins.TaskError(err)
	}
	err = s.st.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		// Writes to a work's chapters take the work's lock first, so they
		// run one at a time per work (rebuilding the unified list locks the
		// same rows in another order).
		if err := q.LockWork(ctx, se.WorkID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		// The work may have been joined into another since the task started:
		// try again, on that one.
		if now, err := q.GetSourceSeries(ctx, se.ID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		} else if err != nil || now.WorkID != se.WorkID {
			return errWorkJoined
		}
		keys := make([]string, 0, len(list))
		for i, c := range list {
			params := db.UpsertSourceChapterParams{
				SourceSeriesID: se.ID, Key: c.GetKey(), Name: c.GetName(), Volume: c.GetVolume(),
				Scanlator: c.GetScanlator(), Lang: c.GetLang(), Url: c.GetUrl(), Position: int32(i), //nolint:gosec // small
				// What a series had when first listed isn't news.
				Announce: se.ListedAt != nil,
			}
			if c.Number != nil {
				n := c.GetNumber()
				params.Number = &n
			}
			if c.GetUploadedAt() != nil {
				at := c.GetUploadedAt().AsTime()
				params.UploadedAt = &at
			}
			if err := q.UpsertSourceChapter(ctx, params); err != nil {
				return err
			}
			keys = append(keys, c.GetKey())
		}
		if err := q.MarkSourceChaptersAbsent(ctx, db.MarkSourceChaptersAbsentParams{SourceSeriesID: se.ID, Listed: keys}); err != nil {
			return err
		}
		return q.SetSeriesChecked(ctx, db.SetSeriesCheckedParams{ID: se.ID})
	})
	if err != nil {
		return nil, err
	}
	added, err := s.unify(ctx, se.WorkID, false, func(q *db.Queries, added int) error {
		return q.RecordUpdateResult(ctx, db.RecordUpdateResultParams{
			TaskID: uuid.NullUUID{UUID: t.ID, Valid: true}, NewChapters: int32(added), //nolint:gosec // small
		})
	})
	if err != nil {
		return nil, err
	}
	return map[string]int{"listed": len(list), "new_chapters": added}, nil
}

func errorText(err error) string {
	var pe *plugin.Error
	if errors.As(err, &pe) {
		if pe.Reason != "" {
			return string(pe.Reason) + ": " + pe.Message
		}
		return pe.Message
	}
	return err.Error()
}

func (s *Service) languages(ctx context.Context) []string {
	raw, err := s.st.GetSetting(ctx, settingLanguages)
	if err != nil {
		return nil
	}
	var langs []string
	_ = json.Unmarshal(raw, &langs)
	return langs
}

func variantOf(r db.WorkVariantsRow) Variant {
	c := r.SourceChapter
	return Variant{
		ID: c.ID, SeriesID: c.SourceSeriesID, SourceID: r.SourceID, Key: c.Key, Name: c.Name, Number: c.Number,
		Volume: VolumeOf(c.Volume, c.Name), Scanlator: c.Scanlator, Lang: c.Lang, UploadedAt: c.UploadedAt, Position: c.Position,
		Priority: r.SeriesPriority, Health: r.SourceHealth, Unusable: !r.SourceUsable, Announce: c.Announce,
	}
}

// Unify rebuilds a work's canonical chapters from its attached series and
// returns how many chapters are new.
func (s *Service) Unify(ctx context.Context, workID uuid.UUID) (int, error) {
	return s.unify(ctx, workID, false, nil)
}

// Rebuild is Unify after two works were joined: no chapter is news, as each
// was there on one of them, so nothing is announced or downloaded.
func (s *Service) Rebuild(ctx context.Context, workID uuid.UUID) error {
	_, err := s.unify(ctx, workID, true, nil)
	return err
}

// unify calls record, when there is one, with how many chapters are new, in the
// transaction that stores them.
func (s *Service) unify(ctx context.Context, workID uuid.UUID, quiet bool, record func(q *db.Queries, added int) error) (int, error) {
	langs := s.languages(ctx)
	var added []uuid.UUID
	err := s.st.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		added = added[:0]
		if err := q.LockWork(ctx, workID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		rows, err := q.WorkVariants(ctx, workID)
		if err != nil {
			return err
		}
		vs := make([]Variant, len(rows))
		for i, r := range rows {
			vs[i] = variantOf(r)
		}
		existing, err := q.ListChapters(ctx, workID)
		if err != nil {
			return err
		}
		byNumber := map[float64]db.Chapter{}
		byExtra := map[string]db.Chapter{}
		for _, c := range existing {
			if c.Number != nil {
				byNumber[*c.Number] = c
			} else {
				byExtra[c.ExtraKey] = c
			}
		}
		copies, err := q.ExtraCopies(ctx, workID)
		if err != nil {
			return err
		}
		available := map[uuid.UUID]bool{}
		for _, c := range existing {
			available[c.ID] = c.Available
		}
		known := make([]extraCopy, len(copies))
		for i, c := range copies {
			known[i] = extraCopy{
				chapterID: c.ChapterID.UUID, seriesID: c.SourceSeriesID,
				name: extraNameOf(c.Volume, c.Name, c.Number), present: c.Present, untilNow: available[c.ChapterID.UUID],
				lastSeen: c.LastSeenAt, uploadedAt: c.UploadedAt,
			}
		}
		groups := GroupVariants(vs)
		// Unnumbered chapters that a listed copy still stands for.
		current := map[uuid.UUID]bool{}
		for _, g := range groups {
			if c, ok := byExtra[g.ExtraKey]; ok && g.Number == nil {
				current[c.ID] = true
			}
		}
		var unseen []Variant
		for _, g := range groups {
			if _, ok := byExtra[g.ExtraKey]; !ok && g.Number == nil {
				unseen = append(unseen, g.Variants[0])
			}
		}
		now := time.Now()
		moves := movedExtras(known, unseen, current, now)
		kept := map[uuid.UUID]bool{}
		for _, g := range groups {
			var cur db.Chapter
			var ok bool
			if g.Number != nil {
				cur, ok = byNumber[*g.Number]
			} else if cur, ok = byExtra[g.ExtraKey]; !ok {
				// A copy under a new key of a chapter the series had:
				// keep the chapter, with everyone's progress on it.
				if id, moved := moves[g.Variants[0].ID]; moved {
					i := slices.IndexFunc(existing, func(c db.Chapter) bool { return c.ID == id })
					cur, ok = existing[i], true
					if err := q.SetChapterExtraKey(ctx, db.SetChapterExtraKeyParams{ID: id, ExtraKey: g.ExtraKey}); err != nil {
						return err
					}
				}
			}
			var pinned *uuid.UUID
			if ok && cur.PinnedVariantID.Valid {
				pinned = &cur.PinnedVariantID.UUID
			}
			choice := Choose(g, pinned, langs)
			preferred := uuid.NullUUID{UUID: choice.Variant.ID, Valid: true}
			if !ok {
				announce := slices.ContainsFunc(g.Variants, func(v Variant) bool { return v.Announce })
				if g.Number == nil {
					v := g.Variants[0]
					announce = announce && !knownExtra(known, v, now)
					// The chapter isn't made yet: the copy's ID stands in for it.
					known = append(known, extraCopy{chapterID: v.ID, seriesID: v.SeriesID, name: extraNameOf(v.Volume, v.Name, v.Number), present: true})
				}
				cur, err = q.InsertChapter(ctx, db.InsertChapterParams{
					WorkID: workID, Number: g.Number, ExtraKey: g.ExtraKey, Volume: g.Volume(),
					Title: choice.Variant.Name, PreferredVariantID: preferred, Reason: choice.Reason,
					Announce: announce && !quiet,
				})
				if err != nil {
					return err
				}
				added = append(added, cur.ID)
				if quiet {
					if err := q.BackdateChapter(ctx, cur.ID); err != nil {
						return err
					}
				}
			} else if err := q.UpdateChapter(ctx, db.UpdateChapterParams{
				ID: cur.ID, Volume: g.Volume(), Title: choice.Variant.Name, PreferredVariantID: preferred,
				Reason: choice.Reason, Available: true,
			}); err != nil {
				return err
			}
			kept[cur.ID] = true
			ids := make([]uuid.UUID, len(g.Variants))
			for i, v := range g.Variants {
				ids[i] = v.ID
			}
			if err := q.AssignVariants(ctx, db.AssignVariantsParams{ChapterID: uuid.NullUUID{UUID: cur.ID, Valid: true}, Ids: ids}); err != nil {
				return err
			}
		}
		// Chapters no attached series lists any more stay, unavailable,
		// except ghosts: those no attached series has any variant for
		// (only a replaced or detached series had them) and that no user's
		// progress or bookmark, downloaded file, pin or pending download
		// points at are deleted. A source that lists nothing for a while
		// thus deletes nothing.
		var gone []uuid.UUID
		for _, c := range existing {
			if !kept[c.ID] {
				gone = append(gone, c.ID)
			}
		}
		deleted := map[uuid.UUID]bool{}
		if len(gone) > 0 {
			// Lock them first, in a statement of its own, so the DELETE
			// sees progress or a bookmark written meanwhile (those writers
			// don't take the work's lock).
			locked, err := q.LockChapters(ctx, db.LockChaptersParams{WorkID: workID, Ids: gone})
			if err != nil {
				return err
			}
			ids, err := q.DeleteGhostChapters(ctx, db.DeleteGhostChaptersParams{WorkID: workID, Ids: locked})
			if err != nil {
				return err
			}
			for _, id := range ids {
				deleted[id] = true
			}
		}
		for _, c := range existing {
			if kept[c.ID] || deleted[c.ID] || !c.Available {
				continue
			}
			if err := q.UpdateChapter(ctx, db.UpdateChapterParams{ID: c.ID, Volume: c.Volume, Title: c.Title, Available: false}); err != nil {
				return err
			}
		}
		if record != nil {
			return record(q, len(added))
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	if quiet {
		s.publish(ctx, workID, 0)
	} else {
		s.publish(ctx, workID, len(added))
	}
	if len(added) > 0 && s.onNew != nil && !quiet {
		s.onNew(ctx, workID, added)
	}
	for _, f := range s.unified {
		f(ctx, workID)
	}
	return len(added), nil
}

func (s *Service) publish(ctx context.Context, workID uuid.UUID, added int) {
	var notices []events.Notice
	if added > 0 {
		ids, err := s.st.LibraryUserIDs(ctx, workID)
		if err != nil {
			s.log.WarnContext(ctx, "library users", "work", workID, "err", err)
		}
		notices = append(notices, events.Notice{Type: "chapters.new", Data: map[string]any{"work_id": workID, "new": added},
			To: events.Audience{Admins: true, Users: ids}})
	}
	s.announce(workID, append(notices, events.Notice{Type: "work.updated", Data: map[string]any{"work_id": workID}, To: events.Audience{All: true}})...)
}

// Pin forces a variant for a chapter (nil unpins), then re-chooses.
func (s *Service) Pin(ctx context.Context, chapterID uuid.UUID, variantID *uuid.UUID) (db.Chapter, error) {
	ch, err := s.st.GetChapter(ctx, chapterID)
	if errors.Is(err, pgx.ErrNoRows) {
		return db.Chapter{}, ErrNotFound
	}
	if err != nil {
		return db.Chapter{}, err
	}
	pin := uuid.NullUUID{}
	if variantID != nil {
		vs, err := s.st.ChapterVariants(ctx, chapterID)
		if err != nil {
			return db.Chapter{}, err
		}
		found := false
		for _, v := range vs {
			if v.SourceChapter.ID == *variantID {
				found = true
			}
		}
		if !found {
			return db.Chapter{}, ErrNotThisChapter
		}
		pin = uuid.NullUUID{UUID: *variantID, Valid: true}
	}
	if err := s.st.SetChapterPin(ctx, db.SetChapterPinParams{ID: chapterID, PinnedVariantID: pin}); err != nil {
		return db.Chapter{}, err
	}
	if _, err := s.Unify(ctx, ch.WorkID); err != nil {
		return db.Chapter{}, err
	}
	return s.st.GetChapter(ctx, chapterID)
}
