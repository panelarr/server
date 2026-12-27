// SPDX-License-Identifier: GPL-3.0-or-later

package importer

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/panelarr/server/internal/library"
	"github.com/panelarr/server/internal/meta"
	"github.com/panelarr/server/internal/store/db"
)

// Why the instance's content limit keeps a work from an import.
const (
	whyInstanceLimit   = "the work is above the content limit of this instance"
	whyInstanceUnrated = "the work has no content rating, and this instance hides those"
	// The same, when no work is clear: the only ones close to the item.
	whyOfferedLimit   = "the only works it might be are above the content limit of this instance"
	whyOfferedUnrated = "the only works it might be have no content rating, and this instance hides those"
)

// limitReasons are the messages of items the instance's limit refused, by
// which they are counted.
var limitReasons = []string{whyInstanceLimit, whyInstanceUnrated, whyOfferedLimit, whyOfferedUnrated}

const whyCeiling = "the work is above your content rating limit"

func instanceReason(rating string) string {
	if rating == "unknown" || rating == "" {
		return whyInstanceUnrated
	}
	return whyInstanceLimit
}

// refusal says why v may not be shown or given the work of an entry, or "":
// it must be within their own ceiling, and be something the instance shows
// unless the work is in their library already.
func (s *Service) refusal(ctx context.Context, v library.Viewer, entryID, rating string) (string, error) {
	switch {
	case !v.InOwnLibrary(nil).AllowsRating(rating):
		return whyCeiling, nil
	case v.AllowsRating(rating) && v.InstanceAllows(rating):
		return "", nil
	}
	have, err := s.st.LibraryEntriesOf(ctx, db.LibraryEntriesOfParams{UserID: v.UserID, EntryIds: []string{entryID}})
	if err != nil {
		return "", err
	}
	if len(have) > 0 {
		return "", nil
	}
	return instanceReason(rating), nil
}

// entryRefusal is refusal for an entry that v's own reading of the
// catalogue didn't find: "" when the instance's limit isn't why.
func (s *Service) entryRefusal(ctx context.Context, v library.Viewer, entryID string) (string, error) {
	e, err := s.meta.GetEntry(ctx, entryID, "", meta.Viewer{System: true})
	if errors.Is(err, meta.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	rating := meta.RatingName(e.GetContentRating())
	if v.InstanceAllows(rating) {
		return "", nil
	}
	return s.refusal(ctx, v, e.GetId(), rating)
}

// openWork reads the work of an import's series as v. When they may not, it
// is the work in their library that is one with it and waits to be joined, if
// there is one: what was read goes there.
func (s *Service) openWork(ctx context.Context, v library.Viewer, workID uuid.UUID) (library.Work, error) {
	w, err := s.lib.Get(ctx, v, workID)
	if !errors.Is(err, library.ErrNotFound) {
		return w, err
	}
	own, qerr := s.st.LibraryWorkWaitingToJoin(ctx, db.LibraryWorkWaitingToJoinParams{UserID: v.UserID, WorkID: workID})
	if errors.Is(qerr, pgx.ErrNoRows) {
		return w, err
	}
	if qerr != nil {
		return w, qerr
	}
	return s.lib.Get(ctx, v, own)
}

// workRefusal is why v may not open a work that is there.
func (s *Service) workRefusal(ctx context.Context, v library.Viewer, workID uuid.UUID) (string, error) {
	w, err := s.st.GetWork(ctx, workID)
	if errors.Is(err, pgx.ErrNoRows) {
		return whyHidden, nil
	}
	if err != nil {
		return "", err
	}
	switch {
	case v.InstanceAllows(w.ContentRating):
	case instanceReason(w.ContentRating) == whyInstanceUnrated:
		return whyInstanceUnrated, nil
	case v.AllowsRating(w.ContentRating):
		return whyInstanceLimit, nil
	}
	return whyHidden, nil
}

// offered are the stored candidates of an item as v may see them now: the
// limit may have been set or lowered since the item was matched.
func (s *Service) offered(ctx context.Context, v library.Viewer, cands []Candidate) ([]Candidate, error) {
	if v.MaxRating == "" && !v.HideUnknown {
		return cands, nil
	}
	out := []Candidate{}
	for _, c := range cands {
		rating := c.ContentRating
		if rating == "" { // stored before candidates kept their rating
			e, err := s.meta.GetEntry(ctx, c.EntryID, "", meta.Viewer{System: true})
			if errors.Is(err, meta.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			rating = meta.RatingName(e.GetContentRating())
		}
		if !v.InstanceAllows(rating) {
			have, err := s.st.LibraryEntriesOf(ctx, db.LibraryEntriesOfParams{UserID: v.UserID, EntryIds: []string{c.EntryID}})
			if err != nil {
				return nil, err
			}
			if len(have) == 0 {
				continue
			}
		}
		out = append(out, c)
	}
	return out, nil
}
