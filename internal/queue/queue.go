// SPDX-License-Identifier: GPL-3.0-or-later

// Package queue runs the server's tasks: one database row per piece of work
// (match a work, check it for updates, download a chapter). Tasks are
// claimed with SKIP LOCKED, hold a lease while they run, retry with
// back-off, and are capped per kind and per limit key (a source), across
// all users' work. Identical live tasks are stored once (dedupe keys).
package queue

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/panelarr/server/internal/events"
	"github.com/panelarr/server/internal/limits"
	"github.com/panelarr/server/internal/metrics"
	"github.com/panelarr/server/internal/redact"
	"github.com/panelarr/server/internal/store"
	"github.com/panelarr/server/internal/store/db"
)

// Task states.
const (
	StateQueued    = "queued"
	StateRunning   = "running"
	StateSucceeded = "succeeded"
	StateFailed    = "failed"
	StateCancelled = "cancelled"
)

// Errors callers map to responses.
var (
	ErrNotFound    = errors.New("queue: task not found")
	ErrNotRetrying = errors.New("queue: only failed or cancelled tasks can be retried")
	ErrFinished    = errors.New("queue: the task has finished")
	ErrUnknownKind = errors.New("queue: unknown task kind")
)

// permanentError fails a task without retrying.
type permanentError struct{ err error }

func (e permanentError) Error() string { return e.err.Error() }
func (e permanentError) Unwrap() error { return e.err }

// Permanent marks err as not worth retrying (bad input, gone for good).
func Permanent(err error) error { return permanentError{err} }

// RetryAfterError asks for the next attempt no sooner than After (e.g. a
// site rate-limited the plugin).
type RetryAfterError struct {
	Err   error
	After time.Duration
}

func (e *RetryAfterError) Error() string { return e.Err.Error() }
func (e *RetryAfterError) Unwrap() error { return e.Err }

// Handler does a task's work and returns a result to keep (or nil).
type Handler func(ctx context.Context, t *Task) (result any, err error)

// Kind configures one kind of task.
type Kind struct {
	Handler Handler
	// Concurrency caps how many of this kind run at once. Default 2.
	Concurrency int
	// MaxAttempts before a task fails. Default 5.
	MaxAttempts int
	// InTurns has the limit keys (sources) take turns where tasks of this kind
	// have the same priority, instead of the oldest task going first: a few
	// sources with a long backlog would otherwise hold every place of the kind
	// until it is done. Each key's own tasks keep their order, also towards
	// those of other kinds.
	InTurns bool
	// LogAttrs gives extra fields for the "task failed" log line, from the
	// task's payload. Keep them to identifiers: no URLs, titles or secrets.
	LogAttrs func(payload []byte) []any
}

// Progress is how far a running task is.
type Progress struct {
	Phase string `json:"phase,omitempty"`
	Done  int64  `json:"done"`
	Total int64  `json:"total,omitempty"`
	Unit  string `json:"unit,omitempty"`
}

// Task is a running task, handed to its handler.
type Task struct {
	db.Task
	q *Queue

	mu        sync.Mutex
	progress  Progress
	lastWrite time.Time
	free      func() // gives the slot of its limit key back, once; nil without one
	answer    Answer
}

// ReleaseSlot gives the slot of the task's limit key back before the task
// ends, for a handler that is done with what the key limits. Callers outside
// the queue (searches, imports) may have it from then on. To the queue the
// task still counts against its key, so no more of the key's tasks run at once
// than it has slots: else a few sources could take the workers of the others.
// The slot can't be taken again: work that needs it once more fails the task,
// and the next attempt waits for its turn in the queue.
func (t *Task) ReleaseSlot() {
	if t.free != nil {
		t.free()
		t.q.poke() // a key with more slots may have a task due
	}
}

// Decode reads the task's payload into v.
func (t *Task) Decode(v any) error { return json.Unmarshal(t.Payload, v) }

// progressEvery throttles progress writes and events.
const progressEvery = time.Second

// SetProgress reports how far the task is. Writes and events are throttled.
func (t *Task) SetProgress(p Progress) {
	t.mu.Lock()
	t.progress = p
	due := time.Since(t.lastWrite) >= progressEvery || (p.Total > 0 && p.Done >= p.Total)
	if due {
		t.lastWrite = time.Now()
	}
	t.mu.Unlock()
	if !due {
		return
	}
	raw, _ := json.Marshal(p)
	if err := t.q.st.SetTaskProgress(context.Background(), db.SetTaskProgressParams{ID: t.ID, Progress: raw}); err != nil {
		t.q.log.Warn("task progress", "task", t.ID, "err", err)
	}
	t.q.publish("task.progress", t.Task, &p)
}

// NewTask is a task to enqueue.
type NewTask struct {
	Kind    string
	Payload any
	// DedupeKey keeps one live (queued or running) task per key.
	DedupeKey string
	// LimitKey caps concurrent tasks per key, e.g. "source:<id>". A task
	// holds one of the key's slots until it ends or calls ReleaseSlot.
	LimitKey  string
	Priority  int32
	CreatedBy uuid.UUID
	// RunAfter delays the task.
	RunAfter time.Time
	// Again: the work asked for must see how things are now (a person's
	// refresh), which a running task with the same key may be too late for.
	// That task then runs once more when it ends. The payload is laid over
	// the live task's, queued or running, except through EnqueueSame.
	Again bool
	// keepPayload leaves the live task's payload as it is, also with Again.
	keepPayload bool
}

