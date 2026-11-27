// Package crawler runs VISION's Tier 1 surface-web crawler (spec Sections 4-6)
// and the route liveness verifier (BUILD-PLAN A3).
//
// Every outbound request, whatever produced it, passes one admission path:
//
//  1. the clearnet gate (scheme, port, darknet, then IP pinning in the dialer),
//  2. the Domain Rejection Registry (opt-outs cover subdomains),
//  3. robots.txt for VISIONBot,
//  4. per-domain politeness (one request in flight, Crawl-delay or 1 s).
package crawler

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"vision/internal/domainpolicy"
	"vision/internal/extract"
	"vision/internal/fetch"
	"vision/internal/frontier"
	"vision/internal/ingest"
	"vision/internal/moments"
	"vision/internal/netgate"
	"vision/internal/politeness"
	"vision/internal/robots"
	"vision/internal/sitemap"
	"vision/internal/sources"
)

// Config tunes a Crawler. Zero values take the defaults below.
type Config struct {
	Workers         int           // concurrent fetches; default 8
	Lease           time.Duration // frontier lease; default 10 min
	PerDomainClaim  int           // max items per domain per batch; default 1
	MinDelay        time.Duration // politeness floor between requests to a domain; default 1 s
	PageMaxBytes    int64         // default 5 MiB
	SitemapMaxBytes int64         // default 50 MiB
	Idle            time.Duration // wait when the frontier has nothing due; default 5 s
	VerifyEvery     time.Duration // liveness re-check interval; default 3 days
	PeerTubeIndex   string        // default sources.PeerTubeIndexURL
	ArchiveBase     string        // default sources.ArchiveBase
}

// Crawler holds the crawl dependencies.
type Crawler struct {
	Gate     *netgate.Gate
	Client   *http.Client // must be netgate.NewHTTPClient(Gate, ...)
	Robots   *robots.Checker
	Policies *domainpolicy.Store
	Frontier *frontier.Store
	Ingest   *ingest.Store
	Moments  *moments.Store // caption cues and windows (Phase 4)
	Limiter  *politeness.Limiter
	// Invalidate drops cached manifests for works whose routes were removed; optional.
	Invalidate func(ctx context.Context, workIDs []string)
	Log        *slog.Logger
	Stats      *Stats
	Cfg        Config
}

func (c *Crawler) cfg() Config {
	cfg := c.Cfg
	if cfg.Workers <= 0 {
		cfg.Workers = 8
	}
	if cfg.Lease <= 0 {
		cfg.Lease = 10 * time.Minute
	}
	if cfg.PerDomainClaim <= 0 {
		cfg.PerDomainClaim = 1
	}
	if cfg.MinDelay < 0 {
		cfg.MinDelay = 0
	} else if cfg.MinDelay == 0 {
		cfg.MinDelay = time.Second
	}
	if cfg.PageMaxBytes <= 0 {
		cfg.PageMaxBytes = 5 << 20
	}
	if cfg.SitemapMaxBytes <= 0 {
		cfg.SitemapMaxBytes = sitemap.MaxBytes
	}
	if cfg.Idle <= 0 {
		cfg.Idle = 5 * time.Second
	}
	if cfg.VerifyEvery <= 0 {
		cfg.VerifyEvery = 3 * 24 * time.Hour
	}
	if cfg.PeerTubeIndex == "" {
		cfg.PeerTubeIndex = sources.PeerTubeIndexURL
	}
	if cfg.ArchiveBase == "" {
		cfg.ArchiveBase = sources.ArchiveBase
	}
	return cfg
}

// ---------- stats ----------

// Stats counts crawl events. Gate rejections are expected and healthy: they
// are requests the gate refused before any connection was made.
type Stats struct {
	mu sync.Mutex
	m  map[string]*atomic.Int64
}

// NewStats returns empty counters.
func NewStats() *Stats { return &Stats{m: map[string]*atomic.Int64{}} }

// Inc adds one to a counter.
func (s *Stats) Inc(name string) { s.Add(name, 1) }

// Add adds n to a counter.
func (s *Stats) Add(name string, n int64) {
	if s == nil || n == 0 {
		return
	}
	s.mu.Lock()
	c, ok := s.m[name]
	if !ok {
		c = &atomic.Int64{}
		s.m[name] = c
	}
	s.mu.Unlock()
	c.Add(n)
}

