// SPDX-License-Identifier: GPL-3.0-or-later

package importer

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/panelarr/server/internal/store/db"
)

// joinRan reports whether err may come from a join of works that ran at the
// same time: a deadlock with it, or a work it has since deleted. What failed
// can be done again.
func joinRan(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && (pg.Code == "40P01" || pg.Code == "23503")
}

// restoreItem takes back a choice (see keepOldChoice), once more if a join ran
// at the same time: the work the series had may be another one now.
func (s *Service) restoreItem(ctx context.Context, p db.RestoreImportItemParams) error {
	err := s.st.RestoreImportItem(ctx, p)
	if !joinRan(err) {
		return err
	}
	if p.WorkID.Valid {
		rows, rerr := s.st.ResolveWorks(ctx, []uuid.UUID{p.WorkID.UUID})
		if rerr != nil {
			return errors.Join(err, rerr)
		}
		for _, r := range rows {
			w, werr := s.st.GetWork(ctx, r.WorkID)
			if werr != nil {
				return errors.Join(err, werr)
			}
			p.WorkID.UUID, p.EntryID = w.ID, w.MetaEntryID.String
		}
	}
	return s.st.RestoreImportItem(ctx, p)
}
