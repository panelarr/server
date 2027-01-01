// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/google/uuid"

	"github.com/panelarr/server/internal/api/apigen"
	"github.com/panelarr/server/internal/auth"
	"github.com/panelarr/server/internal/expression"
	"github.com/panelarr/server/internal/imagecache"
	"github.com/panelarr/server/internal/library"
	"github.com/panelarr/server/internal/meta"
	"github.com/panelarr/server/internal/plugins"
	"github.com/panelarr/server/internal/reader"
	"github.com/panelarr/server/internal/store/db"
	"github.com/panelarr/server/internal/users"
)

// libraryViewer is the caller as the library sees them.
func (s *Server) libraryViewer(ctx context.Context) library.Viewer {
	p := auth.FromContext(ctx)
	return library.Viewer{UserID: p.User.ID, Grants: users.Effective(p.User), Admin: p.IsAdmin(), HideUnknown: s.deps.Meta.HideUnknown(ctx), MaxRating: s.deps.Meta.MaxRating(ctx)}
}

// requireGrant refuses callers without a grant (admins have them all).
func requireGrant(ctx context.Context, name string, has func(users.Grants) bool) error {
	if has(users.Effective(auth.FromContext(ctx).User)) {
		return nil
	}
	return NewProblem(http.StatusForbidden, "grant_required", "your account may not do this (needs "+name+")")
}

func mayAdd(g users.Grants) bool           { return g.MayAdd }
func mayManageMatches(g users.Grants) bool { return g.MayManageMatches }

func libraryError(ctx context.Context, err error) error {
	var bad *meta.BadFilterError
	var metaErr *meta.Error
	switch {
	case err == nil:
		return nil
	case errors.Is(err, library.ErrSourceBusy), errors.Is(err, library.ErrSourceSilent):
		return searchError(ctx, err)
	case errors.Is(err, library.ErrNotFound):
		return NewProblem(http.StatusNotFound, CodeNotFound, "no such work")
	case errors.Is(err, library.ErrSeriesRefused):
		return NewProblem(http.StatusForbidden, "series_refused", "you can't add this series without metadata")
	case errors.Is(err, library.ErrNotInLibrary):
		return NewProblem(http.StatusNotFound, "not_in_library", "the work isn't in your library")
	case errors.Is(err, meta.ErrNotFound), errors.Is(err, meta.ErrNotConfigured), errors.As(err, &bad), errors.As(err, &metaErr):
		return metaError(ctx, err)
	}
	if p := pluginError(ctx, err); p != err { //nolint:errorlint // identity: was it mapped
		return p
	}
	return metaError(ctx, err)
}

func workCover(w db.Work) *string {
	if w.CoverUrl == "" {
		return nil
	}
	u := BasePath + "/works/" + w.ID.String() + "/cover"
	return &u
}

func toWorkSummary(w db.Work, attached int) apigen.WorkSummary {
	out := apigen.WorkSummary{
		Id: w.ID, EntryId: w.MetaEntryID.String, Unmatched: ptr(library.Unmatched(w)), Title: w.Title, Type: nonEmpty(w.Type), Status: nonEmpty(w.Status),
		ContentRating: apigen.EntryContentRating(w.ContentRating), CoverUrl: workCover(w), AttachedSources: attached,
	}
	if w.Year != nil {
		out.Year = ptr(int(*w.Year))
	}
	return out
}

func (s *Server) toMatchSeries(se db.SourceSeries) apigen.MatchSeries {
	ev := library.EvidenceOf(se)
	out := apigen.MatchSeries{
		Id: se.ID, SourceId: se.SourceID, Key: se.Key, Title: se.Title, Url: nonEmpty(se.Url),
		CoverUrl: s.imageURL(se.SourceID, se.CoverRef), State: apigen.MatchSeriesState(se.State),
		Origin: apigen.MatchSeriesOrigin(se.Origin), Score: se.Score, Priority: int(se.Priority),
		Evidence: apigen.MatchEvidence{
			EntryTitle: nonEmpty(ev.EntryTitle), MatchedTitle: nonEmpty(ev.MatchedTitle), Query: nonEmpty(ev.Query),
			TitleScore: float32(ev.TitleScore), AuthorsMatch: ev.AuthorsMatch, SourceAuthors: nonNil(ev.SourceAuthors),
			ChapterCount: ev.ChapterCount, BestEffort: ptr(ev.BestEffort),
		},
	}
	return out
}

