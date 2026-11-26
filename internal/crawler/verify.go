package crawler

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"sync"
	"time"

	"vision/internal/fetch"
	"vision/internal/frontier"
	"vision/internal/hosts"
	"vision/internal/ingest"
	"vision/internal/netgate"
	"vision/internal/sources"
)

// ---------- liveness verification (BUILD-PLAN A3) ----------

// UnknownRetry is how soon an inconclusive check is retried.
const UnknownRetry = 6 * time.Hour

// VerifyBatch checks up to limit routes that are due and returns how many it checked.
func (c *Crawler) VerifyBatch(ctx context.Context, limit int) (int, error) {
	cfg := c.cfg()
	due, err := c.Ingest.RoutesDue(ctx, cfg.VerifyEvery, limit)
	if err != nil || len(due) == 0 {
		return 0, err
	}
	sem := make(chan struct{}, cfg.Workers)
	var wg sync.WaitGroup
	for _, r := range due {
		wg.Add(1)
		sem <- struct{}{}
		go func(r ingest.DueRoute) {
			defer func() { <-sem; wg.Done() }()
			c.verifyRoute(ctx, r)
		}(r)
	}
	wg.Wait()
	return len(due), nil
}

// RunVerifier verifies due routes until ctx ends.
func (c *Crawler) RunVerifier(ctx context.Context, batch int) error {
	cfg := c.cfg()
	for ctx.Err() == nil {
		n, err := c.VerifyBatch(ctx, batch)
		if err != nil {
			c.Log.Error("verify batch failed", "err", err)
		}
		if n == 0 || err != nil {
			select {
			case <-ctx.Done():
			case <-time.After(cfg.Idle * 6):
			}
		}
	}
	return nil
}

func (c *Crawler) verifyRoute(ctx context.Context, r ingest.DueRoute) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	settle := context.WithoutCancel(ctx)

	// The page itself must still be indexable: opted out or disallowed pages
	// are de-indexed, whichever API answers the liveness question.
	if _, _, err := c.admit(ctx, r.PageURL); err != nil {
		if reason, ok := notAdmitted(err); ok && (reason == "robots" || reason == "opted_out" || reason == "gate") {
			c.removePage(settle, r.PageURL)
			return
		}
		c.recordUnknown(settle, r)
		return
	}

	check := hosts.Plan(r.PageURL, r.EmbedURL)
	resp, err := c.get(ctx, check.URL, fetch.Request{MaxBytes: 1 << 20, Accept: "application/json,text/html;q=0.9,*/*;q=0.5"})
	if err != nil {
		if errors.Is(err, fetch.ErrMedia) {
			c.recordUnknown(settle, r)
			return
		}
		// An over-size page is still a page that answered.
		var be *netgate.BlockedError
		if errors.As(err, &be) && be.Reason == netgate.ReasonTooLarge {
			c.Stats.Inc("verify_alive")
			_ = c.Ingest.RecordAlive(settle, r.ID)
			return
		}
		c.recordUnknown(settle, r)
		return
	}

	switch check.Interpret(resp.Status, resp.Body) {
	case hosts.Alive:
		c.Stats.Inc("verify_alive")
		if err := c.Ingest.RecordAlive(settle, r.ID); err != nil {
			c.Log.Warn("record alive", "route", r.ID, "err", err)
		}
	case hosts.Dead:
		c.Stats.Inc("verify_failed_" + check.Host)
		dead, err := c.Ingest.RecordFailure(settle, r.ID, check.Definitive)
		if err != nil {
			c.Log.Warn("record failure", "route", r.ID, "err", err)
			return
		}
		if dead {
			c.Stats.Inc("verify_dead")
			if c.Invalidate != nil {
				c.Invalidate(settle, []string{r.WorkID})
			}
		}
	default:
		c.recordUnknown(settle, r)
	}
}

func (c *Crawler) recordUnknown(ctx context.Context, r ingest.DueRoute) {
	c.Stats.Inc("verify_unknown")
	if err := c.Ingest.RecordUnknown(ctx, r.ID, c.cfg().VerifyEvery, UnknownRetry); err != nil {
		c.Log.Warn("record unknown", "route", r.ID, "err", err)
	}
}

// ---------- seeding (BUILD-PLAN A7 priority order) ----------

// SeedSite queues a site's sitemaps from its robots.txt (or /sitemap.xml).
func (c *Crawler) SeedSite(ctx context.Context, siteURL string) (int, error) {
	u, _, err := c.admit(ctx, siteURL)
	if err != nil {
		return 0, err
	}
	pol, err := c.Robots.Policy(ctx, u)
	if err != nil {
		return 0, err
	}
	maps := pol.Sitemaps()
	if len(maps) == 0 {
		maps = []string{u.Scheme + "://" + u.Host + "/sitemap.xml"}
	}
	var items []frontier.New
	for _, m := range maps {
		mu, err := url.Parse(m)
		if err != nil || c.Gate.CheckURL(mu) != nil {
			continue
		}
		items = append(items, frontier.New{URL: m, Kind: frontier.KindSitemap, Priority: 1, DiscoveredFrom: "seed:" + siteURL})
	}
	return c.Frontier.Enqueue(ctx, items)
}

// SeedURLs queues individual pages (user submissions).
func (c *Crawler) SeedURLs(ctx context.Context, urls []string) (int, error) {
	var items []frontier.New
	for _, raw := range urls {
		u, err := url.Parse(strings.TrimSpace(raw))
		if err != nil || c.Gate.CheckURL(u) != nil {
			continue
		}
		items = append(items, frontier.New{URL: u.String(), Kind: frontier.KindPage, Priority: 3, DiscoveredFrom: "seed"})
	}
	return c.Frontier.Enqueue(ctx, items)
}

// SeedPeerTube queues the largest healthy PeerTube instances.
func (c *Crawler) SeedPeerTube(ctx context.Context, limit int) (int, error) {
	index := c.cfg().PeerTubeIndex
	var hostsList []string
	err := c.call(ctx, strings.TrimSuffix(index, "/")+"/api/v1/instances", func(ctx context.Context) error {
		var err error
		hostsList, err = sources.PeerTubeInstances(ctx, c.Client, index, limit)
		return err
	})
	if err != nil {
		return 0, err
	}
	var items []frontier.New
	for _, h := range hostsList {
		u := &url.URL{Scheme: "https", Host: h}
		if c.Gate.CheckURL(u) != nil {
			continue
		}
		items = append(items, frontier.New{URL: u.String(), Kind: frontier.KindPeerTube, Priority: 2, DiscoveredFrom: "seed:peertube-index"})
	}
	return c.Frontier.Enqueue(ctx, items)
}

// SeedArchive queues Internet Archive collections of moving images.
func (c *Crawler) SeedArchive(ctx context.Context, collections []string) (int, error) {
	base := c.cfg().ArchiveBase
	var items []frontier.New
	for _, col := range collections {
		col = strings.TrimSpace(col)
		if col == "" || strings.ContainsAny(col, " ():\"") {
			continue
		}
		items = append(items, frontier.New{
			URL:  sources.ArchiveKey(base, sources.ArchiveCollectionQuery(col)),
			Kind: frontier.KindArchive, Priority: 2, DiscoveredFrom: "seed:archive",
		})
	}
	return c.Frontier.Enqueue(ctx, items)
}
