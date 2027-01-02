// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/panelarr/server/internal/api/apigen"
	"github.com/panelarr/server/internal/importer"
	"github.com/panelarr/server/internal/library"
	"github.com/panelarr/server/internal/mcp"
	"github.com/panelarr/server/internal/meta"
	"github.com/panelarr/server/internal/store/db"
)

// importBusyRetry is the Retry-After of an upload refused because another
// backup is being read.
const importBusyRetry = 10

// importError maps importer errors. Another user's import is answered like
// a missing one.
func importError(ctx context.Context, err error) error {
	var bad *importer.BadBackupError
	var na *importer.NotAllowedError
	var metaErr *meta.Error
	var badList *importer.BadListError
	var field *importer.FieldError
	var open *importer.DraftOpenError
	switch {
	case errors.As(err, &badList):
		p := NewProblem(http.StatusUnprocessableEntity, "bad_list", "not a usable list: "+badList.Error())
		for _, e := range badList.Errors {
			p.Fields = append(p.Fields, apigen.FieldError{Field: e.Field, Message: e.Message})
		}
		return p
	case errors.As(err, &field):
		return fieldProblem(field.Field, field.Message)
	case errors.As(err, &open):
		return NewProblem(http.StatusConflict, "import_draft_open", "you have an open draft named \""+open.Name+"\": continue it by starting it with that name, or delete it first")
	case errors.Is(err, importer.ErrNotDraft):
		return NewProblem(http.StatusConflict, "import_not_draft", "items can only be added to a draft: the import isn't one, or its preview has started")
	case errors.Is(err, importer.ErrEmpty):
		return NewProblem(http.StatusConflict, "import_empty", "the draft has no items: add some first")
	case errors.Is(err, importer.ErrPreviewState):
		return NewProblem(http.StatusConflict, "import_state", "only a draft can be previewed, or a list whose preview stopped before every item was matched")
	case errors.Is(err, importer.ErrPreviewUnfinished):
		return NewProblem(http.StatusConflict, "import_preview_unfinished", "the series aren't all matched yet: preview the list (again), then choose; a backup whose preview stopped has to be uploaded again")
	case errors.Is(err, importer.ErrRematchState):
		return NewProblem(http.StatusConflict, "import_state", "a draft can't be matched again, and a backup only for not_allowed and needs_choice")
	case errors.Is(err, importer.ErrNothingToMatch):
		return NewProblem(http.StatusConflict, "import_nothing_to_match", "no item with these outcomes is left to match again")
	case errors.Is(err, importer.ErrChoiceTwice):
		return NewProblem(http.StatusConflict, "duplicate_choice", "an earlier choice of this call is for the same series")
	case errors.As(err, &na):
		return NewProblem(http.StatusUnprocessableEntity, "not_allowed", na.Reason)
	case err == nil:
		return nil
	case errors.As(err, &bad):
		return NewProblem(http.StatusUnprocessableEntity, "bad_backup", bad.Error())
	case errors.Is(err, importer.ErrFileTooLarge):
		return tooLargeUpload()
	case errors.Is(err, importer.ErrNotFound):
		return NewProblem(http.StatusNotFound, CodeNotFound, "no such import")
	case errors.Is(err, importer.ErrRunning):
		return NewProblem(http.StatusConflict, "import_running", "an import of yours is running: wait for it, cancel it or delete it")
	case errors.Is(err, importer.ErrTooMany):
		return NewProblem(http.StatusConflict, "too_many_imports", "you keep "+strconv.Itoa(importer.MaxImports)+" imports already: delete one first")
	case errors.Is(err, importer.ErrState):
		return NewProblem(http.StatusConflict, "import_state", "only an import whose preview finished can be applied: in preview, or cancelled or failed after it")
	case errors.Is(err, importer.ErrAttachState):
		return NewProblem(http.StatusConflict, "import_state", "only an applied import can ask its sources again: apply it first, to the end")
	case errors.Is(err, importer.ErrNothingToAttach):
		return NewProblem(http.StatusConflict, "import_nothing_to_attach", "no series of this import is without its source for want of an answer")
	case errors.Is(err, importer.ErrChanged):
		return NewProblem(http.StatusConflict, "import_changed", "the import changed since you looked at it: read it again before applying")
	case errors.Is(err, importer.ErrNotRunning):
		return NewProblem(http.StatusConflict, "import_not_running", "the import isn't running")
	case errors.Is(err, importer.ErrNoSuchItem):
		return NewProblem(http.StatusNotFound, CodeNotFound, "no such series in the import")
	case errors.Is(err, importer.ErrItemState):
		return NewProblem(http.StatusConflict, "import_item_state", "the series can't be resolved that way in its state")
	case errors.Is(err, importer.ErrNoSuchEntry):
		return fieldProblem("entry_id", "no such catalogue entry")
	case errors.Is(err, library.ErrSourceBusy), errors.Is(err, library.ErrSourceSilent):
		return searchError(ctx, err)
	case errors.Is(err, importer.ErrChoicesTooLong):
		return NewProblem(http.StatusTooManyRequests, "source_busy", "not made: the choices took too long; send this one again")
	case errors.Is(err, importer.ErrBusy):
		if w := responseWriter(ctx); w != nil {
			w.Header().Set("Retry-After", strconv.Itoa(importBusyRetry))
		}
		return NewProblem(http.StatusTooManyRequests, "busy", "the server is reading another backup; try again in a few seconds")
	case errors.Is(err, meta.ErrNotConfigured), errors.As(err, &metaErr):
		return metaError(ctx, err)
	}
	return err
}

