// SPDX-License-Identifier: GPL-3.0-or-later

package plugins

import (
	"context"
	"errors"
	"fmt"
	"time"

	sourcev1 "github.com/panelarr/source-api/gen/panelarr/source/v1"
	"github.com/panelarr/source-api/sdk/client"

	"github.com/panelarr/server/internal/network"
	"github.com/panelarr/server/internal/queue"
)

// Network profiles reach plugins here: each source's profile in force
// (see network.Resolver) is pushed with SetNetworkProfile to plugins that
// declare the network profile service, without the solver unless they
// declare the solver service. Only changes are pushed (by hash); after a
// plugin restarts (its instance ID changes, it comes back from down, or
// the server starts) everything is pushed again, and a source isn't used
// before it has its profile (guard.go).

// KindNetworkPush is the task kind that pushes profiles after a change.
const KindNetworkPush = "network.push"

// pushTimeout bounds pushing one plugin's profiles.
const pushTimeout = 2 * time.Minute

// SetNetwork makes the host push network profiles from n, and queue a push
// whenever a profile or assignment changes; also runs in that push (e.g.
// to metadata providers).
func (h *Host) SetNetwork(n *network.Service, q *queue.Queue, also ...func(context.Context) error) {
	h.net = n
	h.alsoPush = also
	q.Register(KindNetworkPush, queue.Kind{Handler: h.handleNetworkPush, Concurrency: 1, MaxAttempts: 3})
	n.SetChanged(func(ctx context.Context) {
		h.profilesGen.Add(1)
		// One live task per dedupe key, queued or running: a change made
		// while a push runs must not join it (it may be past reading the
		// change). Pushes run one at a time, so of two keys at least one
		// has no running task; a change always lands in a queued push.
		for _, key := range []string{KindNetworkPush, KindNetworkPush + ".next"} {
			t, _, err := q.Enqueue(ctx, queue.NewTask{Kind: KindNetworkPush, DedupeKey: key, Priority: 10})
			if err != nil {
				h.log.WarnContext(ctx, "queue network push", "err", err)
				return
			}
			if t.State != "running" {
				return
			}
		}
	})
}

