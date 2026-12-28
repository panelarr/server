// SPDX-License-Identifier: GPL-3.0-or-later

package importer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	sourcev1 "github.com/panelarr/source-api/gen/panelarr/source/v1"
	"github.com/panelarr/source-api/sdk/plugin"
	"github.com/panelarr/source-api/sdk/plugintest"

	"github.com/panelarr/server/internal/importer/mihonbackup/backuptest"
	"github.com/panelarr/server/internal/plugins"
	"github.com/panelarr/server/internal/plugins/pluginstest"
	"github.com/panelarr/server/internal/store/storetest"
)

// hangingSource answers no read of a series until the test is over.
type hangingSource struct {
	*plugintest.Fake
	reads atomic.Int32
	over  chan struct{}
}

func (h *hangingSource) GetSeries(ctx context.Context, _ *sourcev1.GetSeriesRequest) (*sourcev1.GetSeriesResponse, error) {
	h.reads.Add(1)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-h.over:
		return nil, plugin.ErrSourceDown("the test is over")
	}
}

// TestSilentSourceAcrossARestart: the reads a source didn't answer before a
// restart still count after it.
func TestSilentSourceAcrossARestart(t *testing.T) {
	t.Parallel()
	st := storetest.New(t)
	mf := catalogue(t)
	keys := t.TempDir()
	fake := plugintest.New()
	for _, s := range fake.Sources {
		s.Source.CompatIds = []string{plugin.CompatID("mihon", s.Source.GetId())}
	}
	src := &hangingSource{Fake: fake, over: make(chan struct{})}
	url := pluginstest.Serve(t, src, "k")
	t.Cleanup(func() { close(src.over) })

	first := newNode(t, st, mf.URL, keys)
	first.lib.SetQueuedCallTimeout(time.Second)
	if _, err := first.host.Register(context.Background(), plugins.NewPlugin{URL: url, APIKey: "k"}); err != nil {
		t.Fatal(err)
	}
	user := newUser(t, st, "silent")
	var b backuptest.Backup
	for i := range 8 {
		b.Series = append(b.Series, backuptest.Series{SourceID: 1001, URL: "/none/" + strconv.Itoa(i), Title: "Unknown " + strconv.Itoa(i)})
	}
	imp, _, err := first.imp.Upload(context.Background(), viewerFor(t, st, user), bytes.NewReader(b.File()))
	if err != nil {
		t.Fatal(err)
	}
	// The server stops while the third read hangs.
	waitFor(t, "the third read", func() bool { return src.reads.Load() == 3 })
	first.stop()

	second := newNode(t, st, mf.URL, keys)
	second.lib.SetQueuedCallTimeout(time.Second)
	if err := second.host.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	done := waitState(t, second.imp, user, imp.ID, is(StatePreview, StateFailed))
	if done.State != StatePreview {
		t.Fatalf("after the restart: %+v", done)
	}
	if got := src.reads.Load(); got != 4 {
		t.Errorf("%d reads, want the two before, the one cut off and one more", got)
	}
	if n, err := second.imp.SourceUnanswered(context.Background(), imp.ID); err != nil || n != len(b.Series) {
		t.Errorf("%d unanswered after the restart (%v), want all %d", n, err, len(b.Series))
	}
}

// An answer that there is no such series counts as one, by its reason or by
// its code alone.
func TestNoSuchSeries(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		err  error
		want bool
	}{
		"reason":              {plugin.ErrNotFound("gone"), true},
		"code without reason": {plugin.Errorf(plugin.CodeNotFound, "gone"), true},
		"wrapped":             {fmt.Errorf("read: %w", plugin.Errorf(plugin.CodeNotFound, "gone")), true},
		"source down":         {plugin.ErrSourceDown("down"), false},
		"not from a plugin":   {errors.New("not found"), false},
	} {
		if got := noSuchSeries(c.err); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}
