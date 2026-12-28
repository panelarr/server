// SPDX-License-Identifier: GPL-3.0-or-later

package importer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/panelarr/server/internal/library"
	"github.com/panelarr/server/internal/store/db"
)

// StateDraft is a list still being filled: nothing runs, and items may
// come and be replaced until its preview starts.
const StateDraft = "draft"

// Errors callers map to responses.
var (
	// ErrNotDraft: items for an import that isn't an open draft.
	ErrNotDraft = errors.New("importer: the import isn't a draft")
	// ErrEmpty: previewing a draft without items.
	ErrEmpty = errors.New("importer: the draft has no items")
	// ErrPreviewState: previewing an import that isn't a draft, nor a list
	// whose preview stopped early.
	ErrPreviewState = errors.New("importer: the import can't be previewed in its state")
	// ErrPreviewUnfinished: resolving an item that isn't matched yet, or
	// choosing an entry for a list whose preview stopped early, which would
	// apply it before the list is previewed.
	ErrPreviewUnfinished = errors.New("importer: the preview isn't finished")
	// ErrRematchState: matching again an import that isn't a list whose
	// preview or apply is over.
	ErrRematchState = errors.New("importer: the import can't be matched again")
	// ErrNothingToMatch: no item of the outcomes asked for is left.
	ErrNothingToMatch = errors.New("importer: no items to match again")
)

// DraftOpenError: the user has another draft open.
type DraftOpenError struct{ Name string }

func (e *DraftOpenError) Error() string { return "importer: a draft is open: " + e.Name }

// StartList opens a draft for the user, or returns the open one when it
// has the same name (created false), so a repeated call finds it again.
func (s *Service) StartList(ctx context.Context, userID uuid.UUID, name, origin string) (db.Import, bool, error) {
	name, ferr := cleanText("name", name, MaxListName)
	if ferr != nil {
		return db.Import{}, false, ferr
	}
	sum, err := json.Marshal(Summary{Categories: []Category{}})
	if err != nil {
		return db.Import{}, false, err
	}
	for {
		cur, err := s.st.GetImportDraft(ctx, userID)
		switch {
		case err == nil && cur.Name == name:
			return cur, false, nil
		case err == nil:
			return db.Import{}, false, &DraftOpenError{Name: cur.Name}
		case !errors.Is(err, pgx.ErrNoRows):
			return db.Import{}, false, err
		}
		// An upload counted at the same moment may bring the user to one
		// over MaxImports, never more: each kind has an index that allows
		// one at a time.
		if n, err := s.st.CountImports(ctx, userID); err != nil {
			return db.Import{}, false, err
		} else if n >= MaxImports {
			return db.Import{}, false, ErrTooMany
		}
		imp, err := s.st.CreateListImport(ctx, db.CreateListImportParams{UserID: userID, Name: name, State: StateDraft, Summary: sum, Origin: origin})
		if errors.Is(err, pgx.ErrNoRows) {
			// Another call opened a draft since: look at that one.
			if err := ctx.Err(); err != nil {
				return db.Import{}, false, err
			}
			continue
		}
		if err != nil {
			return db.Import{}, false, err
		}
		s.log.InfoContext(ctx, "import list started", "component", "audit", "actor", userID, "import", imp.ID, "origin", origin)
		return imp, true, nil
	}
}

// What adding did with an item.
const (
	ItemAccepted = "accepted"
	ItemReplaced = "replaced"
	ItemInvalid  = "invalid"
)

// ItemAdded is what adding did with one item; Err says why it is invalid.
type ItemAdded struct {
	Ref, Status string
	Err         *FieldError
}

// AddedItems is what adding a batch did.
type AddedItems struct {
	// Results are in the order of the items.
	Results []ItemAdded
	// Items the draft holds now.
	Items int
}

