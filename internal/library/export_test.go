// SPDX-License-Identifier: GPL-3.0-or-later

package library

import (
	"context"

	"github.com/google/uuid"

	sourcev1 "github.com/panelarr/source-api/gen/panelarr/source/v1"

	"github.com/panelarr/server/internal/store/db"
)

// SaveMatchesPaused saves series as a source's weak candidates for a work,
// as matching does, and calls pause between dropping the old candidates
// and saving the new ones.
func SaveMatchesPaused(ctx context.Context, s *Service, workID uuid.UUID, sourceID string, pause func(), series ...*sourcev1.Series) error {
	cands := make([]*candidate, 0, len(series))
	for _, se := range series {
		cands = append(cands, &candidate{series: se, score: 0.5})
	}
	w, err := s.st.GetWork(ctx, workID)
	if err != nil {
		return err
	}
	_, _, err = s.saveMatchesPaused(ctx, w, sourceID, cands, nil, false, nil, pause)
	return err
}

// SaveMatchesOf saves series as candidates for a work as it was read, and
// returns how matching then stands on the source.
func SaveMatchesOf(ctx context.Context, s *Service, w db.Work, sourceID string, series ...*sourcev1.Series) (string, error) {
	cands := make([]*candidate, 0, len(series))
	for _, se := range series {
		cands = append(cands, &candidate{series: se, score: 0.5})
	}
	status, _, err := s.saveMatches(ctx, w, sourceID, cands, nil, false, nil)
	return status, err
}
