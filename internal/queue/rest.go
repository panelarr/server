// SPDX-License-Identifier: GPL-3.0-or-later

package queue

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/panelarr/server/internal/store/db"
)

// A kind's work at a limit key (a source) rests after a number of failures in
// a row: its background tasks wait in the queue, and one of them now and then
// tries whether the source answers again. Kinds are counted apart, as a source
// whose chapter lists fail may still be searched. The rules are in
// docs/configuration.md, "When a source keeps failing".
//
// The state lives in memory: a restart forgets it and finds out again. The
// tasks themselves stay queued as they are, so nothing has to be put back.

// Answer is what an attempt at a task learned about its limit key.
type Answer int

const (
	// AskedNothing: the attempt ended before it asked, or the failure was the
	// server's own.
	AskedNothing Answer = iota
	// Answered ends a count of failures and a rest.
	Answered
	// AboutOne is a failure that says nothing about other tasks, such as a
	// series that is gone: neither a failure nor a success of the key.
	AboutOne
	// NoAnswer is a failure other tasks would meet too.
	NoAnswer
)

// Answer says what this attempt learned about its limit key; the last call
// counts. A kind that never calls it never rests.
func (t *Task) Answer(a Answer) {
	t.mu.Lock()
	t.answer = a
	t.mu.Unlock()
}

// RestRule says when a kind's work at a limit key rests, and for how long.
type RestRule struct {
	// After is how many failures in a row start a rest.
	After int
	// First is the wait before the first try; each one that fails doubles it,
	// up to Longest.
	First, Longest time.Duration
}

// DefaultRest is the rule unless Queue.Rest is changed.
var DefaultRest = RestRule{After: 10, First: time.Minute, Longest: time.Hour}

type restKey struct{ kind, key string }

// rest counts the failures of a kind's work at a limit key, and is its rest
// once since is set.
type rest struct {
	failed int
	gaveUp []uuid.UUID // the tasks among those failures that failed for good
	// asked is when the latest attempt that failed began, by the database's
	// clock: the failure answers what people asked for until then.
	asked  time.Time
	reason string

	since time.Time
	wait  time.Duration
	next  time.Time
	// early: the next try was brought forward (TryNow), so its failure doesn't
	// make the wait longer.
	early  bool
	trying uuid.UUID
}

func (r *rest) resting() bool { return !r.since.IsZero() }

// askedSince says whether a person asked for a task after the latest failed
// attempt began. It is then tried during a rest too. ClaimCandidates,
// UpdateChecksOf and CountAtRest have the same rule.
func askedSince(t *db.Task, asked time.Time) bool {
	return t.Priority > 0 && t.UpdatedAt.After(asked)
}

// Rest is a kind's work at a limit key that rests.
type Rest struct {
	Kind, Key string
	Since     time.Time
	// Reason is the latest failure, as the task has it.
	Reason string
	// NextTry is when a task may try again; zero while one does.
	NextTry time.Time
	// Asked: what people asked for later than this doesn't wait.
	Asked time.Time
}

// Rests lists what rests, sorted by kind and key.
func (q *Queue) Rests() []Rest {
	q.mu.Lock()
	defer q.mu.Unlock()
	var out []Rest
	for k, r := range q.rests {
		if !r.resting() {
			continue
		}
		v := Rest{Kind: k.kind, Key: k.key, Since: r.since, Reason: r.reason, Asked: r.asked}
		if r.trying == uuid.Nil {
			v.NextTry = r.next
		}
		out = append(out, v)
	}
	slices.SortFunc(out, func(a, b Rest) int {
		if c := strings.Compare(a.Kind, b.Kind); c != 0 {
			return c
		}
		return strings.Compare(a.Key, b.Key)
	})
	return out
}

// AtRest says whether a kind's work at a key rests with no try running or due.
func (q *Queue) AtRest(kind, key string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	r := q.rests[restKey{kind, key}]
	return r != nil && r.resting() && r.trying == uuid.Nil && r.next.After(time.Now())
}

// TryNow brings the next try of a kind's work at a key forward to now: there
// is a sign that it answers again, or a person wants to know.
func (q *Queue) TryNow(kind, key string) {
	q.mu.Lock()
	r := q.rests[restKey{kind, key}]
	due := r != nil && r.resting() && r.trying == uuid.Nil
	if due {
		r.next, r.early = time.Now(), true
	}
	q.mu.Unlock()
	if due {
		q.poke()
	}
}

