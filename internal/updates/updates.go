// SPDX-License-Identifier: GPL-3.0-or-later

// Package updates keeps updates of the library: runs that check many series
// for new chapters, for everyone (on a schedule, or started by an admin) or
// for one user's library. A run is a record with one line per series. The
// checks themselves are the chapters package's tasks: a run queues them, and
// its lines follow them. The rules are in docs/updates.md.
package updates

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/panelarr/server/internal/chapters"
	"github.com/panelarr/server/internal/events"
	"github.com/panelarr/server/internal/limits"
	"github.com/panelarr/server/internal/queue"
	"github.com/panelarr/server/internal/store"
	"github.com/panelarr/server/internal/store/db"
)

// Kinds of runs.
const (
	KindReading = "reading"
	KindFull    = "full"
)

// Run states.
const (
	StateRunning   = "running"
	StateFinished  = "finished"
	StateCancelled = "cancelled"
	StateSkipped   = "skipped"
)

// What started a run.
const (
	TriggerSchedule = "schedule"
	TriggerManual   = "manual"
)

// How long runs, and the lines of finished ones, are kept.
const (
	RunRetention  = 30 * 24 * time.Hour
	ItemRetention = 7 * 24 * time.Hour
)

// Errors callers map to responses.
var (
	ErrNotFound   = errors.New("updates: run not found")
	ErrNotRunning = errors.New("updates: the run has ended")
)

// Service starts, follows and cancels runs.
type Service struct {
	st    *store.Store
	queue *queue.Queue
	hub   *events.Hub
	log   *slog.Logger
	now   func() time.Time

	// Every is the shortest time between two looks at the runs, and so between
	// two events of a run. Idle is the longest, without a sign of a change.
	Every, Idle time.Duration
	// Delay is how long after the start the schedule begins: the sources'
	// plugins connect first. Negative: there is no schedule.
	Delay time.Duration

	matcher Matcher
	// checking limits the expressions that admins send, and checked keeps the
	// one in force.
	checking *limits.People
	checked  struct {
		sync.Mutex
		last *compiled
	}

	wake chan struct{}
	mu   sync.Mutex
	// changed are the runs whose event is still to be sent.
	changed map[uuid.UUID]db.UpdateRun
}

// NewService returns the service. hub may be nil. Call Run to follow the runs.
func NewService(st *store.Store, q *queue.Queue, hub *events.Hub, log *slog.Logger) *Service {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Service{
		st: st, queue: q, hub: hub, log: log, now: time.Now, Every: time.Second, Idle: 10 * time.Second, Delay: time.Minute,
		wake: make(chan struct{}, 1), changed: map[uuid.UUID]db.UpdateRun{},
		checking: limits.NewPeople(1, 8, 15*time.Second),
	}
}

func (s *Service) poke() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Run follows the runs and starts the scheduled ones, until ctx ends. Nothing
// of a run is only in memory, so it goes on after a restart where it stopped.
func (s *Service) Run(ctx context.Context) {
	if s.hub != nil {
		go s.listen(ctx)
	}
	begin := time.Now()
	for {
		if err := s.settle(ctx); err != nil && ctx.Err() == nil {
			s.log.WarnContext(ctx, "follow library updates", "err", err)
		}
		if s.Delay >= 0 && time.Since(begin) >= s.Delay {
			if err := s.schedule(ctx); err != nil && ctx.Err() == nil {
				s.log.WarnContext(ctx, "start scheduled library updates", "err", err)
			}
		}
		s.publish()
		select {
		case <-ctx.Done():
			return
		case <-time.After(s.Every):
		}
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
		case <-time.After(max(s.Idle-s.Every, 0)):
		}
	}
}

// listen wakes Run when a chapter check changes.
func (s *Service) listen(ctx context.Context) {
	for ctx.Err() == nil {
		sub := s.hub.Subscribe(events.Viewer{Admin: true})
		stop := context.AfterFunc(ctx, sub.Close)
		for e := range sub.C { // ends when it falls behind, too
			if t, ok := e.Data.(queue.Event); ok && t.Kind == chapters.KindUpdateSeries && strings.HasPrefix(e.Type, "task.") {
				s.poke()
			}
		}
		stop()
		s.poke()
	}
}

// settle brings the runs in line with their checks.
func (s *Service) settle(ctx context.Context) error {
	var runs []db.UpdateRun
	err := s.st.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		if err := q.LockUpdateRuns(ctx); err != nil {
			return err
		}
		var err error
		runs, err = s.settleIn(ctx, q)
		return err
	})
	if err != nil {
		return err
	}
	s.note(runs)
	return nil
}

