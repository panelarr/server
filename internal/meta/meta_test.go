// SPDX-License-Identifier: GPL-3.0-or-later

package meta_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	metav1 "github.com/panelarr/meta/gen/panelarr/meta/v1"
	metadatav1 "github.com/panelarr/meta/gen/panelarr/metadata/v1"

	"github.com/panelarr/server/internal/meta"
	"github.com/panelarr/server/internal/meta/metatest"
	"github.com/panelarr/server/internal/secret"
	"github.com/panelarr/server/internal/store/storetest"
)

func newService(t *testing.T, env meta.Conn) *meta.Service {
	t.Helper()
	st := storetest.New(t)
	box := secret.NewBox("", filepath.Join(t.TempDir(), "secret.key"))
	return meta.NewService(st, box, env, nil)
}

func TestCheckSteps(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fake := metatest.New(t)
	fake.AddKey("reader", "catalog:read")
	s := newService(t, meta.Conn{})

	c := s.Check(ctx, true)
	if c.Configured || c.Ready || !strings.Contains(c.Problem, "Connect") {
		t.Fatalf("unconfigured: %+v", c)
	}
	if _, err := s.Client(); !errors.Is(err, meta.ErrNotConfigured) {
		t.Fatalf("client: %v", err)
	}

	// Unreachable, bad key and missing admin scope are refused and not saved.
	for _, tc := range []struct {
		conn meta.Conn
		want string
	}{
		{meta.Conn{URL: "http://127.0.0.1:1", APIKey: metatest.AdminKey}, "Can't reach"},
		{meta.Conn{URL: fake.URL, APIKey: "wrong"}, "refused the API key"},
		{meta.Conn{URL: fake.URL, APIKey: "reader"}, "admin scope"},
	} {
		c, err := s.Save(ctx, tc.conn)
		if !errors.Is(err, meta.ErrCheckFailed) || !strings.Contains(c.Problem, tc.want) {
			t.Fatalf("%+v: %v %+v", tc.conn, err, c)
		}
	}
	if _, err := s.Client(); err == nil {
		t.Fatal("a failed connection was kept")
	}
	if _, err := s.Save(ctx, meta.Conn{URL: "ftp://meta", APIKey: "x"}); !errors.Is(err, meta.ErrInvalidURL) {
		t.Fatalf("bad URL: %v", err)
	}

	// Reachable with an admin key but no providers: saved, not ready.
	c, err := s.Save(ctx, meta.Conn{URL: fake.URL + "/", APIKey: metatest.AdminKey})
	if err != nil || c.Ready || !c.AdminScope || !strings.Contains(c.Problem, "no metadata provider") {
		t.Fatalf("no providers: %v %+v", err, c)
	}
	if err := s.ReadyCheck(ctx); err == nil {
		t.Fatal("ready without providers")
	}
	fake.SetProviders(map[string]int64{"books": 0})
	if c := s.Check(ctx, true); c.Ready || !strings.Contains(c.Problem, "Run a sync") {
		t.Fatalf("empty provider: %+v", c)
	}
	if id, err := s.RunSync(ctx, "books", "dump"); err != nil || id == "" || len(fake.Syncs()) != 1 {
		t.Fatalf("sync: %q %v", id, err)
	}
	fake.SetProviders(map[string]int64{"books": 42})
	if c := s.Check(ctx, true); !c.Ready || c.Problem != "" || len(c.Providers) != 1 || c.Providers[0].Records != 42 {
		t.Fatalf("ready: %+v", c)
	}

	// The cached check is reused until asked for a fresh one.
	fake.SetDown(true)
	if !s.Check(ctx, false).Ready {
		t.Fatal("cached check not reused")
	}
	if c := s.Check(ctx, true); c.Ready || c.Reachable {
		t.Fatalf("down: %+v", c)
	}
}

func TestConnectionPersistsEncrypted(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fake := metatest.New(t)
	fake.SetProviders(map[string]int64{"books": 1})
	st := storetest.New(t)
	box := secret.NewBox("", filepath.Join(t.TempDir(), "secret.key"))
	s := meta.NewService(st, box, meta.Conn{}, nil)
	if _, err := s.Save(ctx, meta.Conn{URL: fake.URL, APIKey: metatest.AdminKey}); err != nil {
		t.Fatal(err)
	}
	raw, err := st.GetSetting(ctx, "meta.connection")
	if err != nil || strings.Contains(string(raw), metatest.AdminKey) {
		t.Fatalf("stored in the clear: %s %v", raw, err)
	}

	// A restart loads it.
	s2 := meta.NewService(st, box, meta.Conn{}, nil)
	if err := s2.Load(ctx); err != nil {
		t.Fatal(err)
	}
	if !s2.Check(ctx, true).Ready {
		t.Fatal("not ready after reload")
	}
	// Changing only the URL keeps the key.
	if _, err := s2.Save(ctx, meta.Conn{URL: fake.URL}); err != nil {
		t.Fatalf("keep key: %v", err)
	}
}

