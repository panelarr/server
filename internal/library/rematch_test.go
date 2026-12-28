// SPDX-License-Identifier: GPL-3.0-or-later

package library_test

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/panelarr/server/internal/library"
)

// TestRematchWhileMatching: a matching that is running has read whether to
// search the sources that are attached already, so a forced rematch asks for
// it to run again.
func TestRematchWhileMatching(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	var work uuid.UUID
	if err := f.st.Pool.QueryRow(ctx, `INSERT INTO works (meta_entry_id, title, sort_title, content_rating) VALUES ('e1', 'The Lantern Keeper', 'lantern keeper', 'safe') RETURNING id`).Scan(&work); err != nil {
		t.Fatal(err)
	}
	f.exec(t, `INSERT INTO tasks (kind, payload, dedupe_key, state, lease_until) VALUES ($1, jsonb_build_object('work_id', $2::uuid), 'match:' || $2::uuid, 'running', now() + interval '1 hour')`,
		library.KindMatchWork, work)
	task, err := f.lib.Rematch(ctx, work, uuid.Nil, true)
	if err != nil {
		t.Fatal(err)
	}
	var again, force bool
	if err := f.st.Pool.QueryRow(ctx, `SELECT payload ? 'again', payload ? 'force' FROM tasks WHERE id = $1`, task.ID).Scan(&again, &force); err != nil || !again || !force {
		t.Fatalf("again %v, force %v (%v): %s", again, force, err, task.Payload)
	}
}
