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

// RunMoments fetches captions and embeds windows until ctx ends. Without an
// embedder only captions are fetched; lexical moment search still works.
func (c *Crawler) RunMoments(ctx context.Context, e Embedder, batch int) error {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		c.RunCaptions(ctx, batch)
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
