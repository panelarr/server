// SPDX-License-Identifier: GPL-3.0-or-later

package importer

import (
	"context"
	"errors"

	"github.com/google/uuid"

	"github.com/panelarr/server/internal/meta"
	"github.com/panelarr/server/internal/store/db"
)

// MaxChoices is how many choices one call makes.
const MaxChoices = 100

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

// ResolveMany makes choices one after another, as Resolve does, and answers
// for each: one that is refused doesn't stop the others. A choice that was
// made before (a repeated call) counts as made. The error is for the whole
// call: no such import, or it runs.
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
	for i, c := range choices {
		if seen[c.Idx] {
			out[i].Err = ErrChoiceTwice
			continue
		}
		seen[c.Idx] = true
		if unreachable != nil && !c.Skip {
			out[i].Err = unreachable // don't wait for a timeout a hundred times
			continue
		}
		out[i].Item, out[i].Err = s.Resolve(ctx, userID, id, c.Idx, c.Resolution)
		if errors.Is(out[i].Err, ErrItemState) {
			if it, ok := s.chosenBefore(ctx, id, c); ok {
				out[i] = Chosen{Item: it}
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, err // the caller is gone; the choices made stay
		}
		if meta.Unreachable(out[i].Err) {
			unreachable = out[i].Err
		}
	}
	return out, nil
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
		e, err := s.meta.GetEntry(ctx, c.EntryID, "", meta.Viewer{Ceiling: "pornographic", Admin: true})
		return it, err == nil && e.GetId() == it.EntryID
	}
	return it, false
}
