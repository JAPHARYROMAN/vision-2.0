// Package resolver is the Universal Availability Resolver (spec Section 7).
//
// For a work and a region it assembles every known way to watch, from:
//
//   - L1: a Redis manifest cache (30 min, refreshed in the background when
//     close to expiry; shorter when a tier was degraded).
//   - Commercial registries: TMDB watch providers, cached in Postgres for 6 h.
//   - The VISION open-web graph: live routes the crawler has indexed.
//
// The Live JIT web probe tier arrives with the crawler in Phase 2.
//
// Results can be streamed tier by tier (Stream) for SSE, or collected (Resolve).
package resolver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/singleflight"

	"vision/internal/catalog"
	"vision/internal/tmdb"
)

// Tier names, used in LayerStatus and events.
const (
	TierCache      = "l1_cache"
	TierCommercial = "commercial"
	TierOpenWeb    = "open_web"
)

// Layer states.
const (
	StateFresh         = "fresh"          // fetched from the source just now
	StateCached        = "cached"         // served from a cache within its TTL
	StateStale         = "stale"          // refresh failed or impossible; older data served
	StateUnavailable   = "unavailable"    // no data and the source could not be reached
	StateNotApplicable = "not_applicable" // the tier does not cover this work
)

// Route is one way to watch a work.
type Route struct {
	Tier         string `json:"tier"`
	AccessType   string `json:"accessType"`
	ProviderID   int    `json:"providerId,omitempty"`
	ProviderName string `json:"providerName,omitempty"`
	LogoURL      string `json:"logoUrl,omitempty"`
	URL          string `json:"url"`
	Domain       string `json:"domain"`
	PlaybackMode string `json:"playbackMode"`
	RelationType string `json:"relationType,omitempty"`
	// EmbedURL is set only for verified INLINE_SANDBOX routes (ADR 0006);
	// everything else is "Open on host".
	EmbedURL       string `json:"embedUrl,omitempty"`
	SeekCapability string `json:"seekCapability,omitempty"`
	// Open-web routes only: the route's id, and its audio and subtitle
	// languages where known, for the route switcher (ADR 0009).
	RouteID       string   `json:"routeId,omitempty"`
	AudioLangs    []string `json:"audioLangs,omitempty"`
	SubtitleLangs []string `json:"subtitleLangs,omitempty"`
}

// LayerStatus reports what one tier contributed.
type LayerStatus struct {
	Tier      string     `json:"tier"`
	State     string     `json:"state"`
	Routes    int        `json:"routes"`
	FetchedAt *time.Time `json:"fetchedAt,omitempty"`
}

// Manifest is the resolver's answer for a work in a region.
type Manifest struct {
	WorkID      string        `json:"workId"`
	Region      string        `json:"region"`
	Routes      []Route       `json:"routes"`
	Layers      []LayerStatus `json:"layers"`
	Attribution []string      `json:"attribution,omitempty"`
	GeneratedAt time.Time     `json:"generatedAt"`
	FromCache   bool          `json:"fromCache"`
}

// Event is one step of a streamed resolution.
type Event struct {
	Type string // "work", "layer", "done"
	Data any    // catalog.Work, LayerEvent, Manifest
}

// LayerEvent is the payload of a "layer" event.
type LayerEvent struct {
	LayerStatus
	Routes []Route `json:"routeList"`
}

// Catalog is the data the resolver reads and refreshes.
type Catalog interface {
	Get(ctx context.Context, id string) (catalog.Work, error)
	LoadCommercial(ctx context.Context, workID, region string) (catalog.Commercial, bool, error)
	SaveProviders(ctx context.Context, workID string, p tmdb.Providers, fetchedAt time.Time) error
	OpenWebRoutes(ctx context.Context, workID, region string) ([]catalog.OpenRoute, error)
}

// ProviderSource fetches live watch providers. It may be nil when no TMDB
// credentials are configured; the resolver then serves whatever is cached.
type ProviderSource interface {
	WatchProviders(ctx context.Context, k tmdb.Kind, id int) (tmdb.Providers, error)
}

// Cache is the L1 manifest cache.
type Cache interface {
	Get(ctx context.Context, key string) (m Manifest, ttlLeft time.Duration, ok bool, err error)
	Set(ctx context.Context, key string, m Manifest, ttl time.Duration) error
}

// Attribution required whenever TMDB watch-provider data is shown.
const JustWatchAttribution = "Streaming availability data provided by JustWatch, via TMDB."

// Config tunes a Resolver. Zero values take the defaults in New.
type Config struct {
	L1TTL         time.Duration // spec: 15-60 min; default 30 min
	DegradedTTL   time.Duration // L1 TTL when a tier was stale/unavailable; default 5 min
	RefreshBefore time.Duration // refresh L1 in the background when this close to expiry; default 5 min
	CommercialTTL time.Duration // spec: 6 h
	FetchTimeout  time.Duration // cap on a TMDB refresh; default 8 s
}

