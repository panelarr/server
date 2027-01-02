// SPDX-License-Identifier: GPL-3.0-or-later

package library

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/panelarr/server/internal/auth"
	"github.com/panelarr/server/internal/events"
	"github.com/panelarr/server/internal/store/db"
)

// judgeTimeout is how long finding out who may see a work may take before
// its events are given up.
const judgeTimeout = 10 * time.Second

// announcer holds the events about works that wait to be judged and sent, in
// the order they were announced. It runs only while some wait.
type announcer struct {
	mu      sync.Mutex
	pending []announcement
	running bool
}

type announcement struct {
	workID  uuid.UUID
	notices []events.Notice
}

// Announce sends events about a work to those connected who each notice's
// audience names and who may see the work as it is when the events are sent.
// It returns at once and never fails the caller: who may see the work is read
// afterwards, on one connection, whatever the number of callers. Nobody is
// told when that can't be read.
func (s *Service) Announce(workID uuid.UUID, notices ...events.Notice) {
	if s.hub == nil || s.hub.Subscribers() == 0 {
		return
	}
	a := &s.announcing
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pending = append(a.pending, announcement{workID: workID, notices: notices})
	if !a.running {
		a.running = true
		go s.sendAnnouncements()
	}
}

func (s *Service) sendAnnouncements() {
	a := &s.announcing
	for {
		a.mu.Lock()
		if len(a.pending) == 0 {
			a.pending, a.running = nil, false
			a.mu.Unlock()
			return
		}
		next := a.pending[0]
		a.pending[0] = announcement{}
		a.pending = a.pending[1:]
		a.mu.Unlock()
		s.send(next)
	}
}

func (s *Service) send(a announcement) {
	ctx, cancel := context.WithTimeout(context.Background(), judgeTimeout)
	defer cancel()
	seeing, err := s.seeing(ctx, a.workID, s.hub.Users())
	if err != nil {
		s.log.WarnContext(ctx, "who may see the work", "work", a.workID, "err", err)
		return
	}
	for _, n := range a.notices {
		var to []uuid.UUID
		for _, v := range seeing {
			if n.To.Allows(v) {
				to = append(to, v.UserID)
			}
		}
		if len(to) > 0 {
			s.hub.Publish(n.Type, n.Data, events.Audience{Users: to})
		}
	}
}

// seeing returns those of the users who may see a work, each with the role
// they have now (a stream may have opened with another one).
func (s *Service) seeing(ctx context.Context, workID uuid.UUID, userIDs []uuid.UUID) ([]events.Viewer, error) {
	if len(userIDs) == 0 {
		return nil, nil
	}
	w, err := s.st.GetWork(ctx, workID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	attached, err := s.attachedSources(ctx, []uuid.UUID{workID})
	if err != nil {
		return nil, err
	}
	users, err := s.st.UsersByID(ctx, userIDs)
	if err != nil {
		return nil, fmt.Errorf("users: %w", err)
	}
	followers, err := s.st.LibraryUserIDs(ctx, workID)
	if err != nil {
		return nil, fmt.Errorf("library users: %w", err)
	}
	// Without the metadata service there are no limits of the instance.
	var hideUnknown bool
	var maxRating string
	if s.meta != nil {
		hideUnknown, maxRating = s.meta.HideUnknown(ctx), s.meta.MaxRating(ctx)
	}
	var out []events.Viewer
	for _, u := range users {
		v := ViewerOf(u, hideUnknown)
		v.MaxRating = maxRating
		if !u.Disabled && v.maySee(w, attached[workID], slices.Contains(followers, u.ID)) {
			out = append(out, events.Viewer{UserID: u.ID, Admin: u.Role == auth.RoleAdmin})
		}
	}
	return out, nil
}

// maySee is the rule of Get: whether v may see a work, which follows says is
// in their library or not.
func (v Viewer) maySee(w db.Work, attached []string, follows bool) bool {
	v.own, v.attached = false, nil
	if follows {
		return v.InOwnLibrary(attached).Visible(w, attached)
	}
	return v.Visible(w, attached) && v.InstanceAllows(w.ContentRating)
}
