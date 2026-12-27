// SPDX-License-Identifier: GPL-3.0-or-later

package joins

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	metav1 "github.com/panelarr/meta/gen/panelarr/meta/v1"

	"github.com/panelarr/server/internal/library"
	"github.com/panelarr/server/internal/meta"
	"github.com/panelarr/server/internal/meta/metatest"
	"github.com/panelarr/server/internal/secret"
)

// TestManyWorks measures finding and listing pairs among 5,000 works. It
// takes a while: set PANELARR_MANY_WORKS=1 to run it.
func TestManyWorks(t *testing.T) {
	if os.Getenv("PANELARR_MANY_WORKS") == "" {
		t.Skip("set PANELARR_MANY_WORKS=1 to measure finding among 5,000 works")
	}
	ctx := context.Background()
	f := newFixture(t)
	f.exec(`DELETE FROM works`)
	const pairs, others = 500, 4000
	f.exec(`INSERT INTO works (meta_entry_id, title, sort_title) SELECT p || i, p || i, p || i FROM generate_series(1, $1::int) i, unnest(ARRAY['k', 'j']) p`, pairs)
	f.exec(`INSERT INTO works (meta_entry_id, title, sort_title) SELECT 'o' || i, 'o' || i, 'o' || i FROM generate_series(1, $1::int) i`, others)
	f.exec(`INSERT INTO source_series (work_id, source_id, key, title, state, origin) SELECT id, 's1', substr(meta_entry_id, 2), title, 'attached', 'auto' FROM works`)
	f.exec(`INSERT INTO chapters (work_id, number, available) SELECT id, n, true FROM works, generate_series(1, 100) n`)
	f.exec(`INSERT INTO library_entries (user_id, work_id) SELECT u.id, w.id FROM users u, works w`)
	f.exec(`ANALYZE`)

	fake := metatest.New(t)
	fake.SetProviders(map[string]int64{"books": 1})
	add := func(id string) { fake.AddEntry(&metav1.Entry{Id: id, Title: id}) }
	for i := 1; i <= pairs; i++ {
		add(fmt.Sprint("k", i))
		add(fmt.Sprint("j", i))
		fake.Merge(fmt.Sprint("j", i), fmt.Sprint("k", i))
	}
	for i := 1; i <= others; i++ {
		add(fmt.Sprint("o", i))
	}
	box := secret.NewBox("", filepath.Join(t.TempDir(), "secret.key"))
	ms := meta.NewService(f.st, box, meta.Conn{URL: fake.URL, APIKey: metatest.AdminKey}, nil)
	if err := ms.Load(ctx); err != nil {
		t.Fatal(err)
	}
	f.svc.SetCatalog(library.NewService(f.st, ms, nil, f.q, nil, f.svc.hub, nil))
	f.svc.SetQueue(f.q)

	calls := func() int { _, entry, _ := fake.Calls(); return entry }
	step := func(what string, limit int) {
		before, began := calls(), time.Now()
		checked, found, err := f.svc.Step(ctx, limit)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%s: %d works, %d calls, %d merged, %v", what, checked, calls()-before, found, time.Since(began))
	}
	step("one step", 0)
	step("every work, pairs new", pairs*2+others)
	step("every work, pairs known", pairs*2+others)
	step("one step again", 0)

	for _, limit := range []int{50, 200} {
		began := time.Now()
		list, err := f.svc.List(ctx, FilterOpen, nil, limit)
		if err != nil || len(list.Pairs) != limit {
			t.Fatal(len(list.Pairs), err)
		}
		t.Logf("list %d pairs: %v", limit, time.Since(began))
	}
	began := time.Now()
	counts, err := f.svc.Counts(ctx)
	if err != nil || counts.Safe != pairs {
		t.Fatalf("%+v %v", counts, err)
	}
	t.Logf("counts: %v", time.Since(began))
	began = time.Now()
	if _, n, err := f.svc.AskSafe(ctx, f.A, nil); err != nil || n != pairs {
		t.Fatal(n, err)
	}
	t.Logf("ask for %d joins: %v", pairs, time.Since(began))
	began = time.Now()
	run(t, f.q)
	deadline := time.Now().Add(15 * time.Minute)
	for one[bool](f, `SELECT EXISTS (SELECT 1 FROM tasks WHERE kind = 'works.join' AND state IN ('queued', 'running'))`) {
		if time.Now().After(deadline) {
			t.Fatal("the joins don't end")
		}
		time.Sleep(time.Second)
	}
	t.Logf("%d joins by the task: %v", pairs, time.Since(began))
	if n := one[int](f, `SELECT count(*) FROM works`); n != pairs+others {
		t.Fatalf("%d works", n)
	}
}