// Queue runs tasks.
type Queue struct {
	st      *store.Store
	log     *slog.Logger
	hub     *events.Hub
	limits  *limits.Registry
	metrics *metrics.Metrics

	// Workers caps all running tasks. Default 8.
	Workers int
	// Lease is how long a claimed task stays claimed without a heartbeat. A
	// tenth of it is how often heartbeats are sent and expired tasks of a
	// stopped server are taken back.
	Lease time.Duration
	// Poll is how often the queue looks for due tasks without a wake-up.
	Poll time.Duration
	// Backoff gives the delay before attempt n+1 after n failed attempts.
	Backoff func(attempts int32) time.Duration
	// Rest says when work at a source that keeps failing waits (see rest.go).
	Rest RestRule

	mu      sync.Mutex
	kinds   map[string]Kind
	paused  map[string]bool
	running map[uuid.UUID]*running
	// held are the tasks this queue started and hasn't recorded an end for:
	// they are never taken back, even with a lease that ran out.
	held     map[uuid.UUID]bool
	byKind   map[string]int
	rests    map[restKey]*rest
	atKey    map[string]int       // running tasks per limit key, also those that gave their slot back
	kept     []*limits.Key        // with a slot kept for a task (see claimIn); only Run uses it
	half     map[string]halfPlace // of those, the ones within the half, by limit key; only Run uses it
	turns    map[restKey]uint64   // when a key last had its turn in a kind that takes turns; only Run uses it
	turn     uint64               // counts those turns; only Run uses it
	wake     chan struct{}
	wg       sync.WaitGroup
	runCtx   context.Context //nolint:containedctx // the queue's lifetime
	stopping bool
}

type running struct {
	cancel    context.CancelFunc
	cancelled bool
}

// New returns a queue. hub, lim and m may be nil.
func New(st *store.Store, hub *events.Hub, lim *limits.Registry, m *metrics.Metrics, log *slog.Logger) *Queue {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if lim == nil {
		lim = limits.NewRegistry()
	}
	q := &Queue{
		st: st, hub: hub, limits: lim, metrics: m, log: log,
		Workers: 8, Lease: 5 * time.Minute, Poll: 2 * time.Second, Backoff: DefaultBackoff, Rest: DefaultRest,
		kinds: map[string]Kind{}, paused: map[string]bool{}, running: map[uuid.UUID]*running{}, held: map[uuid.UUID]bool{},
		byKind: map[string]int{}, atKey: map[string]int{}, rests: map[restKey]*rest{}, turns: map[restKey]uint64{}, wake: make(chan struct{}, 1),
	}
	lim.OnQueued(q.poke)
	return q
}

// DefaultBackoff waits 30s, 1m, 2m, … up to an hour, with jitter.
func DefaultBackoff(attempts int32) time.Duration {
	d := 30 * time.Second << min(max(attempts-1, 0), 7)
	d = min(d, time.Hour)
	return d + time.Duration(rand.Int64N(int64(d/5)+1)) //nolint:gosec // jitter, not security
}