// AddItems puts items into the user's draft. An item whose ref the draft
// has replaces that one, in its place. Invalid items change nothing and
// don't stop the others.
func (s *Service) AddItems(ctx context.Context, userID, id uuid.UUID, items []ListItem) (AddedItems, error) {
	out := AddedItems{Results: make([]ItemAdded, len(items))}
	rows := make([]listRow, len(items))
	var refs []string
	inCall := map[string]bool{}
	for i, it := range items {
		res := &out.Results[i]
		res.Ref = it.Ref
		if rows[i], res.Err = rowOfItem(it); res.Err != nil {
			continue
		}
		if inCall[rows[i].ref] {
			res.Err = &FieldError{"ref", "an earlier item of this call has the same ref"}
			continue
		}
		inCall[rows[i].ref] = true
		refs = append(refs, rows[i].ref)
	}
	err := s.st.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		// The lock keeps batches one after another (positions and limits)
		// and the preview from starting in between.
		imp, err := q.LockImport(ctx, db.LockImportParams{ID: id, UserID: userID})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if imp.State != StateDraft {
			return ErrNotDraft
		}
		tot, err := q.ImportListTotals(ctx, id)
		if err != nil {
			return err
		}
		cats, err := q.ImportListCategories(ctx, id)
		if err != nil {
			return err
		}
		have, err := q.ImportListRefs(ctx, db.ImportListRefsParams{ImportID: id, Refs: refs})
		if err != nil {
			return err
		}
		at := make(map[string]db.ImportListRefsRow, len(have))
		for _, h := range have {
			at[h.Ref] = h
		}
		budget := listBudget{items: tot.Items, chapters: tot.Chapters, categories: make(map[string]bool, len(cats))}
		for _, c := range cats {
			budget.categories[c.Name] = true
		}
		next := tot.LastIdx + 1
		for i, row := range rows {
			res := &out.Results[i]
			if res.Err != nil {
				continue
			}
			old, replaces := at[row.ref]
			idx, was := next, int32(-1)
			if replaces {
				idx, was = old.Idx, old.Chapters
			}
			if res.Err = budget.admit(row, was); res.Err != nil {
				continue
			}
			if err := q.UpsertImportListItem(ctx, db.UpsertImportListItemParams{
				ImportID: id, Idx: idx, Ref: row.ref, Title: row.title, Author: row.author, AddedAt: row.addedAt,
				Categories: row.categories, Chapters: row.chapters, ChaptersRead: row.read, Bookmarks: row.bookmarks, List: row.list,
			}); err != nil {
				return err
			}
			if res.Status = ItemReplaced; !replaces {
				res.Status = ItemAccepted
				next++
			}
		}
		out.Items = int(budget.items)
		_, err = summarizeList(ctx, q, id)
		return err
	})
	if err != nil {
		return AddedItems{}, err
	}
	for i := range out.Results {
		if out.Results[i].Err != nil {
			out.Results[i].Status = ItemInvalid
		}
	}
	return out, nil
}

// summarizeList sums up a list's items as its import's summary, with what
// is kept but not used yet.
func summarizeList(ctx context.Context, q *db.Queries, id uuid.UUID) ([]byte, error) {
	tot, err := q.ImportListTotals(ctx, id)
	if err != nil {
		return nil, err
	}
	cats, err := q.ImportListCategories(ctx, id)
	if err != nil {
		return nil, err
	}
	sum := Summary{
		Series: int(tot.Items), Chapters: int(tot.Chapters), ChaptersRead: int(tot.ChaptersRead), InProgress: int(tot.InProgress),
		Bookmarks: int(tot.Bookmarks), History: int(tot.Dated), ReadThrough: int(tot.WithReadThrough), Categories: make([]Category, len(cats)),
	}
	for i, c := range cats {
		sum.Categories[i] = Category{Name: c.Name, Series: int(c.Series)}
	}
	if tot.WithCategories > 0 {
		sum.NotUsedYet = append(sum.NotUsedYet, UnusedField{"categories", int(tot.WithCategories)})
	}
	raw, err := json.Marshal(sum)
	if err != nil {
		return nil, err
	}
	return raw, q.SetImportSummary(ctx, db.SetImportSummaryParams{ID: id, Summary: raw})
}

// StartPreview closes the user's draft and starts matching its items. A
// list whose preview was cancelled or failed goes on with the items not
// matched yet: its items can't be uploaded again like a backup.
func (s *Service) StartPreview(ctx context.Context, userID, id uuid.UUID) (db.Import, error) {
	if _, err := s.Get(ctx, userID, id); err != nil { // settles dead imports, too
		return db.Import{}, err
	}
	var imp db.Import
	err := s.st.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		cur, err := q.LockImport(ctx, db.LockImportParams{ID: id, UserID: userID})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if cur.Format != FormatList {
			return ErrPreviewState
		}
		tot, err := q.ImportListTotals(ctx, id)
		if err != nil {
			return err
		}
		switch cur.State {
		case StateDraft:
			if tot.Items == 0 {
				return ErrEmpty
			}
		case StateCancelled, StateFailed:
			if tot.Pending == 0 {
				return ErrPreviewState // every item is matched: apply it
			}
		default:
			return ErrPreviewState
		}
		imp, err = q.StartListPreview(ctx, id)
		if isUniqueViolation(err) {
			return ErrRunning
		}
		if err != nil {
			return err
		}
		created, err := s.enqueuePreview(ctx, q, &imp)
		if err == nil && !created {
			return ErrRunning // the cancelled preview's task still stops, as in Apply
		}
		return err
	})
	if err != nil {
		return db.Import{}, err
	}
	s.log.InfoContext(ctx, "import list previewing", "component", "audit", "actor", userID, "import", id)
	return imp, nil
}