// Snapshot returns current values.
func (s *Stats) Snapshot() map[string]int64 {
	out := map[string]int64{}
	if s == nil {
		return out
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, v := range s.m {
		out[k] = v.Load()
	}
	return out
}

// String renders counters sorted by name.
func (s *Stats) String() string {
	snap := s.Snapshot()
	keys := make([]string, 0, len(snap))
	for k := range snap {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d", k, snap[k]))
	}
	return strings.Join(parts, " ")
}

// ---------- admission ----------

// errNotAdmitted wraps the reason a URL may not be fetched.
type errNotAdmitted struct{ reason string }

func (e *errNotAdmitted) Error() string { return "not admitted: " + e.reason }

func notAdmitted(err error) (string, bool) {
	var na *errNotAdmitted
	if errors.As(err, &na) {
		return na.reason, true
	}
	return "", false
}

// admit runs gates 1-3 and returns the politeness delay for the domain.
func (c *Crawler) admit(ctx context.Context, rawURL string) (*url.URL, time.Duration, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, 0, &errNotAdmitted{"bad_url"}
	}
	if err := c.Gate.CheckURL(u); err != nil {
		var be *netgate.BlockedError
		if errors.As(err, &be) {
			c.Stats.Inc("blocked_gate_" + string(be.Reason))
		}
		return nil, 0, &errNotAdmitted{"gate"}
	}
	if err := c.Policies.CheckAllowed(ctx, u.Hostname()); err != nil {
		if errors.Is(err, domainpolicy.ErrRejected) {
			c.Stats.Inc("blocked_opted_out")
			return nil, 0, &errNotAdmitted{"opted_out"}
		}
		return nil, 0, err
	}
	pol, err := c.Robots.Policy(ctx, u)
	if err != nil {
		return nil, 0, err
	}
	if !pol.Allowed(u) {
		c.Stats.Inc("blocked_robots")
		return nil, 0, &errNotAdmitted{"robots"}
	}
	delay := c.cfg().MinDelay
	if d, ok := pol.CrawlDelay(); ok && d > delay {
		delay = d
	}
	return u, delay, nil
}

// get admits and fetches a URL under the domain's politeness slot.
func (c *Crawler) get(ctx context.Context, rawURL string, req fetch.Request) (fetch.Response, error) {
	u, delay, err := c.admit(ctx, rawURL)
	if err != nil {
		return fetch.Response{}, err
	}
	release, err := c.Limiter.Acquire(ctx, u.Hostname(), delay)
	if err != nil {
		return fetch.Response{}, err
	}
	defer release()
	req.URL = u.String()
	resp, err := fetch.Do(ctx, c.Client, req)
	switch {
	case errors.Is(err, fetch.ErrMedia):
		c.Stats.Inc("refused_media")
	case errors.Is(err, netgate.ErrBlocked):
		c.Stats.Inc("blocked_gate_dial")
	case err == nil && resp.NotModified:
		c.Stats.Inc("not_modified")
	case err == nil:
		c.Stats.Inc("fetched")
	}
	return resp, err
}

// call admits an API URL and runs fn under the domain's politeness slot.
func (c *Crawler) call(ctx context.Context, rawURL string, fn func(context.Context) error) error {
	u, delay, err := c.admit(ctx, rawURL)
	if err != nil {
		return err
	}
	release, err := c.Limiter.Acquire(ctx, u.Hostname(), delay)
	if err != nil {
		return err
	}
	defer release()
	c.Stats.Inc("api_calls")
	return fn(ctx)
}

// ---------- the crawl loop ----------

// Run claims and processes frontier items until ctx ends.
func (c *Crawler) Run(ctx context.Context) error {
	cfg := c.cfg()
	for ctx.Err() == nil {
		n, err := c.RunBatch(ctx)
		if err != nil {
			c.Log.Error("batch failed", "err", err)
		}
		if n == 0 || err != nil {
			select {
			case <-ctx.Done():
			case <-time.After(cfg.Idle):
			}
		}
	}
	return nil
}

// RunBatch claims one batch and processes it. It returns the batch size.
func (c *Crawler) RunBatch(ctx context.Context) (int, error) {
	cfg := c.cfg()
	items, err := c.Frontier.Claim(ctx, cfg.Workers*2, cfg.PerDomainClaim, cfg.Lease)
	if err != nil || len(items) == 0 {
		return 0, err
	}
	sem := make(chan struct{}, cfg.Workers)
	var wg sync.WaitGroup
	for _, it := range items {
		wg.Add(1)
		sem <- struct{}{}
		go func(it frontier.Item) {
			defer func() { <-sem; wg.Done() }()
			c.process(ctx, it)
		}(it)
	}
	wg.Wait()
	return len(items), nil
}

