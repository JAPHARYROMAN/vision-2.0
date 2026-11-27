package resolver

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"vision/internal/catalog"
	"vision/internal/tmdb"
)

const workID = "0b2f8a6c-1d2e-4f3a-9b8c-7d6e5f4a3b2c"

var t0 = time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)

// fakeCatalog is an in-memory Catalog.
type fakeCatalog struct {
	mu         sync.Mutex
	work       catalog.Work
	commercial map[string]catalog.Commercial // by region
	fetchedAt  time.Time
	fetched    bool
	open       []catalog.OpenRoute
	saves      int
}

func newFakeCatalog() *fakeCatalog {
	return &fakeCatalog{
		work: catalog.Work{ID: workID, Type: "MOVIE", Title: "The Matrix", ExternalIDs: map[string]any{"tmdb": float64(603)}},
	}
}

func (f *fakeCatalog) Get(_ context.Context, id string) (catalog.Work, error) {
	if id != workID {
		return catalog.Work{}, catalog.ErrNotFound
	}
	return f.work, nil
}

func (f *fakeCatalog) LoadCommercial(_ context.Context, _ string, region string) (catalog.Commercial, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.fetched {
		return catalog.Commercial{}, false, nil
	}
	c := f.commercial[region]
	c.FetchedAt = f.fetchedAt
	return c, true, nil
}

func (f *fakeCatalog) SaveProviders(_ context.Context, _ string, p tmdb.Providers, at time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.saves++
	f.fetched, f.fetchedAt = true, at
	f.commercial = map[string]catalog.Commercial{}
	for region, rp := range p {
		var offers []catalog.Offer
		for _, o := range rp.Offers {
			offers = append(offers, catalog.Offer{ProviderID: o.ProviderID, ProviderName: o.ProviderName, LogoPath: o.LogoPath, AccessType: o.AccessType})
		}
		f.commercial[region] = catalog.Commercial{Offers: offers, Link: rp.Link}
	}
	return nil
}

func (f *fakeCatalog) OpenWebRoutes(context.Context, string, string) ([]catalog.OpenRoute, error) {
	return f.open, nil
}

// fakeSource is a ProviderSource that counts calls and can fail or block.
type fakeSource struct {
	calls   atomic.Int32
	fail    bool
	release chan struct{}
}

func (s *fakeSource) WatchProviders(context.Context, tmdb.Kind, int) (tmdb.Providers, error) {
	s.calls.Add(1)
	if s.release != nil {
		<-s.release
	}
	if s.fail {
		return nil, errors.New("tmdb down")
	}
	return tmdb.Providers{
		"US": {Link: "https://www.themoviedb.org/movie/603/watch?locale=US", Offers: []tmdb.Offer{
			{ProviderID: 8, ProviderName: "Netflix", LogoPath: "/n.jpg", AccessType: "SUBSCRIPTION"},
			{ProviderID: 2, ProviderName: "Apple TV", AccessType: "RENT"},
		}},
	}, nil
}

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func newTestResolver(cat *fakeCatalog, src *fakeSource, cache *MemoryCache) (*Resolver, *time.Time) {
	now := t0
	var c Cache
	if cache != nil {
		c = cache // a nil *MemoryCache must stay a nil interface
	}
	var s ProviderSource
	if src != nil {
		s = src
	}
	r := New(cat, s, c, Config{}, quietLog())
	r.now = func() time.Time { return now }
	if cache != nil {
		cache.now = func() time.Time { return now }
	}
	return r, &now
}

func layer(m Manifest, tier string) LayerStatus {
	for _, l := range m.Layers {
		if l.Tier == tier {
			return l
		}
	}
	return LayerStatus{}
}

