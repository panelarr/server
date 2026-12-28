// SPDX-License-Identifier: GPL-3.0-or-later

package joins

import (
	"context"
	"testing"
)

// TestSettingLeavesOutGuesses: nobody said what a work is that the server
// matched by itself, so joining automatically leaves a pair with one listed
// for a person, whichever side it is. A person's match counts as their word.
func TestSettingLeavesOutGuesses(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		kept, automatic bool
	}{
		"the kept work":                        {kept: true, automatic: true},
		"the joined work":                      {kept: false, automatic: true},
		"the kept work, matched by a person":   {kept: true},
		"the joined work, matched by a person": {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, _ := finder(t)
			ctx := context.Background()
			work := f.J
			if c.kept {
				work = f.K
			}
			f.exec(`INSERT INTO work_entry_matches (work_id, entry_id, automatic)
				SELECT id, meta_entry_id, $2 FROM works WHERE id = $1`, work, c.automatic)
			f.step()
			if err := f.svc.SetAutomatic(ctx, true); err != nil {
				t.Fatal(err)
			}
			if !c.automatic {
				f.listed(FilterQueued)
				return
			}
			f.listed(FilterSafe)
			// A person may ask for it.
			if _, n, err := f.svc.AskSafe(ctx, f.A, nil); err != nil || n != 1 {
				t.Fatalf("join all: %d %v", n, err)
			}
		})
	}
}
