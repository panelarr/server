// SPDX-License-Identifier: GPL-3.0-or-later

package importer

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/panelarr/server/internal/chapters"
	"github.com/panelarr/server/internal/events"
	"github.com/panelarr/server/internal/library"
	"github.com/panelarr/server/internal/reader"
	"github.com/panelarr/server/internal/store"
	"github.com/panelarr/server/internal/store/db"
	"github.com/panelarr/server/internal/store/storetest"
)

// readingFixture is a user with a server and its catalogue of five works,
// whose chapters the test makes up.
type readingFixture struct {
	t      *testing.T
	st     *store.Store
	n      *node
	reader *reader.Service
	user   uuid.UUID
	v      library.Viewer
}

func newReadingFixture(t *testing.T) *readingFixture {
	t.Helper()
	st := storetest.New(t)
	n := newNode(t, st, catalogue(t).URL, t.TempDir())
	hub := events.NewHub()
	chs := chapters.NewService(st, n.imp.host, n.q, nil, hub, nil)
	user := newUser(t, st, "reading")
	return &readingFixture{
		t: t, st: st, n: n, user: user, v: viewerFor(t, st, user),
		reader: reader.NewService(st, n.imp.host, n.imp.lib, chs, nil, hub, nil),
	}
}

func (f *readingFixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.st.Pool.Exec(context.Background(), sql, args...); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
}

// work adds catalogue entry e<i>'s work with these numbered chapters, not
// in anybody's library.
func (f *readingFixture) work(i int, numbers ...float64) uuid.UUID {
	f.t.Helper()
	var id uuid.UUID
	if err := f.st.Pool.QueryRow(context.Background(), `INSERT INTO works (meta_entry_id, title, sort_title, content_rating)
		VALUES ($1, $2, $2, 'safe') RETURNING id`, fmt.Sprintf("e%d", i), fmt.Sprintf("Work Number %d", i)).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	f.chapters(id, numbers...)
	return id
}

func (f *readingFixture) chapters(work uuid.UUID, numbers ...float64) {
	f.t.Helper()
	f.exec(`INSERT INTO chapters (work_id, number) SELECT $1, unnest($2::float8[])`, work, numbers)
}

// arrive adds chapters like a chapter check does, and waits until the
// importer has dealt with them.
func (f *readingFixture) arrive(work uuid.UUID, numbers ...float64) {
	f.t.Helper()
	f.chapters(work, numbers...)
	f.n.imp.WorkChaptersChanged(context.Background(), work)
	f.quiet()
}

func (f *readingFixture) quiet() {
	f.t.Helper()
	waitFor(f.t, "import.place to end", func() bool {
		var n int
		err := f.st.Pool.QueryRow(context.Background(), `SELECT count(*) FROM tasks WHERE kind = $1 AND state IN ('queued', 'running')`, KindPlace).Scan(&n)
		return err == nil && n == 0
	})
}

func (f *readingFixture) ids(work uuid.UUID, numbers ...float64) []uuid.UUID {
	f.t.Helper()
	var out []uuid.UUID
	for _, n := range numbers {
		var id uuid.UUID
		if err := f.st.Pool.QueryRow(context.Background(), `SELECT id FROM chapters WHERE work_id = $1 AND number = $2`, work, n).Scan(&id); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, id)
	}
	return out
}

// mark marks chapters read or unread, as the user does.
func (f *readingFixture) mark(work uuid.UUID, read bool, numbers ...float64) {
	f.t.Helper()
	if err := f.reader.MarkRead(context.Background(), f.v, work, f.ids(work, numbers...), read); err != nil {
		f.t.Fatal(err)
	}
}

// progress writes the user's progress on a chapter at some time.
func (f *readingFixture) progress(work uuid.UUID, n float64, page int, completed bool, at time.Time) {
	f.t.Helper()
	f.exec(`INSERT INTO progress (user_id, chapter_id, work_id, page, completed, updated_at) VALUES ($1, $2, $3, $4, $5, $6)`,
		f.user, f.ids(work, n)[0], work, page, completed, at)
}

func entryItem(i int, change func(*ListItem)) ListItem {
	entry := fmt.Sprintf("e%d", i)
	it := ListItem{Ref: entry, Title: fmt.Sprintf("Work Number %d", i), EntryID: &entry}
	if change != nil {
		change(&it)
	}
	return it
}

func through(n float64) func(*ListItem) { return func(it *ListItem) { it.ReadThrough = &n } }

// list imports items as a list and applies it.
func (f *readingFixture) list(items ...ListItem) uuid.UUID {
	f.t.Helper()
	ctx := context.Background()
	id := startList(f.t, f.n.imp, f.user)
	added, err := f.n.imp.AddItems(ctx, f.user, id, items)
	if err != nil || added.Items != len(items) {
		f.t.Fatalf("items %+v %v", added, err)
	}
	if _, err := f.n.imp.StartPreview(ctx, f.user, id); err != nil {
		f.t.Fatal(err)
	}
	waitState(f.t, f.n.imp, f.user, id, is(StatePreview))
	if _, err := f.n.imp.Apply(ctx, f.user, id, ""); err != nil {
		f.t.Fatal(err)
	}
	if imp := waitState(f.t, f.n.imp, f.user, id, is(StateDone, StateFailed)); imp.State != StateDone {
		f.t.Fatalf("apply: %s", imp.Message)
	}
	return id
}

