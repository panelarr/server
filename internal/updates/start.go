// SPDX-License-Identifier: GPL-3.0-or-later

package updates

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/panelarr/server/internal/chapters"
	"github.com/panelarr/server/internal/expression"
	"github.com/panelarr/server/internal/store/db"
)

const (
	// The checks of a run for everyone are ordinary background work, spread
	// so that sources aren't hit at once: scheduled ones over half an hour,
	// those an admin started over a second each and half an hour at most.
	everyonePriority = 0
	longestSpread    = 30 * time.Minute
	// Those of a person's own library go ahead of background work and
	// downloads, and behind what a person asks for by itself: one work (20),
	// a first check (15), a match (10).
	ownPriority = 5
)

// ActiveError is a run that wasn't started because another one for the same
// library is going on.
type ActiveError struct{ Run db.UpdateRun }

func (e *ActiveError) Error() string { return "updates: already running as " + e.Run.ID.String() }

// ConditionsError: a reading update wasn't started, because the expression in
// its conditions can't be used. Checking everything instead would be a surprise
// for the sources.
type ConditionsError struct{ Err *expression.Error }

func (e *ConditionsError) Error() string { return "updates: the conditions: " + e.Err.Error() }

// Matcher returns the works of a user's library that the user may see and for
// which an expression is true. asker is the person who started the update, whose
// requests are limited (limits.ErrCrowded); uuid.Nil for a scheduled one.
type Matcher func(ctx context.Context, asker, user uuid.UUID, e *expression.Expression) ([]expression.Work, error)

// SetMatcher connects the library, for conditions with an expression.
func (s *Service) SetMatcher(m Matcher) { s.matcher = m }

// errNotDue: another server started the scheduled run meanwhile.
var errNotDue = errors.New("updates: not due any more")

// Start is a run to start.
type Start struct {
	Kind string
	// User is whose library to check; uuid.Nil: everyone's.
	User uuid.UUID
	// Works are those of the user's library they may see. Not used for
	// everyone.
	Works []uuid.UUID
	// By is the person who asked.
	By uuid.UUID

	// scheduled runs only start while this is still the last of their kind
	// (uuid.Nil: none).
	scheduled bool
	last      uuid.UUID
}

// Start makes a run and queues its checks, all or nothing. A series that has a
// check queued or running isn't checked twice: the run counts that one.
func (s *Service) Start(ctx context.Context, o Start) (db.UpdateRun, error) {
	set, err := s.Settings(ctx)
	if err != nil {
		return db.UpdateRun{}, err
	}
	var chosen []uuid.UUID
	if o.Kind == KindReading && set.Conditions.Expression != "" {
		// A run that is in the way is the answer, without looking for works.
		if err := s.inTheWay(ctx, o.User); err != nil {
			return db.UpdateRun{}, err
		}
		if chosen, err = s.choose(ctx, o, set.Conditions); err != nil {
			return db.UpdateRun{}, err
		}
	}
	for try := 1; ; try++ {
		run, err := s.start(ctx, o, set.Conditions, chosen)
		var pg *pgconn.PgError
		if errors.As(err, &pg) && pg.Code == "40P01" && try < 3 {
			continue // a deadlock with something that locks several checks
		}
		return run, err
	}
}

// inTheWay returns an *ActiveError when a run for the same library is going on.
// One whose last check just ended isn't.
func (s *Service) inTheWay(ctx context.Context, user uuid.UUID) error {
	active, err := s.Active(ctx, user)
	if err != nil || active == nil {
		return err
	}
	if err := s.settle(ctx); err != nil {
		return err
	}
	if active, err = s.Active(ctx, user); err != nil || active == nil {
		return err
	}
	return &ActiveError{Run: *active}
}

// choose returns the works of a reading update whose conditions have an
// expression. They are looked at for each person by themselves: the expression
// and the other conditions must hold for the same one.
func (s *Service) choose(ctx context.Context, o Start, cond Conditions) ([]uuid.UUID, error) {
	e, bad := s.stored(cond.Expression)
	if bad != nil {
		return nil, &ConditionsError{Err: bad}
	}
	var err error
	users, asker := []uuid.UUID{o.User}, o.By
	if asker == uuid.Nil {
		asker = o.User
	}
	if o.User == uuid.Nil {
		if users, err = s.st.LibraryUsers(ctx); err != nil {
			return nil, err
		}
	}
	chosen := map[uuid.UUID]bool{}
	for _, u := range users {
		works, err := s.matcher(ctx, asker, u, e)
		if errors.As(err, &bad) {
			return nil, &ConditionsError{Err: bad}
		}
		if errors.Is(err, pgx.ErrNoRows) {
			continue // the user was deleted meanwhile
		}
		if err != nil {
			return nil, err
		}
		for _, w := range works {
			if cond.hold(w) {
				chosen[w.ID] = true
			}
		}
	}
	if o.User != uuid.Nil {
		seen := make(map[uuid.UUID]bool, len(o.Works))
		for _, id := range o.Works {
			seen[id] = true
		}
		maps.DeleteFunc(chosen, func(id uuid.UUID, _ bool) bool { return !seen[id] })
	}
	return slices.AppendSeq(make([]uuid.UUID, 0, len(chosen)), maps.Keys(chosen)), nil
}