// Register adds a task kind. Call before Run.
func (q *Queue) Register(kind string, k Kind) {
	if k.Concurrency < 1 {
		k.Concurrency = 2
	}
	if k.MaxAttempts < 1 {
		k.MaxAttempts = 5
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.kinds[kind] = k
}

// Kinds lists the registered kinds.
func (q *Queue) Kinds() []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]string, 0, len(q.kinds))
	for k := range q.kinds {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func (q *Queue) poke() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// Wake makes the queue look for due tasks now, after some were added in
// another way than Enqueue.
func (q *Queue) Wake() { q.poke() }

// Enqueue adds a task, or returns the live task with the same dedupe key
// (created is then false).
func (q *Queue) Enqueue(ctx context.Context, n NewTask) (db.Task, bool, error) {
	return q.EnqueueWith(ctx, q.st.Queries, n)
}

// ErrDiffers is an EnqueueSame refused because the live task with its dedupe
// key would do something else.
var ErrDiffers = errors.New("queue: a different task with this key is queued or running")

// EnqueueSame is Enqueue for requests that can share a dedupe key and still
// ask for different things. A live task that same accepts is returned as
// usual; otherwise it is returned with ErrDiffers, so the caller can say why
// rather than let the request pass for queued. No request changes the live
// task's payload.
func (q *Queue) EnqueueSame(ctx context.Context, n NewTask, same func(*Task) bool) (db.Task, error) {
	// Looked at first, so a refused request doesn't bring the live task
	// forward; looked at again for one queued in between.
	live, err := q.st.GetLiveTaskByDedupeKey(ctx, n.DedupeKey)
	switch {
	case err == nil && !same(&Task{Task: live}):
		return live, ErrDiffers
	case err != nil && !errors.Is(err, pgx.ErrNoRows):
		return db.Task{}, err
	}
	// Laid over the live task's, the payload would pass same below however
	// that task differed, and change what it does.
	n.keepPayload = true
	t, created, err := q.Enqueue(ctx, n)
	if err == nil && !created && !same(&Task{Task: t}) {
		return t, ErrDiffers
	}
	return t, err
}

// EnqueueWith enqueues with dbq, so the task can join a transaction.
func (q *Queue) EnqueueWith(ctx context.Context, dbq *db.Queries, n NewTask) (db.Task, bool, error) {
	q.mu.Lock()
	k, ok := q.kinds[n.Kind]
	q.mu.Unlock()
	if !ok {
		return db.Task{}, false, fmt.Errorf("%w: %s", ErrUnknownKind, n.Kind)
	}
	payload, err := json.Marshal(n.Payload)
	if err != nil {
		return db.Task{}, false, err
	}
	if n.Payload == nil {
		payload = []byte("{}")
	}
	over := []byte("{}") // over a live task's payload
	if n.Again && !n.keepPayload {
		over = payload
	}
	runAfter := n.RunAfter
	if runAfter.IsZero() {
		runAfter = time.Now()
	}
	createdBy := uuid.NullUUID{UUID: n.CreatedBy, Valid: n.CreatedBy != uuid.Nil}
	for {
		t, err := dbq.InsertTask(ctx, db.InsertTaskParams{
			Kind: n.Kind, Payload: payload, DedupeKey: n.DedupeKey, LimitKey: n.LimitKey, Priority: n.Priority,
			MaxAttempts: int32(k.MaxAttempts), RunAfter: runAfter, CreatedBy: createdBy, //nolint:gosec // small
		})
		if errors.Is(err, pgx.ErrNoRows) {
			// The same work is queued or running: asking again brings a
			// queued one forward.
			hurried, herr := dbq.HurryTask(ctx, db.HurryTaskParams{
				DedupeKey: n.DedupeKey, RunAfter: runAfter, Priority: n.Priority, Payload: over,
			})
			if herr == nil {
				q.poke()
				return hurried, false, nil
			}
			if !errors.Is(herr, pgx.ErrNoRows) {
				return db.Task{}, false, herr
			}
			var live db.Task
			if n.Again {
				live, err = dbq.RunTaskAgain(ctx, db.RunTaskAgainParams{DedupeKey: n.DedupeKey, Payload: over, Priority: n.Priority})
			} else {
				live, err = dbq.GetLiveTaskByDedupeKey(ctx, n.DedupeKey)
			}
			if errors.Is(err, pgx.ErrNoRows) {
				// The live task ended since the insert (or, with Again, went
				// back to the queue): nothing would do the work asked for
				// now, so start over.
				if err := ctx.Err(); err != nil {
					return db.Task{}, false, err
				}
				continue
			}
			return live, false, err
		}
		if err != nil {
			return db.Task{}, false, err
		}
		q.publish("task.queued", t, nil)
		q.poke()
		return t, true, nil
	}
}

// ReleaseKey frees a running task's dedupe key, for a handler that has
// recorded the end of what the key stands for, in dbq's transaction with that
// record: whoever sees the end and asks again gets a new task, rather than
// this one, which only has to return.
func (q *Queue) ReleaseKey(ctx context.Context, dbq *db.Queries, id uuid.UUID) error {
	return dbq.ReleaseTaskKey(ctx, id)
}

// Run claims and runs tasks until ctx ends, then waits for running tasks
// to stop (they see ctx cancelled and go back to the queue).
func (q *Queue) Run(ctx context.Context) error {
	if err := q.takeBack(ctx); err != nil {
		return err
	}
	// Again and again while running: a task of a server stopped moments ago
	// still has its lease when the next one starts.
	sweep := sweeper{every: q.Lease / beatsPerLease, next: time.Now().Add(q.Lease / beatsPerLease)}
	q.mu.Lock()
	q.runCtx = ctx
	q.mu.Unlock()
	t := time.NewTicker(q.Poll)
	defer t.Stop()
	for {
		sweep.run(ctx, time.Now(), q.st.Pool.Ping, q.takeBack, q.log)
		if err := q.claim(ctx); err != nil && ctx.Err() == nil {
			q.log.WarnContext(ctx, "claim tasks", "err", err)
		}
		select {
		case <-ctx.Done():
			q.mu.Lock()
			q.stopping = true
			q.mu.Unlock()
			q.keep(nil) // nothing will take the slots
			q.wg.Wait()
			return nil
		case <-t.C:
		case <-q.wake:
		}
	}
}

// beatsPerLease is how many heartbeats fit into a lease: that many must go
// missing before a running task counts as abandoned.
const beatsPerLease = 10

// takeBack requeues the running tasks whose lease ran out, and fails those
// that were on their last attempt.
func (q *Queue) takeBack(ctx context.Context) error {
	q.mu.Lock()
	held := slices.AppendSeq([]uuid.UUID{}, maps.Keys(q.held))
	q.mu.Unlock()
	tasks, err := q.st.RequeueExpiredTasks(ctx, db.RequeueExpiredTasksParams{
		Held: held, Interrupted: ReasonInterrupted, GaveUp: ReasonGaveUp,
	})
	if err != nil {
		return err
	}
	for _, t := range tasks {
		if t.State == StateFailed {
			q.log.WarnContext(ctx, "task failed", "task", t.ID, "kind", t.Kind, "attempts", t.Attempts, "err", t.LastError)
			q.publish("task.updated", t, nil)
			continue
		}
		q.log.InfoContext(ctx, "interrupted task requeued", "task", t.ID, "kind", t.Kind)
		q.publish("task.queued", t, nil)
	}
	return nil
}

// sweeper says when to take expired tasks back. After the database failed or
// this process stood still, other servers sharing the database may have
// expired leases only because they couldn't renew them: it waits for their
// heartbeats first.
type sweeper struct {
	every time.Duration
	next  time.Time
	hold  bool
}

func (s *sweeper) run(ctx context.Context, now time.Time, ping, take func(context.Context) error, log *slog.Logger) {
	if now.Before(s.next) {
		return
	}
	// Round(0): by the wall clock, which goes on while a machine sleeps.
	late := now.Round(0).Sub(s.next.Round(0)) > s.every
	s.next = now.Add(s.every)
	var err error
	switch {
	case s.hold || late:
		if err = ping(ctx); err == nil {
			s.next = now.Add(2 * s.every)
		}
		s.hold = err != nil
	default:
		err = take(ctx)
		s.hold = err != nil
	}
	if err != nil && ctx.Err() == nil {
		log.WarnContext(ctx, "take back expired tasks", "err", err)
	}
}

// claimBatch is how many due tasks one query of a claim looks at.
const claimBatch = 50

// claimGrace is how long a claim that a shutdown meets may still take.
const claimGrace = 10 * time.Second

type claimed struct {
	task db.Task
	key  *limits.Key
	try  bool // whether its source answers again
}

// halfPlace is the place of a waiting task within the half of the workers and
// places that waiting tasks may hold (see claimIn).
type halfPlace struct {
	kind     string
	priority int32
}

func (q *Queue) claim(ctx context.Context) error {
	if ctx.Err() != nil {
		return nil
	}
	// A shutdown doesn't cut a claim off. One that loses the answer to its
	// commit would leave tasks marked as running with nobody working on them,
	// until their lease ends. Those claimed now start with a cancelled context
	// and go back to the queue.
	cctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	defer context.AfterFunc(ctx, func() { time.AfterFunc(claimGrace, cancel) })()
	q.mu.Lock()
	// The free workers and what each kind runs are taken at the same moment.
	// Else tasks that end during the claim would free places in their kind but
	// no worker, and a kind could take the workers it is meant to leave free.
	free, busy := q.Workers-len(q.running), maps.Clone(q.byKind)
	var kinds []string
	for name, k := range q.kinds {
		if !q.paused[name] && q.byKind[name] < k.Concurrency {
			kinds = append(kinds, name)
		}
	}
	q.mu.Unlock()
	if free <= 0 || len(kinds) == 0 {
		q.keep(nil) // nothing may take the slots now
		return nil
	}
	var (
		started []claimed
		kept    []*limits.Key
		half    = map[string]halfPlace{}
	)
	err := q.st.InTx(cctx, func(dbq *db.Queries, _ pgx.Tx) error {
		var err error
		started, kept, err = q.claimIn(cctx, dbq, kinds, free, busy, half)
		return err
	})
	if err != nil {
		for _, c := range started {
			if c.key != nil {
				c.key.ReleaseQueued()
			}
		}
		q.kept = append(q.kept, kept...)
		q.keep(nil)
		return err
	}
	q.keep(kept)
	q.half = half
	for _, c := range started {
		q.start(c)
	}
	return nil
}

// keep gives up the slots kept by earlier claims, except those of keys.
func (q *Queue) keep(keys []*limits.Key) {
	for _, k := range q.kept {
		if !slices.Contains(keys, k) {
			k.Withdraw()
		}
	}
	q.kept, q.half = keys, nil
}

// claimIn marks up to free due tasks of kinds as running, best first. A kind
// or key that fills up while going through a batch leaves tasks behind in it,
// so it queries again without them until the workers are taken or nothing
// else is due. What was full once stays out for the rest of the claim, even
// if a slot frees meanwhile: a later task must not overtake an earlier one.
//
// A task whose turn it is, but whose key's slots are taken by callers outside
// the queue (searches, imports), has one kept for it when its turn among them
// comes (see limits.Key.Keep), and keeps its worker and its place in the kind
// free until then. Given to another task, they could be taken
// each time a slot frees, and the task would wait for as long as people
// search. At most one task per key waits like this, and the next claim
// decides anew: a task that is due before it takes the worker.
//
// So that a few slow sources can't stop everyone else's work, tasks that wait
// hold at most half of the workers and half of a kind's places. More of them
// wait only where nothing else is due: the claim for a task that comes later
// gives it their place. Half of one is one: a single worker, or the only place
// of a kind, does stay free for a task that waits, as otherwise any long task
// could take it before each time.
//
// A key that has a place in the half keeps it until its slot comes: a task of
// another key counts it as taken, also when it is due before, unless its
// priority is higher. Else a task could lose its place in the key's line to an
// older one again and again, and wait for the whole backlog of other keys.
//
// A key with as many running tasks as slots is full, also when some of them
// gave their slot back (Task.ReleaseSlot): its next task neither takes a slot
// nor has one kept.
//
// Tasks of work that rests (see rest.go) are left out like those of a full key,
// so they take nothing from the others. When a try is due, one of them
// (TryCandidate) joins the candidates at its priority, and the rest stay out.
//
// In a kind that takes turns (Kind.InTurns), the candidates of a priority are
// put in another order first (see takeTurns).
//
// It also returns the keys with a slot kept, and puts those within the half
// into half. On an error it still returns both, to let go of them.
func (q *Queue) claimIn(ctx context.Context, dbq *db.Queries, kinds []string, free int, busy map[string]int, half map[string]halfPlace) (started []claimed, kept []*limits.Key, err error) {
	type waiting struct {
		kind string
		key  *limits.Key
	}
	var (
		perKind, keptOf = map[string]int{}, map[string]int{}
		startedAt       = map[string]int{}
		behind          []waiting // those over the half
	)
	// The places in the half from the claim before, until this one comes to
	// their key.
	had := maps.Clone(q.half)
	fitsAt := func(name string, key *limits.Key) bool {
		q.mu.Lock()
		defer q.mu.Unlock()
		return q.atKey[name]+startedAt[name] < key.Slots()
	}
	fits := func(kind string) bool {
		q.mu.Lock()
		defer q.mu.Unlock()
		return busy[kind]+perKind[kind] < q.kinds[kind].Concurrency
	}
	// overHalf tells whether a task would be one too many. To a newcomer the
	// places of others are taken, unless its priority is higher.
	overHalf := func(kind string, priority int32, newcomer bool) bool {
		n, ofKind := len(kept), keptOf[kind]
		if newcomer {
			for _, p := range had {
				if p.priority >= priority {
					n++
					if p.kind == kind {
						ofKind++
					}
				}
			}
		}
		q.mu.Lock()
		defer q.mu.Unlock()
		return n >= max(1, q.Workers/2) || ofKind >= max(1, q.kinds[kind].Concurrency/2)
	}
	keep := func(w waiting) bool {
		ok := w.key.Keep()
		if ok {
			kept = append(kept, w.key)
			perKind[w.kind]++
			keptOf[w.kind]++
		}
		return ok
	}
	fullKinds, fullKeys := map[string]bool{}, map[string]bool{}
	// A key with as many running tasks as slots is full from the start, also
	// when limits.Full doesn't list it because some gave their slot back: else
	// its waiting tasks would fill a batch before it is left out.
	q.mu.Lock()
	atKey := maps.Clone(q.atKey)
	q.mu.Unlock()
	for name, n := range atKey {
		if n >= q.limits.For(name).Slots() {
			fullKeys[name] = true
		}
	}
	rests := q.restView()
	var tries []db.Task
	for work, asked := range rests.due {
		if !slices.Contains(kinds, work.kind) || fullKeys[work.key] || !fits(work.kind) {
			continue
		}
		pick := db.TryCandidateParams{Kind: work.kind, LimitKey: work.key, Asked: asked}
		// Picking the try reads every waiting task of the source: only once it
		// has a slot free. Until then any of them stands in line for one.
		var (
			t   db.Task
			err error
		)
		if q.limits.For(work.key).Free() {
			t, err = dbq.TryCandidate(ctx, pick)
		} else {
			t, err = dbq.AnyTryCandidate(ctx, db.AnyTryCandidateParams(pick))
		}
		if errors.Is(err, pgx.ErrNoRows) {
			continue // none waits
		}
		if err != nil {
			return started, kept, err
		}
		tries = append(tries, t)
	}
	for more := true; more; {
		for _, k := range q.limits.Full() {
			fullKeys[k] = true
		}
		kinds = slices.DeleteFunc(kinds, func(k string) bool { return fullKinds[k] })
		if len(kinds) == 0 {
			break
		}
		keys := slices.AppendSeq([]string{}, maps.Keys(fullKeys))
		cands, err := dbq.ClaimCandidates(ctx, db.ClaimCandidatesParams{
			Kinds: kinds, FullKeys: keys, Lim: claimBatch, RestKinds: rests.kinds, RestKeys: rests.keys, RestAsked: rests.asked,
		})
		if err != nil {
			return started, kept, err
		}
		more = len(cands) == claimBatch
		if err := q.takeTurns(ctx, dbq, cands, kinds, keys, rests, func(kind string) int {
			return q.kinds[kind].Concurrency - busy[kind] - perKind[kind]
		}); err != nil {
			return started, kept, err
		}
		// Behind what a person asked for, ahead of the other work of its
		// priority.
		for _, t := range tries {
			i := slices.IndexFunc(cands, func(c db.Task) bool { return c.Priority <= t.Priority })
			if i < 0 {
				i = len(cands)
			}
			cands = slices.Insert(cands, i, t)
		}
		tries = nil
		for _, c := range cands {
			if len(started)+len(kept) >= free {
				return started, kept, nil
			}
			if fullKinds[c.Kind] || fullKeys[c.LimitKey] {
				continue
			}
			if !fits(c.Kind) {
				fullKinds[c.Kind] = true
				continue
			}
			asked, due := rests.due[restKey{c.Kind, c.LimitKey}]
			try := due && !askedSince(&c, asked)
			var key *limits.Key
			if c.LimitKey != "" {
				key = q.limits.For(c.LimitKey)
				_, held := had[c.LimitKey]
				delete(had, c.LimitKey)
				if !fitsAt(c.LimitKey, key) {
					fullKeys[c.LimitKey] = true
					continue
				}
				if !key.TryAcquire() {
					fullKeys[c.LimitKey] = true
					if w := (waiting{c.Kind, key}); overHalf(c.Kind, c.Priority, !held) {
						behind = append(behind, w)
					} else if keep(w) {
						half[c.LimitKey] = halfPlace{c.Kind, c.Priority}
					}
					continue
				}
			}
			t, err := dbq.StartTask(ctx, db.StartTaskParams{ID: c.ID, LeaseSeconds: q.Lease.Seconds()})
			if err != nil {
				if key != nil {
					key.ReleaseQueued()
				}
				return started, kept, err
			}
			perKind[c.Kind]++
			startedAt[c.LimitKey]++
			if q.kinds[c.Kind].InTurns {
				// Also when the claim fails after all: then the others go first.
				q.turn++
				q.turns[restKey{c.Kind, c.LimitKey}] = q.turn
			}
			started = append(started, claimed{task: t, key: key, try: try})
		}
	}
	for _, w := range behind {
		if len(started)+len(kept) < free && fits(w.kind) {
			keep(w)
		}
	}
	return started, kept, nil
}

// takeTurns changes the order of the candidates whose kind takes turns. Of those
// with the same priority, the first is one of the key whose last turn is
// longest ago, and so on; a key comes a second time after all others came once.
// A turn is a task that started. Keys that had none since the server started go
// first, the one with the oldest task before the others.
//
// The tasks of such a kind and priority only change places among themselves, so
// one whose turn it is goes where the oldest of them stood. That can be before
// an older task of another key and kind, and the oldest keeps its place for
// later. It is never before an older task of its own key and priority that may
// run, such as a check at the same source: where the key has one slot, each of
// its downloads would take it first. Such a key has its turn behind that task,
// and until then the next key has it.
//
// The places in a full batch may all be one key's, so the first tasks of each
// key are looked up, as many as could start now. The candidates after them keep
// their order.
func (q *Queue) takeTurns(ctx context.Context, dbq *db.Queries, cands []db.Task, kinds, full []string, rests *restView, places func(kind string) int) error {
	type group struct {
		kind     string
		priority int32
	}
	at := map[group][]int{}            // the places in cands
	priorities := map[string][]int32{} // of each kind that takes turns
	for i, c := range cands {
		if !q.kinds[c.Kind].InTurns {
			continue
		}
		g := group{c.Kind, c.Priority}
		if at[g] == nil {
			priorities[c.Kind] = append(priorities[c.Kind], c.Priority)
		}
		at[g] = append(at[g], i)
	}
	seen := make([]uuid.UUID, len(cands))
	for i, c := range cands {
		seen[i] = c.ID
	}
	for kind, ps := range priorities {
		others := slices.DeleteFunc(slices.Clone(kinds), func(k string) bool { return k == kind })
		first, err := dbq.FirstOfEachSource(ctx, db.FirstOfEachSourceParams{
			Kind: kind, Priorities: ps, FullKeys: full, Each: int64(places(kind)), OtherKinds: others, Seen: seen,
			RestKinds: rests.kinds, RestKeys: rests.keys, RestAsked: rests.asked,
		})
		if err != nil {
			return err
		}
		for _, p := range ps {
			type inLine struct {
				task  db.Task
				nth   int // of its key
				after int // the place in cands of the last task it may not pass, or -1
			}
			var line []inLine
			of, known := map[string]int{}, map[uuid.UUID]bool{}
			// A task that isn't among the candidates comes after all of them.
			after := func(t *db.Task) int {
				last := -1
				for i, c := range cands {
					if c.ID == t.ID {
						break
					}
					if c.LimitKey == t.LimitKey && c.LimitKey != "" && c.Kind != kind {
						last = i
					}
				}
				return last
			}
			for _, t := range first {
				if t.Priority == p {
					line = append(line, inLine{t, of[t.LimitKey], after(&t)})
					of[t.LimitKey]++
					known[t.ID] = true
				}
			}
			slices.SortStableFunc(line, func(a, b inLine) int {
				return cmp.Or(cmp.Compare(a.nth, b.nth),
					cmp.Compare(q.turns[restKey{kind, a.task.LimitKey}], q.turns[restKey{kind, b.task.LimitKey}]))
			})
			places := at[group{kind, p}]
			for _, i := range places {
				if !known[cands[i].ID] {
					line = append(line, inLine{task: cands[i], after: after(&cands[i])})
				}
			}
			for _, i := range places {
				// There always is one: of the tasks that stood at this place and
				// before it, which may all come here, one is left.
				n := slices.IndexFunc(line, func(l inLine) bool { return l.after < i })
				cands[i] = line[n].task
				line = slices.Delete(line, n, n+1)
			}
		}
	}
	return nil
}

func (q *Queue) start(c claimed) {
	t, key := c.task, c.key
	q.mu.Lock()
	base := q.runCtx
	k := q.kinds[t.Kind]
	ctx, cancel := context.WithCancel(base)
	r := &running{cancel: cancel}
	q.running[t.ID] = r
	q.held[t.ID] = true
	q.byKind[t.Kind]++
	if key != nil {
		q.atKey[t.LimitKey]++
	}
	if r := q.rests[restKey{t.Kind, t.LimitKey}]; c.try && r != nil && r.resting() {
		r.trying = t.ID
	}
	q.wg.Add(1)
	q.mu.Unlock()

	go func() {
		defer q.wg.Done()
		defer cancel()
		q.metrics.TaskStarted(t.Kind)
		q.publish("task.started", t, nil)
		begin := time.Now()

		hbDone := make(chan struct{})
		go q.heartbeat(t.ID, hbDone)
		task := &Task{Task: t, q: q}
		if key != nil {
			task.free = sync.OnceFunc(key.ReleaseQueued)
		}
		result, err := q.call(ctx, k.Handler, task)
		close(hbDone)
		if key != nil {
			task.free()
		}

		q.mu.Lock()
		wasCancelled := r.cancelled
		shuttingDown := q.stopping || base.Err() != nil
		delete(q.running, t.ID)
		q.byKind[t.Kind]--
		if q.atKey[t.LimitKey]--; q.atKey[t.LimitKey] <= 0 {
			delete(q.atKey, t.LimitKey)
		}
		q.mu.Unlock()

		task.mu.Lock()
		answer := task.answer
		task.mu.Unlock()
		if err != nil && (wasCancelled || shuttingDown) {
			answer = AskedNothing // cut off
		}
		outcome := q.finish(t, result, err, answer, wasCancelled, shuttingDown)
		q.mu.Lock()
		delete(q.held, t.ID)
		q.mu.Unlock()
		q.metrics.TaskEnded(t.Kind, outcome, time.Since(begin))
		q.poke()
	}()
}

// call runs a handler, turning a panic into a failure.
func (q *Queue) call(ctx context.Context, h Handler, t *Task) (result any, err error) {
	defer func() {
		if v := recover(); v != nil {
			err = Permanent(fmt.Errorf("panic: %v", v))
		}
	}()
	return h(ctx, t)
}

// heartbeat renews the task's lease until its handler returns, also after
// it was asked to stop: until then it is still running.
func (q *Queue) heartbeat(id uuid.UUID, done <-chan struct{}) {
	t := time.NewTicker(q.Lease / beatsPerLease)
	defer t.Stop()
	for {
		select {
		case <-done:
			return
		case <-t.C:
			ctx, cancel := context.WithTimeout(context.Background(), q.Lease/3)
			err := q.st.ExtendTaskLease(ctx, db.ExtendTaskLeaseParams{ID: id, LeaseSeconds: q.Lease.Seconds()})
			cancel()
			if err != nil {
				q.log.Warn("extend task lease", "task", id, "err", err)
			}
		}
	}
}

// finish records how an attempt ended and returns the outcome label.
func (q *Queue) finish(t db.Task, result any, err error, answer Answer, cancelled, shuttingDown bool) string {
	ctx := context.Background()
	rests, waitToo := q.learn(&t, answer, err)
	q.waitWithRest(ctx, waitToo...)
	var (
		out     db.Task
		outcome string
		ferr    error
	)
	switch {
	case err == nil:
		raw, _ := json.Marshal(result)
		if result == nil {
			raw = nil
		}
		out, ferr = q.st.FinishTask(ctx, db.FinishTaskParams{ID: t.ID, State: StateSucceeded, Result: raw})
		outcome = StateSucceeded
	case cancelled:
		out, ferr = q.st.FinishTask(ctx, db.FinishTaskParams{ID: t.ID, State: StateCancelled, LastError: ReasonCancelled})
		outcome = StateCancelled
	case shuttingDown:
		// Not the task's fault: run it again after the restart, without
		// counting this attempt against it.
		out, ferr = q.st.UnclaimTask(ctx, t.ID)
		outcome = "interrupted"
	case rests:
		// Every other task there would fail the same way: this one waits with
		// them, without counting the attempt.
		out, ferr = q.st.WaitTask(ctx, db.WaitTaskParams{ID: t.ID, LastError: pgtype.Text{String: truncate(err.Error()), Valid: true}})
		outcome = "waiting"
	default:
		var perm permanentError
		if errors.As(err, &perm) || t.Attempts >= t.MaxAttempts {
			out, ferr = q.st.FinishTask(ctx, db.FinishTaskParams{ID: t.ID, State: StateFailed, LastError: truncate(err.Error())})
			outcome = StateFailed
			break
		}
		delay := q.Backoff(t.Attempts)
		var ra *RetryAfterError
		if errors.As(err, &ra) && ra.After > delay {
			delay = ra.After
		}
		out, ferr = q.st.RetryTaskLater(ctx, db.RetryTaskLaterParams{ID: t.ID, LastError: truncate(err.Error()), RunAfter: time.Now().Add(delay)})
		outcome = "retried"
	}
	if ferr != nil {
		q.log.Error("record task outcome", "task", t.ID, "err", ferr)
		return outcome
	}
	if out.State == StateFailed {
		outcome = StateFailed // also one that was to be tried again, but may not
	}
	if outcome == StateFailed {
		args := []any{"task", t.ID, "kind", t.Kind, "attempts", t.Attempts, "err", err}
		if k, ok := q.kinds[t.Kind]; ok && k.LogAttrs != nil {
			args = append(args, k.LogAttrs(t.Payload)...)
		}
		q.log.Warn("task failed", args...)
	}
	q.publish("task.updated", out, nil)
	if out.State == StateFailed && answer == NoAnswer && q.gaveUp(&t) {
		q.waitWithRest(ctx, t.ID)
	}
	return outcome
}

// truncate keeps the beginning and the end of a long error, cleaned first so
// that the cut can't leave half of a credential. A shorter one is stored as it
// came.
func truncate(s string) string {
	if len(s) <= 2000 {
		return s
	}
	return redact.Shorten(redact.Clean(s), 500, 1500)
}

// Cancel stops a queued or running task.
func (q *Queue) Cancel(ctx context.Context, id uuid.UUID) (db.Task, error) {
	q.mu.Lock()
	r, isRunning := q.running[id]
	if isRunning {
		r.cancelled = true
		r.cancel()
	}
	q.mu.Unlock()
	if isRunning {
		return q.Get(ctx, id)
	}
	t, err := q.st.CancelQueuedTask(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		cur, gerr := q.Get(ctx, id)
		if gerr != nil {
			return db.Task{}, gerr
		}
		return cur, ErrFinished
	}
	if err != nil {
		return db.Task{}, err
	}
	q.publish("task.updated", t, nil)
	return t, nil
}

// Retry queues a failed or cancelled task again, for a person: it runs ahead of
// background work, and also at a source that rests.
func (q *Queue) Retry(ctx context.Context, id uuid.UUID) (db.Task, error) {
	t, err := q.st.RequeueTask(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		if _, gerr := q.Get(ctx, id); gerr != nil {
			return db.Task{}, gerr
		}
		return db.Task{}, ErrNotRetrying
	}
	if err != nil {
		if isUniqueViolation(err) {
			// A live task for the same work exists already.
			return db.Task{}, ErrNotRetrying
		}
		return db.Task{}, err
	}
	q.publish("task.queued", t, nil)
	q.poke()
	return t, nil
}

// Get returns a task.
func (q *Queue) Get(ctx context.Context, id uuid.UUID) (db.Task, error) {
	t, err := q.st.GetTask(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return db.Task{}, ErrNotFound
	}
	return t, err
}

// SetPaused pauses or resumes a kind: queued tasks of a paused kind wait;
// running ones finish.
func (q *Queue) SetPaused(kind string, paused bool) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if _, ok := q.kinds[kind]; !ok {
		return fmt.Errorf("%w: %s", ErrUnknownKind, kind)
	}
	if paused {
		q.paused[kind] = true
	} else {
		delete(q.paused, kind)
	}
	if !paused {
		select {
		case q.wake <- struct{}{}:
		default:
		}
	}
	return nil
}

