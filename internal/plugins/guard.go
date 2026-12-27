// SPDX-License-Identifier: GPL-3.0-or-later

package plugins

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	sourcev1 "github.com/panelarr/source-api/gen/panelarr/source/v1"
	"github.com/panelarr/source-api/sdk/client"
	"github.com/panelarr/source-api/sdk/plugin"

	"github.com/panelarr/server/internal/network"
	"github.com/panelarr/server/internal/store/db"
)

// Every call to a plugin goes through Host.use (or ask), which makes sure of
// two things. The plugin is the running instance that got its configuration:
// the call names that instance, and a plugin restarted since refuses it before
// doing anything, is set up again and gets the call once more. And a source
// with a network profile assigned has been given it by this server, in this
// run of the plugin; otherwise it is handed over first, and the source isn't
// used when that fails.
//
// A profile edited since counts as not given until the plugin has taken the
// new version. A call hands over only the profiles of the sources it can
// touch, so the first one after a restart doesn't wait for all the others. The next sync
// brings those.

// NotReadyError says why a call didn't reach a plugin that answers: it would
// have run without what it needs.
type NotReadyError struct{ Reason string }

func (e *NotReadyError) Error() string { return "plugins: " + e.Reason }

var (
	errNoProfile  = &NotReadyError{"the plugin hasn't taken this source's network profile"}
	errRestarting = &NotReadyError{"the plugin keeps restarting"}
	// errRestarted is a setup that found another instance halfway.
	errRestarted = errors.New("plugins: the plugin restarted")
)

// session is what a plugin, as reached by one client, was given.
type session struct {
	client client.Client
	// turn is held while the plugin is asked who it is or given something:
	// one at a time. It is taken before mu, never while holding it.
	turn chan struct{}

	// mu guards the fields below, for moments only.
	mu    sync.Mutex
	ready bool // instance has its configuration
	// instance is empty for a plugin that doesn't give one.
	instance string
	info     *sourcev1.PluginInfo
	profiles map[string]given // by source ID, only what was taken
	failures map[string]failure
}

// given is a profile, as of one version, that a source's plugin took.
type given struct{ profileID, hash string }

// failure is the last failed setup ("") or push (by source ID). Calls that
// were waiting for it share it instead of trying again one after another.
type failure struct {
	at  time.Time
	err error
}

func newSession(c client.Client) *session {
	return &session{client: c, turn: make(chan struct{}, 1), profiles: map[string]given{}, failures: map[string]failure{}}
}

func (s *session) lock(ctx context.Context) error {
	select {
	case s.turn <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *session) unlock() { <-s.turn }

// state is the instance that is set up and its info; ok is false when none is.
func (s *session) state() (instance string, info *sourcev1.PluginInfo, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.instance, s.info, s.ready
}

// forget drops what the instance was given: it is gone, or may have lost it.
func (s *session) forget(instance string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.instance == instance {
		s.ready = false
		s.profiles = map[string]given{}
	}
}

func (s *session) taken(sourceID string) (given, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	g, ok := s.profiles[sourceID]
	return g, ok
}

// record keeps how handing over what (a source ID, or "" for the setup) went.
func (s *session) record(what string, g given, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.failures, what)
	switch {
	case err != nil:
		delete(s.profiles, what)
		s.failures[what] = failure{time.Now(), err}
	case what != "":
		s.profiles[what] = g
	}
}

func (s *session) failedSince(what string, t time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f, ok := s.failures[what]; ok && f.at.After(t) {
		return f.err
	}
	return nil
}

// scope is which sources of a plugin a call can touch.
type scope struct {
	source *Source
	every  bool
}

var (
	// noSource is for calls about the plugin itself.
	noSource = scope{}
	// anySource is for calls after which the plugin may use any source.
	anySource = scope{every: true}
)

func only(s Source) scope { return scope{source: &s} }

// request is one call to a plugin that may run.
type request struct {
	client   client.Client
	instance string
}

