package main

import (
	"bufio"
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"

	"vision/internal/crawler"
)

// readSites reads one host or site URL per line. Blank lines and text after
// "#" are ignored; a bare host becomes https://host. Duplicates are dropped.
func readSites(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []string
	seen := map[string]bool{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line, _, _ := strings.Cut(sc.Text(), "#")
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if !strings.Contains(line, "://") {
			line = "https://" + strings.ToLower(line)
		}
		if !seen[line] {
			seen[line] = true
			out = append(out, line)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return out, nil
}

// seedSites seeds sites concurrently. Each one goes through the same gates
// as seed-site: the clearnet gate, the opt-out registry and robots.txt.
func seedSites(ctx context.Context, c *crawler.Crawler, sites []string, workers int, log *slog.Logger) (queued, failed int64) {
	if workers < 1 {
		workers = 1
	}
	jobs := make(chan string)
	var q, f, done atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for s := range jobs {
				n, err := c.SeedSite(ctx, s)
				if err != nil {
					f.Add(1)
					log.Debug("seed failed", "site", s, "err", err)
				} else {
					q.Add(int64(n))
				}
				if d := done.Add(1); d%500 == 0 {
					log.Info("seeding", "done", d, "of", len(sites), "queued", q.Load(), "failed", f.Load())
				}
			}
		}()
	}
	for _, s := range sites {
		if ctx.Err() != nil {
			break
		}
		jobs <- s
	}
	close(jobs)
	wg.Wait()
	return q.Load(), f.Load()
}