// ListLibrary lists the caller's library.
func (s *Server) ListLibrary(ctx context.Context, req apigen.ListLibraryRequestObject) (apigen.ListLibraryResponseObject, error) {
	raw, err := decodePageToken(req.Params.PageToken)
	if err != nil {
		return nil, err
	}
	var after *library.Cursor
	if raw != "" {
		title, id, ok := strings.Cut(raw, "\x00")
		uid, uerr := uuid.Parse(id)
		if !ok || uerr != nil {
			return nil, fieldProblem("page_token", "not a token from this API")
		}
		after = &library.Cursor{SortTitle: title, ID: uid}
	}
	page, err := s.deps.Library.List(ctx, s.libraryViewer(ctx), deref(req.Params.Q), after, pageSize(req.Params.PageSize))
	if err != nil {
		return nil, err
	}
	ids := make([]uuid.UUID, len(page.Entries))
	for i, e := range page.Entries {
		ids[i] = e.Work.ID
	}
	newCounts, err := s.deps.Chapters.NewCounts(ctx, auth.FromContext(ctx).User.ID, ids)
	if err != nil {
		return nil, err
	}
	marks, err := s.deps.Reader.BookmarkCounts(ctx, auth.FromContext(ctx).User.ID, ids)
	if err != nil {
		return nil, err
	}
	stats, err := s.deps.Reader.LibraryStats(ctx, auth.FromContext(ctx).User.ID, ids)
	if err != nil {
		return nil, err
	}
	out := apigen.ListLibrary200JSONResponse{Entries: make([]apigen.LibraryEntry, len(page.Entries))}
	for i, e := range page.Entries {
		le := apigen.LibraryEntry{Work: toWorkSummary(e.Work, e.Attached), AddedAt: e.AddedAt, NewChapters: int(newCounts[e.Work.ID]), Bookmarks: int(marks[e.Work.ID]), AutoDownload: e.AutoDownload}
		withStats(&le, stats[e.Work.ID])
		out.Entries[i] = le
	}
	if page.Next != nil {
		out.NextPageToken = encodePageToken(page.Next.SortTitle + "\x00" + page.Next.ID.String())
	}
	return out, nil
}

// MatchLibrary says which works of the caller's library an expression matches.
func (s *Server) MatchLibrary(ctx context.Context, req apigen.MatchLibraryRequestObject) (apigen.MatchLibraryResponseObject, error) {
	v := s.libraryViewer(ctx)
	e, err := s.deps.Library.Compile(ctx, v.UserID, req.Body.Expression)
	if err != nil {
		return nil, expressionError(err)
	}
	works, err := s.deps.Library.Matches(ctx, v, e)
	if err != nil {
		return nil, expressionError(err)
	}
	out := apigen.MatchLibrary200JSONResponse{WorkIds: make([]uuid.UUID, len(works))}
	for i, w := range works {
		out.WorkIds[i] = w.ID
	}
	return out, nil
}

func expressionError(err error) error {
	var bad *expression.Error
	if errors.As(err, &bad) {
		return placedProblem("expression", bad.Message, bad.Position)
	}
	return err
}

func seriesRef(r *apigen.SeriesRef) *library.SourceRef {
	if r == nil {
		return nil
	}
	return &library.SourceRef{SourceID: r.SourceId, Key: r.Key}
}

// AddToLibrary adds a catalogue entry to the caller's library.
func (s *Server) AddToLibrary(ctx context.Context, req apigen.AddToLibraryRequestObject) (apigen.AddToLibraryResponseObject, error) {
	if err := requireGrant(ctx, "may_add", mayAdd); err != nil {
		return nil, err
	}
	added, err := s.deps.Library.Add(ctx, s.libraryViewer(ctx), req.Body.EntryId, seriesRef(req.Body.Source))
	if err != nil {
		return nil, libraryError(ctx, err)
	}
	entry := apigen.LibraryEntry{Work: toWorkSummary(added.Work, 0), AddedAt: added.AddedAt}
	if added.New {
		return apigen.AddToLibrary201JSONResponse(entry), nil
	}
	return apigen.AddToLibrary200JSONResponse(entry), nil
}