// use runs f, one request to an enabled plugin, once the plugin has what sc
// needs. ctx in f names the plugin's instance.
func (h *Host) use(ctx context.Context, id string, sc scope, f func(context.Context, request) error) error {
	for again := false; ; again = true {
		s, instance, err := h.prepare(ctx, id, sc)
		if err != nil {
			return err
		}
		err = f(client.ExpectInstance(ctx, instance), request{s.client, instance})
		if !plugin.IsInstanceChanged(err) {
			return err
		}
		if again {
			return errRestarting
		}
		h.log.InfoContext(ctx, "plugin restarted, setting it up again", "plugin", id)
		s.forget(instance)
	}
}

// ask is use for a call with an answer, within timeout (0: as long as ctx
// allows). The time a setup takes doesn't count.
func ask[T any](ctx context.Context, h *Host, id string, sc scope, timeout time.Duration, f func(context.Context, client.Client) (T, error)) (T, error) {
	var out T
	err := h.use(ctx, id, sc, func(ctx context.Context, r request) error {
		if timeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, timeout)
			defer cancel()
		}
		var err error
		out, err = f(ctx, r.client)
		return err
	})
	return out, err
}

// send is ask for one of the client's request methods, such as
// client.Client.Popular.
func send[Req, Res any](ctx context.Context, h *Host, id string, sc scope, timeout time.Duration, method func(client.Client, context.Context, *Req) (*Res, error), req *Req) (*Res, error) {
	return ask(ctx, h, id, sc, timeout, func(ctx context.Context, c client.Client) (*Res, error) { return method(c, ctx, req) })
}

// enabled returns an enabled plugin and its session.
func (h *Host) enabled(ctx context.Context, id string) (Plugin, *session, error) {
	p, err := h.st.GetPlugin(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Plugin{}, nil, ErrNotFound
	}
	if err != nil {
		return Plugin{}, nil, err
	}
	if !p.Enabled {
		return Plugin{}, nil, ErrDisabled
	}
	s := h.session(id)
	if s == nil {
		return Plugin{}, nil, ErrNotFound
	}
	return h.decode(p, nil), s, nil
}

// prepare makes sure the plugin is set up and has the profiles of sc's
// sources, and returns the instance that has them.
func (h *Host) prepare(ctx context.Context, id string, sc scope) (*session, string, error) {
	p, s, err := h.enabled(ctx, id)
	if err != nil {
		return nil, "", err
	}
	began := time.Now()
	if !sc.every || h.net == nil {
		var srcs []Source
		if sc.source != nil && sc.source.Present {
			srcs = []Source{*sc.source}
		}
		instance, err := h.bring(ctx, p, s, srcs, began)
		return s, instance, err
	}
	// The plugin can list more sources than the last sync saw (a package
	// installed on its side), so it is asked which it has now.
	for range 2 {
		at, err := h.bring(ctx, p, s, nil, began)
		if err != nil {
			return nil, "", err
		}
		srcs, err := h.listedSources(ctx, p, s, at)
		if errors.Is(err, errRestarted) {
			s.forget(at)
			continue
		}
		if err != nil {
			return nil, "", err
		}
		instance, err := h.bring(ctx, p, s, srcs, began)
		if err != nil || instance == at {
			return s, instance, err
		}
	}
	return nil, "", errRestarting
}

// bring sets the plugin up, hands it the profiles it lacks for srcs and
// returns the instance that has them.
func (h *Host) bring(ctx context.Context, p Plugin, s *session, srcs []Source, began time.Time) (string, error) {
	if instance, _, ok := s.state(); ok {
		missing, err := h.withoutProfile(ctx, p, s, srcs)
		if err != nil {
			return "", err
		}
		if len(missing) == 0 {
			return instance, nil
		}
	}
	if err := s.lock(ctx); err != nil {
		return "", err
	}
	defer s.unlock()
	// Others can be waiting for the same: go on when this caller gives up.
	// Each step is bounded.
	bg := context.WithoutCancel(ctx)
	for range 2 {
		instance, err := h.handOver(bg, p, s, srcs, began)
		if !errors.Is(err, errRestarted) {
			return instance, err
		}
	}
	return "", errRestarting
}