func (s *Server) toImport(ctx context.Context, imp db.Import) (apigen.Import, error) {
	out := apigen.Import{
		Id: imp.ID, Format: apigen.ImportFormat(imp.Format), State: apigen.ImportState(imp.State),
		Message: nonEmpty(importMessage(isAdmin(ctx), imp.Message)), CreatedAt: imp.CreatedAt, FinishedAt: imp.FinishedAt, Outcomes: []apigen.ImportOutcomeCount{},
		Results: []apigen.ImportResultCount{}, Name: nonEmpty(imp.Name),
	}
	if imp.Origin != "" {
		out.Origin = ptr(apigen.ImportOrigin(imp.Origin))
	}
	if err := json.Unmarshal(imp.Summary, &out.Summary); err != nil {
		return apigen.Import{}, err
	}
	if out.Summary.Categories == nil {
		out.Summary.Categories = []apigen.ImportCategory{}
	}
	if out.Summary.PackageHints == nil {
		out.Summary.PackageHints = []apigen.ImportPackageHint{}
	}
	if out.Summary.NotUsedYet != nil {
		left := slices.DeleteFunc(*out.Summary.NotUsedYet, func(f apigen.ImportUnusedField) bool { return importer.UsedSince(f.Field) })
		if out.Summary.NotUsedYet = &left; len(left) == 0 {
			out.Summary.NotUsedYet = nil
		}
	}
	waiting, err := s.deps.Importer.Waiting(ctx, imp.ID)
	if err != nil {
		return apigen.Import{}, err
	}
	out.Waiting = toImportWaiting(waiting)
	without, err := s.deps.Importer.WithoutSource(ctx, imp.ID)
	if err != nil {
		return apigen.Import{}, err
	}
	out.WithoutSource = &without
	unanswered, err := s.deps.Importer.SourceUnanswered(ctx, imp.ID)
	if err != nil {
		return apigen.Import{}, err
	}
	out.SourceUnanswered = &unanswered
	counts, err := s.deps.Importer.Counts(ctx, imp.ID)
	if err != nil {
		return apigen.Import{}, err
	}
	results, err := s.deps.Importer.ResultCounts(ctx, imp.ID)
	if err != nil {
		return apigen.Import{}, err
	}
	for _, r := range results {
		out.Results = append(out.Results, apigen.ImportResultCount{Result: apigen.ImportResult(r.Result), Series: int(r.Series)})
	}
	revision, err := s.deps.Importer.Revision(ctx, imp.ID)
	if err != nil {
		return apigen.Import{}, err
	}
	out.Revision = &revision
	if imp.State == importer.StateApplying {
		p, err := s.deps.Importer.ApplyProgress(ctx, imp.ID)
		if err != nil {
			return apigen.Import{}, err
		}
		out.Progress.Done, out.Progress.Total = int(p.Done), int(p.Total)
	}
	for _, c := range counts {
		if imp.State != importer.StateApplying {
			out.Progress.Total += int(c.Series)
			if c.Outcome != importer.OutcomePending {
				out.Progress.Done += int(c.Series)
			}
		}
		out.Outcomes = append(out.Outcomes, apigen.ImportOutcomeCount{
			Outcome: apigen.ImportOutcome(c.Outcome), Series: int(c.Series), ChaptersRead: int(c.ChaptersRead), Bookmarks: int(c.Bookmarks),
			Skipped: ptr(int(c.Skipped)), AboveInstanceLimit: ptr(int(c.AboveInstanceLimit)),
		})
	}
	return out, nil
}

