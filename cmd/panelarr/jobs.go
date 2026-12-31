// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/panelarr/server/internal/auth"
	"github.com/panelarr/server/internal/chapters"
	"github.com/panelarr/server/internal/jobs"
	"github.com/panelarr/server/internal/joins"
	"github.com/panelarr/server/internal/library"
	"github.com/panelarr/server/internal/meta"
	"github.com/panelarr/server/internal/network"
	"github.com/panelarr/server/internal/plugins"
	"github.com/panelarr/server/internal/store"
	"github.com/panelarr/server/internal/updates"
)

// taskRetention is how long finished tasks stay listed.
const taskRetention = 7 * 24 * time.Hour

// registerJobs adds the server's named background jobs.
func registerJobs(m *jobs.Manager, st *store.Store, a *auth.Service, host *plugins.Host, lib *library.Service, chs *chapters.Service, nw *network.Service, ms *meta.Service, jn *joins.Service, up *updates.Service) {
	m.Register(jobs.Definition{
		ID: "updates.check", Name: "Check for new chapters", Group: "Library",
		Description:    "Starts a full update for everyone: a chapter check of every attached series of works someone follows, spread so sources aren't hit at once. It ends once the checks are queued; the update's own page shows how they go. The scheduled updates have their own settings.",
		ScheduleSource: "the update settings",
		Run: func(ctx context.Context, r *jobs.Run) error {
			run, err := up.Start(ctx, updates.Start{Kind: updates.KindFull})
			var active *updates.ActiveError
			if errors.As(err, &active) {
				return errors.New("an update for everyone is going on already")
			}
			if err != nil {
				return err
			}
			r.Count("queued", int64(updates.CountsOf(run).Total))
			return nil
		},
	})
	m.Register(jobs.Definition{
		ID: "chapters.reunify", Name: "Read chapter names again", Group: "Library",
		Description:    "Rebuilds every work's chapters from the chapters already stored (numbers, volumes, extras), without asking any source. Run it after an update that reads chapter names better.",
		ScheduleSource: "run by hand", Cancellable: true,
		Run: func(ctx context.Context, r *jobs.Run) error {
			n, err := chs.UnifyAll(ctx)
			r.Count("works", int64(n))
			return err
		},
	})
	m.Register(jobs.Definition{
		ID: "works.refresh", Name: "Refresh works from the catalogue", Group: "Library",
		Description: "Copies the latest titles, covers, statuses and ratings of followed works from the metadata service.",
		Interval:    24 * time.Hour, ScheduleSource: "built in",
		Params: []jobs.Param{{Name: "limit", Type: jobs.ParamInt, Default: "1000", Description: "Works per run, least recently refreshed first."}},
		Run: func(ctx context.Context, r *jobs.Run) error {
			limit, _ := strconv.Atoi(r.Params["limit"])
			updated, conflicts, err := lib.RefreshFromMeta(ctx, limit)
			r.Count("updated", int64(updated))
			r.Count("merged_entries", int64(conflicts))
			if conflicts > 0 {
				r.Note("warn", fmt.Sprintf("%d works point at entries the catalogue merged into another work's entry", conflicts), "")
			}
			return err
		},
	})
	m.Register(jobs.Definition{
		ID: "works.merged", Name: "Find works that became one", Group: "Library",
		Description: "Asks the metadata service about some works' entries each time, all of them over a day, and lists those whose entries it merged. It joins nothing, unless joining automatically is turned on.",
		Interval:    10 * time.Minute, ScheduleSource: "built in",
		Params: []jobs.Param{{Name: "limit", Type: jobs.ParamInt, Default: "0", Description: "Works to ask about; 0 is one step of the daily pass."}},
		Run: func(ctx context.Context, r *jobs.Run) error {
			limit, _ := strconv.Atoi(r.Params["limit"])
			checked, found, err := jn.Step(ctx, limit)
			r.Count("checked", int64(checked))
			r.Count("merged_entries", int64(found))
			return err
		},
	})
	m.Register(jobs.Definition{
		ID: "works.suggest", Name: "Look for works' missing entries", Group: "Library",
		Description: "Asks the metadata service about followed works without an entry, each less often the longer nothing is found. A clear entry is taken; others are suggested. It asks no source and joins nothing.",
		Interval:    time.Hour, ScheduleSource: "built in",
		Params: []jobs.Param{{Name: "limit", Type: jobs.ParamInt, Default: "25", Description: "Works per run, least recently asked about first."}},
		Run: func(ctx context.Context, r *jobs.Run) error {
			limit, _ := strconv.Atoi(r.Params["limit"])
			res, err := lib.SuggestEntries(ctx, limit)
			r.Count("asked", int64(res.Asked))
			r.Count("matched", int64(res.Matched))
			r.Count("suggested", int64(res.Suggested))
			return err
		},
	})
	m.Register(lib.RetryFailedJob(5 * time.Second))
	m.Register(jobs.Definition{
		ID: "plugins.sync", Name: "Sync source plugins", Group: "Sources",
		Description: "Refreshes every enabled plugin's info, health and source list.",
		Interval:    5 * time.Minute, ScheduleSource: "built in",
		Run: func(ctx context.Context, r *jobs.Run) error {
			ok, down, err := host.SyncAll(ctx)
			r.Count("ok", int64(ok))
			r.Count("down", int64(down))
			r.SetMessage(fmt.Sprintf("%d ok, %d down", ok, down))
			return err
		},
	})
	m.Register(jobs.Definition{
		ID: "network.meta", Name: "Network profiles to metadata providers", Group: "Network",
		Description: "Makes sure each metadata provider has its network profile in force (meta keeps pushed profiles; this catches a reset or a missed change).",
		Interval:    5 * time.Minute, ScheduleSource: "built in",
		Run: func(ctx context.Context, r *jobs.Run) error {
			pushed, failed, err := nw.PushMeta(ctx, ms, false)
			r.Count("pushed", int64(pushed))
			r.Count("failed", int64(failed))
			return err
		},
	})
	m.Register(jobs.Definition{
		ID: "sessions.cleanup", Name: "Remove expired sessions", Group: "Maintenance",
		Description: "Deletes browser sessions that expired.",
		Interval:    time.Hour, ScheduleSource: "built in",
		Run: func(ctx context.Context, r *jobs.Run) error {
			n, err := a.CleanExpired(ctx)
			r.Count("removed", n)
			return err
		},
	})
	m.Register(jobs.Definition{
		ID: "tasks.prune", Name: "Prune finished tasks", Group: "Maintenance",
		Description: "Deletes tasks that succeeded or were cancelled more than a week ago, the lists of library updates that ended as long ago, and the records of updates after 30 days. Failed tasks stay until retried or removed.",
		Interval:    6 * time.Hour, ScheduleSource: "built in",
		Run: func(ctx context.Context, r *jobs.Run) error {
			n, err := st.PruneFinishedTasks(ctx, ptr(time.Now().Add(-taskRetention)))
			r.Count("removed", n)
			if err != nil {
				return err
			}
			runs, items, err := up.Prune(ctx)
			r.Count("update_runs", runs)
			r.Count("update_items", items)
			return err
		},
	})
}

func ptr[T any](v T) *T { return &v }
