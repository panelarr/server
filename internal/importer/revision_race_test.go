// SPDX-License-Identifier: GPL-3.0-or-later

package importer

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/panelarr/server/internal/store/storetest"
)

// A choice made while an apply is starting waits for it and is refused:
// otherwise it could slip in after the revision was compared.
func TestChoiceWaitsForAStartingApply(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := storetest.New(t)
	n := newNode(t, st, catalogue(t).URL, t.TempDir())
	user := newUser(t, st, "choosing")
	imp := previewed(t, n, st, user, fiveSeries())

	apply, err := st.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = apply.Rollback(ctx) }()
	if _, err := apply.Exec(ctx, `UPDATE imports SET state = 'applying' WHERE id = $1`, imp.ID); err != nil {
		t.Fatal(err)
	}
	chosen := make(chan error, 1)
	go func() {
		_, err := n.imp.Resolve(ctx, user, imp.ID, 0, Resolution{Skip: true})
		chosen <- err
	}()
	select {
	case err := <-chosen:
		t.Fatalf("the choice didn't wait: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	if err := apply.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-chosen; !errors.Is(err, ErrItemState) {
		t.Fatalf("choice after the apply started: %v", err)
	}
}