// KindState is a kind's live state.
type KindState struct {
	Kind        string
	Paused      bool
	Running     int
	Concurrency int
}

// State returns each kind's live state.
func (q *Queue) State() []KindState {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]KindState, 0, len(q.kinds))
	for name, k := range q.kinds {
		out = append(out, KindState{Kind: name, Paused: q.paused[name], Running: q.byKind[name], Concurrency: k.Concurrency})
	}
	slices.SortFunc(out, func(a, b KindState) int {
		if a.Kind < b.Kind {
			return -1
		}
		if a.Kind > b.Kind {
			return 1
		}
		return 0
	})
	return out
}

// Event is the data of task events.
type Event struct {
	ID        uuid.UUID `json:"id"`
	Kind      string    `json:"kind"`
	State     string    `json:"state"`
	Attempts  int32     `json:"attempts"`
	LastError string    `json:"last_error,omitempty"`
	Progress  *Progress `json:"progress,omitempty"`
}

// publish tells admins and the task's creator about a change.
func (q *Queue) publish(typ string, t db.Task, p *Progress) {
	to := events.Audience{Admins: true}
	if t.CreatedBy.Valid {
		to.Users = []uuid.UUID{t.CreatedBy.UUID}
	}
	q.hub.Publish(typ, Event{ID: t.ID, Kind: t.Kind, State: t.State, Attempts: t.Attempts, LastError: t.LastError, Progress: p}, to)
}

func isUniqueViolation(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23505"
}