func (f *readingFixture) item(id uuid.UUID) db.ListImportItemsRow {
	f.t.Helper()
	p, err := f.n.imp.Items(context.Background(), f.user, id, "", "", -1, 1)
	if err != nil {
		f.t.Fatal(err)
	}
	return p.Items[0]
}

// stored is an item's row as it is.
func (f *readingFixture) stored(id uuid.UUID, idx int32) db.ImportItem {
	f.t.Helper()
	it, err := f.st.GetImportItem(context.Background(), db.GetImportItemParams{ImportID: id, Idx: idx})
	if err != nil {
		f.t.Fatal(err)
	}
	return it
}

func (f *readingFixture) note(id uuid.UUID) string {
	f.t.Helper()
	s, err := ItemNote(f.item(id))
	if err != nil {
		f.t.Fatal(err)
	}
	return s
}

// state is the user's reading of a work, in reading order: "1" is read
// without a date, "1@2024-03-01" with one, "(3:p2)" started.
func (f *readingFixture) state(work uuid.UUID) string {
	f.t.Helper()
	rows, err := f.st.Pool.Query(context.Background(), `SELECT c.number, p.page, p.completed, p.updated_at FROM progress p
		JOIN chapters c ON c.id = p.chapter_id WHERE p.user_id = $1 AND p.work_id = $2 ORDER BY c.number NULLS LAST`, f.user, work)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n *float64
		var page int
		var completed bool
		var at time.Time
		if err := rows.Scan(&n, &page, &completed, &at); err != nil {
			f.t.Fatal(err)
		}
		s := "extra"
		if n != nil {
			s = decimal(*n)
		}
		if page > 0 {
			s += fmt.Sprintf(":p%d", page)
		}
		if !completed {
			s = "(" + s + ")"
		}
		if !at.Equal(reader.Undated) {
			s += "@" + at.UTC().Format("2006-01-02")
		}
		out = append(out, s)
	}
	return strings.Join(out, " ")
}

func (f *readingFixture) wantState(work uuid.UUID, want string) {
	f.t.Helper()
	if got := f.state(work); got != want {
		f.t.Fatalf("reading\n got %s\nwant %s", got, want)
	}
}

// wantContinue checks where the work's page and the library continue: a
// chapter number, or -1 when everything is read.
func (f *readingFixture) wantContinue(work uuid.UUID, want float64) {
	f.t.Helper()
	_, at, err := f.reader.WorkProgress(context.Background(), f.v, work)
	if err != nil {
		f.t.Fatal(err)
	}
	stats, err := f.reader.LibraryStats(context.Background(), f.user, []uuid.UUID{work})
	if err != nil {
		f.t.Fatal(err)
	}
	for _, id := range []*uuid.UUID{at, stats[work].Continue} {
		got := -1.0
		if id != nil {
			if err := f.st.Pool.QueryRow(context.Background(), `SELECT number FROM chapters WHERE id = $1`, *id).Scan(&got); err != nil {
				f.t.Fatal(err)
			}
		}
		if got != want {
			f.t.Fatalf("continues at %v, want %v", got, want)
		}
	}
}

