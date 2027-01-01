// SPDX-License-Identifier: GPL-3.0-or-later

package importer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/panelarr/server/internal/reader"
	"github.com/panelarr/server/internal/store/db"
)

// This file places the reading of an item of a list. The rules are in
// docs/import.md, "Reading of a list".

// errWorkGone: the item's work was deleted while its reading was placed.
// Trying again adds it anew.
var errWorkGone = errors.New("importer: the work was deleted meanwhile")

const (
	whyKeptUnreadFmt = "%d chapters stay unread: an earlier list had marked them, and they aren't read now"
	whyWorkGone      = "the work is no longer in Panelarr, so the reading that waited for its chapters can't be placed: import the title again"
	whyNoChaptersFmt = "read up to %s: none of the work's numbered chapters are known yet, they are marked read when they appear"
	whyAboveFmt      = "read up to %s, but the highest chapter Panelarr knows is %s: check the number; chapters up to it are marked read when they appear"
)

// lockWork keeps the work's chapters as they are until q's transaction
// ends. A rebuild of them that is waiting then sees what was recorded, so
// chapters can't slip in between looking for them and recording the rest
// as waiting.
func lockWork(ctx context.Context, q *db.Queries, workID uuid.UUID) error {
	if _, err := q.ShareWork(ctx, workID); errors.Is(err, pgx.ErrNoRows) {
		return errWorkGone
	} else if err != nil {
		return err
	}
	return nil
}

// listMark is the reading to write on one chapter of a list's item.
type listMark struct {
	id   uuid.UUID
	n    float64
	page int32
	read bool
	// at is when it was read; reader.Undated when nobody knows.
	at time.Time
	// again: an earlier list marked the chapter read. If it isn't read
	// now, the user marked it unread since, and it stays so.
	again bool
}

// listPlacement is what placing a list's item did.
type listPlacement struct {
	placement
	// readNumbers are all chapter numbers the item marked read so far.
	readNumbers []float64
	// keptUnread counts chapters left unread because an earlier list had
	// marked them and they aren't read now.
	keptUnread int32
	// marked: this placement marked something read or started.
	marked bool
}

