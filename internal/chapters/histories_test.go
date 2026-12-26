// SPDX-License-Identifier: GPL-3.0-or-later

package chapters_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/panelarr/server/internal/chapters"
	"github.com/panelarr/server/internal/events"
	"github.com/panelarr/server/internal/queue"
	"github.com/panelarr/server/internal/store"
	"github.com/panelarr/server/internal/store/db"
	"github.com/panelarr/server/internal/store/storetest"
)

// Histories of a series' specials, all of one name, and which chapter each
// copy of the last listing stands for.
//
// A listing is written top to bottom. A letter is a special, primes are the
// new keys it moved to, and the digit after them is its upload date (none:
// no date). A token starting with a digit is a numbered chapter.
func TestMovedSpecialHistories(t *testing.T) {
	t.Parallel()
	st := storetest.New(t)
	for i, c := range []struct {
		what  string
		steps []string
		// wrong lists the copies of the last listing that don't stand for
		// their own chapter, with whose they stand for ("new": a moved
		// special with a chapter made anew). A special that wasn't listed
		// before should have a new one.
		wrong string
		// why starts with what that comes to: right, lost (a moved special
		// has no progress; no chapter goes to another special) or wrong.
		why string
	}{
		// The first cases, up to the next comment, are those earlier rules were
		// reviewed with.
		{"dated, new on top", []string{"B2 A1", "Z9 B'2 A'1"}, "", "right: each date is one special's"},
		{"dated, new between", []string{"B2 A1", "B'2 Z9 A'1"}, "", "right: each date is one special's"},
		{"dated, new at the bottom", []string{"B2 A1", "B'2 A'1 Z9"}, "", "right: each date is one special's"},
		{"dated, five moved and reversed, two new", []string{"E5 D4 C3 B2 A1", "A'1 Y8 B'2 C'3 Z9 D'4 E'5"}, "", "right: each date is one special's, wherever it is listed"},
		{"dated, one withdrawn, one moved, new on top", []string{"B2 A1", "Z9 A'1"}, "Z=B", "wrong: A goes by date; one is left that went and one that came"},
		{"undated, moved together", []string{"C B A", "C' B' A'"}, "", "right: as many went as came, in the same order"},
		{"undated, new on top", []string{"B A", "Z B' A'"}, "B'=new A'=new", "lost: two went, three came"},
		{"undated, new between", []string{"B A", "B' Z A'"}, "B'=new A'=new", "lost: two went, three came"},
		{"undated, new at the bottom", []string{"B A", "B' A' Z"}, "B'=new A'=new", "lost: two went, three came"},
		{"undated, one moved only, new on top", []string{"B A", "Z B' A"}, "B'=new", "lost: one went, two came"},
		{"all dates equal, new on top with that date", []string{"B1 A1", "Z1 B'1 A'1"}, "B'=new A'=new", "lost: two went, three came"},
		{"all dates equal, new on top with another", []string{"B1 A1", "Z9 B'1 A'1"}, "", "right: two of the date went and came"},
		{"dates changed", []string{"B2 A1", "B'5 A'4"}, "", "right: as many went as came, in the same order"},
		{"dates changed, new on top", []string{"B2 A1", "Z9 B'5 A'4"}, "B'=new A'=new", "lost: two went, three came"},
		{"dates gained, new on top", []string{"B A", "Z9 B'2 A'1"}, "B'=new A'=new", "lost: two went, three came"},
		{"dates lost, new on top", []string{"B2 A1", "Z B' A'"}, "B'=new A'=new", "lost: two went, three came"},
		{"one dated, new on top", []string{"B2 A", "Z B'2 A'"}, "A'=new", "lost: B goes by date; one went, two came"},
		{"one dated, new between", []string{"B2 A", "B'2 Z9 A'"}, "A'=new", "lost: B goes by date; one went, two came"},
		{"a moved date shifts onto the other's", []string{"B2 A1", "B'1 A'1"}, "", "right: one went with the date and two came, so both go by order"},
		{"withdrawn A, later B moves", []string{"A B", "B", "B'"}, "", "right: only B was listed until the move"},
		{"withdrawn A, later B moves and a new one, dated", []string{"A1 B2", "B2", "Z9 B'2"}, "", "right: A was gone before, so the new one takes nothing"},
		{"withdrawn A, later back under its key", []string{"A B", "B", "A B"}, "", "right: its key tells"},
		{"withdrawn A, later a new one, dated", []string{"A1 B2", "B2", "Z9 B2"}, "", "right: A was gone before"},
		{"moved twice", []string{"B2 A1", "B'2 A'1", "B''2 A''1"}, "", "right: each date is one special's"},
		{"moved and back to the old key", []string{"B2 A1", "B'2 A'1", "B2 A1"}, "", "right: each date is one special's"},
		{"short listing, then new keys", []string{"A B", "B", "A' B'"}, "A'=new B'=new", "lost: one was listed until the move, two came"},
		{"short listing, then new keys, dated", []string{"A1 B2", "B2", "A'1 B'2"}, "", "right: each date is one special's"},

		// More of what the dates and the order can't tell apart.
		{"short listing, then new keys, all of one date", []string{"A1 B1", "B1", "A'1 B'1"}, "A'=new B'=new", "lost: order would have to pair two that share a date, one gone before"},
		{"short listing without the bottom one, then new keys", []string{"B A", "B", "B' A'"}, "B'=new A'=new", "lost: one was listed until the move, two came"},
		{"withdrawn A, later B moves and a new one on top", []string{"B A", "B", "Z B'"}, "B'=new", "lost: one went, two came"},
		{"one of two withdrawn, the other moves", []string{"B A", "B'"}, "B'=new", "lost: two went, one came"},
		{"one withdrawn and a new one in one check", []string{"A", "Z"}, "Z=A", "wrong: one went and one came, as when a special moves"},
		{"the list turns round as all move", []string{"B A", "A' B'"}, "A'=B B'=A", "wrong: as many went as came, but not in the same order"},

		// Numbered chapters around them, listed either way round, make no
		// difference.
		{"oldest first, moved together", []string{"1 A 2 B 3", "1 A' 2 B' 3"}, "", "right: as many went as came, in the same order"},
		{"oldest first, new at the bottom", []string{"1 A 2 B 3", "1 A' 2 B' 3 Z"}, "A'=new B'=new", "lost: two went, three came"},
		{"oldest first, new on top", []string{"1 A 2 B 3", "Z 1 A' 2 B' 3"}, "A'=new B'=new", "lost: two went, three came"},
		{"newest first, new on top", []string{"3 B 2 A 1", "3 Z B' 2 A' 1"}, "B'=new A'=new", "lost: two went, three came"},
	} {
		t.Run(c.what, func(t *testing.T) {
			s := newHistory(t, st, fmt.Sprint("history-", i), 1)
			// Each special's chapter, and whose each chapter is.
			own, owner := map[string]uuid.UUID{}, map[uuid.UUID]string{}
			note := func(step string) {
				for _, it := range listing(step) {
					id := s.chapter(0, it.key)
					if owner[id] == "" {
						owner[id] = it.id
					}
					if own[it.id] == uuid.Nil {
						own[it.id] = id
					}
				}
			}
			last := c.steps[len(c.steps)-1]
			for _, step := range c.steps[:len(c.steps)-1] {
				s.check(0, step)
				note(step)
			}
			s.check(0, last)
			var wrong []string
			for _, it := range listing(last) {
				id, had := s.chapter(0, it.key), own[it.id]
				switch {
				case id == had, had == uuid.Nil && owner[id] == "":
				case owner[id] == "":
					wrong = append(wrong, it.key+"=new")
				default:
					wrong = append(wrong, it.key+"="+owner[id])
				}
			}
			// The outcome the row states is the one its copies add up to.
			outcome := "right"
			if len(wrong) > 0 {
				outcome = "lost"
			}
			if slices.ContainsFunc(wrong, func(w string) bool { return !strings.HasSuffix(w, "=new") }) {
				outcome = "wrong"
			}
			if !strings.HasPrefix(c.why, outcome+": ") {
				t.Errorf("%v: %s, the row says %q", c.steps, outcome, c.why)
			}
			if got := strings.Join(wrong, " "); got != c.wrong {
				t.Errorf("%v: wrong %q, want %q", c.steps, got, c.wrong)
			}
			// The same listing again changes nothing.
			before := s.snapshot()
			for range 2 {
				s.check(0, last)
				if after := s.snapshot(); after != before {
					t.Fatalf("checked again:\n%s\n->\n%s", before, after)
				}
			}
		})
	}
}

