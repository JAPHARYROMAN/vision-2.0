package crawler

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"sync"
	"time"

	"vision/internal/embedcheck"
	"vision/internal/fetch"
	"vision/internal/ingest"
)

// Embed verification (BUILD-PLAN A2, ADR 0006).

// EmbedChecker is the browser stage; *embedcheck.Browser implements it.
type EmbedChecker interface {
	Check(ctx context.Context, embedURL string) embedcheck.Result
}

// CaptionCapturer is a browser stage that also reports caption files the
// player requested; *embedcheck.Browser implements it.
type CaptionCapturer interface {
	CheckDetailed(ctx context.Context, embedURL string) (embedcheck.Result, []string)
}

const (
	// embedRetry is how soon an inconclusive check runs again.
	embedRetry = 24 * time.Hour
	// embedTabs is how many embeds the browser checks at once.
	embedTabs = 3
)

// EmbedBatch verifies up to limit embeds that are due and returns how many it checked.
func (c *Crawler) EmbedBatch(ctx context.Context, browser EmbedChecker, limit int) (int, error) {
	due, err := c.Ingest.EmbedsDue(ctx, ingest.EmbedRecheck, limit)
	if err != nil || len(due) == 0 {
		return 0, err
	}
	sem := make(chan struct{}, embedTabs)
	var wg sync.WaitGroup
	for _, r := range due {
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(r ingest.EmbedRoute) {
			defer func() { <-sem; wg.Done() }()
			c.verifyEmbed(ctx, browser, r)
		}(r)
	}
	wg.Wait()
	return len(due), nil
}

// RunEmbedChecker verifies embeds until ctx ends.
func (c *Crawler) RunEmbedChecker(ctx context.Context, browser EmbedChecker, batch int) error {
	cfg := c.cfg()
	for ctx.Err() == nil {
		n, err := c.EmbedBatch(ctx, browser, batch)
		if err != nil {
			c.Log.Error("embed batch failed", "err", err)
		}
		if n == 0 || err != nil {
			select {
			case <-ctx.Done():
			case <-time.After(cfg.Idle * 12):
			}
		}
	}
	return nil
}

func (c *Crawler) verifyEmbed(parent context.Context, browser EmbedChecker, r ingest.EmbedRoute) {
	ctx, cancel := context.WithTimeout(parent, 90*time.Second)
	defer cancel()
	result, captured := c.checkEmbed(ctx, browser, r.EmbedURL)
	if parent.Err() != nil {
		return // shutting down: leave the route as it was
	}
	settle := context.WithoutCancel(ctx)

	c.Stats.Inc("embed_" + strings.ToLower(string(result)))
	wasInline := r.PlaybackMode == "INLINE_SANDBOX"
	if wasInline {
		// The exit metric: how many embeds already marked playable still pass.
		c.Stats.Inc("embed_recheck_inline")
		if result == embedcheck.OK {
			c.Stats.Inc("embed_recheck_inline_ok")
		}
	}

	if len(captured) > 0 {
		if n, err := c.Ingest.AddCaptionTracks(settle, r.ID, captured); err == nil && n > 0 {
			c.Stats.Add("captions_discovered_by_browser", int64(n))
		}
	}

	mode := result.PlaybackMode()
	retry := embedRetry
	if result == embedcheck.Blocked {
		retry = ingest.EmbedRecheck // VISION's own rules said no; do not retry daily
	}
	if err := c.Ingest.RecordEmbedCheck(settle, r.ID, string(result), mode, ingest.EmbedRecheck, retry); err != nil {
		c.Log.Warn("record embed check", "route", r.ID, "err", err)
		return
	}
	if mode != "" && mode != r.PlaybackMode && c.Invalidate != nil {
		c.Invalidate(settle, []string{r.WorkID}) // the manifest's play buttons changed
	}
}

// checkEmbed runs admission, the header probe and the browser stage.
func (c *Crawler) checkEmbed(ctx context.Context, browser EmbedChecker, embedURL string) (embedcheck.Result, []string) {
	u, err := url.Parse(embedURL)
	if err != nil {
		return embedcheck.HTTPError, nil
	}
	if u.Scheme != "https" {
		return embedcheck.Insecure, nil
	}
	u, delay, err := c.admit(ctx, embedURL)
	if err != nil {
		if _, ok := notAdmitted(err); ok {
			return embedcheck.Blocked, nil
		}
		return embedcheck.Timeout, nil
	}
	// Hold the host's politeness slot for the probe and the browser visit.
	release, err := c.Limiter.Acquire(ctx, u.Hostname(), delay)
	if err != nil {
		return embedcheck.Timeout, nil
	}
	defer release()

	resp, err := fetch.Do(ctx, c.Client, fetch.Request{URL: u.String(), MaxBytes: 2 << 20, Accept: "text/html,*/*;q=0.5"})
	switch {
	case errors.Is(err, fetch.ErrMedia):
		return embedcheck.NoPlayer, nil // a bare media file is not an embeddable player page
	case err != nil:
		return embedcheck.LoadFailed, nil
	}
	c.Stats.Inc("fetched")
	if res, cont := embedcheck.ProbeResult(resp.Status, resp.Header); !cont {
		return res, nil
	}
	if d, ok := browser.(CaptionCapturer); ok {
		return d.CheckDetailed(ctx, u.String())
	}
	return browser.Check(ctx, u.String()), nil
}

// AuditInline re-checks a random sample of embeds already marked playable and
// returns how many were checked and how many still pass. This is the Phase 3
// exit metric. Embeds that now fail are downgraded as usual.
func (c *Crawler) AuditInline(ctx context.Context, browser EmbedChecker, sample int) (checked, ok int64, err error) {
	routes, err := c.Ingest.InlineSample(ctx, sample)
	if err != nil {
		return 0, 0, err
	}
	before := c.Stats.Snapshot()
	sem := make(chan struct{}, embedTabs)
	var wg sync.WaitGroup
	for _, r := range routes {
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(r ingest.EmbedRoute) {
			defer func() { <-sem; wg.Done() }()
			c.verifyEmbed(ctx, browser, r)
		}(r)
	}
	wg.Wait()
	after := c.Stats.Snapshot()
	return after["embed_recheck_inline"] - before["embed_recheck_inline"],
		after["embed_recheck_inline_ok"] - before["embed_recheck_inline_ok"], nil
}