// placeList writes the reading of a list's item on its work's chapters: of
// the listed chapters that still wait (chs), and of every chapter up to
// read_through the item hasn't marked yet (done). markedBefore says that an
// earlier placement of the item marked something, so this one dates nothing
// with last_read_at. The caller holds the work's and the item's lock. No
// time counts as later than latest.
func (s *Service) placeList(ctx context.Context, q *db.Queries, userID uuid.UUID, it db.ImportItem, workID uuid.UUID, chs []Chapter, done []float64, markedBefore bool, created, latest time.Time) (listPlacement, error) {
	out := listPlacement{readNumbers: slices.Clone(done)}
	if out.readNumbers == nil {
		out.readNumbers = []float64{}
	}
	det, err := Details(it.List)
	if err != nil {
		return out, err
	}
	if err := q.LockReading(ctx, db.LockReadingParams{UserID: userID, WorkID: workID}); err != nil {
		return out, err
	}
	order, err := q.ReadingOrder(ctx, workID)
	if err != nil {
		return out, err
	}
	rows, err := q.WorkProgress(ctx, db.WorkProgressParams{UserID: userID, WorkID: workID})
	if err != nil {
		return out, err
	}
	others, err := q.NumbersReadByOtherItems(ctx, db.NumbersReadByOtherItemsParams{WorkID: workID, UserID: userID, ImportID: it.ImportID, Idx: it.Idx})
	if err != nil {
		return out, err
	}
	known := make(map[float64]uuid.UUID, len(order))
	for _, c := range order {
		if c.Number != nil {
			known[*c.Number] = c.ID
		}
	}
	mine, before := setOf(done), setOf(others)
	// completed has the chapters with progress: true for those read.
	completed := make(map[uuid.UUID]bool, len(rows))
	for _, r := range rows {
		completed[r.ChapterID] = r.Completed
	}

	marks := map[float64]*listMark{}
	markOf := func(n float64) *listMark {
		mk := marks[n]
		if mk == nil {
			mk = &listMark{id: known[n], n: n, at: reader.Undated, again: before[n]}
			marks[n] = mk
		}
		return mk
	}
	touched := map[float64]bool{}
	bp := db.ImportBookmarksParams{UserID: userID}
	for _, c := range chs {
		n := number(c.Number)
		id, ok := known[n]
		if !ok {
			out.pending = append(out.pending, c)
			continue
		}
		touched[n] = true
		at, dated := reader.Undated, c.ReadAt != 0
		if dated {
			if at = time.UnixMilli(c.ReadAt).UTC(); at.After(latest) {
				at = latest
				out.clamped++
			}
		}
		if (c.Read || c.Page > 0) && !mine[n] {
			mk := markOf(n)
			mk.read, mk.page, mk.at = c.Read, int32(min(c.Page, math.MaxInt32)), at //nolint:gosec // clamped
		}
		if c.Bookmark {
			if !dated {
				at = earliest(created, latest) // a bookmark's time is never shown
			}
			bp.ChapterIds = append(bp.ChapterIds, id)
			bp.CreatedAt = append(bp.CreatedAt, at)
		}
	}
	if det != nil && det.ReadThrough != nil {
		for n := range known {
			if n <= *det.ReadThrough && !mine[n] {
				markOf(n).read = true
				touched[n] = true
			}
		}
	}
	for n, mk := range marks {
		if mk.read {
			out.readNumbers = append(out.readNumbers, n)
		}
		read, has := completed[mk.id]
		if mk.again && !read && (mk.read || !has) {
			out.keptUnread++
			delete(marks, n)
			delete(touched, n)
		}
	}
	slices.Sort(out.readNumbers)
	out.placed = int32(len(touched)) //nolint:gosec // a work's chapters

	todo := make([]*listMark, 0, len(marks))
	for _, mk := range marks {
		todo = append(todo, mk)
	}
	slices.SortFunc(todo, func(a, b *listMark) int { return slices.Compare(a.id[:], b.id[:]) })
	if !markedBefore {
		clamped, err := dateLast(det, it.Chapters, marks, latest)
		if err != nil {
			return out, err
		}
		out.clamped += clamped
	}
	out.marked = len(marks) > 0
	points, err := q.ContinuePoints(ctx, db.ContinuePointsParams{UserID: userID, WorkIds: []uuid.UUID{workID}})
	if err != nil {
		return out, err
	}
	var point *db.ContinuePoint
	if len(points) > 0 {
		point = &points[0]
	}
	out.droppedDates = keepContinue(order, rows, todo, created, point)

	pp := db.ImportListProgressParams{UserID: userID, Since: created}
	ap := db.ImportListProgressAgainParams{UserID: userID}
	for _, mk := range todo {
		if mk.again {
			ap.ChapterIds, ap.Pages = append(ap.ChapterIds, mk.id), append(ap.Pages, mk.page)
			ap.ReadAt = append(ap.ReadAt, mk.at)
			continue
		}
		pp.ChapterIds, pp.Pages = append(pp.ChapterIds, mk.id), append(pp.Pages, mk.page)
		pp.Completed, pp.ReadAt = append(pp.Completed, mk.read), append(pp.ReadAt, mk.at)
	}
	if len(pp.ChapterIds) > 0 {
		n, err := q.ImportListProgress(ctx, pp)
		if err != nil {
			return out, err
		}
		out.changed += n
	}
	if len(ap.ChapterIds) > 0 {
		n, err := q.ImportListProgressAgain(ctx, ap)
		if err != nil {
			return out, err
		}
		out.changed += n
	}
	if len(bp.ChapterIds) > 0 {
		n, err := q.ImportBookmarks(ctx, bp)
		if err != nil {
			return out, err
		}
		out.changed += n
	}
	return out, nil
}

