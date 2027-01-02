// SPDX-License-Identifier: GPL-3.0-or-later

package plugins

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/google/uuid"

	sourcev1 "github.com/panelarr/source-api/gen/panelarr/source/v1"
	"github.com/panelarr/source-api/sdk/client"
	"github.com/panelarr/source-api/sdk/plugin"

	"github.com/panelarr/server/internal/queue"
	"github.com/panelarr/server/internal/store/db"
)

// Plugins that host many sites (like an extension runtime) install
// packages that provide sources: the package capability. The host lists
// what they offer, installs, updates and uninstalls packages as tasks, and
// syncs the plugin right after each change so sources appear or go absent
// within seconds.

// ErrNoPackages is a plugin without the package capability.
var ErrNoPackages = errors.New("plugins: the plugin doesn't install packages")

// KindPackage is the task kind of installing, updating and uninstalling a
// package.
const KindPackage = "plugin.package"

// Package actions.
const (
	ActionInstall   = "install"
	ActionUpdate    = "update"
	ActionUninstall = "uninstall"
)

// packageTimeout bounds one install or update: plugins answer when done,
// which can take a couple of minutes.
const packageTimeout = 10 * time.Minute

// PackagePayload is a package task's payload.
type PackagePayload struct {
	PluginID  string `json:"plugin_id"`
	PackageID string `json:"package_id"`
	Action    string `json:"action"`
	OriginID  string `json:"origin_id,omitempty"`
}

// InstallPendingError refuses installing a package from one offer while its
// install from another, or from one left to the plugin, is queued or running.
type InstallPendingError struct{ LeftToPlugin bool }

func (e *InstallPendingError) Error() string {
	from := "from another offer"
	if e.LeftToPlugin {
		from = "from an offer the plugin picks"
	}
	return "an install of this package " + from + " is queued or running; wait for it to finish, or cancel its task, before installing from this one"
}

// PackageQuery narrows a plugin's package list.
type PackageQuery struct {
	Query, Lang, OriginID      string
	InstalledOnly, UpdatesOnly bool
}

// HasPackages reports whether a plugin declares the package capability.
func HasPackages(info *sourcev1.PluginInfo) bool {
	return slices.Contains(info.GetCapabilities(), sourcev1.PluginCapability_PLUGIN_CAPABILITY_PACKAGES)
}

// withPackages checks that a plugin is enabled and has the package
// capability.
func (h *Host) withPackages(ctx context.Context, id string) error {
	p, err := h.Get(ctx, id)
	if err != nil {
		return err
	}
	if !p.Enabled {
		return ErrDisabled
	}
	if !HasPackages(p.Info) {
		return ErrNoPackages
	}
	return nil
}

// Packages lists what a plugin offers and has installed, all pages.
func (h *Host) Packages(ctx context.Context, id string, q PackageQuery) ([]*sourcev1.Package, error) {
	if err := h.withPackages(ctx, id); err != nil {
		return nil, err
	}
	req := &sourcev1.ListPackagesRequest{
		Query: q.Query, Lang: q.Lang, OriginId: q.OriginID, InstalledOnly: q.InstalledOnly, UpdatesOnly: q.UpdatesOnly,
	}
	var out []*sourcev1.Package
	for range 1000 {
		res, err := send(ctx, h, id, noSource, callTimeout, client.Client.ListPackages, req)
		if err != nil {
			return nil, err
		}
		out = append(out, res.GetPackages()...)
		if res.GetNextPageToken() == "" || res.GetNextPageToken() == req.PageToken {
			return out, nil
		}
		req.PageToken = res.GetNextPageToken()
	}
	return out, nil
}

// Package returns one of a plugin's packages.
func (h *Host) Package(ctx context.Context, id, pkg string) (*sourcev1.Package, error) {
	if err := h.withPackages(ctx, id); err != nil {
		return nil, err
	}
	res, err := send(ctx, h, id, noSource, callTimeout, client.Client.GetPackage, &sourcev1.GetPackageRequest{PackageId: pkg})
	if err != nil {
		return nil, err
	}
	return res.GetPackage(), nil
}

