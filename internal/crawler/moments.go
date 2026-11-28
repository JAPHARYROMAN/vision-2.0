package crawler

import (
	"context"
	"sync"
	"time"
)

// Embedder turns window text into vectors; *embed.Client implements it.
type Embedder interface {
	Passages(ctx context.Context, texts []string) ([][]float32, error)
}

// EmbedWindowsBatch embeds up to limit windows that have no vector yet.
func (c *Crawler) EmbedWindowsBatch(ctx context.Context, e Embedder, limit int) (int, error) {
	n, err := c.Moments.EmbedPending(ctx, limit, e.Passages)
	if n > 0 {
		c.Stats.Add("windows_embedded", int64(n))
	}
	return n, err
}

// EmbedWorkers is how many embedding loops run at once. Each claims its own
// batch; with a GPU embedder the database's vector-index inserts are the
// bottleneck, and they scale across connections.
const EmbedWorkers = 4

// Backpressure keeps caption fetching from outrunning embedding (ADR 0011):
// fetching pauses while more than High windows wait for a vector, and
// resumes once at most Low do. Zero High disables it.
type Backpressure struct {
	High, Low int
}

// DefaultBackpressure pauses at 50,000 waiting windows (about 9 minutes of
// GPU embedding at the measured ~93 windows/s) and resumes at 20,000.
var DefaultBackpressure = Backpressure{High: 50_000, Low: 20_000}

// captionGate reports, before each caption batch, whether fetching may go
// on. It logs and counts each pause and resume.
func (c *Crawler) captionGate(bp Backpressure) func(ctx context.Context) bool {
	if bp.High <= 0 {
		return func(context.Context) bool { return true }
	}
	if bp.Low <= 0 || bp.Low >= bp.High {
		bp.Low = bp.High / 2
	}
	paused := false
	return func(ctx context.Context) bool {
		limit := bp.High
		if paused {
			limit = bp.Low + 1
		}
		n, err := c.Moments.PendingAtLeast(ctx, limit)
		if err != nil {
			c.Log.Warn("embedding backlog check failed", "err", err)
			return !paused // keep the current state on errors
		}
		switch {
		case !paused && n >= bp.High:
			paused = true
			c.Stats.Add("caption_pauses", 1)
			c.Log.Info("caption fetching paused: embedding backlog is full", "waiting_at_least", n, "resume_at", bp.Low)
		case paused && n <= bp.Low:
			paused = false
			c.Log.Info("caption fetching resumed", "waiting", n)
		}
		return !paused
	}
}

// RunMoments fetches captions and embeds windows until ctx ends. Without an
// embedder only captions are fetched (nothing would drain a backlog, so
// there is no backpressure); lexical moment search still works.
func (c *Crawler) RunMoments(ctx context.Context, e Embedder, batch int, bp Backpressure) error {
	if e == nil {
		bp = Backpressure{}
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		c.RunCaptions(ctx, batch, c.captionGate(bp))
	}()
	for i := 0; e != nil && i < EmbedWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				n, err := c.EmbedWindowsBatch(ctx, e, 256)
				if err != nil {
					c.Log.Warn("embedding batch failed", "err", err)
				}
				if n == 0 || err != nil {
					select {
					case <-ctx.Done():
					case <-time.After(c.cfg().Idle * 6):
					}
				}
			}
		}()
	}
	wg.Wait()
	return nil
}
