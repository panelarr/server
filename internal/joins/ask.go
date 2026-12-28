// SPDX-License-Identifier: GPL-3.0-or-later

package joins

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/panelarr/server/internal/library"
	"github.com/panelarr/server/internal/queue"
	"github.com/panelarr/server/internal/store/db"
)

// Asking for joins. A pair is marked with the task that is to join it, so
// that a restart goes on where it stopped.

// KindJoin is the task that joins the pairs marked with it, one at a time.
const KindJoin = "works.join"

const (
	// An admin's joins go just behind what else people ask for, the
	// setting's behind everything.
	askedPriority     = -1
	automaticPriority = -10
	// busyWait is the shortest wait before pairs that were in use are tried
	// again.
	busyWait         = time.Minute
	settingAutomatic = "joins.automatic"
)

// SetQueue registers the join task. Call before the queue runs.
func (s *Service) SetQueue(q *queue.Queue) {
	s.queue = q
	q.Register(KindJoin, queue.Kind{Handler: s.handleJoin, Concurrency: 1, MaxAttempts: 30})
}

// Automatic reports whether safe pairs are joined without asking. It is off
// until an admin turns it on, and when the setting can't be read.
func (s *Service) Automatic(ctx context.Context) bool {
	raw, err := s.st.GetSetting(ctx, settingAutomatic)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) && ctx.Err() == nil {
			s.log.WarnContext(ctx, "read setting", "key", settingAutomatic, "err", err)
		}
		return false
	}
	var on bool
	_ = json.Unmarshal(raw, &on)
	return on
}

// SetAutomatic turns joining safe pairs by itself on or off.
func (s *Service) SetAutomatic(ctx context.Context, on bool) error {
	raw, err := json.Marshal(on)
	if err != nil {
		return err
	}
	if err := s.st.PutSetting(ctx, db.PutSettingParams{Key: settingAutomatic, Value: raw}); err != nil {
		return err
	}
	return s.queueAutomatic(ctx)
}

func (s *Service) queueAutomatic(ctx context.Context) error {
	if !s.Automatic(ctx) {
		return nil
	}
	_, _, err := s.askSafe(ctx, uuid.Nil, true, nil)
	return err
}

// askSafe marks every safe pair with a new task.
func (s *Service) askSafe(ctx context.Context, by uuid.UUID, automatic bool, foundBefore *time.Time) (uuid.UUID, int, error) {
	var task db.Task
	var n int64
	priority := int32(askedPriority)
	if automatic {
		priority = automaticPriority
	}
	err := s.st.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		var err error
		n, err = q.AskSafeJoins(ctx, db.AskSafeJoinsParams{Automatic: automatic, DecidedBy: nullID(by), FoundBefore: foundBefore})
		if err != nil || n == 0 {
			return err // no empty task
		}
		task, _, err = s.queue.EnqueueWith(ctx, q, queue.NewTask{Kind: KindJoin, Priority: priority, CreatedBy: by})
		if err != nil {
			return err
		}
		return q.GiveTaskJoins(ctx, nullID(task.ID))
	})
	if err != nil {
		return uuid.Nil, 0, err
	}
	return task.ID, int(n), nil
}

// AskSafe asks for every pair nothing speaks against, of those found up to
// foundBefore (nil: all) that haven't changed since: AsOf of a list. It returns
// the task and how many pairs it has; no task when there is none.
func (s *Service) AskSafe(ctx context.Context, by uuid.UUID, foundBefore *time.Time) (uuid.UUID, int, error) {
	return s.askSafe(ctx, by, false, foundBefore)
}

// Ask asks for one pair as the admin saw it: revision is from the list. force
// joins it in spite of the reasons against it. Asked for again while it
// waits, it returns the same task.
func (s *Service) Ask(ctx context.Context, by, id uuid.UUID, revision string, force bool) (uuid.UUID, error) {
	pair, err := s.st.GetJoin(ctx, id)
	if err != nil {
		return uuid.Nil, gone(err)
	}
	switch pair.State {
	case StateJoined:
		return uuid.Nil, ErrJoined
	case StateApart:
		return uuid.Nil, ErrApart
	}
	reasons, now, err := s.look(ctx, id, nil)
	if err != nil {
		return uuid.Nil, err
	}
	if now != revision {
		return uuid.Nil, ErrChanged
	}
	if len(reasons) > 0 && !force {
		return uuid.Nil, &HeldError{Reasons: reasons}
	}
	var task uuid.UUID
	err = s.st.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		pair, err := q.LockJoin(ctx, id)
		if err != nil {
			return gone(err)
		}
		switch pair.State {
		case StateJoined:
			return ErrJoined
		case StateApart:
			return ErrApart
		case StateAsked:
			if pair.TaskID.Valid && !pair.Automatic && pair.AskForce == force && pair.AskRevision == revision {
				t, err := q.GetTask(ctx, pair.TaskID.UUID)
				if err == nil && (t.State == queue.StateQueued || t.State == queue.StateRunning) {
					task = t.ID
					return nil
				}
				if err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return err
				}
			}
		}
		t, _, err := s.queue.EnqueueWith(ctx, q, queue.NewTask{Kind: KindJoin, Priority: askedPriority, CreatedBy: by})
		if err != nil {
			return err
		}
		task = t.ID
		return q.AskJoin(ctx, db.AskJoinParams{ID: id, TaskID: nullID(t.ID), Force: force, Revision: revision, DecidedBy: nullID(by)})
	})
	return task, err
}

