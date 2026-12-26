// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"net/http"
	"testing"
	"time"

	sourcev1 "github.com/panelarr/source-api/gen/panelarr/source/v1"
	"github.com/panelarr/source-api/sdk/plugin"
	"github.com/panelarr/source-api/sdk/plugintest"

	"github.com/panelarr/server/internal/api/apigen"
	"github.com/panelarr/server/internal/downloads"
	"github.com/panelarr/server/internal/importer"
	"github.com/panelarr/server/internal/library"
	"github.com/panelarr/server/internal/queue"
)

// emptyPages is a source that answers a chapter with no pages.
type emptyPages struct{ *brokenFake }

func (e emptyPages) ListPages(context.Context, *sourcev1.ListPagesRequest) (*sourcev1.ListPagesResponse, error) {
	return &sourcev1.ListPagesResponse{}, nil
}

// Code that fails with one of the server's reasons uses the shared sentence,
// so that whoever asked for the work can read it.
func TestDownloadFailsWithSharedReasons(t *testing.T) {
	t.Parallel()
	for reason, broke := range map[string]string{
		queue.ReasonChapterUnlisted: "UPDATE chapters SET available = false WHERE id = $1",
		queue.ReasonCopyGone: `UPDATE chapters SET preferred_variant_id =
			(SELECT preferred_variant_id FROM chapters o WHERE o.id <> chapters.id AND o.preferred_variant_id IS NOT NULL LIMIT 1) WHERE id = $1`,
		queue.ReasonNoPages: "",
	} {
		t.Run(reason, func(t *testing.T) {
			t.Parallel()
			f := newLibraryFixture(t, func(fk *plugintest.Fake) plugin.Plugin {
				return emptyPages{&brokenFake{Fake: fk, errs: map[string]error{}, calls: map[string]int{}}}
			})
			entry := call[apigen.LibraryEntry](f.user, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "e1"}, 201)
			chs := waitChapters(t, f.user, entry.Work.Id.String(), func(cs []apigen.UnifiedChapter) bool { return len(cs) == 3 })
			waitQuiet(t, f.h)
			if err := f.h.queue.SetPaused(downloads.KindDownload, true); err != nil {
				t.Fatal(err)
			}
			call[apigen.DownloadsQueued](f.admin, http.MethodPost, "/api/v1/works/"+entry.Work.Id.String()+"/downloads",
				map[string]any{"chapter_ids": []string{chs[0].Id.String()}}, 202)
			if broke != "" {
				if _, err := f.h.st.Pool.Exec(context.Background(), broke, chs[0].Id); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.h.queue.SetPaused(downloads.KindDownload, false); err != nil {
				t.Fatal(err)
			}
			if got := settledTasks(t, f.h, downloads.KindDownload, 1)[0]; got.LastError != reason {
				t.Errorf("last error %q, want %q", got.LastError, reason)
			}
		})
	}
}

func TestMatchFailsWithSharedReason(t *testing.T) {
	t.Parallel()
	f := newLibraryFixture(t)
	entry := call[apigen.LibraryEntry](f.user, http.MethodPost, "/api/v1/library", map[string]string{"entry_id": "e1"}, 201)
	waitQuiet(t, f.h)
	task, _, err := f.h.queue.Enqueue(context.Background(), queue.NewTask{
		Kind: library.KindMatchSource, Payload: map[string]any{"work_id": entry.Work.Id, "source_id": "fake:gone"},
	})
	if err != nil {
		t.Fatal(err)
	}
	waitQuiet(t, f.h)
	got, err := f.h.st.GetTask(context.Background(), task.ID)
	if err != nil || got.LastError != queue.ReasonSourceGone {
		t.Errorf("last error %q (%v), want %q", got.LastError, err, queue.ReasonSourceGone)
	}
}

// An import whose chapters aren't there yet waits for them: its requester is
// told that, not that the task failed.
func TestImportWaitingForChapters(t *testing.T) {
	t.Parallel()
	f := newImportFixture(t, true)
	imp := waitImport(t, f.user, f.user.uploadImport(readingBackup().File(), 202).Id)
	applyAndWait(t, f.user, imp.Id)
	waitQuiet(t, f.h)
	if _, err := f.h.st.Pool.Exec(context.Background(), "UPDATE tasks SET run_after = now() WHERE kind = $1", importer.KindPending); err != nil {
		t.Fatal(err)
	}
	task := settledTasks(t, f.h, importer.KindPending, 1)[0]
	if task.State != queue.StateQueued || !task.RunAfter.After(time.Now()) || task.CreatedBy.UUID != f.userID {
		t.Fatalf("task %+v", task)
	}
	event := eventData(false, queue.Event{ID: task.ID, Kind: task.Kind, State: task.State, LastError: task.LastError}).(queue.Event)
	if event.LastError != queue.ReasonChaptersWaiting {
		t.Errorf("the requester reads %q", event.LastError)
	}
}
