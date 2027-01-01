// SPDX-License-Identifier: GPL-3.0-or-later

package library

import (
	"context"
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/panelarr/server/internal/expression"
	"github.com/panelarr/server/internal/limits"
	"github.com/panelarr/server/internal/queue"
	"github.com/panelarr/server/internal/store/storetest"
)

// TestMatchesForMany: one person's requests never take the place of another's,
// however many there are, and the scheduled update needs none of theirs. The
// works are held while they are looked at, so it doesn't matter how fast that
// is.
func TestMatchesForMany(t *testing.T) {
	t.Parallel()
	st := storetest.New(t)
	ctx := context.Background()
	s := NewService(st, nil, nil, queue.New(st, nil, nil, nil, nil), nil, nil, nil)
	looking, goOn := make(chan struct{}, 99), make(chan struct{})
	s.now = func() time.Time {
		looking <- struct{}{}
		<-goOn
		return time.Now()
	}
	alice, bob, carol := uuid.New(), uuid.New(), uuid.New()
	if _, err := st.Pool.Exec(ctx, `INSERT INTO users (id, username, password_hash, role) SELECT u, 'user' || o, 'x', 'user' FROM unnest($1::uuid[]) WITH ORDINALITY AS x (u, o)`, []uuid.UUID{alice, bob, carol}); err != nil {
		t.Fatal(err)
	}
	e, err := expression.Compile("true")
	if err != nil {
		t.Fatal(err)
	}
	wait := func(what string, c <-chan struct{}) {
		t.Helper()
		select {
		case <-c:
		case <-time.After(time.Minute):
			t.Fatal("nothing happens: " + what)
		}
	}
	// ask sends a request and returns where its error will be.
	ask := func(ctx context.Context, asker, user uuid.UUID) <-chan error {
		out := make(chan error, 1)
		go func() {
			_, err := s.MatchesOf(ctx, asker, user, false, e)
			out <- err
		}()
		return out
	}

	first := ask(ctx, alice, alice)
	wait("alice's first", looking)
	// The others of hers wait, as many as may; the rest is refused at once.
	const more = maxAsked + 4
	crowded, answers := make(chan struct{}, more), make(chan error, more)
	for range more {
		go func() {
			_, err := s.MatchesOf(ctx, alice, alice, false, e)
			if errors.Is(err, limits.ErrCrowded) {
				crowded <- struct{}{}
			}
			answers <- err
		}()
	}
	for range more - (maxAsked - 1) {
		wait("a refusal", crowded)
	}
	second := ask(ctx, bob, bob)
	wait("bob's", looking)
	// Both places are taken.
	gone, leave := context.WithCancel(ctx)
	left := ask(gone, carol, carol)
	third := ask(ctx, uuid.Nil, carol)
	wait("the server's own", looking)
	select {
	case <-looking:
		t.Error("more people than places")
	case err := <-left:
		t.Errorf("carol doesn't wait: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	leave()
	if err := <-left; !errors.Is(err, context.Canceled) {
		t.Errorf("carol left: %v", err)
	}
	close(goOn)
	for who, c := range map[string]<-chan error{"alice": first, "bob": second, "nobody": third} {
		if err := <-c; err != nil {
			t.Errorf("%s: %v", who, err)
		}
	}
	refused := 0
	for range more {
		if err := <-answers; errors.Is(err, limits.ErrCrowded) {
			refused++
		} else if err != nil {
			t.Error(err)
		}
	}
	if refused != more-(maxAsked-1) {
		t.Errorf("%d refused", refused)
	}
}

// TestCheckingForMany: expressions are checked in the places for that, also
// those of a view. A view without one needs none.
func TestCheckingForMany(t *testing.T) {
	t.Parallel()
	st := storetest.New(t)
	ctx := context.Background()
	s := NewService(st, nil, nil, queue.New(st, nil, nil, nil, nil), nil, nil, nil)
	s.checking = limits.NewPeople(1, 1, time.Minute)
	user := uuid.New()
	if _, err := st.Pool.Exec(ctx, `INSERT INTO users (id, username, password_hash, role) VALUES ($1, 'user1', 'x', 'user')`, user); err != nil {
		t.Fatal(err)
	}
	with, without := []byte(`{"expression": "started"}`), []byte(`{"sort": "title"}`)
	v, err := s.CreateView(ctx, user, "First", with, false)
	if err != nil {
		t.Fatal(err)
	}
	leave, err := s.checking.Enter(ctx, user)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Compile(ctx, user, "started"); !errors.Is(err, limits.ErrCrowded) {
		t.Errorf("compile: %v", err)
	}
	if _, err := s.CreateView(ctx, user, "Second", with, false); !errors.Is(err, limits.ErrCrowded) {
		t.Errorf("create: %v", err)
	}
	if _, err := s.UpdateView(ctx, user, v.ID, ViewPatch{Definition: with}); !errors.Is(err, limits.ErrCrowded) {
		t.Errorf("change: %v", err)
	}
	if _, err := s.UpdateView(ctx, user, v.ID, ViewPatch{Definition: without}); err != nil {
		t.Errorf("without one: %v", err)
	}
	leave()
	if _, err := s.UpdateView(ctx, user, v.ID, ViewPatch{Definition: with}); err != nil {
		t.Errorf("afterwards: %v", err)
	}
}

// TestMatchesLarge measures an expression over a library of 1,200 works with
// 100 chapters each, read by two users; with PANELARR_TEST_LARGE also over
// 10,000, which takes minutes to fill. It asks often enough for PostgreSQL to
// settle on a cached plan. The limit is far above what it takes: it is for a
// query that stops scaling, such as one that counts work by work.
func TestMatchesLarge(t *testing.T) {
	if testing.Short() {
		t.Skip("large")
	}
	sizes := []int{1200}
	if os.Getenv("PANELARR_TEST_LARGE") != "" {
		sizes = append(sizes, 10_000)
	}
	for _, n := range sizes {
		st := storetest.New(t)
		ctx := context.Background()
		exec := func(sql string, args ...any) {
			t.Helper()
			if _, err := st.Pool.Exec(ctx, sql, args...); err != nil {
				t.Fatalf("%s: %v", sql, err)
			}
		}
		users := []uuid.UUID{uuid.New(), uuid.New()}
		exec(`INSERT INTO users (id, username, password_hash, role) SELECT u, 'user' || o, 'x', 'user' FROM unnest($1::uuid[]) WITH ORDINALITY AS x (u, o)`, users)
		exec(`INSERT INTO plugins (id, url) VALUES ('p', 'x')`)
		exec(`INSERT INTO sources (id, plugin_id, source_id, name) VALUES ('p:1', 'p', '1', 'One')`)
		exec(`INSERT INTO works (title, sort_title, status) SELECT 'Work ' || i, 'work ' || lpad(i::text, 6, '0'), 'releasing' FROM generate_series(1, $1) i`, n)
		exec(`INSERT INTO library_entries (user_id, work_id) SELECT u, id FROM works, unnest($1::uuid[]) u`, users)
		exec(`INSERT INTO source_series (work_id, source_id, key, title, state, origin) SELECT id, 'p:1', id::text, 'S', 'attached', 'manual' FROM works`)
		exec(`INSERT INTO chapters (work_id, number) SELECT id, n FROM works, generate_series(1, 100) n`)
		exec(`INSERT INTO source_chapters (source_series_id, key, name, number, uploaded_at, chapter_id)
			SELECT s.id, c.number::text, 'C', c.number, now() - interval '30 days', c.id FROM chapters c JOIN source_series s ON s.work_id = c.work_id`)
		exec(`UPDATE chapters SET preferred_variant_id = v.id FROM source_chapters v WHERE v.chapter_id = chapters.id`)
		// Half of the works are read to the end, by both.
		exec(`INSERT INTO progress (user_id, chapter_id, work_id, completed) SELECT u, c.id, c.work_id, true
			FROM chapters c JOIN works w ON w.id = c.work_id, unnest($1::uuid[]) u WHERE right(w.sort_title, 1)::int < 5`, users)
		exec(`VACUUM ANALYZE`)

		s := NewService(st, nil, nil, queue.New(st, nil, nil, nil, nil), nil, nil, nil)
		for source, want := range map[string]int{
			"!(unread == 0 && started)":                           n / 2,
			"lower(title) contains \"work\" && started":           n / 2,
			"unread > 0 && !released_within(1)":                   n / 2,
			"downloaded == 0 && unread > 0 && !updated_within(3)": n / 2,
		} {
			e, err := expression.Compile(source)
			if err != nil {
				t.Fatal(err)
			}
			var took []time.Duration
			for range 10 {
				begin := time.Now()
				got, err := s.Matches(ctx, Viewer{UserID: users[0], Admin: true}, e)
				took = append(took, time.Since(begin).Round(time.Millisecond))
				if err != nil || len(got) != want {
					t.Fatalf("%s: %d works, %v", source, len(got), err)
				}
			}
			t.Logf("%d works with 100 chapters, %s: %v", n, source, took)
			if m := slices.Max(took); m > 20*time.Second {
				t.Errorf("%s: %d works took %v", source, n, m)
			}
		}
	}
}
