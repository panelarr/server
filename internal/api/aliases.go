// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/panelarr/server/internal/api/apigen"
)

// The IDs of a work that was joined into another one (docs/joining.md), of
// its chapters and of their copies keep working wherever a request names them.
//
// That costs a request nothing as long as it succeeds: an old ID names nothing
// any more, so its request fails, and only then is it looked up and tried
// again with the new one. The same covers a join that commits while a request
// runs, which may find a chapter on another work than it read a moment before
// (see movedUnder). Requests that answer with nothing instead of failing are
// looked up first.
var lookUpFirst = map[string]bool{
	"GetMyHistory": true, "GetReaderSettings": true, "PutReaderSettings": true, "DeleteReaderSettings": true,
}

// followJoins is the middleware that does it.
func (s *Server) followJoins(next apigen.StrictHandlerFunc, operation string) apigen.StrictHandlerFunc {
	return func(ctx context.Context, w http.ResponseWriter, r *http.Request, request any) (any, error) {
		if lookUpFirst[operation] {
			now, _, err := s.currentIDs(ctx, request)
			if err != nil {
				return nil, err
			}
			return next(ctx, w, r, now)
		}
		res, err := next(ctx, w, r, request)
		if err == nil || ctx.Err() != nil {
			return res, err
		}
		now, changed, lerr := s.currentIDs(ctx, request)
		if lerr != nil || !changed && (!namesWorkOrChapter(request) || !movedUnder(err)) {
			return res, err
		}
		return next(ctx, w, r, now)
	}
}

// movedUnder reports whether err may come from a join that committed between
// two statements of a request. A chapter that only the joined work had moves
// and keeps its ID, so nothing is looked up for it: what is asked of the work
// it was read with is not found (also by a write that holds its work first),
// and what is written under that work fails on the foreign key. Such a request
// wrote nothing, so it can simply run again. A source's "not found" is not
// ours: it would only be asked a second time.
func movedUnder(err error) bool {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return pg.Code == foreignKeyViolation
	}
	var p *Problem
	return errors.As(err, &p) && p.Status == http.StatusNotFound && !p.theirs
}

const foreignKeyViolation = "23503"

func namesWorkOrChapter(request any) bool {
	v := reflect.ValueOf(request)
	if v.Kind() != reflect.Struct {
		return false
	}
	// A copy, as collecting the IDs replaces pointers in what it looks at.
	out := reflect.New(v.Type()).Elem()
	out.Set(v)
	var f idFields
	f.collect(out)
	return len(f.works)+len(f.chapters) > 0
}

const workScope = "work:"

// currentIDs returns the request with the IDs of joined works, chapters and
// copies replaced by what they stand for now, and whether there were any.
func (s *Server) currentIDs(ctx context.Context, request any) (any, bool, error) {
	v := reflect.ValueOf(request)
	if v.Kind() != reflect.Struct || s.deps.Store == nil {
		return request, false, nil
	}
	out := reflect.New(v.Type()).Elem()
	out.Set(v)
	var f idFields
	f.collect(out)
	if len(f.works)+len(f.chapters)+len(f.copies) == 0 && f.scope == nil {
		return request, false, nil
	}
	var scoped uuid.UUID
	works := values(f.works)
	if f.scope != nil {
		if id, err := uuid.Parse(strings.TrimPrefix(*f.scope, workScope)); err == nil {
			scoped, works = id, append(works, id)
		}
	}
	to := map[uuid.UUID]uuid.UUID{}
	if len(works) > 0 {
		rows, err := s.deps.Store.ResolveWorks(ctx, works)
		if err != nil {
			return nil, false, err
		}
		for _, a := range rows {
			to[a.OldID] = a.WorkID
		}
	}
	if len(f.chapters) > 0 {
		rows, err := s.deps.Store.ResolveChapters(ctx, values(f.chapters))
		if err != nil {
			return nil, false, err
		}
		for _, a := range rows {
			to[a.OldID] = a.ChapterID
		}
	}
	if len(f.copies) > 0 {
		rows, err := s.deps.Store.ResolveCopies(ctx, values(f.copies))
		if err != nil {
			return nil, false, err
		}
		for _, a := range rows {
			to[a.OldID] = a.CopyID
		}
	}
	if len(to) == 0 {
		return request, false, nil
	}
	for _, p := range append(append(f.works, f.chapters...), f.copies...) {
		if id, ok := to[*p]; ok {
			*p = id
		}
	}
	if id, ok := to[scoped]; ok && f.scope != nil {
		*f.scope = workScope + id.String()
	}
	return out.Interface(), true, nil
}

func values(ps []*uuid.UUID) []uuid.UUID {
	out := make([]uuid.UUID, len(ps))
	for i, p := range ps {
		out[i] = *p
	}
	return out
}

// idFields points at the IDs in a request object, by the names the API uses.
type idFields struct {
	works, chapters, copies []*uuid.UUID
	scope                   *string
}

func (f *idFields) collect(v reflect.Value) {
	t := v.Type()
	for i := range t.NumField() {
		fv, name := v.Field(i), t.Field(i).Name
		switch name {
		case "WorkId":
			f.works = append(f.works, uuids(fv)...)
		case "ChapterId", "ChapterIds":
			f.chapters = append(f.chapters, uuids(fv)...)
		case "VariantId":
			f.copies = append(f.copies, uuids(fv)...)
		case "Scope":
			if fv.Kind() == reflect.String && strings.HasPrefix(fv.String(), workScope) {
				f.scope = fv.Addr().Interface().(*string)
			}
		case "Params":
			if fv.Kind() == reflect.Struct {
				f.collect(fv)
			}
		case "Body":
			if fv.Kind() == reflect.Pointer && !fv.IsNil() && fv.Elem().Kind() == reflect.Struct {
				f.collect(fv.Elem())
			}
		}
	}
}

// uuids returns pointers to the IDs in a field: one, one that may be missing,
// or a list. A pointed-to ID is copied first, so the request it came from
// stays as it was.
func uuids(v reflect.Value) []*uuid.UUID {
	switch p := v.Addr().Interface().(type) {
	case *uuid.UUID:
		return []*uuid.UUID{p}
	case **uuid.UUID:
		if *p == nil {
			return nil
		}
		id := **p
		*p = &id
		return []*uuid.UUID{*p}
	case *[]uuid.UUID:
		return each(*p)
	case **[]uuid.UUID:
		if *p != nil {
			return each(**p)
		}
	}
	return nil
}

func each(ids []uuid.UUID) []*uuid.UUID {
	out := make([]*uuid.UUID, len(ids))
	for i := range ids {
		out[i] = &ids[i]
	}
	return out
}