// SetPackageLanguages sets which of a package's languages its sources are
// offered in (empty: every language the plugin allows), then syncs the
// plugin so its sources follow.
func (h *Host) SetPackageLanguages(ctx context.Context, id, pkg string, langs []string) (*sourcev1.Package, error) {
	if err := h.withPackages(ctx, id); err != nil {
		return nil, err
	}
	res, err := send(ctx, h, id, noSource, callTimeout, client.Client.SetPackageSettings, &sourcev1.SetPackageSettingsRequest{
		PackageId: pkg, Settings: &sourcev1.PackageSettings{EnabledLangs: langs},
	})
	if err != nil {
		return nil, err
	}
	h.log.InfoContext(ctx, "package languages changed", "component", "audit", "plugin", id, "package", pkg, "langs", langs)
	h.packageChanged(ctx, id, pkg)
	return res.GetPackage(), nil
}

// packageChanged syncs a plugin now and a little later, after one of its
// packages changed, and lets the work that rests at the package's sources go
// on: changing the package is how an admin repairs one.
func (h *Host) packageChanged(ctx context.Context, id, pkg string) {
	if _, err := h.Sync(ctx, id); err != nil {
		h.log.WarnContext(ctx, "sync after a package change", "plugin", id, "err", err)
	}
	h.scheduleFollowUp(id)
	rows, err := h.st.ListSources(ctx)
	if err != nil {
		h.log.WarnContext(ctx, "sources of a changed package", "plugin", id, "package", pkg, "err", err)
		return
	}
	for _, r := range rows {
		if r.Source.PluginID == id && r.Source.PackageID == pkg {
			h.endRests(r.Source.ID)
		}
	}
}

// endRests lets the work that rests at a source be tried afresh.
func (h *Host) endRests(sourceID string) {
	if h.queue != nil {
		h.queue.EndRests("source:" + sourceID)
	}
}

// RegisterPackageTasks lets q run package tasks, one at a time.
func (h *Host) RegisterPackageTasks(q *queue.Queue) {
	h.queue = q
	q.Register(KindPackage, queue.Kind{Handler: h.handlePackage, Concurrency: 1, MaxAttempts: 3})
}

// QueuePackage queues installing, updating or uninstalling a package. The
// same action on the same package is queued once, and an install that names
// another offer than the queued one is refused (InstallPendingError). A plugin without the
// capability or turned off, or a package it doesn't know, is refused up
// front.
func (h *Host) QueuePackage(ctx context.Context, by uuid.UUID, p PackagePayload) (db.Task, error) {
	if h.queue == nil {
		return db.Task{}, errors.New("plugins: package tasks aren't registered")
	}
	// An unknown package is refused now rather than as a failed task.
	if _, err := h.Package(ctx, p.PluginID, p.PackageID); err != nil {
		return db.Task{}, err
	}
	var live PackagePayload
	t, err := h.queue.EnqueueSame(ctx, queue.NewTask{
		Kind: KindPackage, Payload: p, CreatedBy: by, Priority: 10,
		DedupeKey: "package:" + p.PluginID + ":" + p.PackageID + ":" + p.Action,
	}, func(t *queue.Task) bool {
		live = PackagePayload{}
		// Naming no offer leaves the choice open, so any queued one will do.
		return t.Decode(&live) == nil && (p.OriginID == "" || live.OriginID == p.OriginID)
	})
	if errors.Is(err, queue.ErrDiffers) {
		return db.Task{}, &InstallPendingError{LeftToPlugin: live.OriginID == ""}
	}
	return t, err
}

// PendingPackageTasks maps a plugin's packages to their queued or running
// task.
func (h *Host) PendingPackageTasks(ctx context.Context, id string) (map[string]uuid.UUID, error) {
	rows, err := h.st.ActiveTasksOf(ctx, db.ActiveTasksOfParams{Kind: KindPackage, Field: "plugin_id", Value: id})
	if err != nil {
		return nil, err
	}
	out := map[string]uuid.UUID{}
	for _, r := range rows {
		t := queue.Task{Task: r}
		var p PackagePayload
		if t.Decode(&p) == nil && p.PackageID != "" {
			if _, ok := out[p.PackageID]; !ok {
				out[p.PackageID] = r.ID
			}
		}
	}
	return out, nil
}

