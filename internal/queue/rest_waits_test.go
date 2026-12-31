// SPDX-License-Identifier: GPL-3.0-or-later

package queue_test

import (
	"testing"
	"time"

	"github.com/panelarr/server/internal/queue"
	"github.com/panelarr/server/internal/store/db"
)

// A task waits for a rest to end unless its kind's work at its limit key
// doesn't rest, or a person asked for it since the latest failure.
func TestWaits(t *testing.T) {
	t.Parallel()
	f, s := newSite(t, queue.RestRule{After: 1, First: time.Hour, Longest: time.Hour})
	s.answer(kindCheck, badSource, unreadable)
	f.add(t, kindCheck, badSource, 0, 0)
	f.start(t)
	f.rests(t, kindCheck, badSource)
	asked := f.q.Rests()[0].Asked
	for name, c := range map[string]struct {
		task  db.Task
		waits bool
	}{
		"background":         {db.Task{Kind: kindCheck, LimitKey: badSource, UpdatedAt: asked.Add(time.Second)}, true},
		"asked for before":   {db.Task{Kind: kindCheck, LimitKey: badSource, Priority: 10, UpdatedAt: asked.Add(-time.Second)}, true},
		"asked for since":    {db.Task{Kind: kindCheck, LimitKey: badSource, Priority: 10, UpdatedAt: asked.Add(time.Second)}, false},
		"another source's":   {db.Task{Kind: kindCheck, LimitKey: goodSource}, false},
		"another kind of it": {db.Task{Kind: kindSearch, LimitKey: badSource}, false},
	} {
		if got := f.q.Waits(&c.task); got != c.waits {
			t.Errorf("%s: waits %v", name, got)
		}
	}
}
