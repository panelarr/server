// SPDX-License-Identifier: GPL-3.0-or-later

package importer

import (
	"context"
	"fmt"
	"testing"

	"github.com/google/uuid"

	"github.com/panelarr/server/internal/chapters"
	"github.com/panelarr/server/internal/events"
	"github.com/panelarr/server/internal/joins"
	"github.com/panelarr/server/internal/meta/metatest"
	"github.com/panelarr/server/internal/store/storetest"
)

// TestImportAgainAfterAJoin: a list whose two items became one work. Reading
// that waits goes along with the join, and repeating the list finds the work
// that stayed and changes nothing.
func TestImportAgainAfterAJoin(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := storetest.New(t)
	mf := catalogue(t)
	n := newNode(t, st, mf.URL, t.TempDir())
	f := &readingFixture{t: t, st: st, n: n, user: newUser(t, st, "reading")}
	f.v = viewerFor(t, st, f.user)
	kept, old := f.work(0, 1, 2, 3), f.work(1, 1, 2, 3)
	items := []ListItem{entryItem(0, through(2)), entryItem(1, through(5))} // 4 and 5 don't exist yet
	f.list(items...)
	f.quiet()

	f.merge(mf, kept, old)
	f.quiet()
	reading := func() string {
		var s string
		if err := st.Pool.QueryRow(ctx, `SELECT string_agg(c.number || ' ' || p.completed || ' ' || p.page || ' ' || p.updated_at, ', ' ORDER BY c.number)
			|| ' | ' || (SELECT string_agg(l.work_id || ' ' || l.added_at || ' ' || l.seen_at, ', ') FROM library_entries l)
			|| ' | ' || (SELECT count(*) FROM works) FROM progress p JOIN chapters c ON c.id = p.chapter_id`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	if n := libraryCount(t, st, f.user); n != 1 {
		t.Fatalf("%d library entries", n)
	}
	// The chapters the second item waits for arrive on the work that stayed.
	f.arrive(kept, 4, 5)
	var read int
	if err := st.Pool.QueryRow(ctx, `SELECT count(*) FROM progress WHERE user_id = $1 AND work_id = $2 AND completed`, f.user, kept).Scan(&read); err != nil || read != 5 {
		t.Fatalf("%d chapters read, want 5 (%v)", read, err)
	}
	before := reading()
	f.list(items...)
	f.quiet()
	if after := reading(); after != before {
		t.Errorf("the repeated import changed something:\nbefore %s\nafter  %s", before, after)
	}
}

// merge merges the entries in the catalogue and joins the works.
func (f *readingFixture) merge(mf *metatest.Fake, kept, old uuid.UUID) {
	f.t.Helper()
	ctx := context.Background()
	hub := events.NewHub()
	chs := chapters.NewService(f.st, nil, f.n.q, nil, hub, nil)
	chs.OnUnified(f.n.imp.WorkChaptersChanged)
	svc := joins.NewService(f.st, chs, hub, func(context.Context) bool { return false }, nil)
	k, err := f.st.GetWork(ctx, kept)
	if err != nil {
		f.t.Fatal(err)
	}
	o, err := f.st.GetWork(ctx, old)
	if err != nil {
		f.t.Fatal(err)
	}
	mf.Merge(o.MetaEntryID.String, k.MetaEntryID.String)
	pair, err := svc.Found(ctx, k, o)
	if err != nil {
		f.t.Fatal(err)
	}
	waitFor(f.t, fmt.Sprintf("joining %s", o.Title), func() bool { err = svc.Join(ctx, pair.ID, false); return err == nil })
}