func TestEnvConnection(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fake := metatest.New(t)
	fake.SetProviders(map[string]int64{"books": 1})
	s := newService(t, meta.Conn{URL: fake.URL, APIKey: metatest.AdminKey})
	if err := s.Load(ctx); err != nil {
		t.Fatal(err)
	}
	st := s.Status(ctx)
	if !st.ManagedByEnv || !st.Check.Ready {
		t.Fatalf("status %+v", st)
	}
	if _, err := s.Save(ctx, meta.Conn{URL: fake.URL, APIKey: "x"}); !errors.Is(err, meta.ErrManagedByEnv) {
		t.Fatalf("save over env: %v", err)
	}
}

func entry(id, title string, rating metadatav1.ContentRating) *metav1.Entry {
	return &metav1.Entry{
		Id: id, Title: title, ContentRating: rating, Type: metadatav1.EntryType_ENTRY_TYPE_MANGA,
		Titles: []*metadatav1.Title{{Text: title, Language: "en", IsPrimary: true}},
		Images: []*metadatav1.Image{{Kind: metadatav1.ImageKind_IMAGE_KIND_COVER, Url: "http://covers.test/" + id + ".jpg"}},
	}
}

func TestCatalogRatings(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fake := metatest.New(t)
	fake.SetProviders(map[string]int64{"books": 3})
	fake.AddEntry(entry("e1", "Gentle Story", metadatav1.ContentRating_CONTENT_RATING_SAFE))
	fake.AddEntry(entry("e2", "Spicy Story", metadatav1.ContentRating_CONTENT_RATING_EROTIC))
	fake.AddEntry(entry("e3", "Unrated Story", metadatav1.ContentRating_CONTENT_RATING_UNSPECIFIED))
	s := newService(t, meta.Conn{URL: fake.URL, APIKey: metatest.AdminKey})
	if err := s.Load(ctx); err != nil {
		t.Fatal(err)
	}
	user := meta.Viewer{Ceiling: "suggestive"}

	res, err := s.Search(ctx, meta.Query{Text: "story"}, user)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, h := range res.GetHits() {
		ids = append(ids, h.GetEntry().GetId())
	}
	if strings.Join(ids, ",") != "e1,e3" {
		t.Fatalf("hits %v", ids)
	}
	if _, err := s.GetEntry(ctx, "e2", "", user); !errors.Is(err, meta.ErrNotFound) {
		t.Fatalf("above the ceiling: %v", err)
	}
	if _, err := s.CoverURL(ctx, "e2", user); !errors.Is(err, meta.ErrNotFound) {
		t.Fatalf("cover above the ceiling: %v", err)
	}
	if u, err := s.CoverURL(ctx, "e1", user); err != nil || u != "http://covers.test/e1.jpg" {
		t.Fatalf("cover %q %v", u, err)
	}
	if _, err := s.GetEntry(ctx, "missing", "", user); !errors.Is(err, meta.ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	if e, err := s.GetEntry(ctx, "e2", "", meta.Viewer{Ceiling: "pornographic"}); err != nil || e.GetId() != "e2" {
		t.Fatalf("within the ceiling: %v", err)
	}

	// Bad filters are reported, not passed on.
	var bad *meta.BadFilterError
	if _, err := s.Browse(ctx, meta.Query{Types: []string{"scroll"}}, user); !errors.As(err, &bad) || bad.Field != "type" {
		t.Fatalf("bad type: %v", err)
	}
	if _, err := s.Browse(ctx, meta.Query{Sort: "unspecified"}, user); !errors.As(err, &bad) {
		t.Fatalf("bad sort: %v", err)
	}
	b, err := s.Browse(ctx, meta.Query{Types: []string{"manga"}, Sort: "popularity"}, user)
	if err != nil || len(b.GetEntries()) != 2 {
		t.Fatalf("browse: %v %d", err, len(b.GetEntries()))
	}
	if f := fake.LastFilter(); len(f.GetTypes()) != 1 || f.GetTypes()[0] != metadatav1.EntryType_ENTRY_TYPE_MANGA {
		t.Fatalf("filter %v", f)
	}
}

func TestNames(t *testing.T) {
	for in, want := range map[metadatav1.ContentRating]string{
		metadatav1.ContentRating_CONTENT_RATING_SAFE:         "safe",
		metadatav1.ContentRating_CONTENT_RATING_PORNOGRAPHIC: "pornographic",
		metadatav1.ContentRating_CONTENT_RATING_UNKNOWN:      "unknown",
		metadatav1.ContentRating_CONTENT_RATING_UNSPECIFIED:  "unknown",
	} {
		if got := meta.RatingName(in); got != want {
			t.Errorf("%v: %q", in, got)
		}
	}
	if meta.TypeName(metadatav1.EntryType_ENTRY_TYPE_LIGHT_NOVEL) != "light_novel" || meta.TypeName(0) != "" {
		t.Fatal("type names")
	}
	if meta.StatusName(metadatav1.EntryStatus_ENTRY_STATUS_RELEASING) != "releasing" {
		t.Fatal("status names")
	}
}

func TestErrorClassification(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fake := metatest.New(t)
	fake.SetProviders(map[string]int64{"books": 1, "comics": 1})
	s := newService(t, meta.Conn{URL: fake.URL, APIKey: metatest.AdminKey})
	if err := s.Load(ctx); err != nil {
		t.Fatal(err)
	}

	// The service answers that a provider's plugin is down: not "meta down".
	fake.SetProviderDown("books", false)
	_, err := s.RunSync(ctx, "books", "dump")
	var pu *meta.ProviderUnavailableError
	if !errors.As(err, &pu) || pu.Provider != "books" || meta.Unreachable(err) {
		t.Fatalf("implicit: %v", err)
	}
	fake.SetProviderDown("comics", true)
	if _, err := s.RunSync(ctx, "comics", "dump"); !errors.As(err, &pu) || pu.Provider != "comics" {
		t.Fatalf("explicit: %v", err)
	}

	// Other answered errors stay what they are.
	fake.FailWith(connect.CodeInternal)
	_, err = s.Search(ctx, meta.Query{Text: "x"}, meta.Viewer{Admin: true})
	if err == nil || meta.Unreachable(err) || errors.As(err, &pu) {
		t.Fatalf("internal: %v", err)
	}
	fake.FailWith(0)

	// No answer at all.
	fake.SetDown(true)
	if _, err := s.RunSync(ctx, "books", "dump"); !meta.Unreachable(err) || errors.As(err, &pu) {
		t.Fatalf("down: %v", err)
	}
	if c := s.Check(ctx, true); c.Reachable || !strings.Contains(c.Problem, "Can't reach") {
		t.Fatalf("check while down: %+v", c)
	}
}

func TestCheckNotSpoiledByACancelledCaller(t *testing.T) {
	t.Parallel()
	fake := metatest.New(t)
	fake.SetProviders(map[string]int64{"books": 1})
	s := newService(t, meta.Conn{URL: fake.URL, APIKey: metatest.AdminKey})
	if err := s.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	fake.SetDelay(150 * time.Millisecond)

	// A caller that gives up mid-check gets an uncached "didn't finish".
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	c := s.Check(ctx, true)
	cancel()
	if c.Ready || !strings.Contains(c.Problem, "didn't finish") {
		t.Fatalf("cancelled caller: %+v", c)
	}
	// The check carried on; others see its real result, never the
	// caller's cancellation.
	deadline := time.Now().Add(5 * time.Second)
	for {
		c = s.Check(context.Background(), false)
		if c.Ready {
			break
		}
		if strings.Contains(c.Problem, "context canceled") || time.Now().After(deadline) {
			t.Fatalf("cached check: %+v", c)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := s.ReadyCheck(context.Background()); err != nil {
		t.Fatalf("ready: %v", err)
	}
}

func TestRunSyncUsesTheJobsAPI(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fake := metatest.New(t)
	fake.SetProviders(map[string]int64{"books": 1})
	s := newService(t, meta.Conn{URL: fake.URL, APIKey: metatest.AdminKey})
	if err := s.Load(ctx); err != nil {
		t.Fatal(err)
	}
	if id, err := s.RunSync(ctx, "books", "dump"); err != nil || id == "" {
		t.Fatalf("jobs: %q %v", id, err)
	}
	// An older service without the jobs API gets the older call.
	fake.SetLegacy(true)
	if id, err := s.RunSync(ctx, "books", "delta"); err != nil || id == "" {
		t.Fatalf("legacy: %q %v", id, err)
	}
	if via := fake.SyncVia(); len(via) != 2 || via[0] != "jobs" || via[1] != "admin" {
		t.Fatalf("via %v", via)
	}
	if syncs := fake.Syncs(); syncs[0].GetKind() != "dump" || syncs[1].GetKind() != "delta" {
		t.Fatalf("syncs %v", syncs)
	}
	// A down provider is reported the same through the jobs API.
	fake.SetLegacy(false)
	fake.SetProviderDown("books", true)
	var pu *meta.ProviderUnavailableError
	if _, err := s.RunSync(ctx, "books", "dump"); !errors.As(err, &pu) || pu.Provider != "books" {
		t.Fatalf("down: %v", err)
	}
}

// TestLookupExternal: an ID leads to its entry, also through a merge, and a
// provider that can't be asked is told from an ID nobody has.
func TestLookupExternal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fake := metatest.New(t)
	s := newService(t, meta.Conn{})
	if _, err := s.Save(ctx, meta.Conn{URL: fake.URL, APIKey: metatest.AdminKey}); err != nil {
		t.Fatal(err)
	}
	add := func(id, anilist string, r metadatav1.ContentRating) {
		fake.AddEntry(&metav1.Entry{Id: id, Title: id, ContentRating: r, ExternalIds: []*metadatav1.ExternalId{{Provider: "anilist", Id: anilist}}})
	}
	add("a", "1", metadatav1.ContentRating_CONTENT_RATING_SAFE)
	add("old", "2", metadatav1.ContentRating_CONTENT_RATING_SAFE)
	add("x", "3", metadatav1.ContentRating_CONTENT_RATING_EROTIC)
	fake.Merge("old", "a")
	admin, user := meta.Viewer{Admin: true}, meta.Viewer{Ceiling: "safe"}
	for _, c := range []struct {
		provider, id string
		v            meta.Viewer
		want         string // "" for ErrNotFound
	}{
		{"anilist", "1", user, "a"}, {"anilist", "2", user, "a"}, {"anilist", "3", admin, "x"},
		{"anilist", "3", user, ""}, {"anilist", "4", admin, ""}, {"mal", "1", admin, ""},
	} {
		m, err := s.LookupExternal(ctx, c.provider, c.id, c.v)
		got := ""
		if m != nil {
			got = m.Entry.GetId()
		}
		if (c.want == "") != errors.Is(err, meta.ErrNotFound) || got != c.want {
			t.Errorf("%s %s: %s %v", c.provider, c.id, got, err)
		}
	}
	// A shared ID: every entry the viewer may see, and no sign of another.
	add("adult1", "5", metadatav1.ContentRating_CONTENT_RATING_EROTIC)
	add("b", "5", metadatav1.ContentRating_CONTENT_RATING_SAFE)
	add("c", "5", metadatav1.ContentRating_CONTENT_RATING_SAFE)
	add("d", "6", metadatav1.ContentRating_CONTENT_RATING_SAFE)
	add("adult2", "6", metadatav1.ContentRating_CONTENT_RATING_EROTIC)
	fake.SetMoreEntries("anilist", "1")
	fake.SetMoreEntries("anilist", "5")
	for _, c := range []struct {
		id   string
		v    meta.Viewer
		want string
		more bool
	}{
		{"5", admin, "adult1 b c", true}, {"5", user, "b c", false}, {"6", user, "d", false}, {"1", user, "a", true},
	} {
		m, err := s.LookupExternal(ctx, "anilist", c.id, c.v)
		if err != nil {
			t.Fatal(err)
		}
		got := []string{m.Entry.GetId()}
		for _, e := range m.Others {
			got = append(got, e.GetId())
		}
		if strings.Join(got, " ") != c.want || m.More != c.more {
			t.Errorf("shared %s: %q more %t, want %q %t", c.id, got, m.More, c.want, c.more)
		}
	}
	for _, explicit := range []bool{true, false} {
		fake.SetProviderDown("mal", explicit)
		var down *meta.ProviderUnavailableError
		if _, err := s.LookupExternal(ctx, "mal", "1", admin); !errors.As(err, &down) || down.Provider != "mal" {
			t.Errorf("provider down (%t): %v", explicit, err)
		}
	}
	// A provider's own failure, whatever its code, isn't the service's.
	fake.FailWith(connect.CodeResourceExhausted)
	var down *meta.ProviderUnavailableError
	if _, err := s.LookupExternal(ctx, "mal", "1", admin); !errors.As(err, &down) {
		t.Errorf("rate limit: %v", err)
	}
	// The service itself being away, or refusing the key, is.
	fake.FailWith(connect.CodePermissionDenied)
	if _, err := s.LookupExternal(ctx, "mal", "1", admin); err == nil || errors.As(err, &down) || errors.Is(err, meta.ErrNotFound) {
		t.Errorf("key refused: %v", err)
	}
	fake.FailWith(0)
	fake.SetDown(true)
	if _, err := s.LookupExternal(ctx, "mal", "1", admin); err == nil || errors.Is(err, meta.ErrNotFound) {
		t.Errorf("service down: %v", err)
	}
}