// process handles one item and always settles it in the frontier.
func (c *Crawler) process(parent context.Context, it frontier.Item) {
	ctx, cancel := context.WithTimeout(parent, 2*time.Minute)
	defer cancel()

	var res frontier.Result
	var err error
	switch it.Kind {
	case frontier.KindSitemap:
		res, err = c.doSitemap(ctx, it)
	case frontier.KindPage:
		res, err = c.doPage(ctx, it)
	case frontier.KindPeerTube:
		res, err = c.doPeerTube(ctx, it)
	case frontier.KindArchive:
		res, err = c.doArchive(ctx, it)
	default:
		err = fmt.Errorf("unknown kind %s", it.Kind)
	}

	settle := context.WithoutCancel(ctx)
	if err != nil && parent.Err() != nil {
		// Stopped mid-visit by shutdown: not the site's fault. Hand the item
		// back untouched instead of counting a failure and backing off.
		c.Stats.Inc("interrupted")
		_ = c.Frontier.Release(settle, it.URL)
		return
	}
	if reason, ok := notAdmitted(err); ok {
		// Refused URLs leave the frontier; robots or opt-out also de-index the page.
		if it.Kind == frontier.KindPage && (reason == "robots" || reason == "opted_out") {
			c.removePage(settle, it.URL)
		}
		_ = c.Frontier.Remove(settle, it.URL)
		return
	}
	if errors.Is(err, errGone) || errors.Is(err, fetch.ErrMedia) {
		_ = c.Frontier.Remove(settle, it.URL)
		return
	}
	if err != nil {
		c.Stats.Inc("errors_" + strings.ToLower(it.Kind))
		c.Log.Debug("visit failed", "url", it.URL, "kind", it.Kind, "err", err)
		if ferr := c.Frontier.Fail(settle, it, res.Status); ferr != nil {
			c.Log.Error("frontier fail", "url", it.URL, "err", ferr)
		}
		return
	}
	if cerr := c.Frontier.Complete(settle, it, res); cerr != nil {
		c.Log.Error("frontier complete", "url", it.URL, "err", cerr)
	}
}

// errGone means the URL no longer exists (404/410) or is not crawlable content.
var errGone = errors.New("gone")

// HTTPStatusError is a non-2xx answer other than 404/410.
type HTTPStatusError struct{ Status int }

func (e *HTTPStatusError) Error() string { return fmt.Sprintf("status %d", e.Status) }

// Refused reports whether the host denied access (401, 403).
func (e *HTTPStatusError) Refused() bool {
	return e.Status == http.StatusUnauthorized || e.Status == http.StatusForbidden
}

// statusErr turns a non-2xx response into the right outcome.
func statusErr(resp fetch.Response) error {
	switch {
	case resp.Status == http.StatusNotFound || resp.Status == http.StatusGone:
		return errGone
	case resp.Status < 200 || resp.Status >= 300:
		return &HTTPStatusError{Status: resp.Status}
	}
	return nil
}

func hash(b []byte) []byte {
	h := sha256.Sum256(b)
	return h[:]
}

// ---------- sitemaps ----------