// AddFromSource adds a series seen on a source, or offers entries to pick.
func (s *Server) AddFromSource(ctx context.Context, req apigen.AddFromSourceRequestObject) (apigen.AddFromSourceResponseObject, error) {
	if err := requireGrant(ctx, "may_add", mayAdd); err != nil {
		return nil, err
	}
	ref := library.SourceRef{SourceID: req.Body.SourceId, Key: req.Body.Key}
	res, err := s.deps.Library.AddFromSource(ctx, s.libraryViewer(ctx), ref, deref(req.Body.WithoutEntry))
	if err != nil {
		return nil, libraryError(ctx, err)
	}
	out := apigen.AddFromSource200JSONResponse{Candidates: []apigen.EntryCandidate{}}
	if res.Added != nil {
		out.Added = true
		out.Entry = &apigen.LibraryEntry{Work: toWorkSummary(res.Added.Work, 1), AddedAt: res.Added.AddedAt}
	}
	for _, c := range res.Candidates {
		out.Candidates = append(out.Candidates, toEntryCandidate(c))
	}
	return out, nil
}

func toEntryCandidate(c library.EntryCandidate) apigen.EntryCandidate {
	return apigen.EntryCandidate{
		Entry: toSummary(c.Entry), Score: float32(c.Score), MatchedTitle: nonEmpty(c.MatchedTitle), AuthorsMatch: c.AuthorsMatch,
	}
}

// AddWorkToLibrary puts a work that exists into the caller's library.
func (s *Server) AddWorkToLibrary(ctx context.Context, req apigen.AddWorkToLibraryRequestObject) (apigen.AddWorkToLibraryResponseObject, error) {
	if err := requireGrant(ctx, "may_add", mayAdd); err != nil {
		return nil, err
	}
	added, err := s.deps.Library.AddExisting(ctx, s.libraryViewer(ctx), req.WorkId, library.AddOptions{})
	if err != nil {
		return nil, libraryError(ctx, err)
	}
	entry := apigen.LibraryEntry{Work: toWorkSummary(added.Work, 0), AddedAt: added.AddedAt}
	if added.New {
		return apigen.AddWorkToLibrary201JSONResponse(entry), nil
	}
	return apigen.AddWorkToLibrary200JSONResponse(entry), nil
}

// RemoveFromLibrary takes a work out of the caller's library.
func (s *Server) RemoveFromLibrary(ctx context.Context, req apigen.RemoveFromLibraryRequestObject) (apigen.RemoveFromLibraryResponseObject, error) {
	if err := s.deps.Library.Remove(ctx, s.libraryViewer(ctx), req.WorkId); err != nil {
		return nil, libraryError(ctx, err)
	}
	return apigen.RemoveFromLibrary204Response{}, nil
}

// GetWork returns a work with its matching per source.
func (s *Server) GetWork(ctx context.Context, req apigen.GetWorkRequestObject) (apigen.GetWorkResponseObject, error) {
	w, err := s.deps.Library.Get(ctx, s.libraryViewer(ctx), req.WorkId)
	if err != nil {
		return nil, libraryError(ctx, err)
	}
	attached := 0
	out := apigen.Work{
		Id: w.ID, EntryId: w.MetaEntryID.String, Unmatched: ptr(library.Unmatched(w.Work)), Title: w.Title, Type: nonEmpty(w.Type), Status: nonEmpty(w.Status),
		ContentRating: apigen.EntryContentRating(w.ContentRating), CoverUrl: workCover(w.Work),
		InLibrary: w.InLibrary, AddedAt: w.AddedAt, Sources: make([]apigen.WorkSourceState, 0, len(w.Sources)),
	}
	if w.Year != nil {
		out.Year = ptr(int(*w.Year))
	}
	if library.Unmatched(w.Work) {
		d, err := s.deps.Library.SourceDetails(ctx, w.ID)
		if err != nil {
			return nil, err
		}
		out.Details = &apigen.WorkDetails{
			Description: nonEmpty(d.Description), AltTitles: nonNil(d.AltTitles), Authors: nonNil(d.Authors),
			Artists: nonNil(d.Artists), Genres: nonNil(d.Genres),
		}
	} else {
		m, err := s.deps.Library.MatchedLater(ctx, w.ID)
		if err != nil {
			return nil, err
		}
		out.EntryMatch = toEntryMatch(ctx, m)
	}
	admin := isAdmin(ctx)
	for _, ws := range w.Sources {
		message := ws.Message
		if ws.Status == library.MatchFailed {
			message = storedFailure(admin, message)
		}
		st := apigen.WorkSourceState{
			Source: s.toSourceInfo(ws.Source, admin), Status: apigen.WorkSourceStateStatus(ws.Status), Message: nonEmpty(message),
			Queries: nonNil(ws.Queries), CheckedAt: ws.CheckedAt, Candidates: make([]apigen.MatchSeries, len(ws.Candidates)),
		}
		if ws.Attached != nil {
			ms := s.toMatchSeries(*ws.Attached)
			st.Attached = &ms
			attached++
		}
		for i, c := range ws.Candidates {
			st.Candidates[i] = s.toMatchSeries(c)
		}
		out.Sources = append(out.Sources, st)
	}
	out.AttachedSources = attached
	return apigen.GetWork200JSONResponse(out), nil
}

