// SPDX-License-Identifier: GPL-3.0-or-later

package joins

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/panelarr/server/internal/store/db"
)

// What a list can be narrowed to. FilterOpen is what isn't decided: safe,
// held and queued.
const (
	FilterOpen   = "open"
	FilterSafe   = "safe"
	FilterHeld   = "held"
	FilterQueued = "queued"
	FilterApart  = "apart"
	FilterJoined = "joined"
)

// Side is what one work of a pair has, as numbers: never who.
type Side struct {
	WorkID uuid.UUID
	Title  string
	// Nil once the pair is joined.
	Counts *db.JoinSidesRow
}

// Pair is a pair as listed.
type Pair struct {
	db.WorkJoin
	// State is one of found, asked, apart and joined.
	State        string
	Kept, Joined Side
	// Revision goes back with a request to join the pair; empty for joined
	// pairs.
	Revision string
}

// Cursor is where a page ended.
type Cursor struct {
	At time.Time
	ID uuid.UUID
}

// List returns up to limit pairs, newest first (joined ones by when they were
// joined), and where the next page starts (nil at the end). The reasons of the
// pairs it returns are looked at again.
func (s *Service) List(ctx context.Context, filter string, after *Cursor, limit int) ([]Pair, *Cursor, error) {
	p := db.ListJoinsParams{Filter: filter, Lim: int32(limit + 1)} //nolint:gosec // bounded by the caller
	if after != nil {
		p.BeforeAt, p.BeforeID = &after.At, nullID(after.ID)
	}
	rows, err := s.st.ListJoins(ctx, p)
	if err != nil {
		return nil, nil, err
	}
	var next *Cursor
	if len(rows) > limit {
		rows = rows[:limit]
		next = &Cursor{At: rows[limit-1].SortedAt, ID: rows[limit-1].WorkJoin.ID}
	}
	var works []uuid.UUID
	out := make([]Pair, 0, len(rows))
	for _, r := range rows {
		j := r.WorkJoin
		pair := Pair{
			WorkJoin: j, State: r.Effective,
			Kept:   Side{WorkID: j.KeptWorkID, Title: r.KeptNow},
			Joined: Side{WorkID: j.JoinedWorkID, Title: r.JoinedNow},
		}
		if r.Effective != StateJoined {
			reasons, revision, err := s.look(ctx, j.ID)
			switch {
			case errors.Is(err, ErrGone):
				continue // changed since the page was read
			case err != nil:
				return nil, nil, err
			}
			pair.Reasons, pair.Revision = reasons, revision
			works = append(works, j.KeptWorkID, j.JoinedWorkID)
		}
		out = append(out, pair)
	}
	sides, err := s.st.JoinSides(ctx, ids(works))
	if err != nil {
		return nil, nil, err
	}
	byID := map[uuid.UUID]*db.JoinSidesRow{}
	for i := range sides {
		byID[sides[i].ID] = &sides[i]
	}
	for i := range out {
		if out[i].State != StateJoined {
			out[i].Kept.Counts, out[i].Joined.Counts = byID[out[i].Kept.WorkID], byID[out[i].Joined.WorkID]
		}
	}
	return out, next, nil
}

// Counts is how many pairs there are of each kind.
func (s *Service) Counts(ctx context.Context) (db.CountJoinsRow, error) {
	return s.st.CountJoins(ctx)
}