func (c *Crawler) doSitemap(ctx context.Context, it frontier.Item) (frontier.Result, error) {
	resp, err := c.get(ctx, it.URL, fetch.Request{
		ETag: it.ETag, LastModified: it.LastModified, MaxBytes: c.cfg().SitemapMaxBytes,
		Accept: "application/xml,text/xml;q=0.9,*/*;q=0.5",
	})
	if err != nil {
		return frontier.Result{Status: resp.Status}, err
	}
	res := frontier.Result{Status: resp.Status, ETag: resp.ETag, LastModified: resp.LastModified}
	if resp.NotModified {
		return res, nil
	}
	if err := statusErr(resp); err != nil {
		return res, err
	}
	body, err := sitemap.Decompress(resp.Body)
	if err != nil {
		return res, errGone
	}
	res.ContentHash = hash(body)
	if it.ContentHash != nil && string(res.ContentHash) == string(it.ContentHash) {
		return res, nil // unchanged; skip re-ingesting
	}
	sm, err := sitemap.Parse(body)
	if err != nil {
		return res, errGone
	}
	base, _ := url.Parse(resp.FinalURL)

	if sm.IsIndex {
		var children []frontier.New
		for _, loc := range sm.Sitemaps {
			if sameSite(base, loc) {
				children = append(children, frontier.New{URL: loc, Kind: frontier.KindSitemap, Priority: it.Priority, DiscoveredFrom: it.URL})
			}
		}
		n, err := c.Frontier.Enqueue(ctx, children)
		c.Stats.Add("enqueued_sitemaps", int64(n))
		return res, err
	}

	var pages []frontier.New
	for _, u := range sm.URLs {
		// The sitemaps protocol only lets a sitemap list URLs on its own site.
		if !sameSite(base, u.Loc) {
			continue
		}
		if len(u.Videos) == 0 {
			pages = append(pages, frontier.New{URL: u.Loc, Kind: frontier.KindPage, Priority: 6, DiscoveredFrom: it.URL})
			continue
		}
		cand := fromSitemapVideo(u)
		if err := c.ingestChecked(ctx, cand); err != nil {
			return res, err
		}
	}
	n, err := c.Frontier.Enqueue(ctx, pages)
	c.Stats.Add("enqueued_pages", int64(n))
	return res, err
}

func fromSitemapVideo(u sitemap.URL) ingest.Candidate {
	v := u.Videos[0]
	c := ingest.Candidate{
		PageURL:        u.Loc,
		Title:          v.Title,
		Description:    v.Description,
		DurationSec:    v.DurationSec,
		UploadDate:     v.PublicationDate,
		ThumbnailURL:   httpsOnly(v.ThumbnailLoc),
		EmbedURL:       httpsOnly(v.PlayerLoc),
		Via:            ingest.ViaVideoSitemap,
		FamilyFriendly: v.FamilyFriendly,
		Trailer:        strings.Contains(strings.ToLower(v.Title), "trailer"),
	}
	if r := v.Restriction; r != nil && r.Allow && len(r.Countries) > 0 {
		c.Regions = r.Countries // deny-lists cannot be expressed yet; those stay GLOBAL
	}
	return c
}

// ingestChecked applies the opt-out registry and robots.txt to a candidate
// page that VISION did not fetch itself (sitemap and API sources), then stores it.
func (c *Crawler) ingestChecked(ctx context.Context, cand ingest.Candidate) error {
	u, err := url.Parse(cand.PageURL)
	if err != nil || c.Gate.CheckURL(u) != nil {
		c.Stats.Inc("skipped_candidates")
		return nil
	}
	if err := c.Policies.CheckAllowed(ctx, u.Hostname()); err != nil {
		if errors.Is(err, domainpolicy.ErrRejected) {
			c.Stats.Inc("blocked_opted_out")
			return nil
		}
		return err
	}
	pol, err := c.Robots.Policy(ctx, u)
	if err != nil {
		return err
	}
	if !pol.Allowed(u) {
		c.Stats.Inc("blocked_robots")
		c.removePage(ctx, cand.PageURL)
		return nil
	}
	return c.store(ctx, cand)
}

func (c *Crawler) store(ctx context.Context, cand ingest.Candidate) error {
	if cand.Title == "" {
		c.Stats.Inc("skipped_candidates")
		return nil
	}
	r, err := c.Ingest.Upsert(ctx, cand)
	if err != nil {
		c.Stats.Inc("skipped_candidates")
		c.Log.Debug("ingest failed", "url", cand.PageURL, "err", err)
		return nil // one bad candidate must not fail the whole visit
	}
	switch {
	case r.Created:
		c.Stats.Inc("routes_created")
	default:
		c.Stats.Inc("routes_refreshed")
	}
	if r.Linked {
		c.Stats.Inc("routes_linked")
	}
	return nil
}

func (c *Crawler) removePage(ctx context.Context, pageURL string) {
	ids, err := c.Ingest.DeletePage(ctx, pageURL)
	if err != nil {
		c.Log.Warn("de-index failed", "url", pageURL, "err", err)
		return
	}
	if len(ids) > 0 {
		c.Stats.Inc("routes_removed")
		if c.Invalidate != nil {
			c.Invalidate(ctx, ids)
		}
	}
}

// ---------- pages ----------

