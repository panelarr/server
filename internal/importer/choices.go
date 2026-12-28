// SPDX-License-Identifier: GPL-3.0-or-later

package importer

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/panelarr/server/internal/library"
	"github.com/panelarr/server/internal/meta"
	"github.com/panelarr/server/internal/store/db"
)

// MaxChoices is how many choices one call makes.
const MaxChoices = 100

// DefaultChoicesTime is how long one call of many choices goes on reading
// series at their sources. A choice under way is finished; the later ones
// that need a source are refused with ErrChoicesTooLong.
const DefaultChoicesTime = 30 * time.Second

// ErrChoicesTooLong: the call had taken too long to make this choice too.
var ErrChoicesTooLong = errors.New("importer: the call had taken too long to make this choice too")

// ErrChoiceTwice: an earlier choice of the same call is for the same item.
var ErrChoiceTwice = errors.New("importer: an earlier choice of this call is for the same series")

// Choice is a Resolution for the series at Idx.
type Choice struct {
	Idx int32
	Resolution
}

// Chosen is what became of a choice: the series after it, or why it was
// refused.
type Chosen struct {
	Item db.ImportItem
	Err  error
}

// SetChoicesTime changes DefaultChoicesTime, before the server serves.
func (s *Service) SetChoicesTime(d time.Duration) { s.choicesTime = d }

// ResolveMany makes choices one after another, as Resolve does, and answers
// for each: one that is refused doesn't stop the others. A choice that was
// made before (a repeated call) counts as made. The error is for the whole
// call: no such import, or it runs.
//
// So that somebody gets their answer, choices that need a source which gave
// this call no turn or no answer are refused without asking it again, and
// after DefaultChoicesTime so is every choice that needs a source. A refused
// choice changes nothing and can be sent again.
func (s *Service) ResolveMany(ctx context.Context, userID, id uuid.UUID, choices []Choice) ([]Chosen, error) {
	imp, err := s.Get(ctx, userID, id)
	if err != nil {
		return nil, err
	}
	if imp.State == StatePreviewing || imp.State == StateApplying {
		return nil, ErrRunning
	}
	out := make([]Chosen, len(choices))
	seen := make(map[int32]bool, len(choices))
	var unreachable error
	began, within := s.now(), s.choicesTime
	refused := map[string]error{} // by source
	var asked string              // the source the choice at hand reads from
	mayRead := func(sourceID string) error {
		if err := refused[sourceID]; err != nil {
			return err
		}
		if s.now().Sub(began) >= within {
			return ErrChoicesTooLong
		}
		asked = sourceID
		return nil
	}
	offered := map[string]bool{} // by source, checked once in this call
	order := make([]int, 0, len(choices))
	for i, c := range choices {
		if seen[c.Idx] {
			out[i].Err = ErrChoiceTwice
			continue
		}
		seen[c.Idx] = true
		order = append(order, i)
	}
	// A series its source didn't answer for before goes last: first, it
	// would take the call's time and its source from the others every time.
	late := internalOf(imp).Unanswered
	slices.SortStableFunc(order, func(a, b int) int {
		return cmp.Compare(boolInt(slices.Contains(late, choices[a].Idx)), boolInt(slices.Contains(late, choices[b].Idx)))
	})
	for _, i := range order {
		c := choices[i]
		if unreachable != nil && !c.Skip {
			out[i].Err = unreachable // don't wait for a timeout a hundred times
			continue
		}
		asked = ""
		out[i].Item, out[i].Err = s.resolve(ctx, userID, id, c.Idx, c.Resolution, mayRead, offered)
		if errors.Is(out[i].Err, ErrItemState) {
			if it, ok := s.chosenBefore(ctx, id, c); ok {
				out[i] = Chosen{Item: it}
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, err // the caller is gone; the choices made stay
		}
		switch err := out[i].Err; {
		case errors.Is(err, library.ErrSourceBusy), errors.Is(err, library.ErrSourceSilent):
			// Also when the answer didn't come: not the catalogue's fault.
			refused[asked] = err
		case meta.Unreachable(err):
			unreachable = err
		}
	}
	return out, nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// chosenBefore reports whether the series already is as c wants it.
func (s *Service) chosenBefore(ctx context.Context, id uuid.UUID, c Choice) (db.ImportItem, bool) {
	it, err := s.st.GetImportItem(ctx, db.GetImportItemParams{ImportID: id, Idx: c.Idx})
	if err != nil {
		return db.ImportItem{}, false
	}
	if c.Skip {
		return it, it.Result == ResultSkipped
	}
	switch it.Outcome {
	case OutcomeReady, OutcomeInLibrary, OutcomeSourceMissing:
		if it.Result == ResultSkipped {
			return it, false
		}
		if it.EntryID == c.EntryID {
			return it, true
		}
		// It may have been chosen by the ID of an entry merged since.
		e, err := s.meta.GetEntry(ctx, c.EntryID, "", meta.Viewer{System: true})
		return it, err == nil && e.GetId() == it.EntryID
	}
	return it, false
}