// settleIn is settle in a transaction that holds LockUpdateRuns. It returns
// the runs that changed, and those of ids.
func (s *Service) settleIn(ctx context.Context, q *db.Queries, ids ...uuid.UUID) ([]db.UpdateRun, error) {
	var p db.SettleUpdateItemsParams
	for _, r := range s.queue.Rests() {
		if r.Kind == chapters.KindUpdateSeries {
			p.RestKeys, p.RestAsked = append(p.RestKeys, r.Key), append(p.RestAsked, r.Asked)
		}
	}
	seen := make(map[uuid.UUID]bool, len(ids))
	changed, err := q.SettleUpdateItems(ctx, p)
	if err != nil {
		return nil, err
	}
	for _, id := range append(changed, ids...) {
		seen[id] = true
	}
	ids = make([]uuid.UUID, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	return q.CountUpdateRuns(ctx, ids)
}

func (s *Service) note(runs []db.UpdateRun) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range runs {
		s.changed[r.ID] = r
	}
}

// Counts are a run's series by state, and the chapters found.
type Counts struct {
	Queued      int `json:"queued"`
	Checking    int `json:"checking"`
	Waiting     int `json:"waiting"`
	Done        int `json:"done"`
	Failed      int `json:"failed"`
	Skipped     int `json:"skipped"`
	Cancelled   int `json:"cancelled"`
	Total       int `json:"total"`
	NewChapters int `json:"new_chapters"`
}

// CountsOf returns a run's counts.
func CountsOf(r db.UpdateRun) Counts {
	return Counts{
		Queued: int(r.Queued), Checking: int(r.Checking), Waiting: int(r.Waiting), Done: int(r.Done), Failed: int(r.Failed),
		Skipped: int(r.Skipped), Cancelled: int(r.Cancelled), NewChapters: int(r.NewChapters),
		Total: int(r.Queued + r.Checking + r.Waiting + r.Done + r.Failed + r.Skipped + r.Cancelled),
	}
}

// Event is the data of an updates.run event.
type Event struct {
	RunID    uuid.UUID `json:"run_id"`
	Kind     string    `json:"kind"`
	Everyone bool      `json:"everyone"`
	State    string    `json:"state"`
	Counts   Counts    `json:"counts"`
}

// publish tells who may see the runs that changed: a user their own, admins
// those for everyone. What one person's update checks says what they read, so
// it isn't the admins' to see.
func (s *Service) publish() {
	s.mu.Lock()
	changed := s.changed
	s.changed = map[uuid.UUID]db.UpdateRun{}
	s.mu.Unlock()
	for _, r := range changed {
		to := events.Audience{Admins: true}
		if r.UserID.Valid {
			to = events.Audience{Users: []uuid.UUID{r.UserID.UUID}}
		}
		s.hub.Publish("updates.run", Event{RunID: r.ID, Kind: r.Kind, Everyone: !r.UserID.Valid, State: r.State, Counts: CountsOf(r)}, to)
	}
}

// Viewer is who looks at runs.
type Viewer struct {
	UserID uuid.UUID
	Admin  bool
}

// Get returns a run v may see: their own, or as an admin one for everyone.
// Any other is ErrNotFound, also to admins.
func (s *Service) Get(ctx context.Context, v Viewer, id uuid.UUID) (db.UpdateRun, error) {
	r, err := s.st.GetUpdateRun(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return db.UpdateRun{}, ErrNotFound
	}
	if err != nil {
		return db.UpdateRun{}, err
	}
	if (r.UserID.Valid && r.UserID.UUID == v.UserID) || (!r.UserID.Valid && v.Admin) {
		return r, nil
	}
	return db.UpdateRun{}, ErrNotFound
}

// Active returns the run going on for a user (uuid.Nil: for everyone), or nil.
func (s *Service) Active(ctx context.Context, user uuid.UUID) (*db.UpdateRun, error) {
	r, err := s.st.ActiveUpdateRun(ctx, uuid.NullUUID{UUID: user, Valid: user != uuid.Nil})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// Paused says whether chapter checks are paused, so that runs stand still.
func (s *Service) Paused() bool {
	for _, k := range s.queue.State() {
		if k.Kind == chapters.KindUpdateSeries {
			return k.Paused
		}
	}
	return false
}

// Prune deletes old runs, and the lines of runs that ended a while ago.
func (s *Service) Prune(ctx context.Context) (runs, items int64, err error) {
	now := s.now()
	if items, err = s.st.PruneUpdateRunItems(ctx, now.Add(-ItemRetention)); err != nil {
		return 0, 0, err
	}
	runs, err = s.st.PruneUpdateRuns(ctx, now.Add(-RunRetention))
	return runs, items, err
}
