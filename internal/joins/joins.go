// SPDX-License-Identifier: GPL-3.0-or-later

// Package joins joins two works that turned out to be one, after the metadata
// service merged their entries: everything of the joined work goes to the one
// that stays, for every user, and its old IDs keep resolving. The rules are in
// docs/joining.md.
package joins

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/panelarr/server/internal/events"
	"github.com/panelarr/server/internal/library"
	"github.com/panelarr/server/internal/queue"
	"github.com/panelarr/server/internal/store"
	"github.com/panelarr/server/internal/store/db"
)

// States of a pair.
const (
	StateFound  = "found"
	StateAsked  = "asked"
	StateApart  = "apart"
	StateJoined = "joined"
)

// Reasons a pair isn't joined unless an admin says so.
const (
	// ReasonDifferentSeries: a source has a different series attached to
	// each, so it knows them as two.
	ReasonDifferentSeries = "different_series"
	// ReasonRejectedSeries: a person rejected the series that the other
	// work has attached.
	ReasonRejectedSeries = "rejected_series"
	// ReasonHidesWork: somebody who follows one of them could no longer
	// see the work.
	ReasonHidesWork = "hides_work"
	// ReasonApartFromThird: one of the two is kept apart from a third work
	// and the other isn't. The catalogue says that all three are one, so
	// which two belong together is for an admin to say.
	ReasonApartFromThird = "apart_from_third"
)

// Errors callers map to responses.
var (
	// ErrBusy: a task, an import or a reader is using one of the works.
	// Nothing was changed; try again later.
	ErrBusy = errors.New("joins: one of the works is in use")
	// ErrGone: the pair is no longer two works of one entry.
	ErrGone = errors.New("joins: the pair doesn't exist any more")
	// ErrApart: an admin wants to keep the two works.
	ErrApart = errors.New("joins: the works are kept apart")
	// ErrChanged: the pair isn't as it was when it was listed.
	ErrChanged = errors.New("joins: the pair has changed")
	// ErrJoined: the two works are one already.
	ErrJoined = errors.New("joins: the works are joined already")
	// errNotAsked: the task isn't the one to join the pair any more.
	errNotAsked = errors.New("joins: the pair isn't asked for by this task")
)

// HeldError is a pair that needs an admin's word.
type HeldError struct{ Reasons []string }

func (e *HeldError) Error() string { return "joins: left apart: " + strings.Join(e.Reasons, ", ") }

// EventJoined tells clients that a work is now another one.
const EventJoined = "work.joined"

// JoinedEvent is the event's data.
type JoinedEvent struct {
	WorkID uuid.UUID `json:"work_id"`
	Into   uuid.UUID `json:"into"`
}

// Chapters rebuilds a work's chapters.
type Chapters interface {
	// Rebuild must announce and download nothing: every chapter was there
	// on one of the sides.
	Rebuild(ctx context.Context, workID uuid.UUID) error
}

// Service joins works.
type Service struct {
	st          *store.Store
	chapters    Chapters
	hub         *events.Hub
	log         *slog.Logger
	hideUnknown func(ctx context.Context) bool
	catalog     Catalog
	queue       *queue.Queue
	// announce sends events about a work to those who may see it.
	announce func(workID uuid.UUID, notices ...events.Notice)
	// entryTimeout is a constant but for tests.
	entryTimeout time.Duration
	// step, when set, runs before each step of a join; an error ends it
	// there (tests only).
	step func(name string) error
}

// NewService returns the service. hideUnknown says whether the instance hides
// works without a content rating.
func NewService(st *store.Store, chs Chapters, hub *events.Hub, hideUnknown func(ctx context.Context) bool, log *slog.Logger) *Service {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Service{st: st, chapters: chs, hub: hub, hideUnknown: hideUnknown, log: log, entryTimeout: entryTimeout,
		announce: func(uuid.UUID, ...events.Notice) {}}
}

// SetAnnouncer sets how events about a work reach those who may see it; until
// then they are sent to nobody.
func (s *Service) SetAnnouncer(f func(workID uuid.UUID, notices ...events.Notice)) {
	s.announce = f
}