// Resolver resolves availability manifests.
type Resolver struct {
	cat   Catalog
	src   ProviderSource
	cache Cache
	cfg   Config
	log   *slog.Logger
	now   func() time.Time

	sf      singleflight.Group
	bgDone  chan struct{} // test hook: signalled after a background refresh
	bgLimit chan struct{} // bounds concurrent background refreshes
}

// New builds a Resolver. src may be nil.
func New(cat Catalog, src ProviderSource, cache Cache, cfg Config, log *slog.Logger) *Resolver {
	if cfg.L1TTL == 0 {
		cfg.L1TTL = 30 * time.Minute
	}
	if cfg.DegradedTTL == 0 {
		cfg.DegradedTTL = 5 * time.Minute
	}
	if cfg.RefreshBefore == 0 {
		cfg.RefreshBefore = 5 * time.Minute
	}
	if cfg.CommercialTTL == 0 {
		cfg.CommercialTTL = 6 * time.Hour
	}
	if cfg.FetchTimeout == 0 {
		cfg.FetchTimeout = 8 * time.Second
	}
	if log == nil {
		log = slog.Default()
	}
	return &Resolver{
		cat: cat, src: src, cache: cache, cfg: cfg, log: log, now: time.Now,
		bgLimit: make(chan struct{}, 8),
	}
}

func cacheKey(workID, region string) string {
	return "vision:manifest:v1:" + workID + ":" + region
}

// Resolve returns the full manifest.
func (r *Resolver) Resolve(ctx context.Context, workID, region string) (Manifest, error) {
	var out Manifest
	err := r.Stream(ctx, workID, region, func(e Event) error {
		if e.Type == "done" {
			out = e.Data.(Manifest)
		}
		return nil
	})
	return out, err
}

// Stream resolves and calls emit for each step: "work" first, then one
// "layer" per tier as it completes, then "done" with the full manifest.
// An error from emit (such as a closed client connection) stops the stream.
func (r *Resolver) Stream(ctx context.Context, workID, region string, emit func(Event) error) error {
	if !catalog.ValidRegion(region) {
		return fmt.Errorf("resolver: invalid region %q", region)
	}
	work, err := r.cat.Get(ctx, workID)
	if err != nil {
		return err
	}
	if err := emit(Event{Type: "work", Data: work}); err != nil {
		return err
	}

	key := cacheKey(work.ID, region)
	if r.cache != nil {
		m, ttlLeft, ok, err := r.cache.Get(ctx, key)
		if err != nil {
			r.log.Warn("l1 cache get failed", "key", key, "err", err)
		} else if ok {
			if ttlLeft < r.cfg.RefreshBefore {
				r.refreshInBackground(work, region)
			}
			m.FromCache = true
			hit := LayerEvent{LayerStatus: LayerStatus{Tier: TierCache, State: StateCached, Routes: len(m.Routes)}, Routes: m.Routes}
			if err := emit(Event{Type: "layer", Data: hit}); err != nil {
				return err
			}
			return emit(Event{Type: "done", Data: m})
		}
	}

	m, err := r.build(ctx, work, region, emit)
	if err != nil {
		return err
	}
	r.store(ctx, key, m)
	return emit(Event{Type: "done", Data: m})
}

// build queries every tier, emitting each as it completes.
func (r *Resolver) build(ctx context.Context, work catalog.Work, region string, emit func(Event) error) (Manifest, error) {
	m := Manifest{WorkID: work.ID, Region: region, Routes: []Route{}}

	// The open-web tier is a local query, so it goes first and paints fast.
	open, err := r.openWebLayer(ctx, work, region)
	if err != nil {
		return Manifest{}, err
	}
	m.add(open)
	if err := emit(Event{Type: "layer", Data: open}); err != nil {
		return Manifest{}, err
	}

	com, err := r.commercialLayer(ctx, work, region)
	if err != nil {
		return Manifest{}, err
	}
	m.add(com)
	if len(com.Routes) > 0 {
		m.Attribution = append(m.Attribution, JustWatchAttribution)
	}
	if err := emit(Event{Type: "layer", Data: com}); err != nil {
		return Manifest{}, err
	}

	m.GeneratedAt = r.now()
	return m, nil
}

func (m *Manifest) add(l LayerEvent) {
	m.Routes = append(m.Routes, l.Routes...)
	m.Layers = append(m.Layers, l.LayerStatus)
}

// degraded reports whether any tier could not deliver current data.
func (m Manifest) degraded() bool {
	for _, l := range m.Layers {
		if l.State == StateStale || l.State == StateUnavailable {
			return true
		}
	}
	return false
}

func (r *Resolver) store(ctx context.Context, key string, m Manifest) {
	if r.cache == nil {
		return
	}
	ttl := r.cfg.L1TTL
	if m.degraded() {
		ttl = r.cfg.DegradedTTL
	}
	if err := r.cache.Set(ctx, key, m, ttl); err != nil {
		r.log.Warn("l1 cache set failed", "key", key, "err", err)
	}
}