func (h *Host) handlePackage(ctx context.Context, t *queue.Task) (any, error) {
	var p PackagePayload
	if err := t.Decode(&p); err != nil {
		return nil, queue.Permanent(err)
	}
	if err := h.withPackages(ctx, p.PluginID); err != nil {
		return nil, queue.Permanent(err)
	}
	if t.DedupeKey == "" {
		// The plugin had answered; the server stopped before recording the end.
		h.packageChanged(ctx, p.PluginID, p.PackageID)
		return nil, nil
	}
	t.SetProgress(queue.Progress{Phase: p.Action})
	var (
		pkg *sourcev1.Package
		err error
	)
	switch p.Action {
	case ActionInstall:
		var res *sourcev1.InstallPackageResponse
		if res, err = send(ctx, h, p.PluginID, noSource, packageTimeout, client.Client.InstallPackage, &sourcev1.InstallPackageRequest{PackageId: p.PackageID, OriginId: p.OriginID}); err == nil {
			pkg = res.GetPackage()
		}
	case ActionUpdate:
		var res *sourcev1.UpdatePackageResponse
		if res, err = send(ctx, h, p.PluginID, noSource, packageTimeout, client.Client.UpdatePackage, &sourcev1.UpdatePackageRequest{PackageId: p.PackageID}); err == nil {
			pkg = res.GetPackage()
		}
	case ActionUninstall:
		_, err = send(ctx, h, p.PluginID, noSource, packageTimeout, client.Client.UninstallPackage, &sourcev1.UninstallPackageRequest{PackageId: p.PackageID})
	default:
		return nil, queue.Permanent(fmt.Errorf("unknown package action %q", p.Action))
	}
	if err != nil {
		// The task's error keeps the plugin's reason (e.g.
		// STORE_FETCH_FAILED: …) for clients to tell failures apart.
		// An unknown package, a bad signature or a broken store fails at
		// once; a store that couldn't be reached is tried again.
		msg := errorMessage(err)
		var pe *plugin.Error
		if errors.As(err, &pe) && pe.Reason != "" {
			msg = string(pe.Reason) + ": " + msg
		}
		return nil, TaskError(&reportedError{msg: msg, err: err}, plugin.CodeInvalidArgument)
	}
	h.log.InfoContext(ctx, "package changed", "component", "audit", "action", p.Action, "plugin", p.PluginID, "package", p.PackageID,
		"version", pkg.GetInstalledVersion())
	// The change is made. Free the key before the sync below shows it: whoever
	// sees it and asks again gets a new task, not this one.
	if err := h.queue.ReleaseKey(ctx, h.st.Queries, t.ID); err != nil {
		h.log.WarnContext(ctx, "free a package task's key", "task", t.ID, "err", err)
	}
	h.packageChanged(ctx, p.PluginID, p.PackageID)
	out := map[string]string{"plugin_id": p.PluginID, "package_id": p.PackageID, "action": p.Action}
	if v := pkg.GetInstalledVersion(); v != "" {
		out["version"] = v
	}
	return out, nil
}

// installedPackages is what a plugin's installed packages say about its
// sources: their package names, and which sources they provide in a
// language turned off. ok is false when the plugin has no packages or
// didn't answer.
type installedPackages struct {
	ok          bool
	names       map[string]string
	languageOff []string
}

func (h *Host) installedPackages(ctx context.Context, c client.Client, info *sourcev1.PluginInfo) installedPackages {
	out := installedPackages{names: map[string]string{}, languageOff: []string{}}
	if !HasPackages(info) {
		return out
	}
	res, err := c.ListPackages(ctx, &sourcev1.ListPackagesRequest{InstalledOnly: true})
	if err != nil {
		h.log.DebugContext(ctx, "list installed packages", "err", err)
		return out
	}
	out.ok = true
	for _, p := range res.GetPackages() {
		out.names[p.GetId()] = p.GetName()
		for _, src := range p.GetSources() {
			if !src.GetAvailable() {
				out.languageOff = append(out.languageOff, src.GetId())
			}
		}
	}
	return out
}

// PackageIcon fetches a package's own icon. ErrNotFound when it has none.
func (h *Host) PackageIcon(ctx context.Context, id, pkg string) (string, io.Reader, error) {
	profile, err := h.profileOf(ctx, id, pkg, "")
	if err != nil {
		return "", nil, err
	}
	return h.packageIcon(ctx, id, pkg, profile)
}

func (h *Host) packageIcon(ctx context.Context, id, pkg, profile string) (string, io.Reader, error) {
	p, err := h.Package(ctx, id, pkg)
	if err != nil {
		var pe *plugin.Error
		if errors.As(err, &pe) && pe.Code == plugin.CodeNotFound {
			return "", nil, ErrNotFound
		}
		return "", nil, err
	}
	if p.GetIconUrl() == "" {
		return "", nil, ErrNotFound
	}
	return h.icon(ctx, id, p.GetIconUrl(), noSource, profile)
}