func TestColdResolveFetchesProvidersAndCaches(t *testing.T) {
	cat, src, cache := newFakeCatalog(), &fakeSource{}, NewMemoryCache()
	r, _ := newTestResolver(cat, src, cache)

	m, err := r.Resolve(context.Background(), workID, "US")
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Routes) != 2 || m.FromCache {
		t.Fatalf("manifest = %+v", m)
	}
	if l := layer(m, TierCommercial); l.State != StateFresh || l.Routes != 2 {
		t.Fatalf("commercial layer = %+v", l)
	}
	if m.Routes[0].URL != "https://www.themoviedb.org/movie/603/watch?locale=US" || m.Routes[0].PlaybackMode != "EXTERNAL_HANDOFF" {
		t.Fatalf("route = %+v", m.Routes[0])
	}
	if m.Routes[0].LogoURL != tmdb.ImageBaseURL+"w92/n.jpg" {
		t.Fatalf("logo = %q", m.Routes[0].LogoURL)
	}
	if len(m.Attribution) != 1 {
		t.Fatalf("JustWatch attribution missing: %v", m.Attribution)
	}

	m2, err := r.Resolve(context.Background(), workID, "US")
	if err != nil {
		t.Fatal(err)
	}
	if !m2.FromCache || len(m2.Routes) != 2 {
		t.Fatalf("second call should be an L1 hit: %+v", m2)
	}
	if n := src.calls.Load(); n != 1 {
		t.Fatalf("TMDB called %d times, want 1", n)
	}
}

func TestCommercialCacheWithinTTLSkipsTMDB(t *testing.T) {
	cat, src := newFakeCatalog(), &fakeSource{}
	cat.SaveProviders(context.Background(), workID, tmdb.Providers{"US": {Offers: []tmdb.Offer{{ProviderID: 1, ProviderName: "X", AccessType: "BUY"}}}}, t0.Add(-5*time.Hour))
	r, _ := newTestResolver(cat, src, nil) // no L1

	m, _ := r.Resolve(context.Background(), workID, "US")
	if l := layer(m, TierCommercial); l.State != StateCached || l.Routes != 1 {
		t.Fatalf("layer = %+v", l)
	}
	if src.calls.Load() != 0 {
		t.Fatal("TMDB must not be called within the 6 h TTL")
	}
}

func TestExpiredCommercialIsRefreshed(t *testing.T) {
	cat, src := newFakeCatalog(), &fakeSource{}
	cat.SaveProviders(context.Background(), workID, tmdb.Providers{}, t0.Add(-7*time.Hour))
	r, _ := newTestResolver(cat, src, nil)

	m, _ := r.Resolve(context.Background(), workID, "US")
	if l := layer(m, TierCommercial); l.State != StateFresh || l.Routes != 2 {
		t.Fatalf("layer = %+v", l)
	}
}

func TestTMDBFailureServesStaleAndShortensL1(t *testing.T) {
	cat, src, cache := newFakeCatalog(), &fakeSource{fail: true}, NewMemoryCache()
	cat.SaveProviders(context.Background(), workID, tmdb.Providers{"US": {Offers: []tmdb.Offer{{ProviderID: 1, ProviderName: "Old", AccessType: "BUY"}}}}, t0.Add(-7*time.Hour))
	r, now := newTestResolver(cat, src, cache)

	m, err := r.Resolve(context.Background(), workID, "US")
	if err != nil {
		t.Fatal(err)
	}
	if l := layer(m, TierCommercial); l.State != StateStale || l.Routes != 1 {
		t.Fatalf("layer = %+v", l)
	}
	_, ttl, ok, _ := cache.Get(context.Background(), cacheKey(workID, "US"))
	if !ok || ttl != 5*time.Minute {
		t.Fatalf("degraded manifest TTL = %v ok=%v, want 5m", ttl, ok)
	}
	*now = now.Add(6 * time.Minute)
	if _, _, ok, _ := cache.Get(context.Background(), cacheKey(workID, "US")); ok {
		t.Fatal("degraded manifest should have expired")
	}
}

func TestNoDataAndNoSourceIsUnavailableNotError(t *testing.T) {
	r, _ := newTestResolver(newFakeCatalog(), nil, nil)
	m, err := r.Resolve(context.Background(), workID, "US")
	if err != nil {
		t.Fatal(err)
	}
	if l := layer(m, TierCommercial); l.State != StateUnavailable {
		t.Fatalf("layer = %+v", l)
	}
	if len(m.Attribution) != 0 {
		t.Fatal("no attribution without provider data")
	}
}