func (r *Resolver) openWebLayer(ctx context.Context, work catalog.Work, region string) (LayerEvent, error) {
	rows, err := r.cat.OpenWebRoutes(ctx, work.ID, region)
	if err != nil {
		return LayerEvent{}, err
	}
	routes := make([]Route, 0, len(rows))
	for _, o := range rows {
		rt := Route{
			Tier: TierOpenWeb, AccessType: o.AccessType, URL: o.PageURL, Domain: o.Domain,
			PlaybackMode: o.PlaybackMode, RelationType: o.RelationType,
			RouteID: o.ID, AudioLangs: o.AudioLangs, SubtitleLangs: o.SubLangs,
		}
		if o.PlaybackMode == "INLINE_SANDBOX" && strings.HasPrefix(o.EmbedURL, "https://") {
			rt.EmbedURL, rt.SeekCapability = o.EmbedURL, o.Seek
		}
		routes = append(routes, rt)
	}
	return LayerEvent{LayerStatus: LayerStatus{Tier: TierOpenWeb, State: StateCached, Routes: len(routes)}, Routes: routes}, nil
}

func (r *Resolver) commercialLayer(ctx context.Context, work catalog.Work, region string) (LayerEvent, error) {
	kind, tmdbID, hasRef := work.TMDBRef()
	if !hasRef {
		return LayerEvent{LayerStatus: LayerStatus{Tier: TierCommercial, State: StateNotApplicable}}, nil
	}

	c, ok, err := r.cat.LoadCommercial(ctx, work.ID, region)
	if err != nil {
		return LayerEvent{}, err
	}
	state := StateCached
	if !ok || r.now().Sub(c.FetchedAt) >= r.cfg.CommercialTTL {
		switch fetchErr := r.refreshProviders(ctx, work.ID, kind, tmdbID); {
		case fetchErr == nil:
			if c, ok, err = r.cat.LoadCommercial(ctx, work.ID, region); err != nil {
				return LayerEvent{}, err
			}
			state = StateFresh
		case ok:
			r.log.Warn("provider refresh failed; serving stale data", "work", work.ID, "err", fetchErr)
			state = StateStale
		default:
			r.log.Warn("provider refresh failed; no cached data", "work", work.ID, "err", fetchErr)
			return LayerEvent{LayerStatus: LayerStatus{Tier: TierCommercial, State: StateUnavailable}}, nil
		}
	}

	link := c.Link
	if link == "" {
		link = "https://www.themoviedb.org/" + string(kind) + "/" + strconv.Itoa(tmdbID) + "/watch?locale=" + region
	}
	routes := make([]Route, 0, len(c.Offers))
	for _, o := range c.Offers {
		rt := Route{
			Tier: TierCommercial, AccessType: o.AccessType, ProviderID: o.ProviderID, ProviderName: o.ProviderName,
			URL: link, Domain: "themoviedb.org", PlaybackMode: "EXTERNAL_HANDOFF", RelationType: "FULL_WORK",
		}
		if o.LogoPath != "" {
			rt.LogoURL = tmdb.ImageBaseURL + "w92" + o.LogoPath
		}
		routes = append(routes, rt)
	}
	fetched := c.FetchedAt
	return LayerEvent{
		LayerStatus: LayerStatus{Tier: TierCommercial, State: state, Routes: len(routes), FetchedAt: &fetched},
		Routes:      routes,
	}, nil
}

// errNoSource means provider data cannot be refreshed (no credentials).
var errNoSource = errors.New("resolver: no provider source configured")

// refreshProviders fetches and saves providers for a work, collapsing
// concurrent refreshes of the same work into one TMDB call.
func (r *Resolver) refreshProviders(ctx context.Context, workID string, kind tmdb.Kind, tmdbID int) error {
	if r.src == nil {
		return errNoSource
	}
	_, err, _ := r.sf.Do("providers:"+workID, func() (any, error) {
		fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.cfg.FetchTimeout)
		defer cancel()
		p, err := r.src.WatchProviders(fctx, kind, tmdbID)
		if err != nil {
			return nil, err
		}
		return nil, r.cat.SaveProviders(fctx, workID, p, r.now())
	})
	return err
}

// refreshInBackground rebuilds an L1 entry that is about to expire, so
// popular titles never pay the full resolution cost on the request path.
func (r *Resolver) refreshInBackground(work catalog.Work, region string) {
	key := cacheKey(work.ID, region)
	select {
	case r.bgLimit <- struct{}{}:
	default:
		return // enough refreshes in flight; the entry will be rebuilt on expiry
	}
	go func() {
		defer func() {
			<-r.bgLimit
			if r.bgDone != nil {
				r.bgDone <- struct{}{}
			}
		}()
		r.sf.Do("bg:"+key, func() (any, error) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*r.cfg.FetchTimeout)
			defer cancel()
			m, err := r.build(ctx, work, region, func(Event) error { return nil })
			if err != nil {
				r.log.Warn("background refresh failed", "key", key, "err", err)
				return nil, err
			}
			r.store(ctx, key, m)
			return nil, nil
		})
	}()
}