// Found records that joined's entry was merged into kept's. Two works that are
// kept apart stay so: it returns that pair. ErrGone when one of the works is
// gone or has another entry by now.
func (s *Service) Found(ctx context.Context, kept, joined db.Work) (db.WorkJoin, error) {
	var pair db.WorkJoin
	err := s.st.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		var err error
		pair, err = found(ctx, q, kept, joined)
		return err
	})
	return pair, err
}

func found(ctx context.Context, q *db.Queries, kept, joined db.Work) (db.WorkJoin, error) {
	works, err := q.LockJoinWorks(ctx, []uuid.UUID{kept.ID, joined.ID})
	if err != nil {
		return db.WorkJoin{}, err
	}
	if len(works) != 2 {
		return db.WorkJoin{}, ErrGone
	}
	for _, w := range works {
		if w.ID == kept.ID && w.MetaEntryID.String != kept.MetaEntryID.String || w.ID == joined.ID && w.MetaEntryID.String != joined.MetaEntryID.String {
			return db.WorkJoin{}, ErrGone
		}
	}
	if err := q.DropOtherJoins(ctx, db.DropOtherJoinsParams{Kept: kept.ID, Joined: joined.ID}); err != nil {
		return db.WorkJoin{}, err
	}
	pair, err := q.RefreshApart(ctx, db.RefreshApartParams{
		Kept: kept.ID, Joined: joined.ID, KeptEntryID: kept.MetaEntryID.String, JoinedEntryID: joined.MetaEntryID.String,
		KeptTitle: kept.Title, JoinedTitle: joined.Title,
	})
	if !errors.Is(err, pgx.ErrNoRows) {
		return pair, err
	}
	return q.FoundJoin(ctx, db.FoundJoinParams{
		KeptWorkID: kept.ID, JoinedWorkID: joined.ID, KeptEntryID: kept.MetaEntryID.String, JoinedEntryID: joined.MetaEntryID.String,
		KeptTitle: kept.Title, JoinedTitle: joined.Title,
	})
}

// lockTimeout is how long a join waits for a lock somebody holds, while they
// may wait for its own.
const lockTimeout = "250ms"

// Check looks at a pair without changing the works and records why it needs an
// admin's word (nothing when it is safe).
func (s *Service) Check(ctx context.Context, id uuid.UUID) ([]string, error) {
	reasons, _, err := s.look(ctx, id, nil)
	return reasons, err
}

// look is Check, with the revision of the pair as it is now. A pair that isn't
// as it was at the last look has changed at the given time (nil: now).
func (s *Service) look(ctx context.Context, id uuid.UUID, at *time.Time) ([]string, string, error) {
	hide := s.hideUnknown(ctx)
	var reasons []string
	var revision string
	err := s.st.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		pair, err := q.GetJoin(ctx, id)
		if err != nil {
			return gone(err)
		}
		if pair.State == StateJoined {
			return ErrGone
		}
		p, err := load(ctx, q, pair, false)
		if err != nil {
			return err
		}
		if reasons, err = p.reasons(ctx, q, hide); err != nil {
			return err
		}
		revision = p.revision(reasons)
		return q.SetJoinReasons(ctx, db.SetJoinReasonsParams{ID: id, Reasons: reasons, Revision: revision, ChangedAt: at})
	})
	return reasons, revision, err
}

// Join joins a pair in one transaction: afterwards it is joined completely or
// not at all. force joins it in spite of the reasons against it. ErrBusy asks
// to try again later.
func (s *Service) Join(ctx context.Context, id uuid.UUID, force bool) error {
	return s.join(ctx, id, force, uuid.NullUUID{})
}

