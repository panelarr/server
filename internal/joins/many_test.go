// SPDX-License-Identifier: GPL-3.0-or-later

package joins

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/panelarr/server/internal/events"
	"github.com/panelarr/server/internal/library"
	"github.com/panelarr/server/internal/plugins"
	"github.com/panelarr/server/internal/reader"
	"github.com/panelarr/server/internal/secret"
)

// TestManyJoins measures 500 joins, and what somebody reading meanwhile
// notices. It takes a while: set PANELARR_MANY_JOINS=1 to run it.
func TestManyJoins(t *testing.T) {
	if os.Getenv("PANELARR_MANY_JOINS") == "" {
		t.Skip("set PANELARR_MANY_JOINS=1 to measure 500 joins")
	}
	ctx := context.Background()
	f := newFixture(t)
	const pairs = 500
	// Works with 100 chapters each, from the same source on both sides; two
	// people have read half of them, and 4,000 other works fill the tables.
	f.exec(`INSERT INTO works (meta_entry_id, title, sort_title) SELECT p || i, p || i, p || i FROM generate_series(1, $1::int) i, unnest(ARRAY['k', 'j']) p`, pairs)
	f.exec(`INSERT INTO works (meta_entry_id, title, sort_title) SELECT 'o' || i, 'o' || i, 'o' || i FROM generate_series(1, 4000) i`)
	f.exec(`INSERT INTO source_series (work_id, source_id, key, title, state, origin, listed_at, checked_at) SELECT id, 's1', substr(meta_entry_id, 2), title, 'attached', 'auto', now(), now() FROM works WHERE meta_entry_id ~ '^[kjo][0-9]'`)
	f.exec(`INSERT INTO chapters (work_id, number, available) SELECT id, n, true FROM works, generate_series(1, 100) n WHERE meta_entry_id ~ '^[kjo][0-9]'`)
	f.exec(`INSERT INTO source_chapters (source_series_id, key, name, number, position, chapter_id)
		SELECT s.id, c.number::text, 'Chapter ' || c.number, c.number, c.number, c.id FROM source_series s JOIN chapters c ON c.work_id = s.work_id`)
	f.exec(`UPDATE chapters c SET preferred_variant_id = v.id FROM source_chapters v WHERE v.chapter_id = c.id`)
	f.exec(`INSERT INTO library_entries (user_id, work_id) SELECT u.id, w.id FROM users u, works w WHERE w.meta_entry_id ~ '^[kjo][0-9]'`)
	f.exec(`INSERT INTO progress (user_id, chapter_id, work_id, page, pages, completed, updated_at)
		SELECT u.id, c.id, c.work_id, 19, 20, true, now() - random() * interval '90 days' FROM users u, chapters c WHERE c.number <= 50`)
	f.exec(`ANALYZE`)
	works := func(p string) []uuid.UUID {
		rows, err := f.st.Pool.Query(ctx, `SELECT id FROM works WHERE meta_entry_id ~ ('^' || $1 || '[0-9]') ORDER BY substr(meta_entry_id, 2)::int`, p)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []uuid.UUID
		for rows.Next() {
			var id uuid.UUID
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			out = append(out, id)
		}
		return out
	}
	kept, joined, others := works("k"), works("j"), works("o")

	// Somebody reads: half the time in works that are being joined.
	hub := events.NewHub()
	host := plugins.NewHost(f.st, secret.NewBox("", filepath.Join(t.TempDir(), "secret.key")), plugins.RemoteDialer, nil)
	rd := reader.NewService(f.st, nil, library.NewService(f.st, nil, host, f.q, nil, hub, nil), f.chs, nil, hub, nil)
	u, err := f.st.GetUser(ctx, f.A)
	if err != nil {
		t.Fatal(err)
	}
	v := viewerOf(u, false)
	reading := func(ctx context.Context) (times []time.Duration) {
		for i := 0; ctx.Err() == nil; i++ {
			w := others[i%len(others)]
			if i%2 == 0 {
				w = kept[(i/2)%len(kept)]
			}
			began := time.Now()
			if _, _, err := rd.WorkProgress(context.Background(), v, w); err != nil && !errors.Is(err, library.ErrNotFound) {
				t.Error(err)
			}
			if err := rd.MarkRead(context.Background(), v, w, []uuid.UUID{f.anyChapter(w)}, true); err != nil {
				t.Error(err)
			}
			times = append(times, time.Since(began))
			time.Sleep(5 * time.Millisecond)
		}
		return times
	}
	show := func(what string, ds []time.Duration) {
		slices.Sort(ds)
		t.Logf("%s: %d, median %v, 95%% %v, longest %v", what, len(ds), ds[len(ds)/2], ds[len(ds)*95/100], ds[len(ds)-1])
	}
	alone, stop := context.WithTimeout(ctx, 5*time.Second)
	show("reading alone", reading(alone))
	stop()

	during, stop := context.WithCancel(ctx)
	var wg sync.WaitGroup
	var meanwhile []time.Duration
	wg.Add(1)
	go func() { defer wg.Done(); meanwhile = reading(during) }()
	var took []time.Duration
	busy := 0
	began := time.Now()
	for i := range kept {
		pair, err := f.svc.Found(ctx, f.work1(kept[i]), f.work1(joined[i]))
		if err != nil {
			t.Fatal(err)
		}
		for {
			one := time.Now()
			err := f.svc.Join(ctx, pair.ID, false)
			took = append(took, time.Since(one))
			if err == nil {
				break
			}
			if !errors.Is(err, ErrBusy) {
				t.Fatal(err)
			}
			busy++
		}
	}
	total := time.Since(began)
	stop()
	wg.Wait()
	t.Logf("%d joins in %v (%d tried again)", pairs, total, busy)
	show("a join", took)
	show("reading during the joins", meanwhile)
	if n := one[int](f, `SELECT count(*) FROM works WHERE meta_entry_id ~ '^[kj][0-9]'`); n != pairs {
		t.Errorf("%d works", n)
	}
	if n := one[int](f, `SELECT count(*) FROM progress p JOIN works w ON w.id = p.work_id WHERE w.meta_entry_id ~ '^k[0-9]' AND completed`); n != pairs*2*50 {
		t.Errorf("%d chapters read", n)
	}
}

func (f *fixture) anyChapter(work uuid.UUID) uuid.UUID { return f.chapter(work, 7) }