// KeepApart remembers that the two works stay two, whatever either of them is
// joined with later. A join of them that runs right now ends first
// (ErrJoined).
func (s *Service) KeepApart(ctx context.Context, by, id uuid.UUID) error {
	return s.decide(ctx, id, func(q *db.Queries, pair db.WorkJoin) error {
		if pair.State == StateJoined {
			return ErrJoined
		}
		if err := q.SetJoinApart(ctx, db.SetJoinApartParams{ID: id, DecidedBy: nullID(by)}); err != nil {
			return err
		}
		if pair.JoinedEntryID == "" {
			kept, err := q.GetWork(ctx, pair.KeptWorkID)
			if err != nil {
				return err
			}
			if err := library.RejectPartner(ctx, q, pair.JoinedWorkID, kept, pair.KeptEntryID); err != nil {
				return err
			}
		}
		// The same two, listed the other way round.
		if err := q.DropApartJoins(ctx, pair.JoinedWorkID); err != nil {
			return err
		}
		// Somebody may have asked to match the work: this is the answer.
		return q.DropEntryRequest(ctx, pair.JoinedWorkID)
	})
}

// AllowJoin takes KeepApart back. It joins nothing.
func (s *Service) AllowJoin(ctx context.Context, by, id uuid.UUID) error {
	return s.decide(ctx, id, func(q *db.Queries, pair db.WorkJoin) error {
		if pair.State != StateApart {
			return nil
		}
		n, err := q.UnsetJoinApart(ctx, db.UnsetJoinApartParams{ID: id, DecidedBy: nullID(by)})
		if err != nil || n > 0 {
			return err
		}
		// The joined work is listed with another one.
		return q.DropApart(ctx, id)
	})
}

// decide runs f on a pair while nobody else can join, find or decide about its
// works. A joined pair comes without locks.
func (s *Service) decide(ctx context.Context, id uuid.UUID, f func(q *db.Queries, pair db.WorkJoin) error) error {
	for {
		again := false
		err := s.st.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
			seen, err := q.GetJoin(ctx, id)
			if err != nil {
				return gone(err)
			}
			if seen.State == StateJoined {
				return f(q, seen)
			}
			// The works first, like whoever finds pairs.
			works, err := q.LockJoinWorks(ctx, []uuid.UUID{seen.KeptWorkID, seen.JoinedWorkID})
			if err != nil {
				return err
			}
			pair, err := q.LockJoin(ctx, id)
			if err != nil {
				return gone(err)
			}
			if pair.State != StateJoined && (pair.KeptWorkID != seen.KeptWorkID || pair.JoinedWorkID != seen.JoinedWorkID) {
				again = true // one of them was joined with another meanwhile
				return nil
			}
			if pair.State != StateJoined && len(works) != 2 {
				return ErrGone
			}
			return f(q, pair)
		})
		if err != nil || !again {
			return err
		}
	}
}

// JoinResult is what a join task keeps.
type JoinResult struct {
	Pairs  int64 `json:"pairs"`
	Joined int64 `json:"joined"`
}

func (s *Service) handleJoin(ctx context.Context, t *queue.Task) (any, error) {
	mine := nullID(t.ID)
	pairs, err := s.st.TaskJoins(ctx, mine)
	if err != nil {
		return nil, err
	}
	progress := func() (db.TaskJoinCountsRow, error) {
		c, err := s.st.TaskJoinCounts(ctx, mine)
		if err == nil {
			t.SetProgress(queue.Progress{Phase: "joining", Done: c.Done, Total: c.Total, Unit: "pairs"})
		}
		return c, err
	}
	if _, err := progress(); err != nil {
		return nil, err
	}
	busyPairs := false
	for _, p := range pairs {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		problem := ""
		// Asked for again as it is now: it may have been taken over, kept
		// apart or, for the setting's, no longer wanted.
		now, err := s.st.GetJoin(ctx, p.ID)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			continue
		case err != nil:
			return nil, err
		case now.State != StateAsked || now.TaskID != mine:
			continue
		case now.Automatic && !s.Automatic(ctx):
			// Turned off since.
		default:
			err = s.join(ctx, p.ID, false, mine)
			var held *HeldError
			switch {
			case err == nil, errors.Is(err, ErrApart), errors.Is(err, errNotAsked):
			case errors.Is(err, ErrBusy):
				busyPairs = true
				continue
			case errors.As(err, &held):
				problem = "held"
			case errors.Is(err, ErrChanged), errors.Is(err, ErrGone):
				problem = "changed"
			case ctx.Err() != nil:
				return nil, ctx.Err()
			default:
				problem = "failed"
				s.log.ErrorContext(ctx, "join two works", "work", now.JoinedWorkID, "into", now.KeptWorkID, "err", err)
			}
		}
		// Does nothing to a pair that is joined or gone.
		if err := s.st.LeaveJoin(ctx, db.LeaveJoinParams{ID: p.ID, TaskID: mine, Problem: problem}); err != nil {
			return nil, err
		}
		if _, err := progress(); err != nil {
			return nil, err
		}
	}
	c, err := progress()
	if err != nil {
		return nil, err
	}
	if busyPairs {
		return nil, &queue.RetryAfterError{Err: ErrBusy, After: busyWait}
	}
	// What follows a join that failed there is done here.
	if err := s.Settle(ctx); err != nil {
		return nil, err
	}
	return JoinResult{Pairs: c.Total, Joined: c.Joined}, nil
}

func nullID(id uuid.UUID) uuid.NullUUID { return uuid.NullUUID{UUID: id, Valid: id != uuid.Nil} }