// MaxIconBytes caps an icon (of a package or a source).
const MaxIconBytes = 2 << 20

// AcceptsProfiles reports whether a plugin declares the network profile
// service: only those receive network profiles.
func AcceptsProfiles(info *sourcev1.PluginInfo) bool {
	return slices.Contains(info.GetCommonServices(), sourcev1.CommonService_COMMON_SERVICE_NETWORK_PROFILE)
}

// AcceptsSolver reports whether a plugin declares the solver service: only
// those receive a profile's solver.
func AcceptsSolver(info *sourcev1.PluginInfo) bool {
	return slices.Contains(info.GetCommonServices(), sourcev1.CommonService_COMMON_SERVICE_SOLVER)
}

// ErrNoHealthChecks is a plugin without the health checks capability.
var ErrNoHealthChecks = errors.New("plugins: the plugin doesn't run source health checks")

// HasHealthChecks reports whether a plugin runs scheduled source health
// checks that can be turned off per source.
func HasHealthChecks(info *sourcev1.PluginInfo) bool {
	return slices.Contains(info.GetCapabilities(), sourcev1.PluginCapability_PLUGIN_CAPABILITY_HEALTH_CHECKS)
}

// Origins lists where a plugin's packages come from (e.g. stores), with
// their state.
func (h *Host) Origins(ctx context.Context, id string) ([]*sourcev1.Origin, error) {
	if err := h.withPackages(ctx, id); err != nil {
		return nil, err
	}
	res, err := send(ctx, h, id, noSource, callTimeout, client.Client.ListOrigins, &sourcev1.ListOriginsRequest{})
	if err != nil {
		return nil, err
	}
	return res.GetOrigins(), nil
}

// RefreshOrigin fetches an origin's package list again now.
func (h *Host) RefreshOrigin(ctx context.Context, id, origin string) (*sourcev1.Origin, error) {
	if err := h.withPackages(ctx, id); err != nil {
		return nil, err
	}
	res, err := send(ctx, h, id, noSource, packageTimeout, client.Client.RefreshOrigin, &sourcev1.RefreshOriginRequest{OriginId: origin})
	if err != nil {
		return nil, err
	}
	h.log.InfoContext(ctx, "package origin refreshed", "component", "audit", "plugin", id, "origin", origin)
	return res.GetOrigin(), nil
}

// ReloadPackage loads an installed package again (retrying a failed load,
// or applying settings that need it), then syncs the plugin.
func (h *Host) ReloadPackage(ctx context.Context, id, pkg string) (*sourcev1.Package, error) {
	if err := h.withPackages(ctx, id); err != nil {
		return nil, err
	}
	res, err := send(ctx, h, id, noSource, packageTimeout, client.Client.ReloadPackage, &sourcev1.ReloadPackageRequest{PackageId: pkg})
	if err != nil {
		return nil, err
	}
	h.log.InfoContext(ctx, "package reloaded", "component", "audit", "plugin", id, "package", pkg)
	h.packageChanged(ctx, id, pkg)
	return res.GetPackage(), nil
}

// SetHealthCheck turns a source's scheduled health checks on or off, then
// syncs its plugin so the source shows it.
func (h *Host) SetHealthCheck(ctx context.Context, sourceID string, enabled bool) (Source, error) {
	s, err := h.Source(ctx, sourceID, Viewer{Admin: true, Testing: true})
	if err != nil {
		return Source{}, err
	}
	p, err := h.Get(ctx, s.PluginID)
	if err != nil {
		return Source{}, err
	}
	if !HasHealthChecks(p.Info) {
		return Source{}, ErrNoHealthChecks
	}
	sc := noSource
	if enabled {
		sc = only(s) // it may check the source at once
	}
	if _, err := send(ctx, h, s.PluginID, sc, callTimeout, client.Client.SetSourceHealthCheck, &sourcev1.SetSourceHealthCheckRequest{SourceId: s.SourceID, Enabled: enabled}); err != nil {
		return Source{}, err
	}
	h.log.InfoContext(ctx, "source health checks changed", "component", "audit", "source", sourceID, "enabled", enabled)
	if _, err := h.Sync(ctx, s.PluginID); err != nil {
		return Source{}, err
	}
	return h.Source(ctx, sourceID, Viewer{Admin: true, AnyKnown: true})
}