func TestWebVideoHasNoCommercialTier(t *testing.T) {
	cat := newFakeCatalog()
	cat.work = catalog.Work{ID: workID, Type: "WEB_VIDEO", Title: "Talk", ExternalIDs: map[string]any{}}
	cat.open = []catalog.OpenRoute{{Domain: "archive.org", PageURL: "https://archive.org/details/x", AccessType: "PUBLIC_DOMAIN", PlaybackMode: "INLINE_SANDBOX", RelationType: "FULL_WORK"}}
	src := &fakeSource{}
	r, _ := newTestResolver(cat, src, nil)

	m, _ := r.Resolve(context.Background(), workID, "TZ")
	if l := layer(m, TierCommercial); l.State != StateNotApplicable {
		t.Fatalf("commercial = %+v", l)
	}
	if l := layer(m, TierOpenWeb); l.Routes != 1 || m.Routes[0].Domain != "archive.org" {
		t.Fatalf("open web = %+v routes = %+v", l, m.Routes)
	}
	if src.calls.Load() != 0 {
		t.Fatal("no TMDB call for works without a TMDB id")
	}
}

func TestRegionWithoutOffersIsEmptyButFetched(t *testing.T) {
	r, _ := newTestResolver(newFakeCatalog(), &fakeSource{}, nil)
	m, _ := r.Resolve(context.Background(), workID, "TZ")
	if l := layer(m, TierCommercial); l.State != StateFresh || l.Routes != 0 {
		t.Fatalf("layer = %+v", l)
	}
}