// dateLast gives the item's last_read_at to its last chapter: the highest
// one with reading among marks, unless that has a date of its own. When the
// item dates another chapter as late, that one already tells it. Only the
// first placement that marks something calls it, so the date is given once.
// It returns how many times it capped at latest.
func dateLast(det *ListDetails, chapters []byte, marks map[float64]*listMark, latest time.Time) (int32, error) {
	if det == nil || det.LastReadAt == nil || len(marks) == 0 {
		return 0, nil
	}
	var last *listMark
	for _, mk := range marks {
		if last == nil || mk.n > last.n {
			last = mk
		}
	}
	if !last.at.Equal(reader.Undated) {
		return 0, nil
	}
	var listed []Chapter
	if err := json.Unmarshal(chapters, &listed); err != nil {
		return 0, err
	}
	for _, c := range listed {
		if c.ReadAt >= det.LastReadAt.UnixMilli() {
			return 0, nil
		}
	}
	if last.at = det.LastReadAt.UTC(); last.at.After(latest) {
		last.at = latest
		return 1, nil
	}
	return 0, nil
}

// keepContinue makes sure the marks don't move where the user continues
// the work back: a date later than their last reading here may only move it
// forward. If the dates would move it back, those later ones are dropped,
// and the chapters are marked without a date. It returns how many dates it
// dropped.
func keepContinue(order []db.ReadingOrderRow, rows []db.Progress, marks []*listMark, since time.Time, point *db.ContinuePoint) (dropped int32) {
	if len(rows) == 0 {
		return 0 // nothing read here yet
	}
	chs := make([]reader.ReadingChapter, len(order))
	pos := make(map[uuid.UUID]int, len(order))
	for i, c := range order {
		chs[i], pos[c.ID] = reader.ReadingChapter{ID: c.ID, Available: c.Available}, i
	}
	at := func(rows []db.Progress) int {
		if id := reader.ContinueAt(chs, rows, point); id != nil {
			return pos[*id]
		}
		return len(order) // everything is read
	}
	if at(withMarks(rows, marks, since)) >= at(rows) {
		return 0
	}
	newest := slices.MaxFunc(rows, func(a, b db.Progress) int { return a.UpdatedAt.Compare(b.UpdatedAt) }).UpdatedAt
	for _, mk := range marks {
		if mk.at.After(newest) {
			mk.at = reader.Undated
			dropped++
		}
	}
	return dropped
}

// withMarks is the user's progress as ImportListProgress would leave it.
func withMarks(rows []db.Progress, marks []*listMark, since time.Time) []db.Progress {
	out := slices.Clone(rows)
	idx := make(map[uuid.UUID]int, len(rows))
	for i, r := range rows {
		idx[r.ChapterID] = i
	}
	for _, mk := range marks {
		i, ok := idx[mk.id]
		if !ok {
			out = append(out, db.Progress{ChapterID: mk.id, Completed: mk.read, UpdatedAt: mk.at})
			continue
		}
		r := &out[i]
		if newer := mk.at.After(r.UpdatedAt); newer || !r.UpdatedAt.After(since) {
			r.Completed = r.Completed || mk.read
			if newer {
				r.UpdatedAt = mk.at
			}
		}
	}
	return out
}

func setOf(ns []float64) map[float64]bool {
	out := make(map[float64]bool, len(ns))
	for _, n := range ns {
		out[n] = true
	}
	return out
}