// Rematch matches the items of a list again that have one of the outcomes
// (not_found, needs_choice, not_allowed) and weren't chosen, skipped or
// applied, once its preview or apply is over. A backup takes not_allowed,
// and needs_choice for the series its source didn't answer for. The import
// then is in preview again, and applying it goes on with what is new.
func (s *Service) Rematch(ctx context.Context, userID, id uuid.UUID, outcomes []string) (db.Import, error) {
	if _, err := s.Get(ctx, userID, id); err != nil { // settles dead imports, too
		return db.Import{}, err
	}
	var imp db.Import
	var n int64
	err := s.st.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		cur, err := q.LockImport(ctx, db.LockImportParams{ID: id, UserID: userID})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		backup := cur.Format != FormatList
		switch {
		// A backup is matched again only for what may turn out otherwise by
		// now: what the content limit or the account's grants refused, and
		// what its source didn't answer for.
		case cur.State == StateDraft || (backup && slices.ContainsFunc(outcomes, func(o string) bool {
			return o != OutcomeNotAllowed && o != OutcomeNeedsChoice
		})):
			return ErrRematchState
		case cur.State == StatePreviewing || cur.State == StateApplying:
			return ErrRunning
		}
		reset := db.ResetImportItemsParams{ImportID: id, Outcomes: outcomes}
		if backup {
			reset.Unanswered = []string{whyNoAnswer, whyGivenUp, whyNoAnswerOld}
		}
		if n, err = q.ResetImportItems(ctx, reset); err != nil {
			return err
		}
		if n == 0 {
			return ErrNothingToMatch
		}
		imp, err = q.StartListPreview(ctx, id)
		if isUniqueViolation(err) {
			return ErrRunning
		}
		if err != nil {
			return err
		}
		created, err := s.enqueuePreview(ctx, q, &imp)
		if err == nil && !created {
			return ErrRunning // as in StartPreview
		}
		return err
	})
	if err != nil {
		return db.Import{}, err
	}
	s.log.InfoContext(ctx, "import list matching again", "component", "audit", "actor", userID, "import", id, "series", n)
	return imp, nil
}

// UploadList reads a whole list from a JSON file and starts its preview,
// under the rules of a backup's upload (see Upload).
func (s *Service) UploadList(ctx context.Context, v library.Viewer, file io.Reader) (db.Import, bool, error) {
	empty := &BadListError{[]FieldError{{"file", "is empty"}}}
	return s.receive(ctx, v, file, empty, s.storeList)
}

func (s *Service) storeList(ctx context.Context, v library.Viewer, f *os.File, sum string) (db.Import, bool, error) {
	if s.beforeRead != nil {
		s.beforeRead()
	}
	name, rows, err := readList(f)
	_ = f.Close()
	_ = os.Remove(f.Name())
	if err != nil {
		return db.Import{}, false, err
	}
	var imp db.Import
	err = s.st.InTx(ctx, func(q *db.Queries, tx pgx.Tx) error {
		if n, err := q.CountImports(ctx, v.UserID); err != nil {
			return err
		} else if n >= MaxImports {
			return ErrTooMany
		}
		var err error
		imp, err = q.CreateListImport(ctx, db.CreateListImportParams{UserID: v.UserID, Name: name, FileSha256: sum, State: StatePreviewing, Summary: []byte("{}"), Origin: OriginFile})
		if isUniqueViolation(err) {
			return ErrRunning
		}
		if err != nil {
			return err
		}
		if _, err := tx.CopyFrom(ctx, pgx.Identifier{"import_items"}, listItemColumns, pgx.CopyFromSlice(len(rows), func(i int) ([]any, error) {
			r := rows[i]
			return []any{imp.ID, i, r.ref, r.title, r.author, "", "", r.addedAt, r.categories, r.chapters, r.read, r.bookmarks, r.list}, nil
		})); err != nil {
			return err
		}
		if imp.Summary, err = summarizeList(ctx, q, imp.ID); err != nil {
			return err
		}
		_, err = s.enqueuePreview(ctx, q, &imp)
		return err
	})
	if err != nil {
		return db.Import{}, false, err
	}
	s.log.InfoContext(ctx, "import list uploaded", "component", "audit", "actor", v.UserID, "import", imp.ID, "series", len(rows))
	return imp, true, nil
}

// listItemColumns are the columns an uploaded list fills.
var listItemColumns = []string{
	"import_id", "idx", "ref", "title", "author", "source_compat_id", "series_key",
	"added_at", "categories", "chapters", "chapters_read", "bookmarks", "list",
}

// Details are what a list gave for an item (import_items.list); nil for a
// backup's series.
func Details(raw []byte) (*ListDetails, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var d ListDetails
	if err := json.Unmarshal(raw, &d); err != nil {
		return nil, fmt.Errorf("list details: %w", err)
	}
	return &d, nil
}