func TestStreamEventOrder(t *testing.T) {
	r, _ := newTestResolver(newFakeCatalog(), &fakeSource{}, NewMemoryCache())
	var types []string
	var tiers []string
	err := r.Stream(context.Background(), workID, "US", func(e Event) error {
		types = append(types, e.Type)
		if le, ok := e.Data.(LayerEvent); ok {
			tiers = append(tiers, le.Tier)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"work", "layer", "layer", "done"}
	if len(types) != len(want) {
		t.Fatalf("events = %v", types)
	}
	for i := range want {
		if types[i] != want[i] {
			t.Fatalf("events = %v, want %v", types, want)
		}
	}
	if tiers[0] != TierOpenWeb || tiers[1] != TierCommercial {
		t.Fatalf("tier order = %v; open web must paint first", tiers)
	}
}

func TestStreamStopsWhenEmitFails(t *testing.T) {
	src := &fakeSource{}
	r, _ := newTestResolver(newFakeCatalog(), src, nil)
	gone := errors.New("client gone")
	err := r.Stream(context.Background(), workID, "US", func(e Event) error {
		if e.Type == "work" {
			return gone
		}
		return nil
	})
	if !errors.Is(err, gone) {
		t.Fatalf("err = %v", err)
	}
	if src.calls.Load() != 0 {
		t.Fatal("no work should happen after the client disconnects")
	}
}

func TestInvalidInput(t *testing.T) {
	r, _ := newTestResolver(newFakeCatalog(), nil, nil)
	if _, err := r.Resolve(context.Background(), workID, "us"); err == nil {
		t.Fatal("lower-case region must be rejected")
	}
	if _, err := r.Resolve(context.Background(), "00000000-0000-0000-0000-000000000000", "US"); !errors.Is(err, catalog.ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestConcurrentColdRequestsShareOneTMDBCall(t *testing.T) {
	src := &fakeSource{release: make(chan struct{})}
	r, _ := newTestResolver(newFakeCatalog(), src, nil)

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.Resolve(context.Background(), workID, "US")
		}()
	}
	time.Sleep(100 * time.Millisecond)
	close(src.release)
	wg.Wait()
	if n := src.calls.Load(); n != 1 {
		t.Fatalf("TMDB called %d times for concurrent requests, want 1", n)
	}
}

func TestNearExpiryHitRefreshesInBackground(t *testing.T) {
	cat, src, cache := newFakeCatalog(), &fakeSource{}, NewMemoryCache()
	r, now := newTestResolver(cat, src, cache)
	r.bgDone = make(chan struct{}, 1)

	r.Resolve(context.Background(), workID, "US") // cold: fills L1 for 30 min
	*now = now.Add(27 * time.Minute)              // 3 min left, inside RefreshBefore

	m, err := r.Resolve(context.Background(), workID, "US")
	if err != nil || !m.FromCache {
		t.Fatalf("should still serve from cache: %+v %v", m, err)
	}
	select {
	case <-r.bgDone:
	case <-time.After(2 * time.Second):
		t.Fatal("background refresh did not run")
	}
	_, ttl, ok, _ := cache.Get(context.Background(), cacheKey(workID, "US"))
	if !ok || ttl != 30*time.Minute {
		t.Fatalf("L1 not refreshed: ttl=%v ok=%v", ttl, ok)
	}
}

func TestRedisCacheRoundTrip(t *testing.T) {
	url := os.Getenv("VISION_TEST_REDIS_URL")
	if url == "" {
		t.Skip("VISION_TEST_REDIS_URL not set")
	}
	ctx := context.Background()
	rc, err := NewRedisCache(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()

	key := "vision:test:" + t.Name()
	if _, _, ok, err := rc.Get(ctx, key); ok || err != nil {
		t.Fatalf("missing key: ok=%v err=%v", ok, err)
	}
	in := Manifest{WorkID: workID, Region: "US", Routes: []Route{{Tier: TierCommercial, URL: "u", ProviderName: "Netflix"}}, GeneratedAt: t0}
	if err := rc.Set(ctx, key, in, time.Minute); err != nil {
		t.Fatal(err)
	}
	out, ttl, ok, err := rc.Get(ctx, key)
	if err != nil || !ok {
		t.Fatalf("get: ok=%v err=%v", ok, err)
	}
	if out.Routes[0].ProviderName != "Netflix" || !out.GeneratedAt.Equal(t0) {
		t.Fatalf("round trip = %+v", out)
	}
	if ttl <= 50*time.Second || ttl > time.Minute {
		t.Fatalf("ttl = %v", ttl)
	}
	rc.c.Del(ctx, key)
}

func TestInvalidateWork(t *testing.T) {
	ctx := context.Background()
	mc := NewMemoryCache()
	other := "11111111-1111-4111-8111-111111111111"
	for _, k := range []string{cacheKey(workID, "US"), cacheKey(workID, "TZ"), cacheKey(other, "US")} {
		mc.Set(ctx, k, Manifest{}, time.Minute)
	}
	if err := mc.InvalidateWork(ctx, workID); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]bool{cacheKey(workID, "US"): false, cacheKey(workID, "TZ"): false, cacheKey(other, "US"): true} {
		if _, _, ok, _ := mc.Get(ctx, k); ok != want {
			t.Errorf("%s present=%v want %v", k, ok, want)
		}
	}

	url := os.Getenv("VISION_TEST_REDIS_URL")
	if url == "" {
		return
	}
	rc, err := NewRedisCache(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	rc.Set(ctx, cacheKey(workID, "US"), Manifest{}, time.Minute)
	rc.Set(ctx, cacheKey(other, "US"), Manifest{}, time.Minute)
	if err := rc.InvalidateWork(ctx, workID); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, _ := rc.Get(ctx, cacheKey(workID, "US")); ok {
		t.Fatal("redis entry survived invalidation")
	}
	if _, _, ok, _ := rc.Get(ctx, cacheKey(other, "US")); !ok {
		t.Fatal("unrelated redis entry was deleted")
	}
	rc.c.Del(ctx, cacheKey(other, "US"))
}

func TestOnlyVerifiedEmbedsAreExposed(t *testing.T) {
	cat := newFakeCatalog()
	cat.work = catalog.Work{ID: workID, Type: "WEB_VIDEO", Title: "Talk", ExternalIDs: map[string]any{}}
	cat.open = []catalog.OpenRoute{
		{Domain: "a.example", PageURL: "https://a.example/w/1", EmbedURL: "https://a.example/videos/embed/1", PlaybackMode: "INLINE_SANDBOX", Seek: "URL_PARAM", AccessType: "FREE_OPEN"},
		{Domain: "b.example", PageURL: "https://b.example/w/2", EmbedURL: "https://b.example/videos/embed/2", PlaybackMode: "EMBED_UNVERIFIED", AccessType: "FREE_OPEN"},
		{Domain: "c.example", PageURL: "https://c.example/w/3", EmbedURL: "https://c.example/e/3", PlaybackMode: "EXTERNAL_HANDOFF", AccessType: "FREE_OPEN"},
	}
	r, _ := newTestResolver(cat, nil, nil)
	m, err := r.Resolve(context.Background(), workID, "TZ")
	if err != nil {
		t.Fatal(err)
	}
	if m.Routes[0].EmbedURL != "https://a.example/videos/embed/1" || m.Routes[0].SeekCapability != "URL_PARAM" {
		t.Fatalf("verified route: %+v", m.Routes[0])
	}
	for _, rt := range m.Routes[1:] {
		if rt.EmbedURL != "" {
			t.Fatalf("unverified/refused route exposed an embed: %+v", rt)
		}
	}
}