// GetWorkCover serves a work's cover from the image cache.
func (s *Server) GetWorkCover(ctx context.Context, req apigen.GetWorkCoverRequestObject) (apigen.GetWorkCoverResponseObject, error) {
	w, err := s.deps.Library.Get(ctx, s.libraryViewer(ctx), req.WorkId)
	if err != nil {
		return nil, libraryError(ctx, err)
	}
	if w.CoverUrl == "" {
		return nil, NewProblem(http.StatusNotFound, CodeNotFound, "the work has no cover")
	}
	img, err := s.workCoverImage(ctx, w.Work)
	if err != nil {
		if errors.Is(err, imagecache.ErrNotImage) || errors.Is(err, plugins.ErrNotFound) {
			return nil, NewProblem(http.StatusNotFound, CodeNotFound, "the work has no usable cover")
		}
		return nil, NewProblem(http.StatusBadGateway, "image_unavailable", "the cover couldn't be fetched")
	}
	f, err := os.Open(img.Path)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return apigen.GetWorkCover200ImageResponse{
		Body: f, ContentType: img.ContentType, ContentLength: st.Size(),
		Headers: apigen.GetWorkCover200ResponseHeaders{CacheControl: ptr("private, max-age=86400")},
	}, nil
}

// workCoverImage gets a work's cover from the cache, or from where it is. The
// cover of a work without an entry is one of its source's images: only the
// source's plugin can fetch it.
func (s *Server) workCoverImage(ctx context.Context, w db.Work) (imagecache.Image, error) {
	if !library.Unmatched(w) {
		return s.deps.Images.Get(ctx, w.CoverUrl)
	}
	d, err := s.deps.Library.SourceDetails(ctx, w.ID)
	if err != nil {
		return imagecache.Image{}, err
	}
	return s.deps.Images.GetInTurn(ctx, "source\x00"+d.SourceID+"\x00"+w.CoverUrl, s.coverTurn(d.SourceID), func(ctx context.Context) (string, io.Reader, error) {
		ct, data, err := s.deps.Library.CoverImage(ctx, d.SourceID, w.CoverUrl)
		if err != nil {
			return "", nil, err
		}
		return ct, bytes.NewReader(data), nil
	})
}

// coverTurn has a cover wait for its turn in its source's image limits.
func (s *Server) coverTurn(sourceID string) imagecache.Turn {
	return func(ctx context.Context) (func(), error) { return s.deps.Library.CoverTurn(ctx, sourceID) }
}

// MatchWork queues matching of a work.
func (s *Server) MatchWork(ctx context.Context, req apigen.MatchWorkRequestObject) (apigen.MatchWorkResponseObject, error) {
	if err := requireGrant(ctx, "may_manage_matches", mayManageMatches); err != nil {
		return nil, err
	}
	v := s.libraryViewer(ctx)
	if _, err := s.deps.Library.Get(ctx, v, req.WorkId); err != nil {
		return nil, libraryError(ctx, err)
	}
	force := req.Body != nil && deref(req.Body.Force)
	t, err := s.deps.Library.Rematch(ctx, req.WorkId, v.UserID, force)
	if err != nil {
		return nil, libraryError(ctx, err)
	}
	return apigen.MatchWork202JSONResponse{TaskId: t.ID}, nil
}

