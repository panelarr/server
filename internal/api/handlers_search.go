// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/panelarr/server/internal/api/apigen"
	"github.com/panelarr/server/internal/library"
)

// Searching the sources as a user, for whoever may add series. The admin's
// view of the sources is in handlers_sources.go.

// busyRetryAfter is when a client may ask a busy source again, unless the
// source's rate says later.
const busyRetryAfter = 5 * time.Second

func searchError(ctx context.Context, err error) error {
	switch {
	case errors.Is(err, library.ErrSourceBusy):
		after := busyRetryAfter
		if busy := (*library.BusyError)(nil); errors.As(err, &busy) {
			after = max(after, busy.After)
		}
		if w := responseWriter(ctx); w != nil {
			w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(after.Seconds()))))
		}
		return NewProblem(http.StatusTooManyRequests, "source_busy", "the source is busy; try again shortly")
	case errors.Is(err, library.ErrSourceSilent), errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil:
		return NewProblem(http.StatusBadGateway, "source_failed", "the source didn't answer in time")
	}
	return pluginError(ctx, err)
}

// UserSourceList lists the sources the caller may search.
func (s *Server) UserSourceList(ctx context.Context, _ apigen.UserSourceListRequestObject) (apigen.UserSourceListResponseObject, error) {
	if err := requireGrant(ctx, "may_add", mayAdd); err != nil {
		return nil, err
	}
	rows, err := s.deps.Library.SearchableSources(ctx, s.libraryViewer(ctx))
	if err != nil {
		return nil, err
	}
	out := apigen.UserSourceList200JSONResponse{Sources: make([]apigen.SearchSource, len(rows))}
	for i, src := range rows {
		// As anyone sees a source's health, admins too: their details are
		// in the admin calls.
		info := s.toSourceInfo(src, false)
		out.Sources[i] = apigen.SearchSource{Id: info.Id, Name: info.Name, Lang: info.Lang, IconUrl: info.IconUrl, Health: info.Health}
	}
	return out, nil
}

// UserSourceSearch searches one source.
func (s *Server) UserSourceSearch(ctx context.Context, req apigen.UserSourceSearchRequestObject) (apigen.UserSourceSearchResponseObject, error) {
	if err := requireGrant(ctx, "may_add", mayAdd); err != nil {
		return nil, err
	}
	query := strings.TrimSpace(req.Body.Query)
	if query == "" {
		return nil, fieldProblem("query", "give a query")
	}
	res, err := s.deps.Library.FindOnSource(ctx, s.libraryViewer(ctx), req.SourceId, query, page(req.Body.Page))
	if err != nil {
		return nil, searchError(ctx, err)
	}
	out := s.toPage(req.SourceId, res.Page)
	for i := range out.Series {
		if m, ok := res.Marks[out.Series[i].Key]; ok {
			out.Series[i].Work = toWorkMark(m)
		}
	}
	return apigen.UserSourceSearch200JSONResponse(out), nil
}

// UserSourceSeries returns one series of a source with its chapters.
func (s *Server) UserSourceSeries(ctx context.Context, req apigen.UserSourceSeriesRequestObject) (apigen.UserSourceSeriesResponseObject, error) {
	if err := requireGrant(ctx, "may_add", mayAdd); err != nil {
		return nil, err
	}
	res, err := s.deps.Library.ReadOnSource(ctx, s.libraryViewer(ctx), req.SourceId, req.Params.Key)
	if err != nil {
		return nil, searchError(ctx, err)
	}
	se := s.toSeries(req.SourceId, res.Series)
	if res.Mark != nil {
		se.Work = toWorkMark(*res.Mark)
	}
	return apigen.UserSourceSeries200JSONResponse{Series: se, Chapters: toChapters(res.Chapters)}, nil
}

func toWorkMark(m library.WorkMark) *apigen.SeriesWorkRef {
	return &apigen.SeriesWorkRef{WorkId: m.WorkID, InLibrary: m.InLibrary}
}
