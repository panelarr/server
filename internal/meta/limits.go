// SPDX-License-Identifier: GPL-3.0-or-later

package meta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/proto"

	metav1 "github.com/panelarr/meta/gen/panelarr/meta/v1"
	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"

	"github.com/panelarr/server/internal/store/db"
)

// The instance's content limit holds for everyone, admins included, on top
// of each user's own ceiling. It narrows what the catalogue shows; works in
// a user's library stay as they are.

// settingMaxRating is the highest content rating the instance shows: safe,
// suggestive, erotic or pornographic. Unset: no limit.
const settingMaxRating = "catalog.max_content_rating"

// duplicateSync is how often the metadata service's copy of the limit is
// checked, for a change it missed.
const duplicateSync = time.Minute

// MaxRating is the instance's highest content rating, or "" for no limit.
func (s *Service) MaxRating(ctx context.Context) string {
	raw, err := s.st.GetSetting(ctx, settingMaxRating)
	if errors.Is(err, pgx.ErrNoRows) {
		return ""
	}
	var max string
	if err == nil {
		err = json.Unmarshal(raw, &max)
	}
	if err != nil || (max != "" && ratingIndex(max) < 0) {
		if ctx.Err() == nil {
			s.log.WarnContext(ctx, "read setting", "key", settingMaxRating, "err", err)
		}
		return RatingName(ratingOrder[0]) // fail closed
	}
	return max
}

func ratingIndex(name string) int {
	return slices.IndexFunc(ratingOrder, func(r metadatav1.ContentRating) bool { return RatingName(r) == name })
}

// SetContentLimits stores the instance's limit ("" for none) and whether
// entries without a rating are hidden, and tells the metadata service. A
// service that can't be told now is told later (see KeepDuplicateFilter).
func (s *Service) SetContentLimits(ctx context.Context, max string, hideUnrated bool) error {
	if max != "" && ratingIndex(max) < 0 {
		return &BadFilterError{Field: "max_content_rating", Value: max}
	}
	for key, v := range map[string]any{settingMaxRating: max, settingHideUnknown: hideUnrated} {
		raw, err := json.Marshal(v)
		if err != nil {
			return err
		}
		if err := s.st.PutSetting(ctx, db.PutSettingParams{Key: key, Value: raw}); err != nil {
			return err
		}
	}
	if err := s.SyncDuplicateFilter(ctx); err != nil && !errors.Is(err, ErrNotConfigured) {
		s.log.WarnContext(ctx, "tell the metadata service the content limit; trying again later", "err", err)
	}
	return nil
}

// duplicateFilter is the limit as the metadata service takes it.
func (s *Service) duplicateFilter(ctx context.Context) *metav1.DuplicateRatingFilter {
	f := &metav1.DuplicateRatingFilter{HideUnrated: s.HideUnknown(ctx)}
	if i := ratingIndex(s.MaxRating(ctx)); i >= 0 {
		f.MaxContentRating = ratingOrder[i]
	}
	return f
}

// SyncDuplicateFilter makes the metadata service's stored filter, which its
// duplicate jobs go by, the instance's limit.
func (s *Service) SyncDuplicateFilter(ctx context.Context) error {
	c, err := s.Client()
	if err != nil {
		return err
	}
	want := s.duplicateFilter(ctx)
	got, err := c.Duplicates.GetDuplicateRatingFilter(ctx, connect.NewRequest(&metav1.GetDuplicateRatingFilterRequest{}))
	if err != nil {
		return fmt.Errorf("meta: read the duplicate filter: %w", err)
	}
	if proto.Equal(got.Msg.GetFilter(), want) {
		return nil
	}
	if _, err := c.Duplicates.SetDuplicateRatingFilter(ctx, connect.NewRequest(&metav1.SetDuplicateRatingFilterRequest{Filter: want})); err != nil {
		return fmt.Errorf("meta: set the duplicate filter: %w", err)
	}
	return nil
}

// KeepDuplicateFilter syncs the duplicate filter now and then until ctx
// ends: after a change the metadata service missed, or a restore of its
// database.
func (s *Service) KeepDuplicateFilter(ctx context.Context) {
	t := time.NewTicker(duplicateSync)
	defer t.Stop()
	for {
		if err := s.SyncDuplicateFilter(ctx); err != nil && ctx.Err() == nil && !errors.Is(err, ErrNotConfigured) {
			s.log.DebugContext(ctx, "sync the content limit to the metadata service", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
