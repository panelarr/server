// SPDX-License-Identifier: GPL-3.0-or-later

package joins

import (
	"context"
	"fmt"
	"testing"

	"github.com/google/uuid"
)

// TestKeptApartAcrossRollback: J and K are kept apart, then M takes K's entry,
// so J-M and K-M are both open. With joining on automatically, migration 00028
// is rolled back (one step, or two) and forward again, and the pass runs: nothing
// is joined, and after one step the pair is still listed as apart.
func TestKeptApartAcrossRollback(t *testing.T) {
	t.Parallel()
	for _, steps := range []int{1, 2} {
		t.Run(fmt.Sprint("steps=", steps), func(t *testing.T) {
			t.Parallel()
			f, c := finder(t)
			ctx := context.Background()
			f.exec(`DELETE FROM works`)
			id := func(n int) uuid.UUID { return uuid.MustParse(fmt.Sprintf("00000000-0000-4000-8000-%012d", n)) }
			j, k, m := id(1), id(2), id(3)
			for w, e := range map[uuid.UUID]string{j: "ej", k: "ek", m: "em"} {
				f.exec(`INSERT INTO works (id, meta_entry_id, title, sort_title) VALUES ($1, $2, $2, $2)`, w, e)
			}
			stop := run(t, f.q)
			f.step()
			if err := f.svc.KeepApart(ctx, f.A, f.pairOf(FilterSafe, j, k).ID); err != nil {
				t.Fatal(err)
			}
			if err := f.svc.SetAutomatic(ctx, true); err != nil {
				t.Fatal(err)
			}
			c.mu.Lock()
			c.merged["ek"] = "em"
			c.mu.Unlock()
			for range 2 {
				f.step()
				f.quiet()
			}
			apart := [][2]uuid.UUID{{j, k}}
			f.stillApart("before the rollback", apart)
			// The apart row shares its joined work with an open pair: the case
			// the rollback has to decide.
			if n := one[int](f, `SELECT count(*) FROM work_joins a JOIN work_joins o
				ON o.state IN ('found', 'asked') AND o.joined_work_id = a.joined_work_id
				WHERE a.state = 'apart'`); n == 0 {
				t.Fatal("the pair doesn't share a work with an open pair: nothing to roll back")
			}

			stop()
			for range steps + 2 { // 00029 and 00030 lie on top
				if _, err := f.st.MigrateDown(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := f.st.Migrate(ctx); err != nil {
				t.Fatal(err)
			}
			if f.svc.Automatic(ctx) {
				t.Fatal("automatic joining survived the rollback")
			}
			run(t, f.q)
			f.step()
			f.quiet()
			if n := len(f.pairs(FilterJoined)); n != 0 || f.works() != 3 {
				t.Fatalf("after the rollback and the pass: %d pairs joined, %d works", n, f.works())
			}
			if steps == 1 {
				f.stillApart("after one step back", apart)
			}
		})
	}
}