// EndRests ends the rests at a key and forgets its failures: it stopped being
// used, or is used again.
func (q *Queue) EndRests(key string) {
	q.mu.Lock()
	maps.DeleteFunc(q.rests, func(k restKey, _ *rest) bool { return k.key == key })
	q.mu.Unlock()
	q.poke()
}

// Waits says whether a task's work rests and the task waits for that to end:
// no person asked for it since the latest failure.
func (q *Queue) Waits(t *db.Task) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	r := q.rests[restKey{t.Kind, t.LimitKey}]
	return r != nil && r.resting() && !askedSince(t, r.asked)
}

// restView is what a claim has to know about the rests.
type restView struct {
	// The work whose waiting tasks are left out, in the form of the query.
	kinds, keys []string
	asked       []time.Time
	// due is the work of which one waiting task may try (TryCandidate), and
	// since when what was asked for doesn't count.
	due map[restKey]time.Time
}

func (q *Queue) restView() *restView {
	q.mu.Lock()
	defer q.mu.Unlock()
	v := &restView{due: map[restKey]time.Time{}}
	now := time.Now()
	for k, r := range q.rests {
		if !r.resting() {
			continue
		}
		v.kinds, v.keys, v.asked = append(v.kinds, k.kind), append(v.keys, k.key), append(v.asked, r.asked)
		if r.trying == uuid.Nil && !r.next.After(now) {
			v.due[k] = r.asked
		}
	}
	return v
}

// learn records what an attempt that ended learned. It says whether the work
// rests now, so that the failed task waits with the others, and which tasks
// that failed for good before the rest began are to wait too.
func (q *Queue) learn(t *db.Task, a Answer, err error) (rests bool, waitToo []uuid.UUID) {
	if t.LimitKey == "" {
		return false, nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	k := restKey{t.Kind, t.LimitKey}
	r := q.rests[k]
	tried := r != nil && r.trying == t.ID
	if tried {
		r.trying = uuid.Nil
	}
	now := time.Now()
	switch a {
	case AskedNothing: // a try is still due
	case Answered:
		if r != nil && r.resting() {
			q.log.Info("the source answers again", "kind", k.kind, "limit_key", k.key, "rested", now.Sub(r.since).Round(time.Second))
		}
		delete(q.rests, k)
	case AboutOne:
		// The source has answered, so a try needn't wait long for the next
		// one. Not at once: they may all be like this.
		if tried {
			r.next, r.early = now.Add(q.Rest.First), false
		}
	case NoAnswer:
		if err == nil {
			break
		}
		if r == nil {
			r = &rest{}
			q.rests[k] = r
		}
		r.failed++
		r.reason = truncate(err.Error())
		if t.StartedAt != nil && t.StartedAt.After(r.asked) {
			r.asked = *t.StartedAt
		}
		switch {
		case !r.resting():
			if r.failed < q.Rest.After {
				return false, nil
			}
			r.since, r.wait = now, q.Rest.First
			waitToo, r.gaveUp = r.gaveUp, nil
			q.log.Warn("the source keeps failing: this work waits until it answers", "kind", k.kind, "limit_key", k.key, "failures", r.failed, "err", err)
		case !tried:
			return true, nil // begun before the rest, or asked for by a person
		case !r.early:
			r.wait = min(2*r.wait, q.Rest.Longest)
		}
		r.early = false
		wait := r.wait
		var ra *RetryAfterError
		if errors.As(err, &ra) {
			wait = max(wait, ra.After)
		}
		r.next = now.Add(wait)
		return true, waitToo
	}
	return false, nil
}

// gaveUp notes that a task failed for good without an answer, so that a rest
// that begins later takes it along. One that began meanwhile takes it now:
// the answer is then true.
func (q *Queue) gaveUp(t *db.Task) (rests bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	r := q.rests[restKey{t.Kind, t.LimitKey}]
	switch {
	case r == nil:
		return false // it answered since
	case r.resting():
		return true
	}
	r.gaveUp = append(r.gaveUp, t.ID)
	return false
}

// waitWithRest lets tasks that failed for good wait for the end of a rest.
func (q *Queue) waitWithRest(ctx context.Context, ids ...uuid.UUID) {
	for _, id := range ids {
		t, err := q.st.WaitTask(ctx, db.WaitTaskParams{ID: id})
		switch {
		case err == nil:
			q.publish("task.queued", t, nil)
		case errors.Is(err, pgx.ErrNoRows), isUniqueViolation(err):
			// Queued again or removed meanwhile, or another task does the
			// same work.
		default:
			q.log.Error("let a failed task wait", "task", id, "err", err)
		}
	}
}
