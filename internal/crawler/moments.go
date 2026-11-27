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
	pending, err := c.Moments.Unembedded(ctx, limit)
	if err != nil || len(pending) == 0 {
		return 0, err
	}
	ids := make([]string, len(pending))
	texts := make([]string, len(pending))
	for i, p := range pending {
		ids[i], texts[i] = p.ID, p.Text
	}
	vecs, err := e.Passages(ctx, texts)
	if err != nil {
		return 0, err
	}
	if err := c.Moments.SetEmbeddings(context.WithoutCancel(ctx), ids, vecs); err != nil {
		return 0, err
	}
	c.Stats.Add("windows_embedded", int64(len(ids)))
	return len(ids), nil
}

// RunMoments fetches captions and embeds windows until ctx ends. Without an
// embedder only captions are fetched; lexical moment search still works.
func (c *Crawler) RunMoments(ctx context.Context, e Embedder, batch int) error {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		c.RunCaptions(ctx, batch)
	}()
	if e != nil {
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