// AttachSeries attaches a series by source and key, or by URL.
func (s *Server) AttachSeries(ctx context.Context, req apigen.AttachSeriesRequestObject) (apigen.AttachSeriesResponseObject, error) {
	if err := requireGrant(ctx, "may_manage_matches", mayManageMatches); err != nil {
		return nil, err
	}
	b := req.Body
	v := s.libraryViewer(ctx)
	var (
		se  db.SourceSeries
		err error
	)
	switch {
	case b.Url != nil && b.SourceId == nil && b.Key == nil:
		se, err = s.deps.Library.AttachURL(ctx, v, req.WorkId, *b.Url)
		if errors.Is(err, plugins.ErrNotFound) {
			// The sources were asked and none knows it.
			return nil, theirs(NewProblem(http.StatusNotFound, "url_unknown", "no source recognises this URL"))
		}
	case b.Url == nil && b.SourceId != nil && b.Key != nil:
		se, err = s.deps.Library.AttachRef(ctx, v, req.WorkId, library.SourceRef{SourceID: *b.SourceId, Key: *b.Key}, library.OriginManual)
	default:
		return nil, fieldProblem("url", "give either source_id and key, or url")
	}
	if err != nil {
		return nil, libraryError(ctx, err)
	}
	return apigen.AttachSeries201JSONResponse(s.toMatchSeries(se)), nil
}

// SearchWorkSource searches one of the work's sources to fix its match.
func (s *Server) SearchWorkSource(ctx context.Context, req apigen.SearchWorkSourceRequestObject) (apigen.SearchWorkSourceResponseObject, error) {
	if err := requireGrant(ctx, "may_manage_matches", mayManageMatches); err != nil {
		return nil, err
	}
	query, filters, err := searchRequest(req.Body)
	if err != nil {
		return nil, err
	}
	res, err := s.deps.Library.SearchSource(ctx, s.libraryViewer(ctx), req.WorkId, req.SourceId, query, page(req.Body.Page), filters)
	if err != nil {
		return nil, libraryError(ctx, err)
	}
	out := s.toPage(req.SourceId, res.Page)
	for i := range out.Series {
		if se, ok := res.Known[out.Series[i].Key]; ok {
			out.Series[i].Match = &apigen.SeriesMatchRef{SeriesId: se.ID, State: apigen.SeriesMatchRefState(se.State)}
		}
	}
	return apigen.SearchWorkSource200JSONResponse(out), nil
}

// UpdateWorkSeries sets a series' priority.
func (s *Server) UpdateWorkSeries(ctx context.Context, req apigen.UpdateWorkSeriesRequestObject) (apigen.UpdateWorkSeriesResponseObject, error) {
	if err := requireGrant(ctx, "may_manage_matches", mayManageMatches); err != nil {
		return nil, err
	}
	se, err := s.deps.Library.SetPriority(ctx, s.libraryViewer(ctx), req.WorkId, req.SeriesId, int32(req.Body.Priority)) //nolint:gosec // bounded by the spec
	if err != nil {
		return nil, libraryError(ctx, err)
	}
	return apigen.UpdateWorkSeries200JSONResponse(s.toMatchSeries(se)), nil
}

// AttachCandidate attaches a candidate.
func (s *Server) AttachCandidate(ctx context.Context, req apigen.AttachCandidateRequestObject) (apigen.AttachCandidateResponseObject, error) {
	if err := requireGrant(ctx, "may_manage_matches", mayManageMatches); err != nil {
		return nil, err
	}
	se, err := s.deps.Library.Attach(ctx, s.libraryViewer(ctx), req.WorkId, req.SeriesId)
	if err != nil {
		return nil, libraryError(ctx, err)
	}
	return apigen.AttachCandidate200JSONResponse(s.toMatchSeries(se)), nil
}

// DetachSeries rejects a series for the work.
func (s *Server) DetachSeries(ctx context.Context, req apigen.DetachSeriesRequestObject) (apigen.DetachSeriesResponseObject, error) {
	if err := requireGrant(ctx, "may_manage_matches", mayManageMatches); err != nil {
		return nil, err
	}
	se, err := s.deps.Library.Detach(ctx, s.libraryViewer(ctx), req.WorkId, req.SeriesId)
	if err != nil {
		return nil, libraryError(ctx, err)
	}
	return apigen.DetachSeries200JSONResponse(s.toMatchSeries(se)), nil
}

// withStats adds the user's reading of the work to a library entry.
func withStats(le *apigen.LibraryEntry, st reader.ReadingStats) {
	le.Chapters, le.Unread, le.Downloaded, le.Started = st.Chapters, st.Unread, st.Downloaded, st.Started
	le.ContinueChapterId, le.LastReadAt, le.LatestChapterAt = st.Continue, st.LastReadAt, st.LatestChapterAt
	le.LastUpdatedAt = st.LastUpdatedAt
}
