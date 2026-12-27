// SPDX-License-Identifier: GPL-3.0-or-later

package joins

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/panelarr/server/internal/library"
	"github.com/panelarr/server/internal/store/db"
)

// Finding pairs: the metadata service has no list of its merges, so each work
// is asked about by its entry. Finding only records; it joins nothing.

// Catalog says what became of a work's catalogue entry.
type Catalog interface {
	CheckEntry(ctx context.Context, w db.Work) (library.EntryMove, error)
}

// SetCatalog sets where works' entries are looked up. Call before use.
func (s *Service) SetCatalog(c Catalog) { s.catalog = c }

const (
	// stepsPerDay is how many steps a day's pass over all works takes, one
	// every StepEvery.
	stepsPerDay   = 144
	settingCursor = "joins.find_cursor"
	// maxFailures in a row end a step: the service is down, not one entry
	// broken.
	maxFailures = 5
	// entryTimeout is how long the catalogue has to answer about one entry.
	entryTimeout = 15 * time.Second
)

// Merged records that joined's entry was merged into entry, which another
// work has.
func (s *Service) Merged(ctx context.Context, joined db.Work, entry string) error {
	kept, err := s.st.WorkOfEntry(ctx, entry)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	pair, err := s.Found(ctx, kept, joined)
	if errors.Is(err, ErrGone) {
		return nil // joined or moved on meanwhile: the next pass looks again
	}
	if err != nil || pair.State == StateApart {
		return err
	}
	if _, err := s.Check(ctx, pair.ID); err != nil && !errors.Is(err, ErrGone) {
		return err
	}
	return nil
}

// find asks about one work and records what it learns.
func (s *Service) find(ctx context.Context, w db.Work) (found bool, err error) {
	cctx, cancel := context.WithTimeout(ctx, s.entryTimeout)
	defer cancel()
	move, err := s.catalog.CheckEntry(cctx, w)
	if err != nil {
		return false, err
	}
	switch {
	case move.Taken:
		return true, s.Merged(ctx, w, move.Entry)
	case move.Gone:
		return false, nil
	default:
		return false, s.st.DropResolvedJoin(ctx, w.ID)
	}
}

// Step checks the next works in a fixed order, round and round: a day's share
// of them, or limit. It returns how many it asked about and how many of those
// are one with another work.
func (s *Service) Step(ctx context.Context, limit int) (checked, found int, err error) {
	total, err := s.st.CountWorks(ctx)
	if err != nil {
		return 0, 0, err
	}
	if limit <= 0 {
		limit = int((total + stepsPerDay - 1) / stepsPerDay)
	}
	limit = int(min(int64(limit), total))
	cursor, err := s.cursor(ctx)
	if err != nil {
		return 0, 0, err
	}
	works, err := s.st.WorksAfter(ctx, db.WorksAfterParams{After: cursor, Lim: int32(limit)}) //nolint:gosec // at most the works there are
	if err != nil {
		return 0, 0, err
	}
	if len(works) < limit {
		first, err := s.st.WorksAfter(ctx, db.WorksAfterParams{After: uuid.Nil, Lim: int32(limit - len(works))}) //nolint:gosec // bounded
		if err != nil {
			return 0, 0, err
		}
		works = append(works, first...)
	}
	// done is how far the cursor may go: not past works that may have failed
	// only because the service was down.
	done, failures := cursor, 0
	var failed error
	for _, w := range works {
		hit, ferr := s.find(ctx, w)
		if ferr != nil {
			if ctx.Err() != nil {
				return checked, found, ctx.Err()
			}
			failures++
			failed = fmt.Errorf("work %s: %w", w.ID, ferr)
			s.log.WarnContext(ctx, "look for a merged entry", "work", w.ID, "err", ferr)
			if failures >= maxFailures {
				break
			}
			continue
		}
		done, failures = w.ID, 0
		checked++
		if hit {
			found++
		}
	}
	// Nothing answered: move on by one, or works the catalogue never answers
	// for would hold the pass up for good.
	if checked == 0 && failures > 0 {
		done = works[0].ID
	}
	if err := s.setCursor(ctx, done); err != nil {
		return checked, found, err
	}
	if failures >= maxFailures || checked == 0 {
		err = failed
	}
	return checked, found, errors.Join(err, s.queueAutomatic(ctx))
}

// Confirmed looks at the works of entries that were just merged into one, so
// that the pair is listed at once.
func (s *Service) Confirmed(ctx context.Context, entries ...string) error {
	var errs []error
	for _, id := range entries {
		w, err := s.st.WorkOfEntry(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err == nil {
			_, err = s.find(ctx, w)
		}
		errs = append(errs, err)
	}
	return errors.Join(append(errs, s.queueAutomatic(ctx))...)
}

func (s *Service) cursor(ctx context.Context) (uuid.UUID, error) {
	var id uuid.UUID
	raw, err := s.st.GetSetting(ctx, settingCursor)
	if errors.Is(err, pgx.ErrNoRows) {
		return id, nil
	}
	if err != nil {
		return id, err
	}
	_ = json.Unmarshal(raw, &id) // unreadable: start over
	return id, nil
}

func (s *Service) setCursor(ctx context.Context, id uuid.UUID) error {
	raw, err := json.Marshal(id)
	if err != nil {
		return err
	}
	return s.st.PutSetting(ctx, db.PutSettingParams{Key: settingCursor, Value: raw})
}