// start makes the run. chosen are the works of a reading update whose
// conditions have an expression.
func (s *Service) start(ctx context.Context, o Start, cond Conditions, chosen []uuid.UUID) (db.UpdateRun, error) {
	owner := uuid.NullUUID{UUID: o.User, Valid: o.User != uuid.Nil}
	p := db.InsertUpdateRunParams{Kind: o.Kind, UserID: owner, Trigger: TriggerManual, StartedBy: uuid.NullUUID{UUID: o.By, Valid: o.By != uuid.Nil}}
	if o.scheduled {
		p.Trigger = TriggerSchedule
	}
	if o.Kind == KindReading {
		p.Conditions, _ = json.Marshal(cond)
	}
	var (
		run     db.UpdateRun
		active  *ActiveError
		changed []db.UpdateRun
	)
	err := s.st.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		if err := q.LockUpdateRuns(ctx); err != nil {
			return err
		}
		// A run whose last check just ended isn't in the way.
		var err error
		if changed, err = s.settleIn(ctx, q); err != nil {
			return err
		}
		if o.scheduled {
			last, err := lastRuns(ctx, q)
			if err != nil {
				return err
			}
			if last[o.Kind].ID != o.last {
				return errNotDue
			}
		}
		run, err = q.InsertUpdateRun(ctx, p)
		if errors.Is(err, pgx.ErrNoRows) {
			cur, err := q.ActiveUpdateRun(ctx, owner)
			if err != nil {
				return err
			}
			active = &ActiveError{Run: cur}
			return nil
		}
		if err != nil {
			return err
		}
		sel := db.SelectUpdateItemsParams{
			RunID: run.ID, UserID: owner, OnlyWorks: owner.Valid, WorkIds: o.Works, Reading: o.Kind == KindReading,
			Started: cond.Started, NotCompleted: cond.NotCompleted, AutoDownload: cond.AutoDownload, MatchAny: cond.Match == MatchAny,
		}
		if sel.Reading && cond.Expression != "" {
			sel.OnlyWorks, sel.WorkIds, sel.Reading = true, chosen, false
		}
		n, err := q.SelectUpdateItems(ctx, sel)
		if err != nil {
			return err
		}
		if err := s.queueItems(ctx, q, o, run.ID, n); err != nil {
			return err
		}
		more, err := s.settleIn(ctx, q, run.ID)
		if err != nil {
			return err
		}
		for _, r := range more {
			if r.ID == run.ID {
				run = r
			}
		}
		changed = append(changed, more...)
		return nil
	})
	if err != nil {
		return db.UpdateRun{}, err
	}
	s.note(changed)
	s.poke()
	if active != nil {
		return db.UpdateRun{}, active
	}
	s.queue.Wake()
	return run, nil
}

// queueItems gives every item of a new run its check.
func (s *Service) queueItems(ctx context.Context, q *db.Queries, o Start, run uuid.UUID, n int64) error {
	priority, spread := int32(everyonePriority), longestSpread
	switch {
	case o.User != uuid.Nil:
		priority, spread = ownPriority, 0
	case !o.scheduled:
		spread = min(spread, time.Duration(n)*time.Second)
	}
	// Again when a check that was in the way ended before it could be counted.
	for range 10 {
		if err := q.QueueUpdateItems(ctx, db.QueueUpdateItemsParams{
			RunID: run, Priority: priority, MaxAttempts: chapters.UpdateAttempts, Spread: spread.Seconds(),
		}); err != nil {
			return err
		}
		linked, err := q.LinkUpdateItems(ctx, db.LinkUpdateItemsParams{RunID: run, Priority: priority, Spread: spread.Seconds()})
		if err != nil {
			return err
		}
		if n -= linked; n == 0 {
			return nil
		}
	}
	return errors.New("updates: the checks of some series kept changing")
}

// schedule starts what is due for everyone. While another run is going on, a
// reading update is left out until its next time (the record says so), and a
// full one waits, so that a day isn't lost. A reading update whose conditions
// can't be used is left out like that too, with the reason.
func (s *Service) schedule(ctx context.Context) error {
	set, err := s.Settings(ctx)
	if err != nil {
		return err
	}
	last, err := lastRuns(ctx, s.st.Queries)
	if err != nil {
		return err
	}
	// Full first: it checks what the other would.
	for _, k := range []struct {
		kind string
		s    Schedule
	}{{KindFull, set.Full}, {KindReading, set.Reading}} {
		if !k.s.Enabled || s.now().Before(k.s.next(last[k.kind])) {
			continue
		}
		run, err := s.Start(ctx, Start{Kind: k.kind, scheduled: true, last: last[k.kind].ID})
		var active *ActiveError
		var bad *ConditionsError
		switch {
		case err == nil:
			s.log.InfoContext(ctx, "library update started", "run", run.ID, "kind", k.kind, "series", CountsOf(run).Total)
		case errors.Is(err, errNotDue):
		case errors.As(err, &active):
			if k.kind == KindReading {
				if err := s.st.RecordSkippedUpdateRun(ctx, db.RecordSkippedUpdateRunParams{Kind: k.kind}); err != nil {
					return err
				}
			}
		case errors.As(err, &bad):
			s.log.WarnContext(ctx, "library update left out: the expression in its conditions can't be used", "kind", k.kind, "err", bad.Err)
			raw, err := json.Marshal(RunConditions{Conditions: set.Conditions, Error: bad.Err})
			if err != nil {
				return err
			}
			if err := s.st.RecordSkippedUpdateRun(ctx, db.RecordSkippedUpdateRunParams{Kind: k.kind, Conditions: raw}); err != nil {
				return err
			}
		default:
			return err
		}
	}
	return nil
}
