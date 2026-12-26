// SPDX-License-Identifier: GPL-3.0-or-later

package importer

import (
	"context"
	"testing"

	"github.com/panelarr/server/internal/library"
	"github.com/panelarr/server/internal/store/db"
	"github.com/panelarr/server/internal/store/storetest"
)

// TestApplyMatchesBehindPeople: the works an apply adds are matched below
// the priority of downloads.
func TestApplyMatchesBehindPeople(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := storetest.New(t)
	u, err := st.CreateUser(ctx, db.CreateUserParams{Username: "reader", PasswordHash: "x", Role: "user", MayAdd: true,
		ContentRatingCeiling: "suggestive", AllSources: true, AllowedSources: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	n := newNode(t, st, catalogue(t).URL, t.TempDir())
	imp := previewed(t, n, st, u.ID, fiveSeries())
	if _, err := n.imp.Apply(ctx, u.ID, imp.ID, ""); err != nil {
		t.Fatal(err)
	}
	waitState(t, n.imp, u.ID, imp.ID, is(StateDone))
	ts, err := st.ListTasks(ctx, db.ListTasksParams{Lim: 100})
	if err != nil {
		t.Fatal(err)
	}
	matches := 0
	for _, task := range ts {
		if task.Kind == library.KindMatchWork {
			matches++
			if task.Priority >= 0 {
				t.Errorf("match of an imported work: priority %d", task.Priority)
			}
		}
	}
	if matches != 5 {
		t.Fatalf("%d works matched", matches)
	}
}