// ListMyImports lists the caller's imports.
func (s *Server) ListMyImports(ctx context.Context, req apigen.ListMyImportsRequestObject) (apigen.ListMyImportsResponseObject, error) {
	raw, err := decodePageToken(req.Params.PageToken)
	if err != nil {
		return nil, err
	}
	var after *importer.ImportCursor
	if raw != "" {
		c, ok := parseImportCursor(raw)
		if !ok {
			return nil, fieldProblem("page_token", "not a token from this API")
		}
		after = &c
	}
	page, err := s.deps.Importer.List(ctx, callerID(ctx), after, pageSize(req.Params.PageSize))
	if err != nil {
		return nil, err
	}
	out := apigen.ListMyImports200JSONResponse{Imports: make([]apigen.Import, len(page.Imports))}
	for i, imp := range page.Imports {
		if out.Imports[i], err = s.toImport(ctx, imp); err != nil {
			return nil, err
		}
	}
	if page.Next != nil {
		out.NextPageToken = encodePageToken(page.Next.CreatedAt.UTC().Format(time.RFC3339Nano) + " " + page.Next.ID.String())
	}
	return out, nil
}

func parseImportCursor(raw string) (importer.ImportCursor, bool) {
	at, id, ok := strings.Cut(raw, " ")
	if !ok {
		return importer.ImportCursor{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		return importer.ImportCursor{}, false
	}
	u, err := uuid.Parse(id)
	if err != nil {
		return importer.ImportCursor{}, false
	}
	return importer.ImportCursor{CreatedAt: t, ID: u}, true
}

// ApplyMyImport starts applying one of the caller's imports.
func (s *Server) ApplyMyImport(ctx context.Context, req apigen.ApplyMyImportRequestObject) (apigen.ApplyMyImportResponseObject, error) {
	var revision string
	if req.Body != nil && req.Body.Revision != nil {
		// The importer takes "" for none, which would apply unseen what a
		// client that lost its value meant to compare.
		if revision = *req.Body.Revision; revision == "" {
			return nil, fieldProblem("revision", "the revision is empty: leave it out to apply without a comparison")
		}
	}
	imp, err := s.deps.Importer.Apply(ctx, callerID(ctx), req.Id, revision)
	if err != nil {
		return nil, importError(ctx, err)
	}
	out, err := s.toImport(ctx, imp)
	if err != nil {
		return nil, err
	}
	return apigen.ApplyMyImport202JSONResponse(out), nil
}

// AttachMyImport asks again for the series of an applied import that were
// imported without their source.
func (s *Server) AttachMyImport(ctx context.Context, req apigen.AttachMyImportRequestObject) (apigen.AttachMyImportResponseObject, error) {
	imp, err := s.deps.Importer.Attach(ctx, callerID(ctx), req.Id)
	if err != nil {
		return nil, importError(ctx, err)
	}
	out, err := s.toImport(ctx, imp)
	if err != nil {
		return nil, err
	}
	return apigen.AttachMyImport202JSONResponse(out), nil
}

// CancelMyImport stops one of the caller's imports while it runs.
func (s *Server) CancelMyImport(ctx context.Context, req apigen.CancelMyImportRequestObject) (apigen.CancelMyImportResponseObject, error) {
	imp, err := s.deps.Importer.Cancel(ctx, callerID(ctx), req.Id)
	if err != nil {
		return nil, importError(ctx, err)
	}
	out, err := s.toImport(ctx, imp)
	if err != nil {
		return nil, err
	}
	return apigen.CancelMyImport200JSONResponse(out), nil
}

// toResolution checks that a choice is either an entry or skip.
func toResolution(entryID *string, skip *bool) (importer.Resolution, error) {
	switch {
	case deref(skip) && entryID != nil:
		return importer.Resolution{}, fieldProblem("skip", "give entry_id or skip, not both")
	case deref(skip):
		return importer.Resolution{Skip: true}, nil
	case strings.TrimSpace(deref(entryID)) != "":
		return importer.Resolution{EntryID: *entryID}, nil
	}
	return importer.Resolution{}, fieldProblem("entry_id", "give entry_id or skip")
}

// ResolveMyImportItems makes many choices at once.
func (s *Server) ResolveMyImportItems(ctx context.Context, req apigen.ResolveMyImportItemsRequestObject) (apigen.ResolveMyImportItemsResponseObject, error) {
	out := apigen.ResolveMyImportItems200JSONResponse{Results: make([]apigen.ImportChoiceResult, len(req.Body.Choices))}
	refuse := func(i int, err error) {
		r := &out.Results[i]
		r.Status = apigen.ImportChoiceResultStatusRefused
		out.Refused++
		var p *Problem
		if !errors.As(err, &p) {
			s.deps.Log.ErrorContext(ctx, "resolve import series", "import", req.Id, "idx", r.Idx, "err", err, "request_id", RequestID(ctx))
			p = NewProblem(http.StatusInternalServerError, CodeInternal, "something went wrong; try this one again")
		}
		r.Code, r.Message = &p.Code, nonEmpty(p.Detail)
		// Said for one choice, not for the answer to the call.
		if w := responseWriter(ctx); w != nil {
			w.Header().Del("Retry-After")
		}
	}
	var choices []importer.Choice
	var at []int // the position of each choice in the call
	for i, c := range req.Body.Choices {
		out.Results[i].Idx = int(c.Idx)
		r, err := toResolution(c.EntryId, c.Skip)
		if err != nil {
			refuse(i, err)
			continue
		}
		choices, at = append(choices, importer.Choice{Idx: c.Idx, Resolution: r}), append(at, i)
	}
	chosen, err := s.deps.Importer.ResolveMany(ctx, callerID(ctx), req.Id, choices)
	if err != nil {
		return nil, importError(ctx, err)
	}
	for j, c := range chosen {
		if c.Err != nil {
			refuse(at[j], importError(ctx, c.Err))
			continue
		}
		r := &out.Results[at[j]]
		if r.Status = apigen.ImportChoiceResultStatusResolved; choices[j].Skip {
			r.Status = apigen.ImportChoiceResultStatusSkipped
			out.Skipped++
		} else {
			out.Resolved++
		}
		r.Outcome = ptr(apigen.ImportOutcome(c.Item.Outcome))
		if c.Item.Result != "" {
			r.Result = ptr(apigen.ImportResult(c.Item.Result))
		}
	}
	return out, nil
}

// RematchMyImport matches items of the caller's list again.
func (s *Server) RematchMyImport(ctx context.Context, req apigen.RematchMyImportRequestObject) (apigen.RematchMyImportResponseObject, error) {
	outcomes := []string{importer.OutcomeNotFound}
	if req.Body != nil && req.Body.Outcomes != nil {
		outcomes = nil
		for _, o := range *req.Body.Outcomes {
			outcomes = append(outcomes, string(o))
		}
	}
	imp, err := s.deps.Importer.Rematch(ctx, callerID(ctx), req.Id, outcomes)
	if err != nil {
		return nil, importError(ctx, err)
	}
	out, err := s.toImport(ctx, imp)
	if err != nil {
		return nil, err
	}
	return apigen.RematchMyImport202JSONResponse(out), nil
}

// ResolveMyImportItem chooses the work of one of an import's series, or
// skips it.
func (s *Server) ResolveMyImportItem(ctx context.Context, req apigen.ResolveMyImportItemRequestObject) (apigen.ResolveMyImportItemResponseObject, error) {
	if req.Body == nil {
		return nil, fieldProblem("entry_id", "give entry_id or skip")
	}
	r, err := toResolution(req.Body.EntryId, req.Body.Skip)
	if err != nil {
		return nil, err
	}
	if _, err := s.deps.Importer.Resolve(ctx, callerID(ctx), req.Id, req.Idx, r); err != nil {
		return nil, importError(ctx, err)
	}
	page, err := s.deps.Importer.Items(ctx, callerID(ctx), req.Id, "", "", req.Idx-1, 1)
	if err != nil {
		return nil, importError(ctx, err)
	}
	if len(page.Items) == 0 || page.Items[0].Idx != req.Idx {
		return nil, importError(ctx, importer.ErrNoSuchItem) // deleted meanwhile
	}
	item, err := toImportItem(page.Items[0], page.InLibrary)
	if err != nil {
		return nil, err
	}
	return apigen.ResolveMyImportItem200JSONResponse(item), nil
}

// toImportWaiting is what of an import still waits; nil when nothing does.
func toImportWaiting(w db.ImportWaitingRow) *apigen.ImportWaiting {
	if w.Series == 0 {
		return nil
	}
	return &apigen.ImportWaiting{Series: int(w.Series), Chapters: int(w.Chapters), ReadThrough: int(w.ReadThrough), WorksGone: int(w.WorksGone)}
}

// CreateMyImport reads an uploaded backup and starts its preview.
func (s *Server) CreateMyImport(ctx context.Context, req apigen.CreateMyImportRequestObject) (apigen.CreateMyImportResponseObject, error) {
	out, created, err := s.uploadImport(ctx, req.Body, "backup", s.deps.Importer.Upload)
	if err != nil {
		return nil, err
	}
	if created {
		return apigen.CreateMyImport202JSONResponse(out), nil
	}
	return apigen.CreateMyImport200JSONResponse(out), nil
}

// UploadMyImportList reads an uploaded list and starts its preview.
func (s *Server) UploadMyImportList(ctx context.Context, req apigen.UploadMyImportListRequestObject) (apigen.UploadMyImportListResponseObject, error) {
	out, created, err := s.uploadImport(ctx, req.Body, "list", s.deps.Importer.UploadList)
	if err != nil {
		return nil, err
	}
	if created {
		return apigen.UploadMyImportList202JSONResponse(out), nil
	}
	return apigen.UploadMyImportList200JSONResponse(out), nil
}

// uploadImport hands the multipart field file to upload. what names the
// file for the caller.
func (s *Server) uploadImport(ctx context.Context, body *multipart.Reader, what string,
	upload func(context.Context, library.Viewer, io.Reader) (db.Import, bool, error),
) (apigen.Import, bool, error) {
	missing := fieldProblem("file", "send the "+what+" as the multipart field file")
	if body == nil {
		return apigen.Import{}, false, missing
	}
	for {
		part, err := body.NextPart()
		if errors.Is(err, io.EOF) {
			return apigen.Import{}, false, missing
		}
		if err != nil {
			var mb *http.MaxBytesError
			if errors.As(err, &mb) {
				return apigen.Import{}, false, tooLargeUpload()
			}
			return apigen.Import{}, false, NewProblem(http.StatusBadRequest, CodeInvalidRequest, "not a valid multipart body")
		}
		if part.FormName() != "file" {
			_ = part.Close()
			continue
		}
		imp, created, err := upload(ctx, s.libraryViewer(ctx), &arrivedFile{r: part, judge: func() error { return judgeAgain(ctx) }})
		_ = part.Close()
		if err != nil {
			return apigen.Import{}, false, importError(ctx, err)
		}
		out, err := s.toImport(ctx, imp)
		return out, created, err
	}
}

// arrivedFile asks judge once the whole file has arrived: its refusal takes
// the place of the end of the file, so nothing is made of it.
type arrivedFile struct {
	r     io.Reader
	judge func() error
}

func (f *arrivedFile) Read(p []byte) (int, error) {
	n, err := f.r.Read(p)
	if errors.Is(err, io.EOF) {
		if refused := f.judge(); refused != nil {
			return n, refused
		}
	}
	return n, err
}

// StartMyImportList opens a draft for the caller, or returns their open
// one of the same name.
func (s *Server) StartMyImportList(ctx context.Context, req apigen.StartMyImportListRequestObject) (apigen.StartMyImportListResponseObject, error) {
	origin := importer.OriginAPI
	if mcp.FromAssistant(ctx) {
		origin = importer.OriginAssistant
	}
	imp, created, err := s.deps.Importer.StartList(ctx, callerID(ctx), req.Body.Name, origin)
	if err != nil {
		return nil, importError(ctx, err)
	}
	out, err := s.toImport(ctx, imp)
	if err != nil {
		return nil, err
	}
	if created {
		return apigen.StartMyImportList201JSONResponse(out), nil
	}
	return apigen.StartMyImportList200JSONResponse(out), nil
}

// AddMyImportItems adds items to the caller's draft.
func (s *Server) AddMyImportItems(ctx context.Context, req apigen.AddMyImportItemsRequestObject) (apigen.AddMyImportItemsResponseObject, error) {
	items := make([]importer.ListItem, len(req.Body.Items))
	for i, it := range req.Body.Items {
		items[i] = fromImportListItem(it)
	}
	added, err := s.deps.Importer.AddItems(ctx, callerID(ctx), req.Id, items)
	if err != nil {
		return nil, importError(ctx, err)
	}
	out := apigen.AddMyImportItems200JSONResponse{Items: added.Items, Results: make([]apigen.ImportItemAdded, len(added.Results))}
	for i, r := range added.Results {
		out.Results[i] = apigen.ImportItemAdded{Ref: r.Ref, Status: apigen.ImportItemAddedStatus(r.Status)}
		switch r.Status {
		case importer.ItemAccepted:
			out.Accepted++
		case importer.ItemReplaced:
			out.Replaced++
		default:
			out.Invalid++
			out.Results[i].Field, out.Results[i].Reason = nonEmpty(r.Err.Field), &r.Err.Message
		}
	}
	return out, nil
}

func fromImportListItem(it apigen.ImportListItem) importer.ListItem {
	out := importer.ListItem{
		Ref: it.Ref, Title: it.Title, AltTitles: deref(it.AltTitles), Authors: deref(it.Authors), Year: it.Year, Type: it.Type,
		EntryID: it.EntryId, AddedAt: it.AddedAt, LastReadAt: it.LastReadAt, ReadThrough: it.ReadThrough, Categories: deref(it.Categories),
	}
	for _, x := range deref(it.ExternalIds) {
		out.ExternalIDs = append(out.ExternalIDs, importer.ExternalID{Provider: x.Provider, ID: x.Id})
	}
	for _, c := range deref(it.Chapters) {
		out.Chapters = append(out.Chapters, importer.ListChapter{
			Number: &c.Number, Read: deref(c.Read), Page: deref(c.Page), ReadAt: c.ReadAt, Bookmark: deref(c.Bookmark),
		})
	}
	return out
}

// PreviewMyImport starts matching the items of the caller's draft.
func (s *Server) PreviewMyImport(ctx context.Context, req apigen.PreviewMyImportRequestObject) (apigen.PreviewMyImportResponseObject, error) {
	imp, err := s.deps.Importer.StartPreview(ctx, callerID(ctx), req.Id)
	if err != nil {
		return nil, importError(ctx, err)
	}
	out, err := s.toImport(ctx, imp)
	if err != nil {
		return nil, err
	}
	return apigen.PreviewMyImport202JSONResponse(out), nil
}

func tooLargeUpload() error {
	return NewProblem(http.StatusRequestEntityTooLarge, "too_large", "the file is over "+strconv.Itoa(importer.MaxFileSize>>20)+" MiB")
}

// GetMyImport returns one of the caller's imports.
func (s *Server) GetMyImport(ctx context.Context, req apigen.GetMyImportRequestObject) (apigen.GetMyImportResponseObject, error) {
	imp, err := s.deps.Importer.Get(ctx, callerID(ctx), req.Id)
	if err != nil {
		return nil, importError(ctx, err)
	}
	out, err := s.toImport(ctx, imp)
	if err != nil {
		return nil, err
	}
	return apigen.GetMyImport200JSONResponse(out), nil
}

// DeleteMyImport deletes one of the caller's imports.
func (s *Server) DeleteMyImport(ctx context.Context, req apigen.DeleteMyImportRequestObject) (apigen.DeleteMyImportResponseObject, error) {
	lost, err := s.deps.Importer.Delete(ctx, callerID(ctx), req.Id)
	if err != nil {
		return nil, importError(ctx, err)
	}
	if w := toImportWaiting(lost); w != nil {
		return apigen.DeleteMyImport200JSONResponse{Waiting: *w}, nil
	}
	return apigen.DeleteMyImport204Response{}, nil
}

// ListMyImportItems lists the series of one of the caller's imports.
func (s *Server) ListMyImportItems(ctx context.Context, req apigen.ListMyImportItemsRequestObject) (apigen.ListMyImportItemsResponseObject, error) {
	raw, err := decodePageToken(req.Params.PageToken)
	if err != nil {
		return nil, err
	}
	after := int64(-1)
	if raw != "" {
		after, err = strconv.ParseInt(raw, 10, 32)
		if err != nil || after < 0 {
			return nil, fieldProblem("page_token", "not a token from this API")
		}
	}
	outcome := ""
	if req.Params.Outcome != nil {
		outcome = string(*req.Params.Outcome)
	}
	result := ""
	if req.Params.Result != nil {
		result = string(*req.Params.Result)
	}
	page, err := s.deps.Importer.Items(ctx, callerID(ctx), req.Id, outcome, result, int32(after), pageSize(req.Params.PageSize))
	if err != nil {
		return nil, importError(ctx, err)
	}
	out := apigen.ListMyImportItems200JSONResponse{Items: make([]apigen.ImportItem, len(page.Items))}
	for i, it := range page.Items {
		if out.Items[i], err = toImportItem(it, page.InLibrary); err != nil {
			return nil, err
		}
	}
	if page.Next >= 0 {
		out.NextPageToken = encodePageToken(strconv.Itoa(int(page.Next)))
	}
	return out, nil
}

func toImportItem(it db.ListImportItemsRow, inLibrary map[string]bool) (apigen.ImportItem, error) {
	item := apigen.ImportItem{
		Idx: int(it.Idx), Title: it.Title, Author: it.Author, Artist: it.Artist, SourceName: it.SourceName,
		SourceCompatId: it.SourceCompatID, SeriesKey: it.SeriesKey, AddedAt: it.AddedAt, Categories: nonNil(it.Categories),
		Outcome: apigen.ImportOutcome(it.Outcome), Message: nonEmpty(it.Message), EntryId: nonEmpty(it.EntryID),
		SourceId: nonEmpty(it.SourceID), Chapters: int(it.Chapters), ChaptersRead: int(it.ChaptersRead),
		Bookmarks: int(it.Bookmarks), Candidates: []apigen.ImportCandidate{}, AppliedAt: it.AppliedAt,
		Placed: int(it.Placed), Unplaced: int(it.Unplaced), Pending: int(it.Pending),
	}
	list, err := importer.Details(it.List)
	if err != nil {
		return apigen.ImportItem{}, err
	}
	if list != nil {
		item.Ref, item.List = nonEmpty(it.Ref), toImportListDetails(*list)
	}
	note, err := importer.ItemNote(it)
	if err != nil {
		return apigen.ImportItem{}, err
	}
	if note != "" {
		if it.Message != "" {
			note = it.Message + "; " + note
		}
		item.Message = &note
	}
	if it.Result != "" {
		item.Result = ptr(apigen.ImportResult(it.Result))
		item.Added = &it.Added
	}
	if it.Attach != "" && it.WorkID.Valid {
		item.WithoutSource = ptr(true)
	}
	if importer.SourceUnanswered(it.Outcome, it.Result, it.Message) {
		item.SourceUnanswered = ptr(true)
	}
	if it.HighestChapter >= 0 {
		item.HighestChapter = &it.HighestChapter
	}
	if it.WorkID.Valid {
		item.WorkId = ptr(it.WorkID.UUID)
	}
	var cands []importer.Candidate
	if err := json.Unmarshal(it.Candidates, &cands); err != nil {
		return apigen.ImportItem{}, err
	}
	for _, c := range cands {
		ic := apigen.ImportCandidate{EntryId: c.EntryID, Title: c.Title, Score: float32(c.Score), MatchedTitle: nonEmpty(c.MatchedTitle), AuthorsMatch: c.AuthorsMatch,
			Type: nonEmpty(c.Type), InLibrary: ptr(inLibrary[c.EntryID])}
		if len(c.Authors) > 0 {
			ic.Authors = &c.Authors
		}
		if c.Year > 0 {
			ic.Year = ptr(int(c.Year))
		}
		item.Candidates = append(item.Candidates, ic)
	}
	return item, nil
}

func toImportListDetails(d importer.ListDetails) *apigen.ImportListDetails {
	out := &apigen.ImportListDetails{
		EntryId: nonEmpty(d.EntryID), LastReadAt: d.LastReadAt, ReadThrough: d.ReadThrough, Type: nonEmpty(d.Type),
	}
	if len(d.AltTitles) > 0 {
		out.AltTitles = &d.AltTitles
	}
	if len(d.Authors) > 0 {
		out.Authors = &d.Authors
	}
	if d.Year != 0 {
		out.Year = &d.Year
	}
	if len(d.ExternalIDs) > 0 {
		ids := make([]apigen.ImportExternalId, len(d.ExternalIDs))
		for i, x := range d.ExternalIDs {
			ids[i] = apigen.ImportExternalId{Provider: x.Provider, Id: x.ID}
		}
		out.ExternalIds = &ids
	}
	return out
}