// history lists what History shows as "number@day".
func (f *readingFixture) history(perSeries bool) string {
	f.t.Helper()
	items, err := f.reader.History(context.Background(), f.user, reader.HistoryQuery{PerSeries: perSeries}, nil, 100)
	if err != nil {
		f.t.Fatal(err)
	}
	var out []string
	for _, it := range items {
		out = append(out, decimal(*it.Chapter.Number)+"@"+it.Progress.UpdatedAt.UTC().Format("2006-01-02"))
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

func (f *readingFixture) lastRead(work uuid.UUID) string {
	f.t.Helper()
	stats, err := f.reader.LibraryStats(context.Background(), f.user, []uuid.UUID{work})
	if err != nil {
		f.t.Fatal(err)
	}
	if at := stats[work].LastReadAt; at != nil {
		return at.UTC().Format("2006-01-02")
	}
	return ""
}

func day(s string) time.Time {
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		panic(err)
	}
	return t
}

func ptrTo[T any](v T) *T { return &v }

// TestReadThroughWaitsAndStays: "read up to 3" marks what appears, whoever
// brings it and however late, and each chapter once.
func TestReadThroughWaitsAndStays(t *testing.T) {
	t.Parallel()
	f := newReadingFixture(t)
	work := f.work(0)
	id := f.list(entryItem(0, through(3)))
	if it := f.item(id); it.Result != ResultApplied || !it.Added || it.Pending != 0 || it.Placed != 0 {
		t.Fatalf("before the chapters %+v", it)
	}
	if n := f.note(id); !strings.Contains(n, "none of the work's numbered chapters") {
		t.Fatalf("note %q", n)
	}
	// Long after a backup would have given up.
	f.exec(`UPDATE import_items SET applied_at = applied_at - interval '60 days'`)
	f.exec(`UPDATE imports SET created_at = created_at - interval '60 days'`)

	f.exec(`INSERT INTO chapters (work_id, extra_key, title) VALUES ($1, 'v:1', 'Side Story')`, work)
	f.arrive(work, 0, 1, 2, 4)
	f.wantState(work, "0 1 2")
	f.wantContinue(work, 4)
	if it := f.item(id); it.Placed != 3 || f.note(id) != "" {
		t.Fatalf("placed %+v, note %q", it, f.note(id))
	}

	f.mark(work, false, 2)
	f.wantState(work, "0 1")
	// A second source has more, below and above; and 2 is made again after
	// its source was replaced.
	f.exec(`DELETE FROM chapters WHERE work_id = $1 AND number = 2`, work)
	f.arrive(work, 1.5, 2, 3, 3.5, 5)
	f.wantState(work, "0 1 1.5 3")
	f.n.imp.WorkChaptersChanged(context.Background(), work)
	f.quiet()
	f.wantState(work, "0 1 1.5 3")

	var tasks int
	if err := f.st.Pool.QueryRow(context.Background(), `SELECT count(*) FROM tasks WHERE kind = $1`, KindPending).Scan(&tasks); err != nil || tasks != 0 {
		t.Fatalf("%d import.pending tasks (%v): a list has no deadline", tasks, err)
	}
}

// TestReadThroughDecimals: numbers compare as numbers, and N is included.
func TestReadThroughDecimals(t *testing.T) {
	t.Parallel()
	f := newReadingFixture(t)
	a, b := f.work(0, 44.9, 45, 45.5, 46), f.work(1, 44.9, 45, 45.5, 46)
	id := f.list(entryItem(0, through(45)), entryItem(1, through(45.5)))
	f.wantState(a, "44.9 45")
	f.wantState(b, "44.9 45 45.5")
	if n := f.note(id); n != "" {
		t.Fatalf("note %q", n)
	}
	// The work was in Panelarr, not in the user's library: added now.
	if it := f.item(id); !it.Added || it.Result != ResultApplied || it.Placed != 2 || it.HighestChapter != 46 {
		t.Fatalf("item %+v", it)
	}
	// Again: nothing is added or changed.
	again := f.list(entryItem(0, through(45)))
	if it := f.item(again); it.Added || it.Result != ResultAlreadyImported {
		t.Fatalf("again %+v", it)
	}
}

// TestListedChaptersWaitWithoutADeadline: placing some of a list's chapters
// starts no deadline for the rest.
func TestListedChaptersWaitWithoutADeadline(t *testing.T) {
	t.Parallel()
	f := newReadingFixture(t)
	work := f.work(0, 1)
	id := f.list(entryItem(0, func(it *ListItem) {
		it.Chapters = []ListChapter{
			{Number: ptrTo(1.0), Read: true, ReadAt: ptrTo(day("2024-01-01"))},
			{Number: ptrTo(2.0), Read: true, ReadAt: ptrTo(day("2024-01-02"))},
			{Number: ptrTo(3.0), Page: 7, Bookmark: true},
		}
	}))
	until := func() (n int) {
		if err := f.st.Pool.QueryRow(context.Background(), `SELECT count(*) FROM import_items WHERE pending_until IS NOT NULL`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if it := f.item(id); it.Pending != 2 || it.Placed != 1 || until() != 0 {
		t.Fatalf("applied %+v", it)
	}
	f.arrive(work, 2)
	if it := f.item(id); it.Pending != 1 || it.Placed != 2 || until() != 0 {
		t.Fatalf("one more %+v", it)
	}
	f.exec(`UPDATE import_items SET applied_at = applied_at - interval '400 days'`)
	f.arrive(work, 3)
	f.wantState(work, "1@2024-01-01 2@2024-01-02 (3:p7)")
	if it := f.item(id); it.Pending != 0 || it.Placed != 3 || it.Unplaced != 0 {
		t.Fatalf("all %+v", it)
	}
	f.wantContinue(work, 3)
}

// TestListDates: undated reading shows nowhere as read at some time, and
// last_read_at is shown on the last chapter.
func TestListDates(t *testing.T) {
	t.Parallel()
	f := newReadingFixture(t)
	undated, dated, listed := f.work(0, 1, 2, 3), f.work(1, 1, 2, 3, 4), f.work(2, 1, 2, 3)
	last := day("2024-05-06")
	f.list(
		entryItem(0, through(2)),
		entryItem(1, func(it *ListItem) { it.ReadThrough, it.LastReadAt = ptrTo(3.0), &last }),
		// The list dates chapter 1 as late as last_read_at: it was read again.
		entryItem(2, func(it *ListItem) {
			it.LastReadAt = &last
			it.Chapters = []ListChapter{{Number: ptrTo(1.0), Read: true, ReadAt: &last}, {Number: ptrTo(2.0), Read: true}}
		}),
	)
	f.wantState(undated, "1 2")
	f.wantState(dated, "1 2 3@2024-05-06")
	f.wantState(listed, "1@2024-05-06 2")
	for _, per := range []bool{false, true} {
		if got := f.history(per); got != "1@2024-05-06 3@2024-05-06" {
			t.Fatalf("history (per series %v) %q", per, got)
		}
	}
	if got := f.lastRead(undated) + "," + f.lastRead(dated); got != ",2024-05-06" {
		t.Fatalf("last read %q", got)
	}
	stats, err := f.reader.LibraryStats(context.Background(), f.user, []uuid.UUID{undated})
	if err != nil || !stats[undated].Started || stats[undated].Unread != 1 {
		t.Fatalf("stats %+v (%v)", stats[undated], err)
	}
	f.wantContinue(undated, 3)
	f.wantContinue(dated, 4)
	// Real reading replaces the missing date.
	if _, err := f.reader.SetProgress(context.Background(), f.v, f.ids(undated, 2)[0], 1, nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := f.lastRead(undated); got != time.Now().UTC().Format("2006-01-02") {
		t.Fatalf("read again: last read %q", got)
	}
}

// TestLastReadAtIsGivenOnce: the first placement that marks something gets
// last_read_at. Chapters marked later have no date, higher ones too, and
// "continue" still follows.
func TestLastReadAtIsGivenOnce(t *testing.T) {
	t.Parallel()
	f := newReadingFixture(t)
	numbers := func(from, to int) (out []float64) {
		for n := from; n <= to; n++ {
			out = append(out, float64(n))
		}
		return out
	}
	read := func(to, dated int) string {
		var out []string
		for n := 1; n <= to; n++ {
			s := fmt.Sprint(n)
			if n == dated {
				s += "@2024-05-06"
			}
			out = append(out, s)
		}
		return strings.Join(out, " ")
	}
	last := day("2024-05-06")
	item := func(i int) ListItem {
		return entryItem(i, func(it *ListItem) { it.ReadThrough, it.LastReadAt = ptrTo(100.0), &last })
	}

	work := f.work(0, numbers(1, 80)...)
	id := f.list(item(0))
	if n := f.note(id); !strings.Contains(n, "read up to 100, but the highest chapter Panelarr knows is 80") {
		t.Fatalf("note %q", n)
	}
	f.arrive(work, numbers(81, 90)...)
	f.arrive(work, numbers(91, 100)...)
	f.wantState(work, read(100, 80))
	for _, per := range []bool{false, true} {
		if got := f.history(per); got != "80@2024-05-06" {
			t.Fatalf("history (per series %v) %q", per, got)
		}
	}
	if got := f.lastRead(work); got != "2024-05-06" {
		t.Fatalf("last read %q", got)
	}
	f.wantContinue(work, -1)
	f.arrive(work, 101)
	f.wantContinue(work, 101)

	// Nothing exists at first: the first chapters to arrive get the date.
	empty := f.work(1)
	f.list(item(1))
	f.arrive(empty, 1, 2, 3)
	f.wantState(empty, read(3, 3))
	f.arrive(empty, 4, 5)
	f.wantState(empty, read(5, 3))
	f.wantContinue(empty, -1)
	f.arrive(empty, 101)
	f.wantContinue(empty, 101)
}

// TestContinueStaysOnDatedUnfinished: known behaviour. The unfinished
// chapter got last_read_at, so a higher one that appears later, read and
// without a date, doesn't move "continue" past it.
func TestContinueStaysOnDatedUnfinished(t *testing.T) {
	t.Parallel()
	f := newReadingFixture(t)
	work := f.work(0, 50)
	last := day("2024-05-06")
	f.list(entryItem(0, func(it *ListItem) {
		it.LastReadAt = &last
		it.Chapters = []ListChapter{{Number: ptrTo(50.0), Page: 5}, {Number: ptrTo(60.0), Read: true}}
	}))
	f.arrive(work, 60, 61)
	f.wantState(work, "(50:p5)@2024-05-06 60")
	f.wantContinue(work, 50)
}

// TestInterruptedPlacingDatesOnce: a placement that fails and is repeated
// gives last_read_at once, and later ones don't give it again.
func TestInterruptedPlacingDatesOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newReadingFixture(t)
	work := f.work(0)
	last := day("2024-05-06")
	id := f.list(entryItem(0, func(it *ListItem) { it.ReadThrough, it.LastReadAt = ptrTo(10.0), &last }))
	// A sequence isn't rolled back: only the first placement fails.
	f.exec(`CREATE SEQUENCE attempts`)
	f.exec(`CREATE FUNCTION fail_once() RETURNS trigger LANGUAGE plpgsql AS
		$$ BEGIN IF nextval('attempts') = 1 THEN RAISE 'interrupted'; END IF; RETURN NEW; END $$`)
	f.exec(`CREATE TRIGGER fail_once BEFORE UPDATE ON import_items FOR EACH ROW EXECUTE FUNCTION fail_once()`)
	place := func() error {
		_, _, _, err := f.n.imp.placePending(ctx, id, 0, false)
		return err
	}
	f.chapters(work, 1, 2)
	if err := place(); err == nil {
		t.Fatal("the placement wasn't interrupted")
	}
	f.wantState(work, "")
	if err := place(); err != nil {
		t.Fatal(err)
	}
	f.wantState(work, "1 2@2024-05-06")
	// Nothing new: that the date was given is kept.
	if err := place(); err != nil {
		t.Fatal(err)
	}
	f.chapters(work, 3)
	if err := place(); err != nil {
		t.Fatal(err)
	}
	f.wantState(work, "1 2@2024-05-06 3")
}

// TestFutureLastReadAt: a date from the future counts as the time of the
// apply, also when the first chapters come later.
func TestFutureLastReadAt(t *testing.T) {
	t.Parallel()
	f := newReadingFixture(t)
	work := f.work(0)
	future := time.Now().Add(48 * time.Hour)
	f.list(entryItem(0, func(it *ListItem) { it.ReadThrough, it.LastReadAt = ptrTo(3.0), &future }))
	f.exec(`UPDATE import_items SET applied_at = '2024-06-01'`)
	f.arrive(work, 1, 2)
	f.wantState(work, "1 2@2024-06-01")
}

// TestUnreadThroughProgressStays: unread set as progress, which keeps the
// row, is kept by the next list like a chapter marked unread in bulk.
func TestUnreadThroughProgressStays(t *testing.T) {
	t.Parallel()
	f := newReadingFixture(t)
	work := f.work(0, 1, 2, 3, 4, 5)
	f.list(entryItem(0, through(5)))
	if _, err := f.reader.SetProgress(context.Background(), f.v, f.ids(work, 3)[0], 0, nil, ptrTo(false)); err != nil {
		t.Fatal(err)
	}
	today := time.Now().UTC().Format("2006-01-02")
	second := f.list(entryItem(0, func(it *ListItem) {
		it.ReadThrough = ptrTo(6.0)
		it.Chapters = []ListChapter{{Number: ptrTo(3.0), Read: true, ReadAt: ptrTo(day("2024-05-06"))}}
	}))
	f.wantState(work, "1 2 (3)@"+today+" 4 5")
	if it := f.item(second); !strings.Contains(it.Message, "1 chapters stay unread") {
		t.Fatalf("second %+v", it)
	}
}

// TestBackupPlacingTakesReadingLock: placing a backup's reading waits for a
// list's placing or a bulk mark of the same user and work, so they can't
// deadlock on the progress rows.
func TestBackupPlacingTakesReadingLock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newReadingFixture(t)
	work := f.work(0, 1)
	other, err := f.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Rollback(ctx) }()
	if err := db.New(other).LockReading(ctx, db.LockReadingParams{UserID: f.user, WorkID: work}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- f.st.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
			_, err := f.n.imp.place(ctx, q, f.user, work, "", "", []Chapter{{Number: 1, Read: true}}, time.Now())
			return err
		})
	}()
	waitFor(t, "the backup to wait for the lock", func() bool {
		if len(done) > 0 {
			t.Fatal("placed without waiting for the lock")
		}
		var n int
		err := f.st.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event = 'advisory'`).Scan(&n)
		return err == nil && n == 1
	})
	if err := other.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// TestListNeverGoesBack: reading in Panelarr that is further, newer or
// going on is kept.
func TestListNeverGoesBack(t *testing.T) {
	t.Parallel()
	f := newReadingFixture(t)
	now := time.Now()
	jan, mar := day("2024-01-10"), day("2024-03-10")

	// Newer and older dates, and a chapter started before the import.
	a := f.work(0, 1, 2, 3, 4)
	f.progress(a, 1, 5, true, mar)
	f.progress(a, 2, 3, false, jan)
	// At chapter 5 since January; 3 was skipped on purpose.
	b := f.work(1, 1, 2, 3, 4, 5, 6)
	f.progress(b, 1, 0, true, jan)
	f.progress(b, 5, 4, false, jan.Add(time.Hour))
	// Everything read.
	c := f.work(2, 1, 2)
	f.progress(c, 1, 0, true, jan)
	f.progress(c, 2, 0, true, jan)
	// Opened after the import was made: being read now.
	d := f.work(3, 1, 2, 3)
	f.progress(d, 2, 6, false, now.Add(time.Hour))

	first := f.list(
		entryItem(0, func(it *ListItem) {
			it.Chapters = []ListChapter{{Number: ptrTo(1.0), Read: true, Page: 1, ReadAt: &jan}, {Number: ptrTo(2.0), Read: true}}
		}),
		entryItem(1, func(it *ListItem) { it.ReadThrough, it.LastReadAt = ptrTo(2.0), &mar }),
		entryItem(2, func(it *ListItem) { it.ReadThrough, it.LastReadAt = ptrTo(1.0), &mar }),
		entryItem(3, through(3)),
	)
	f.wantState(a, "1:p5@2024-03-10 2:p3@2024-01-10")
	f.wantContinue(a, 3)
	// March on chapter 2 would continue at 3: marked without that date.
	f.wantState(b, "1@2024-01-10 2 (5:p4)@2024-01-10")
	f.wantContinue(b, 5)
	f.wantState(c, "1@2024-03-10 2@2024-01-10")
	f.wantContinue(c, -1)
	f.wantState(d, "1 (2:p6)@"+now.Add(time.Hour).UTC().Format("2006-01-02")+" 3")
	f.wantContinue(d, 2)

	f.wantDroppedDates(first, 1) // chapter 2 of b

	// The list's exact dates may not move it back either.
	second := f.list(entryItem(1, func(it *ListItem) {
		it.Chapters = []ListChapter{{Number: ptrTo(3.0), Read: true, ReadAt: &mar}}
	}))
	f.wantState(b, "1@2024-01-10 2 3 (5:p4)@2024-01-10")
	f.wantContinue(b, 5)
	f.wantDroppedDates(second, 1)
}

func (f *readingFixture) wantDroppedDates(id uuid.UUID, want int) {
	f.t.Helper()
	imp, err := f.n.imp.Get(context.Background(), f.user, id)
	if err != nil {
		f.t.Fatal(err)
	}
	var s Summary
	if err := json.Unmarshal(imp.Summary, &s); err != nil || s.DroppedDates != want {
		f.t.Fatalf("dropped dates %d, want %d (%v)", s.DroppedDates, want, err)
	}
}

// TestSeveralLists: the higher N counts, and what the user marked unread
// after one list isn't marked by the next.
func TestSeveralLists(t *testing.T) {
	t.Parallel()
	f := newReadingFixture(t)
	work := f.work(0, 1, 2, 3, 4, 5)
	first := f.list(entryItem(0, through(3)))
	f.wantState(work, "1 2 3")
	f.mark(work, false, 2)

	last := day("2024-05-06")
	second := f.list(entryItem(0, func(it *ListItem) {
		it.ReadThrough, it.LastReadAt = ptrTo(4.0), &last
		it.Chapters = []ListChapter{{Number: ptrTo(1.0), Read: true, ReadAt: ptrTo(day("2024-05-01"))}, {Number: ptrTo(2.0), Read: true}}
	}))
	f.wantState(work, "1@2024-05-01 3 4@2024-05-06")
	if it := f.item(second); it.Placed != 3 || !strings.Contains(it.Message, "1 chapters stay unread") {
		t.Fatalf("second %+v", it)
	}
	// Lower than before: nothing is taken back.
	f.list(entryItem(0, through(1)))
	f.wantState(work, "1@2024-05-01 3 4@2024-05-06")
	f.arrive(work, 2.5, 3.5, 4.5)
	f.wantState(work, "1@2024-05-01 2.5 3 3.5 4@2024-05-06")

	// Without the earlier lists nobody knows chapter 2 was marked unread.
	for _, id := range []uuid.UUID{first, second} {
		if _, err := f.n.imp.Delete(context.Background(), f.user, id); err != nil {
			t.Fatal(err)
		}
	}
	f.list(entryItem(0, through(4)))
	f.wantState(work, "1@2024-05-01 2 2.5 3 3.5 4@2024-05-06")
}

// TestReadingWhenTheWorkGoes: removing the library entry changes nothing;
// deleting the work is reported, and so is deleting the import.
func TestReadingWhenTheWorkGoes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newReadingFixture(t)
	kept, gone := f.work(0, 1), f.work(1, 1)
	id := f.list(entryItem(0, through(3)), entryItem(1, func(it *ListItem) {
		it.Chapters = []ListChapter{{Number: ptrTo(1.0), Read: true}, {Number: ptrTo(2.0), Read: true}}
	}), entryItem(2, nil))
	want := db.ImportWaitingRow{Series: 2, Chapters: 1, ReadThrough: 1}
	if w, err := f.n.imp.Waiting(ctx, id); err != nil || w != want {
		t.Fatalf("waiting %+v (%v)", w, err)
	}
	if err := f.n.imp.lib.Remove(ctx, f.v, kept); err != nil {
		t.Fatal(err)
	}
	f.arrive(kept, 2)
	f.wantState(kept, "1 2")

	f.exec(`DELETE FROM works WHERE id = $1`, gone)
	if it := f.stored(id, 1); it.WorkID.Valid || it.Pending != 1 {
		t.Fatalf("item %+v", it)
	}
	p, err := f.n.imp.Items(ctx, f.user, id, "", "", 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := ItemNote(p.Items[0]); err != nil || n != whyWorkGone {
		t.Fatalf("note %q (%v)", n, err)
	}
	if left, _, _, err := f.n.imp.placePending(ctx, id, 1, false); err != nil || left != 0 {
		t.Fatalf("placing on nothing: %d %v", left, err)
	}
	want.WorksGone = 1
	if w, err := f.n.imp.Delete(ctx, f.user, id); err != nil || w != want {
		t.Fatalf("deleted %+v (%v)", w, err)
	}
}

// TestListsAppliedBefore: items the previous version applied, which kept
// read_through unused and gave up after 24 hours, need no new upload.
func TestListsAppliedBefore(t *testing.T) {
	t.Parallel()
	f := newReadingFixture(t)
	a, b := f.work(0, 1, 2, 3), f.work(1)
	last := day("2024-05-06")
	id := f.list(
		entryItem(0, func(it *ListItem) {
			it.ReadThrough, it.LastReadAt = ptrTo(4.0), &last
			it.Chapters = []ListChapter{{Number: ptrTo(2.0), Read: true}}
		}),
		entryItem(1, func(it *ListItem) {
			it.ReadThrough = ptrTo(3.0)
			it.Chapters = []ListChapter{{Number: ptrTo(1.0), Read: true}, {Number: ptrTo(9.0), Page: 3}}
		}),
	)
	// As version S1 left them: chapter 2 placed, and marked unread since;
	// the other item given up on.
	f.exec(`DELETE FROM progress`)
	f.exec(`UPDATE import_items SET read_numbers = NULL, added = false, applied_at = now() - interval '3 days', pending = 0, pending_chapters = NULL`)
	f.exec(`UPDATE import_items SET unplaced = 2, message = '2 chapters couldn''t be placed' WHERE idx = 1`)

	f.n.imp.WorkChaptersChanged(context.Background(), a)
	f.quiet()
	// What that version placed was the first placement, so nothing is dated
	// with last_read_at any more.
	f.wantState(a, "1 3")
	f.arrive(b, 1, 2)
	f.wantState(b, "1 2")
	if it := f.stored(id, 1); it.Pending != 1 || it.Unplaced != 0 || it.Message != "" {
		t.Fatalf("taken up again %+v", it)
	}
	f.arrive(b, 9)
	f.wantState(b, "1 2 (9:p3)")
}

// TestInterruptedApplyKnowsWhatItAdded: apply stops between adding the
// work and recording the item, and is run again.
func TestInterruptedApplyKnowsWhatItAdded(t *testing.T) {
	t.Parallel()
	f := newReadingFixture(t)
	f.work(0, 1)
	f.exec(`CREATE SEQUENCE attempts`)
	f.exec(`CREATE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS
		$$ BEGIN IF nextval('attempts') = 1 THEN RAISE 'refused'; END IF; RETURN NEW; END $$`)
	f.exec(`CREATE TRIGGER refuse BEFORE UPDATE ON import_items FOR EACH ROW
		WHEN (OLD.applied_at IS NULL AND NEW.applied_at IS NOT NULL) EXECUTE FUNCTION refuse()`)
	ctx := context.Background()
	id := startList(t, f.n.imp, f.user)
	if _, err := f.n.imp.AddItems(ctx, f.user, id, []ListItem{entryItem(0, through(1))}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.n.imp.StartPreview(ctx, f.user, id); err != nil {
		t.Fatal(err)
	}
	waitState(t, f.n.imp, f.user, id, is(StatePreview))
	if _, err := f.n.imp.Apply(ctx, f.user, id, ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the first attempt to fail", func() bool {
		var n int
		err := f.st.Pool.QueryRow(ctx, `SELECT count(*) FROM tasks WHERE kind = $1 AND state = 'queued' AND attempts = 1`, KindApply).Scan(&n)
		return err == nil && n == 1
	})
	if libraryCount(t, f.st, f.user) != 1 {
		t.Fatal("the work wasn't added by the first attempt")
	}
	f.exec(`UPDATE tasks SET run_after = now() WHERE kind = $1`, KindApply)
	waitState(t, f.n.imp, f.user, id, is(StateDone))
	if it := f.item(id); !it.Added || it.Result != ResultApplied {
		t.Fatalf("item %+v", it)
	}
}

// TestPlacingBesideTheUser: chapters arrive, two lists are placed and the
// user marks chapters read and unread, all at once. Nothing fails, and the
// user's last word on each chapter stands.
func TestPlacingBesideTheUser(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newReadingFixture(t)
	const total = 60
	var first []float64
	for i := range total {
		first = append(first, float64(i+1))
	}
	work := f.work(0, first...)
	a, b := f.list(entryItem(0, through(total*2))), f.list(entryItem(0, through(total*2)))
	var wg sync.WaitGroup
	fail := make(chan error, 100)
	run := func(fn func(i int) error) {
		wg.Go(func() {
			for i := range 20 {
				if err := fn(i); err != nil {
					fail <- err
					return
				}
			}
		})
	}
	run(func(i int) error {
		_, err := f.st.Pool.Exec(ctx, `INSERT INTO chapters (work_id, number) VALUES ($1, $2)`, work, total+i+1)
		return err
	})
	for _, id := range []uuid.UUID{a, b} {
		run(func(int) error { _, _, _, err := f.n.imp.placePending(ctx, id, 0, false); return err })
	}
	run(func(int) error { // a rebuild of the chapters
		return f.st.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error { return q.LockWork(ctx, work) })
	})
	odd := f.ids(work, 1, 3, 5, 7, 9, 11, 13)
	run(func(i int) error {
		if i%2 == 1 {
			slices.Reverse(odd)
		}
		return f.reader.MarkRead(ctx, f.v, work, odd, i%2 == 0) // unread at last
	})
	wg.Wait()
	close(fail)
	for err := range fail {
		t.Fatal(err)
	}
	f.n.imp.WorkChaptersChanged(ctx, work)
	f.quiet()
	var want []string
	for i := 1; i <= total+20; i++ {
		if i > 13 || i%2 == 0 {
			want = append(want, fmt.Sprint(i))
		}
	}
	f.wantState(work, strings.Join(want, " "))
}

// TestRebuildWaitsForPlacing: a rebuild of the chapters that starts while
// a list is applied waits for it, and then finds the item waiting.
func TestRebuildWaitsForPlacing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newReadingFixture(t)
	// No chapters yet, so applying writes no progress: that would lock the
	// work by itself.
	work := f.work(0)
	f.exec(`CREATE FUNCTION hold() RETURNS trigger LANGUAGE plpgsql AS
		$$ BEGIN PERFORM pg_advisory_xact_lock(4711); RETURN NEW; END $$`)
	f.exec(`CREATE TRIGGER hold BEFORE UPDATE ON import_items FOR EACH ROW
		WHEN (OLD.applied_at IS NULL AND NEW.applied_at IS NOT NULL) EXECUTE FUNCTION hold()`)
	lock, err := f.st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Rollback(ctx) }()
	if _, err := lock.Exec(ctx, `SELECT pg_advisory_xact_lock(4711)`); err != nil {
		t.Fatal(err)
	}
	done := make(chan uuid.UUID)
	go func() { done <- f.list(entryItem(0, through(2))) }()
	waiting := func(what string) {
		waitFor(t, what, func() bool {
			var n int
			err := f.st.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
				WHERE datname = current_database() AND wait_event_type = 'Lock' AND (wait_event = 'advisory') = $1`, what == "apply").Scan(&n)
			return err == nil && n == 1
		})
	}
	waiting("apply")
	rebuilt := make(chan error)
	go func() {
		rebuilt <- f.st.InTx(ctx, func(q *db.Queries, tx pgx.Tx) error {
			if err := q.LockWork(ctx, work); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO chapters (work_id, number) VALUES ($1, 2)`, work)
			return err
		})
	}()
	waiting("rebuild")
	if err := lock.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-rebuilt; err != nil {
		t.Fatal(err)
	}
	f.n.imp.WorkChaptersChanged(ctx, work)
	<-done
	f.quiet()
	f.wantState(work, "2")
}

// TestManyWaitingWorks: thousands of works that wait make a chapter check
// neither read through them all nor queue work for nothing.
func TestManyWaitingWorks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newReadingFixture(t)
	const works = 20000
	f.exec(`INSERT INTO works (meta_entry_id, title, sort_title) SELECT 'w' || i, 'W', 'w' FROM generate_series(1, $1::int) i`, works)
	f.exec(`INSERT INTO chapters (work_id, number) SELECT id, n FROM works, generate_series(1, 20) n`)
	f.exec(`INSERT INTO imports (user_id, format, file_sha256, state) SELECT $1, 'list', '', 'done' FROM generate_series(1, 4)`, f.user)
	// Read up to 30 of 20 known chapters, and 10 more listed that wait.
	f.exec(`INSERT INTO import_items (import_id, idx, ref, title, source_compat_id, series_key, work_id, result, applied_at, list, chapters, pending, pending_chapters, read_numbers)
		SELECT (SELECT array_agg(id) FROM imports)[1 + w.i % 4], w.i, 'r' || w.i, 'W', '', '', w.id, 'applied', now(), '{"read_through": 30, "counts": {}}', '[]',
			10, (SELECT jsonb_agg(jsonb_build_object('key', '', 'number', 100 + n)) FROM generate_series(1, 10) n),
			(SELECT array_agg(n) FROM generate_series(1, 20) n)
		FROM (SELECT id, row_number() OVER ()::int AS i FROM works) w`)
	f.exec(`ANALYZE`)
	rows, err := f.st.Pool.Query(ctx, `SELECT id FROM works LIMIT 500`)
	if err != nil {
		t.Fatal(err)
	}
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	start := time.Now()
	for _, id := range ids {
		f.n.imp.WorkChaptersChanged(ctx, id)
	}
	t.Logf("%s per chapter check with %d waiting works", time.Since(start)/time.Duration(len(ids)), works)
	// The time says little on a busy machine; what the database read says
	// whether the check found its items by the index.
	if err := f.st.InTx(ctx, func(q *db.Queries, tx pgx.Tx) error {
		if _, err := q.PlaceableImportItems(ctx, db.PlaceableImportItemsParams{WorkID: ids[0], RestedNote: whyRestedNote, UnlistedNote: whyUnlistedNote}); err != nil {
			return err
		}
		var scans int
		if err := tx.QueryRow(ctx, `SELECT seq_scan FROM pg_stat_xact_user_tables WHERE relname = 'import_items'`).Scan(&scans); err != nil {
			return err
		}
		if scans != 0 {
			t.Errorf("a chapter check read all of import_items %d times", scans)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var tasks int
	if err := f.st.Pool.QueryRow(ctx, `SELECT count(*) FROM tasks WHERE kind = $1`, KindPlace).Scan(&tasks); err != nil || tasks != 0 {
		t.Fatalf("%d tasks queued for nothing (%v)", tasks, err)
	}
	var id uuid.UUID
	if err := f.st.Pool.QueryRow(ctx, `SELECT id FROM imports LIMIT 1`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	if w, err := f.n.imp.Waiting(ctx, id); err != nil || w.Series != works/4 || w.ReadThrough != works/4 || w.Chapters != works/4*10 {
		t.Fatalf("waiting %+v (%v)", w, err)
	}
	t.Logf("%s for the waiting of an import of %d", time.Since(start), works/4)

	f.arrive(ids[0], 25, 105)
	f.wantState(ids[0], "25")
}