func (c *Crawler) doPage(ctx context.Context, it frontier.Item) (frontier.Result, error) {
	resp, err := c.get(ctx, it.URL, fetch.Request{
		ETag: it.ETag, LastModified: it.LastModified, MaxBytes: c.cfg().PageMaxBytes,
		Accept: "text/html,application/xhtml+xml;q=0.9",
	})
	if err != nil {
		return frontier.Result{Status: resp.Status}, err
	}
	res := frontier.Result{Status: resp.Status, ETag: resp.ETag, LastModified: resp.LastModified}
	if resp.NotModified {
		return res, nil
	}
	if err := statusErr(resp); err != nil {
		if errors.Is(err, errGone) {
			c.removePage(ctx, it.URL)
		}
		return res, err
	}
	if resp.ContentType != "text/html" && resp.ContentType != "application/xhtml+xml" {
		return res, errGone // not a page VISION indexes
	}
	res.ContentHash = hash(resp.Body)
	if it.ContentHash != nil && string(res.ContentHash) == string(it.ContentHash) {
		return res, nil
	}
	final, _ := url.Parse(resp.FinalURL)
	page := extract.HTML(final, resp.Body, resp.Header)
	if page.NoIndex {
		c.Stats.Inc("noindex")
		c.removePage(ctx, it.URL)
		if page.CanonicalURL != it.URL {
			c.removePage(ctx, page.CanonicalURL)
		}
		return res, nil
	}
	cand, ok := ingest.FromPage(page)
	if !ok {
		c.Stats.Inc("pages_without_video")
		return res, nil
	}
	if cand.PageURL != resp.FinalURL {
		// A same-site canonical URL is still subject to robots.txt.
		return res, c.ingestChecked(ctx, cand)
	}
	return res, c.store(ctx, cand)
}

// ---------- PeerTube ----------

func (c *Crawler) doPeerTube(ctx context.Context, it frontier.Item) (frontier.Result, error) {
	start, _ := strconv.Atoi(it.Cursor)
	instance := strings.TrimSuffix(it.URL, "/")
	var cands []ingest.Candidate
	next := -1
	err := c.call(ctx, sources.PeerTubeVideosURL(instance, start), func(ctx context.Context) error {
		var err error
		cands, next, err = sources.PeerTubeVideos(ctx, c.Client, instance, start)
		return err
	})
	if err != nil {
		return frontier.Result{Status: apiStatus(err)}, apiErr(err)
	}
	for _, cand := range cands {
		if err := c.ingestChecked(ctx, cand); err != nil {
			return frontier.Result{Status: 200}, err
		}
	}
	res := frontier.Result{Status: 200}
	if next >= 0 {
		res.Cursor, res.Again = strconv.Itoa(next), true
	}
	return res, nil
}

// ---------- Internet Archive ----------

func (c *Crawler) doArchive(ctx context.Context, it frontier.Item) (frontier.Result, error) {
	u, err := url.Parse(it.URL)
	if err != nil {
		return frontier.Result{}, errGone
	}
	query := u.Query().Get("q")
	base := u.Scheme + "://" + u.Host
	var cands []ingest.Candidate
	next := ""
	err = c.call(ctx, sources.ArchiveScrapeURL(base, query, it.Cursor), func(ctx context.Context) error {
		var err error
		cands, next, err = sources.ArchiveItems(ctx, c.Client, base, query, it.Cursor)
		return err
	})
	if err != nil {
		return frontier.Result{Status: apiStatus(err)}, apiErr(err)
	}
	for _, cand := range cands {
		if err := c.ingestChecked(ctx, cand); err != nil {
			return frontier.Result{Status: 200}, err
		}
	}
	return frontier.Result{Status: 200, Cursor: next, Again: next != ""}, nil
}

func apiStatus(err error) int {
	var se *sources.StatusError
	if errors.As(err, &se) {
		return se.Status
	}
	return 0
}

// apiErr keeps admission refusals intact and treats a vanished API as gone.
func apiErr(err error) error {
	if _, ok := notAdmitted(err); ok {
		return err
	}
	if s := apiStatus(err); s == http.StatusNotFound || s == http.StatusGone {
		return errGone
	}
	return err
}

// ---------- helpers ----------

func sameSite(base *url.URL, other string) bool {
	u, err := url.Parse(other)
	if err != nil || base == nil {
		return false
	}
	a := strings.TrimPrefix(strings.ToLower(base.Hostname()), "www.")
	b := strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
	return a == b
}

func httpsOnly(u string) string {
	if strings.HasPrefix(u, "https://") {
		return u
	}
	return ""
}