func (h *Host) handleNetworkPush(ctx context.Context, _ *queue.Task) (any, error) {
	rows, err := h.st.ListPlugins(ctx)
	if err != nil {
		return nil, err
	}
	pushed, failed := 0, 0
	// One plugin's error doesn't keep the others, or the metadata service,
	// from theirs; the task still fails and is tried again.
	var errs []error
	for _, p := range rows {
		if !p.Enabled {
			continue
		}
		n, f, err := h.PushProfiles(ctx, p.ID, false)
		if err != nil {
			errs = append(errs, fmt.Errorf("plugin %s: %w", p.ID, err))
		}
		pushed, failed = pushed+n, failed+f
	}
	for _, fn := range h.alsoPush {
		if err := fn(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return map[string]int{"pushed": pushed, "failed": failed}, nil
}

// PushProfiles pushes a plugin's sources' profiles that changed or that this
// run of the plugin wasn't given (all of them with force) and keeps the
// server's own source limits in line with them. It returns how many pushes
// went and failed; failures are retried at the next sync, and when a source
// is used.
func (h *Host) PushProfiles(ctx context.Context, id string, force bool) (pushed, failed int, err error) {
	if h.net == nil {
		return 0, 0, nil
	}
	p, s, err := h.enabled(ctx, id)
	if errors.Is(err, ErrDisabled) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, err
	}
	for range 2 {
		var n, f int
		n, f, err = h.pushProfiles(ctx, p, s, force)
		pushed, failed = pushed+n, failed+f
		if !errors.Is(err, errRestarted) {
			break
		}
	}
	if pushed+failed > 0 {
		h.log.InfoContext(ctx, "network profiles pushed", "plugin", id, "pushed", pushed, "failed", failed, "all", force)
	}
	return pushed, failed, err
}

func (h *Host) pushProfiles(ctx context.Context, p Plugin, s *session, force bool) (pushed, failed int, err error) {
	srcs, err := h.presentSources(ctx, p.ID)
	if err != nil {
		return 0, 0, err
	}
	prev, err := h.net.Pushes(ctx, network.KindSource)
	if err != nil {
		return 0, 0, err
	}
	// away is why the plugin can't be given anything now.
	var away error
	if _, _, ok := s.state(); !ok && AcceptsProfiles(p.Info) {
		if _, away = h.meet(ctx, p, s, nil); errors.Is(away, errRestarted) {
			return 0, 0, away
		}
	}
	if _, info, ok := s.state(); ok {
		p.Info = info
	}
	v := h.newProfileView()
	for _, src := range srcs {
		if err := ctx.Err(); err != nil {
			return pushed, failed, err
		}
		g, prof, err := v.of(ctx, src, p.Info)
		if err != nil {
			return pushed, failed, err
		}
		h.limitFromProfile(p, src, prof)
		if !AcceptsProfiles(p.Info) {
			continue
		}
		last, seen := prev[src.ID]
		has, ok := s.taken(src.ID)
		switch {
		case !seen && g.hash == network.UnsetHash:
			continue // never pushed, nothing to push
		case ok && has == g && !force:
			continue
		}
		if away != nil {
			if seen && last.Hash == g.hash {
				continue // it had this one: the next sync gives it again
			}
			failed++
			if err := h.net.RecordPush(ctx, network.KindSource, src.ID, p.ID, g.hash, wrapPush(away)); err != nil {
				return pushed, failed, err
			}
			continue
		}
		if err := s.lock(ctx); err != nil {
			return pushed, failed, err
		}
		err = h.pushProfile(ctx, p.ID, s, src, v)
		s.unlock()
		switch {
		case errors.Is(err, errRestarted):
			return pushed, failed, err
		case err != nil:
			failed++
		default:
			pushed++
		}
	}
	return pushed, failed, nil
}

func wrapPush(err error) error {
	if err == nil {
		return nil
	}
	return errors.New(errorMessage(err))
}

// limitFromProfile sets the server's own caps for a source, for its calls
// and for its images: the profile's rate limit and concurrency where it
// sets them (a profile's limits cover every request, images included),
// else the plugin's declared limits.
func (h *Host) limitFromProfile(p Plugin, s Source, prof *sourcev1.NetworkProfile) {
	if h.limits == nil {
		return
	}
	l, il := sourceLimit(p.Info), imageLimit(p.Info)
	if c := prof.GetConcurrency(); c > 0 {
		l.Concurrency, il.Concurrency = int(c), int(c)
	}
	if rl := prof.GetRateLimit(); rl.GetRequests() > 0 && rl.GetPeriod().AsDuration() > 0 &&
		rl.GetScope() != sourcev1.RateLimitScope_RATE_LIMIT_SCOPE_HOST {
		l.Every = rl.GetPeriod().AsDuration() / time.Duration(rl.GetRequests())
		l.Burst = max(int(rl.GetBurst()), 1)
		il.Every, il.Burst = l.Every, l.Burst
	}
	h.limits.Set("source:"+s.ID, l)
	h.limits.Set(ImageKey(s.ID), il)
}

// Applied is what a plugin says it applies to a source: "pushed" (the
// server's profile), "plugin" (its own settings) or "none" (direct), or
// "unknown" when the plugin can't say.
func (h *Host) Applied(ctx context.Context, sourceID string) (string, string, error) {
	s, err := h.Source(ctx, sourceID, Viewer{Admin: true, AnyKnown: true})
	if err != nil {
		return "", "", err
	}
	res, err := ask(ctx, h, s.PluginID, noSource, callTimeout, func(ctx context.Context, c client.Client) (*sourcev1.GetNetworkProfileResponse, error) {
		return c.GetNetworkProfile(ctx, s.SourceID)
	})
	if err != nil {
		return "unknown", "", nil //nolint:nilerr // optional for plugins, and one turned off can't say
	}
	switch res.GetOrigin() {
	case sourcev1.NetworkProfileOrigin_NETWORK_PROFILE_ORIGIN_PUSHED:
		return "pushed", res.GetProfile().GetName(), nil
	case sourcev1.NetworkProfileOrigin_NETWORK_PROFILE_ORIGIN_PLUGIN:
		return "plugin", res.GetProfile().GetName(), nil
	case sourcev1.NetworkProfileOrigin_NETWORK_PROFILE_ORIGIN_NONE:
		return "none", "", nil
	}
	return "unknown", "", nil
}