// With several sources on a work, the same listings again change nothing.
func TestSameListingsChangeNothing(t *testing.T) {
	t.Parallel()
	s := newHistory(t, storetest.New(t), "several", 3)
	lists := []string{"3 C B 2 A 1", "1 A 2 B 3 C", "B2 A"}
	for ser, l := range lists {
		s.check(ser, l)
	}
	// New keys, a new special and a withdrawn one, so there is history.
	lists = []string{"3 Z C' B' 2 A' 1", "1 A' 2 3 C' Y", "A' B'2"}
	for ser, l := range lists {
		s.check(ser, l)
	}
	before := s.snapshot()
	for range 2 {
		for ser, l := range lists {
			s.check(ser, l)
			if after := s.snapshot(); after != before {
				t.Fatalf("source %d checked again:\n%s\n->\n%s", ser, before, after)
			}
		}
	}
}

type listed struct {
	id, key, name string
	day           int
	number        *float64
}

func listing(spec string) []listed {
	var out []listed
	for _, f := range strings.Fields(spec) {
		if f[0] >= '0' && f[0] <= '9' {
			var n float64
			_, _ = fmt.Sscan(f, &n)
			out = append(out, listed{id: f, key: f, name: "Chapter " + f, number: &n})
			continue
		}
		rest := strings.TrimLeft(f[1:], "'")
		it := listed{id: f[:1], key: f[:len(f)-len(rest)], name: "Extra"}
		_, _ = fmt.Sscan(rest, &it.day)
		out = append(out, it)
	}
	return out
}