// listedSources asks the instance which sources it has now, when any profile
// is assigned that one of them could need.
func (h *Host) listedSources(ctx context.Context, p Plugin, s *session, instance string) ([]Source, error) {
	if _, info, _ := s.state(); !AcceptsProfiles(info) {
		return nil, nil
	}
	res, err := h.net.Resolver(ctx)
	if err != nil || !res.AssignsSources() {
		return nil, err
	}
	lctx, cancel := context.WithTimeout(client.ExpectInstance(ctx, instance), callTimeout)
	defer cancel()
	list, err := s.client.ListSources(lctx, &sourcev1.ListSourcesRequest{})
	if plugin.IsInstanceChanged(err) {
		return nil, errRestarted
	}
	if err != nil {
		return nil, err
	}
	out := make([]Source, 0, len(list.GetSources()))
	for _, src := range list.GetSources() {
		row := sourceParams(p.ID, src)
		out = append(out, Source{Source: db.Source{ID: row.ID, PluginID: p.ID, SourceID: row.SourceID, PackageID: row.PackageID, Present: true}})
	}
	return out, nil
}

// handOver gives the plugin what it lacks for srcs. Callers hold the turn.
func (h *Host) handOver(ctx context.Context, p Plugin, s *session, srcs []Source, began time.Time) (string, error) {
	if _, _, ok := s.state(); !ok {
		if err := s.failedSince("", began); err != nil {
			return "", err
		}
		if _, err := h.greet(ctx, p, s, nil, false); err != nil {
			return "", err
		}
		// The other sources' profiles, and what else changed.
		h.scheduleRecheck(p.ID)
	}
	missing, err := h.withoutProfile(ctx, p, s, srcs)
	if err != nil {
		return "", err
	}
	v := h.newProfileView()
	for _, src := range missing {
		if s.failedSince(src.ID, began) != nil {
			return "", errNoProfile
		}
		if err := h.pushProfile(ctx, p.ID, s, src, v); err != nil {
			if errors.Is(err, errRestarted) {
				return "", err
			}
			return "", errNoProfile
		}
	}
	instance, _, _ := s.state()
	return instance, nil
}

// greet asks the plugin which instance it is and, when that isn't the one
// that was set up, gives it its configuration. again does that in any case,
// for a plugin that was away. info is what GetInfo just answered, nil to ask.
// Callers hold the turn.
func (h *Host) greet(ctx context.Context, p Plugin, s *session, info *sourcev1.PluginInfo, again bool) (*sourcev1.HealthResponse, error) {
	hctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	hr, err := s.client.Health(hctx)
	if err != nil && plugin.ErrorCode(err) != plugin.CodeUnimplemented {
		s.record("", given{}, err)
		return nil, err
	}
	instance, known, ok := s.state()
	if ok && instance == hr.GetInstanceId() && !again {
		if info != nil && info != known {
			s.mu.Lock()
			s.info = info
			s.mu.Unlock()
		}
		return hr, nil
	}
	if ok && instance != hr.GetInstanceId() {
		h.log.InfoContext(ctx, "plugin restarted", "plugin", p.ID)
	}
	if info == nil {
		// It may be another version than the one last synced.
		if info, err = s.client.GetInfo(hctx); err != nil {
			s.record("", given{}, err)
			return nil, err
		}
	}
	s.mu.Lock()
	s.ready, s.instance, s.info = false, hr.GetInstanceId(), info
	s.profiles = map[string]given{}
	s.mu.Unlock()
	switch err := h.pushConfig(client.ExpectInstance(ctx, hr.GetInstanceId()), p.Plugin, s.client); {
	case plugin.IsInstanceChanged(err):
		return nil, errRestarted
	case err != nil:
		h.log.WarnContext(ctx, "plugin config", "plugin", p.ID, "err", err)
	}
	s.record("", given{}, nil)
	s.mu.Lock()
	s.ready = true
	s.mu.Unlock()
	return hr, nil
}

// presentSources lists the sources a plugin lists now, turned off or not.
func (h *Host) presentSources(ctx context.Context, id string) ([]Source, error) {
	all, err := h.Sources(ctx, Viewer{Admin: true}, true)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(all, func(s Source) bool { return s.PluginID != id || !s.Present }), nil
}

