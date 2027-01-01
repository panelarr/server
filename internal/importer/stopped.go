// SPDX-License-Identifier: GPL-3.0-or-later

package importer

import (
	"context"

	"github.com/google/uuid"

	"github.com/panelarr/server/internal/store/db"
)

// A series chosen for after an import was applied is recorded first and applied
// next. In between it is marked (import_items.chosen_at), so that a server that
// stops there doesn't leave it looking chosen for ever: the next start skips it
// and asks for the choice again. It applies nothing itself, as the library and
// the reading may have moved on since. Only marked series are touched. Others
// can look the same and be years old.

// whyStopped is what a series says whose choice a stop left unapplied.
const whyStopped = "the server stopped before this choice was applied: choose again"

// SkipStoppedChoices skips the series whose choice was recorded and neither
// applied nor refused, except those a running server is applying (see
// holdChoice). Call it at startup. It returns how many it skipped.
func (s *Service) SkipStoppedChoices(ctx context.Context) (int64, error) {
	n, err := s.st.SkipStoppedChoices(ctx, whyStopped)
	if err != nil {
		return 0, err
	}
	if n > 0 {
		s.log.InfoContext(ctx, "skipped series whose choice was not applied before a stop", "series", n)
	}
	return n, nil
}

// holdChoice says, until release is called, that this server is applying a
// choice for a series. The database forgets it when the server stops.
func (s *Service) holdChoice(ctx context.Context, importID uuid.UUID, idx int32) (release func(), err error) {
	return s.st.Hold(ctx,
		func(ctx context.Context, q *db.Queries) error {
			return q.HoldImportChoice(ctx, db.HoldImportChoiceParams{ImportID: importID, Idx: idx})
		},
		func(ctx context.Context, q *db.Queries) error {
			return q.ReleaseImportChoice(ctx, db.ReleaseImportChoiceParams{ImportID: importID, Idx: idx})
		})
}