// history is a work whose series' listings are stored as an update check
// stores them.
type history struct {
	t      *testing.T
	st     *store.Store
	svc    *chapters.Service
	work   uuid.UUID
	series []uuid.UUID
}

func newHistory(t *testing.T, st *store.Store, entry string, sources int) *history {
	t.Helper()
	ctx := context.Background()
	hub := events.NewHub()
	s := &history{t: t, st: st, svc: chapters.NewService(st, nil, queue.New(st, hub, nil, nil, nil), nil, hub, nil)}
	s.must(st.Pool.QueryRow(ctx, "INSERT INTO works (meta_entry_id, title, sort_title) VALUES ($1, 'W', 'w') RETURNING id", entry).Scan(&s.work))
	_, err := st.Pool.Exec(ctx, "INSERT INTO plugins (id, url) VALUES ('p', 'http://p') ON CONFLICT DO NOTHING")
	s.must(err)
	for i := range sources {
		source := fmt.Sprintf("p:s%d", i)
		_, err := st.Pool.Exec(ctx, "INSERT INTO sources (id, plugin_id, source_id, name) VALUES ($1, 'p', $1, $1) ON CONFLICT DO NOTHING", source)
		s.must(err)
		var id uuid.UUID
		s.must(st.Pool.QueryRow(ctx, "INSERT INTO source_series (work_id, source_id, key, title, state, origin) VALUES ($1, $2, 'k', 'W', 'attached', 'auto') RETURNING id", s.work, source).Scan(&id))
		s.series = append(s.series, id)
	}
	return s
}

func (s *history) must(err error) {
	s.t.Helper()
	if err != nil {
		s.t.Fatal(err)
	}
}

func (s *history) check(source int, spec string) {
	s.t.Helper()
	ctx := context.Background()
	s.must(s.st.InTx(ctx, func(q *db.Queries, _ pgx.Tx) error {
		var keys []string
		for i, it := range listing(spec) {
			p := db.UpsertSourceChapterParams{SourceSeriesID: s.series[source], Key: it.key, Name: it.name, Number: it.number, Position: int32(i)} //nolint:gosec // small
			if it.day != 0 {
				at := time.Date(2026, 1, it.day, 0, 0, 0, 0, time.UTC)
				p.UploadedAt = &at
			}
			if err := q.UpsertSourceChapter(ctx, p); err != nil {
				return err
			}
			keys = append(keys, it.key)
		}
		return q.MarkSourceChaptersAbsent(ctx, db.MarkSourceChaptersAbsentParams{SourceSeriesID: s.series[source], Listed: keys})
	}))
	_, err := s.svc.Unify(ctx, s.work)
	s.must(err)
}

func (s *history) chapter(source int, key string) uuid.UUID {
	s.t.Helper()
	var id uuid.UUID
	s.must(s.st.Pool.QueryRow(context.Background(), "SELECT chapter_id FROM source_chapters WHERE key = $1 AND source_series_id = $2", key, s.series[source]).Scan(&id))
	return id
}

// snapshot is which chapter every copy stands for, and each chapter's key and
// availability.
func (s *history) snapshot() string {
	s.t.Helper()
	var out string
	s.must(s.st.Pool.QueryRow(context.Background(), `SELECT string_agg(concat_ws('|', sc.source_series_id, sc.key, sc.present, c.id, c.extra_key, c.available), E'\n' ORDER BY sc.id)
		FROM source_chapters sc JOIN chapters c ON c.id = sc.chapter_id WHERE c.work_id = $1`, s.work).Scan(&out))
	return out
}