// adoptList works out where the reading of an item stands that was applied
// before read_through was used: the chapters still to place, and the
// numbers marked read already. Such an item may have given up on chapters
// after PendingFor; those not there by then wait again.
func adoptList(ctx context.Context, q *db.Queries, it db.ImportItem, workID uuid.UUID) (waiting []Chapter, done []float64, err error) {
	var all []Chapter
	if err := json.Unmarshal(it.Chapters, &all); err != nil {
		return nil, nil, err
	}
	if len(it.PendingChapters) > 0 {
		if err := json.Unmarshal(it.PendingChapters, &waiting); err != nil {
			return nil, nil, err
		}
	} else if it.Unplaced > 0 && it.AppliedAt != nil {
		order, err := q.ReadingOrder(ctx, workID)
		if err != nil {
			return nil, nil, err
		}
		inTime := map[float64]bool{}
		for _, c := range order {
			if c.Number != nil && !c.CreatedAt.After(it.AppliedAt.Add(PendingFor)) {
				inTime[*c.Number] = true
			}
		}
		for _, c := range all {
			if !inTime[number(c.Number)] {
				waiting = append(waiting, c)
			}
		}
	}
	still := map[float64]bool{}
	for _, c := range waiting {
		still[number(c.Number)] = true
	}
	done = []float64{}
	for _, c := range all {
		if n := number(c.Number); c.Read && !still[n] {
			done = append(done, n)
		}
	}
	return waiting, done, nil
}

// placeWaitingList places what a list's applied item has for the chapters
// its work has now, and returns how many listed chapters still wait and how many it placed. It has
// no deadline.
func (s *Service) placeWaitingList(ctx context.Context, q *db.Queries, userID uuid.UUID, it db.ImportItem, created time.Time) (left, placed int32, err error) {
	upd := db.SetImportItemPendingParams{ImportID: it.ImportID, Idx: it.Idx, Placed: it.Placed, Unplaced: it.Unplaced, Message: it.Message}
	var waiting []Chapter
	done, marked := it.ReadNumbers, it.ReadMarked
	if done == nil {
		// Applied before read_numbers existed: what it placed then was
		// its first placement.
		marked = it.Placed > 0
		if waiting, done, err = adoptList(ctx, q, it, it.WorkID.UUID); err != nil {
			return 0, 0, err
		}
		if it.Unplaced > 0 {
			upd.Unplaced, upd.Message = 0, "" // it only said what was given up
		}
	} else if len(it.PendingChapters) > 0 {
		if err := json.Unmarshal(it.PendingChapters, &waiting); err != nil {
			return 0, 0, err
		}
	}
	latest := s.now()
	if it.AppliedAt != nil {
		// A time from the future counts as the time of the apply, so it
		// can't pass for newer than reading done since.
		latest = earliest(*it.AppliedAt, latest)
	}
	res, err := s.placeList(ctx, q, userID, it, it.WorkID.UUID, waiting, done, marked, created, latest)
	if err != nil {
		return 0, 0, err
	}
	upd.Placed += res.placed
	upd.ReadNumbers, upd.ReadMarked = res.readNumbers, marked || res.marked
	if err := res.count(ctx, q, it.ImportID); err != nil {
		return 0, 0, err
	}
	if err := res.setPending(&upd.Pending, &upd.PendingChapters, &upd.PendingUntil, nil); err != nil {
		return 0, 0, err
	}
	return upd.Pending, res.placed, q.SetImportItemPending(ctx, upd)
}

// ItemNote says, for the report, what the reading of an import's series
// waits for: "" when for nothing. It depends on the chapters known now, so
// it isn't stored.
func ItemNote(it db.ListImportItemsRow) (string, error) {
	det, err := Details(it.List)
	if err != nil {
		return "", err
	}
	through := det != nil && det.ReadThrough != nil
	applied := it.Result == ResultApplied || it.Result == ResultAlreadyImported
	switch {
	case applied && !it.WorkID.Valid && (it.Pending > 0 || through):
		return whyWorkGone, nil
	case !through || !it.WorkID.Valid || it.HighestChapter >= *det.ReadThrough:
		return "", nil
	case it.HighestChapter >= 0:
		return fmt.Sprintf(whyAboveFmt, decimal(*det.ReadThrough), decimal(it.HighestChapter)), nil
	case applied:
		return fmt.Sprintf(whyNoChaptersFmt, decimal(*det.ReadThrough)), nil
	}
	return "", nil
}

func decimal(n float64) string { return strconv.FormatFloat(n, 'f', -1, 64) }