// withoutProfile lists the sources that have a profile assigned which this run
// of the plugin wasn't given, or was given an older version of. Sources
// without one are never held up.
func (h *Host) withoutProfile(ctx context.Context, p Plugin, s *session, srcs []Source) ([]Source, error) {
	_, info, _ := s.state()
	if len(srcs) == 0 || h.net == nil || !AcceptsProfiles(info) {
		return nil, nil
	}
	res, err := h.net.Resolver(ctx)
	if err != nil {
		return nil, err
	}
	var out []Source
	for _, src := range srcs {
		want := res.Source(src.ID, p.ID, src.PackageID).ProfileID
		if want == "" {
			continue
		}
		if g, ok := s.taken(src.ID); ok && g.profileID == want {
			// One that can't be built counts as not taken: handing it
			// over fails, and the source isn't used.
			if _, hash, err := h.builtProfile(ctx, want, AcceptsSolver(info)); err == nil && g.hash == hash {
				continue
			}
		}
		out = append(out, src)
	}
	return out, nil
}

// builtProfiles keeps the profiles as plugins get them until one changes, so
// that a call can compare what its source's plugin took without reading the
// profile again.
type builtProfiles struct {
	mu  sync.Mutex
	gen uint64
	m   map[builtKey]builtProfile
}

type builtKey struct {
	id     string
	solver bool
}

type builtProfile struct {
	profile *sourcev1.NetworkProfile
	hash    string
}

// builtProfile returns a profile as plugins get it, and its hash. The
// profile is shared: don't change it.
func (h *Host) builtProfile(ctx context.Context, id string, withSolver bool) (*sourcev1.NetworkProfile, string, error) {
	k := builtKey{id, withSolver}
	// Read before the profile: one changed while it is built is built again.
	gen := h.profilesGen.Load()
	h.built.mu.Lock()
	if h.built.gen < gen || h.built.m == nil {
		h.built.gen, h.built.m = gen, map[builtKey]builtProfile{}
	}
	b, ok := h.built.m[k]
	h.built.mu.Unlock()
	if ok {
		return b.profile, b.hash, nil
	}
	prof, err := h.net.SourceProfile(ctx, id, withSolver)
	if err != nil {
		return nil, "", err
	}
	b = builtProfile{prof, network.Hash(prof)}
	h.built.mu.Lock()
	if h.built.gen == gen {
		h.built.m[k] = b
	}
	h.built.mu.Unlock()
	return b.profile, b.hash, nil
}

// profileView is the assignments in force, read again when they change.
type profileView struct {
	h    *Host
	read bool
	gen  uint64
	res  *network.Resolver
}

func (h *Host) newProfileView() *profileView { return &profileView{h: h} }

// of returns a source's profile in force as its plugin gets it, nil for none.
func (v *profileView) of(ctx context.Context, src Source, info *sourcev1.PluginInfo) (given, *sourcev1.NetworkProfile, error) {
	if gen := v.h.profilesGen.Load(); !v.read || gen != v.gen {
		res, err := v.h.net.Resolver(ctx)
		if err != nil {
			return given{}, nil, err
		}
		v.read, v.gen, v.res = true, gen, res
	}
	id := v.res.Source(src.ID, src.PluginID, src.PackageID).ProfileID
	if id == "" {
		return given{hash: network.UnsetHash}, nil, nil
	}
	prof, hash, err := v.h.builtProfile(ctx, id, AcceptsSolver(info))
	if err != nil {
		return given{}, nil, err
	}
	return given{id, hash}, prof, nil
}

// pushProfile hands the plugin the profile a source has now and records how it
// went. Callers hold the turn, so the last profile a plugin gets is the
// newest.
func (h *Host) pushProfile(ctx context.Context, id string, s *session, src Source, v *profileView) error {
	instance, info, _ := s.state()
	g, prof, err := v.of(ctx, src, info)
	if err != nil {
		return err
	}
	pctx, cancel := context.WithTimeout(client.ExpectInstance(ctx, instance), callTimeout)
	defer cancel()
	perr := s.client.SetNetworkProfile(pctx, src.SourceID, prof)
	if plugin.IsInstanceChanged(perr) {
		s.forget(instance)
		return errRestarted
	}
	if perr != nil {
		h.log.WarnContext(ctx, "network profile push failed", "plugin", id, "source", src.ID, "err", errorMessage(perr))
	}
	s.record(src.ID, g, perr)
	if err := h.net.RecordPush(ctx, network.KindSource, src.ID, id, g.hash, wrapPush(perr)); err != nil {
		return err
	}
	return perr
}
