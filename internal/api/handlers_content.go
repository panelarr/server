// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"

	"github.com/panelarr/server/internal/api/apigen"
)

func (s *Server) catalogSettings(ctx context.Context) apigen.CatalogSettings {
	out := apigen.CatalogSettings{HideUnrated: s.deps.Meta.HideUnknown(ctx)}
	if max := s.deps.Meta.MaxRating(ctx); max != "" {
		out.MaxContentRating = ptr(apigen.CatalogSettingsMaxContentRating(max))
	}
	return out
}

// GetCatalogSettings returns the instance's content limit.
func (s *Server) GetCatalogSettings(ctx context.Context, _ apigen.GetCatalogSettingsRequestObject) (apigen.GetCatalogSettingsResponseObject, error) {
	return apigen.GetCatalogSettings200JSONResponse(s.catalogSettings(ctx)), nil
}

// SetCatalogSettings changes the instance's content limit.
func (s *Server) SetCatalogSettings(ctx context.Context, req apigen.SetCatalogSettingsRequestObject) (apigen.SetCatalogSettingsResponseObject, error) {
	var max string
	if req.Body.MaxContentRating != nil {
		max = string(*req.Body.MaxContentRating)
	}
	if err := s.deps.Meta.SetContentLimits(ctx, max, req.Body.HideUnrated); err != nil {
		return nil, metaError(ctx, err)
	}
	s.deps.Log.InfoContext(ctx, "content limit changed", "component", "audit", "max_content_rating", max, "hide_unrated", req.Body.HideUnrated)
	return apigen.SetCatalogSettings200JSONResponse(s.catalogSettings(ctx)), nil
}