// join is Join. For a task, it joins the pair only as it was asked of that
// task: when it has changed since the admin saw it, it is left alone
// (ErrChanged).
func (s *Service) join(ctx context.Context, id uuid.UUID, force bool, task uuid.NullUUID) error {
	hide := s.hideUnknown(ctx)
	var done db.WorkJoin
	var held *HeldError
	changed := false
	err := s.st.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		if err := q.SetLockTimeout(ctx, lockTimeout); err != nil {
			return err
		}
		pair, err := q.LockJoin(ctx, id)
		if err != nil {
			return gone(err)
		}
		switch pair.State {
		case StateJoined:
			return nil // by an attempt whose answer got lost
		case StateApart:
			return ErrApart
		}
		revision := ""
		if task.Valid {
			if pair.State != StateAsked || pair.TaskID != task {
				return errNotAsked // taken back or taken over meanwhile
			}
			force, revision = pair.AskForce, pair.AskRevision
		}
		p, err := load(ctx, q, pair, true)
		if err != nil {
			return err
		}
		// With both works locked, so nobody can decide it from here on.
		if apart, err := q.KeptApart(ctx, db.KeptApartParams{A: p.kept.ID, B: p.joined.ID}); err != nil {
			return err
		} else if apart {
			return ErrApart
		}
		reasons, err := p.reasons(ctx, q, hide)
		if err != nil {
			return err
		}
		now := db.SetJoinReasonsParams{ID: id, Reasons: reasons, Revision: p.revision(reasons)}
		if revision != "" && now.Revision != revision {
			changed = true
			return q.SetJoinReasons(ctx, now)
		}
		if len(reasons) > 0 && !force {
			held = &HeldError{Reasons: reasons}
			return q.SetJoinReasons(ctx, now)
		}
		p.step = s.step
		if err := p.join(ctx, q); err != nil {
			return err
		}
		if err := q.FinishJoin(ctx, db.FinishJoinParams{ID: id, Reasons: reasons, Forced: len(reasons) > 0}); err != nil {
			return err
		}
		done = pair
		return p.at("commit")
	})
	if err != nil {
		return busy(err)
	}
	if changed {
		return ErrChanged
	}
	if held != nil {
		return held
	}
	if done.ID == uuid.Nil {
		return nil
	}
	s.log.InfoContext(ctx, "works joined", "component", "audit", "work", done.JoinedWorkID, "into", done.KeptWorkID, "forced", force)
	if err := s.settle(ctx, done); err != nil {
		// Done again by Settle.
		s.log.WarnContext(ctx, "rebuild a joined work", "work", done.KeptWorkID, "err", err)
	}
	return nil
}

// Settle does what follows a join for those that were interrupted before it.
func (s *Service) Settle(ctx context.Context) error {
	rows, err := s.st.UnsettledJoins(ctx)
	if err != nil {
		return err
	}
	for _, j := range rows {
		if err := s.settle(ctx, j); err != nil {
			return err
		}
	}
	return nil
}

// settle rebuilds the work's chapters, which also places imported reading that
// waits, and tells clients. All of it may run twice.
func (s *Service) settle(ctx context.Context, j db.WorkJoin) error {
	// The work may have been joined into another one since.
	into := j.KeptWorkID
	if id, err := s.st.ResolveWork(ctx, into); err == nil {
		into = id
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if err := s.chapters.Rebuild(ctx, into); err != nil {
		return err
	}
	ids, err := s.st.LibraryUserIDs(ctx, into)
	if err != nil {
		return err
	}
	to := events.Audience{Admins: true, Users: ids}
	// Whoever asked for it may follow neither work.
	if by := j.DecidedBy; by.Valid && !slices.Contains(ids, by.UUID) {
		to.Users = append(slices.Clone(ids), by.UUID)
	}
	// Who may see the work that stayed; the joined one is gone.
	s.announce(into, events.Notice{Type: EventJoined, Data: JoinedEvent{WorkID: j.JoinedWorkID, Into: into}, To: to})
	s.hub.Publish("library.changed", map[string]any{"work_id": into}, events.Audience{Users: ids})
	return s.st.SettleJoin(ctx, j.ID)
}

func gone(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrGone
	}
	return err
}

// busy maps a lock that wasn't free in time, or a deadlock, to ErrBusy.
func busy(err error) error {
	var pg *pgconn.PgError
	if errors.As(err, &pg) && (pg.Code == "55P03" || pg.Code == "40P01") {
		return fmt.Errorf("%w: %w", ErrBusy, err)
	}
	return err
}

func viewerOf(u db.User, hideUnknown bool) library.Viewer {
	return library.ViewerOf(u, hideUnknown)
}
