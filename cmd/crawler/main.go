// Command crawler runs VISION's open-web crawler.
//
//	crawler check <url>                       run one URL through every gate and fetch it
//	crawler seed-site <url> [<url>...]        queue a site's sitemaps (from robots.txt)
//	crawler seed-sites -hosts hosts.txt       queue the sitemaps of every host in a file
//	crawler seed-url <url> [<url>...]         queue individual pages
//	crawler seed-peertube [-limit 50]         queue the largest healthy PeerTube instances
//	crawler seed-archive [-collections ...]   queue Internet Archive collections
//	crawler crawl [-workers 8] [-for 0]       crawl the frontier (until stopped, or for a duration)
//	crawler verify [-batch 200] [-for 0]      re-check routes that are due (liveness)
//	crawler embeds [-batch 50] [-for 0]       verify embeds in headless Chrome (VISION_CHROME_PATH)
//	crawler moments [-batch 50] [-for 0]      fetch captions, embed moment windows (VISION_EMBED_URL)
//	crawler purge [-every 6h]                 purge opted-out and blocked domains (repeat with -every)
//	crawler stats                             frontier and index counts
//
// Environment: VISION_DATABASE_URL (required except for check),
// VISION_REDIS_URL (optional; lets removals invalidate cached manifests).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"vision/internal/crawler"
	"vision/internal/domainpolicy"
	"vision/internal/egress"
	"vision/internal/embed"
	"vision/internal/embedcheck"
	"vision/internal/frontier"
	"vision/internal/graph"
	"vision/internal/ingest"
	"vision/internal/moments"
	"vision/internal/netgate"
	"vision/internal/optout"
	"vision/internal/politeness"
	"vision/internal/rerank"
	"vision/internal/resolver"
	"vision/internal/robots"
	"vision/internal/timeline"
)

const usage = `usage: crawler <command> [flags]
  check <url>                     run one URL through every gate and fetch it
  seed-site <url>...              queue a site's sitemaps
  seed-sites -hosts hosts.txt [-workers 8]
                                  queue the sitemaps of every host in a file (one host or URL per line)
  seed-url <url>...               queue individual pages
  seed-peertube [-limit 50]       queue PeerTube instances
  seed-archive [-collections a,b] queue Internet Archive collections
  crawl [-workers 8] [-for 10m]   crawl the frontier
  verify [-batch 200] [-for 10m]  re-check due routes
  embeds [-batch 50] [-for 10m]   verify embeds in headless Chrome (Viewing Shell)
  embeds -audit 100               re-check a sample of playable embeds; report the pass rate
  moments [-batch 50] [-for 10m] [-backlog-high 50000] [-backlog-low 20000]
                                  fetch captions and embed moment windows (VISION_EMBED_URL); caption
                                  fetching pauses while the embedding backlog is full
  moments-eval [-file f.json]     score moment search on a hand-built test set (VISION_RERANK_URL adds a reranked run)
  moments-rewindow                rebuild moment windows from stored cues (after a window-size change)
  purge [-every 6h]               purge opted-out domains (repeating with -every)
  candidates [-every 24h]         score possible duplicate works for review (ADR 0009)
  timeline -q "topic" [-days 30]  print a topic's event timeline (VISION_EMBED_URL clusters by meaning)
  stats                           show counts`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level()}))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cmd, args := os.Args[1], os.Args[2:]
	var err error
	if cmd == "check" {
		err = runCheck(ctx, args, os.Stdout)
	} else {
		err = run(ctx, log, cmd, args)
	}
	if err != nil {
		log.Error("failed", "cmd", cmd, "err", err)
		os.Exit(1)
	}
}

func level() slog.Level {
	if os.Getenv("VISION_LOG_DEBUG") != "" {
		return slog.LevelDebug
	}
	return slog.LevelInfo
}

// env holds the wired dependencies for database-backed commands.
type env struct {
	pool    *pgxpool.Pool
	crawler *crawler.Crawler
	optout  *optout.Service
	closers []func()
}

func (e *env) close() {
	for i := len(e.closers) - 1; i >= 0; i-- {
		e.closers[i]()
	}
}

func setup(ctx context.Context, log *slog.Logger, workers int) (*env, error) {
	dsn := os.Getenv("VISION_DATABASE_URL")
	if dsn == "" {
		return nil, errors.New("VISION_DATABASE_URL is required")
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("database: %w", err)
	}
	e := &env{pool: pool, closers: []func(){pool.Close}}

	var invalidate func(context.Context, []string)
	if ru := os.Getenv("VISION_REDIS_URL"); ru != "" {
		rc, err := resolver.NewRedisCache(ctx, ru)
		if err != nil {
			e.close()
			return nil, err
		}
		e.closers = append(e.closers, func() { rc.Close() })
		invalidate = func(ctx context.Context, ids []string) {
			for _, id := range ids {
				if err := rc.InvalidateWork(ctx, id); err != nil {
					log.Warn("cache invalidation failed", "work", id, "err", err)
				}
			}
		}
	}

	gate := netgate.New(netgate.DefaultConfig())
	client := netgate.NewHTTPClient(gate, netgate.DefaultClientOptions())
	policies := domainpolicy.New(pool)
	fr := frontier.NewStore(pool)
	ing := ingest.NewStore(pool)

	e.crawler = &crawler.Crawler{
		Gate:       gate,
		Client:     client,
		Robots:     robots.NewChecker(client, policies), // robots.txt cached in domain_policies
		Policies:   policies,
		Frontier:   fr,
		Ingest:     ing,
		Moments:    moments.NewStore(pool),
		Limiter:    politeness.New(),
		Invalidate: invalidate,
		Log:        log,
		Stats:      crawler.NewStats(),
		Cfg:        crawler.Config{Workers: workers},
	}
	e.optout = &optout.Service{
		DB: pool, Policies: policies, Routes: ing, Frontier: fr, Gate: gate, Client: client, Invalidate: invalidate,
	}
	return e, nil
}

func run(ctx context.Context, log *slog.Logger, cmd string, args []string) error {
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	workers := fs.Int("workers", 8, "concurrent fetches")
	limit := fs.Int("limit", 50, "number of PeerTube instances to seed")
	collections := fs.String("collections", "feature_films,classic_tv,short_films,prelinger",
		"comma-separated Internet Archive collections")
	batch := fs.Int("batch", 200, "routes per verification batch")
	dur := fs.Duration("for", 0, "stop after this long (0 = until interrupted)")
	topicQ := fs.String("q", "", "timeline: the topic")
	days := fs.Int("days", 30, "timeline: look-back window in days")
	join := fs.Float64("join", 0, "timeline: similarity needed to join an event (0 = default)")
	every := fs.Duration("every", 0, "purge, candidates: repeat at this interval (0 = run once)")
	evalFile := fs.String("file", "docs/eval/moments.json", "moments-eval: the test set")
	hostsFile := fs.String("hosts", "", "seed-sites: file with one host or site URL per line (# starts a comment)")
	backlogHigh := fs.Int("backlog-high", crawler.DefaultBackpressure.High,
		"moments: pause caption fetching while at least this many windows wait for embeddings (0 = never pause)")
	embedWorkers := fs.Int("embed-workers", crawler.DefaultEmbedWorkers, "moments: concurrent embedding loops (vector-index inserts)")
	backlogLow := fs.Int("backlog-low", crawler.DefaultBackpressure.Low, "moments: resume caption fetching at this many waiting windows")
	audit := fs.Int("audit", 0, "embeds: re-check a random sample of this many playable embeds, report the pass rate, and exit")
	fs.Parse(args)

	e, err := setup(ctx, log, *workers)
	if err != nil {
		return err
	}
	defer e.close()
	c := e.crawler

	if *dur > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, *dur)
		defer cancel()
	}

	switch cmd {
	case "seed-site":
		total := 0
		for _, u := range fs.Args() {
			n, err := c.SeedSite(ctx, u)
			if err != nil {
				log.Warn("seed failed", "site", u, "err", err)
				continue
			}
			total += n
		}
		log.Info("seeded sitemaps", "queued", total)
	case "seed-sites":
		if *hostsFile == "" {
			return errors.New("seed-sites needs -hosts")
		}
		sites, err := readSites(*hostsFile)
		if err != nil {
			return err
		}
		queued, failed := seedSites(ctx, c, sites, *workers, log)
		log.Info("seeded sites", "sites", len(sites), "queued", queued, "failed", failed)
	case "seed-url":
		n, err := c.SeedURLs(ctx, fs.Args())
		if err != nil {
			return err
		}
		log.Info("seeded pages", "queued", n)
	case "seed-peertube":
		n, err := c.SeedPeerTube(ctx, *limit)
		if err != nil {
			return err
		}
		log.Info("seeded PeerTube instances", "queued", n)
	case "seed-archive":
		n, err := c.SeedArchive(ctx, strings.Split(*collections, ","))
		if err != nil {
			return err
		}
		log.Info("seeded Internet Archive collections", "queued", n)
	case "crawl":
		stopStats := reportStats(ctx, log, c)
		err := c.Run(ctx)
		stopStats()
		return err
	case "verify":
		stopStats := reportStats(ctx, log, c)
		err := c.RunVerifier(ctx, *batch)
		stopStats()
		return err
	case "moments":
		var emb crawler.Embedder
		if u := os.Getenv("VISION_EMBED_URL"); u != "" {
			client := embed.New(u)
			if !client.Healthy(ctx) {
				log.Warn("embedding service not answering yet; it will be retried", "url", u)
			}
			emb = client
		} else {
			log.Warn("VISION_EMBED_URL not set: fetching captions only; semantic moment search needs embeddings")
		}
		stopStats := reportStats(ctx, log, c)
		err := c.RunMoments(ctx, emb, *batch, crawler.Backpressure{High: *backlogHigh, Low: *backlogLow, EmbedWorkers: *embedWorkers})
		stopStats()
		return err
	case "moments-rewindow":
		keys, err := c.Moments.TrackKeys(ctx)
		if err != nil {
			return err
		}
		total := 0
		for i, k := range keys {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			n, err := c.Moments.Rewindow(ctx, k)
			if err != nil {
				return fmt.Errorf("rewindow %s/%s: %w", k.RouteID, k.Lang, err)
			}
			total += n
			if (i+1)%500 == 0 {
				log.Info("rewindowing", "tracks", i+1, "of", len(keys), "windows", total)
			}
		}
		log.Info("rewindow done", "tracks", len(keys), "windows", total)
		return nil
	case "moments-eval":
		set, err := moments.LoadEvalSet(*evalFile)
		if err != nil {
			return err
		}
		lexical, err := c.Moments.Evaluate(ctx, set, nil, nil)
		if err != nil {
			return err
		}
		fmt.Print(moments.FormatEval("text search only", lexical))
		if u := os.Getenv("VISION_EMBED_URL"); u != "" {
			emb := embed.New(u)
			hybrid, err := c.Moments.Evaluate(ctx, set, emb, nil)
			if err != nil {
				return err
			}
			fmt.Println()
			fmt.Print(moments.FormatEval("hybrid (text + meaning)", hybrid))
			if ru := os.Getenv("VISION_RERANK_URL"); ru != "" {
				reranked, err := c.Moments.Evaluate(ctx, set, emb, rerank.New(ru))
				if err != nil {
					return err
				}
				fmt.Println()
				fmt.Print(moments.FormatEval("hybrid + cross-encoder rerank", reranked))
			}
		}
		return nil
	case "embeds":
		proxy, err := egress.Start(c.Gate, egress.Options{})
		if err != nil {
			return err
		}
		defer proxy.Close()
		browser, err := embedcheck.NewBrowser(ctx, embedcheck.BrowserOptions{
			ExecPath:  os.Getenv("VISION_CHROME_PATH"),
			ProxyURL:  proxy.URL(),
			NoSandbox: os.Getenv("VISION_CHROME_NO_SANDBOX") != "",
		})
		if err != nil {
			return fmt.Errorf("start headless Chrome (set VISION_CHROME_PATH): %w", err)
		}
		defer browser.Close()
		if *audit > 0 {
			checked, ok, err := c.AuditInline(ctx, browser, *audit)
			if err != nil {
				return err
			}
			rate := 0.0
			if checked > 0 {
				rate = 100 * float64(ok) / float64(checked)
			}
			log.Info("audit of embeds marked playable", "checked", checked, "still_ok", ok, "pass_rate_pct", fmt.Sprintf("%.1f", rate),
				"stats", c.Stats.String())
			return nil
		}
		stopStats := reportStats(ctx, log, c)
		err = c.RunEmbedChecker(ctx, browser, *batch)
		stopStats()
		log.Info("egress proxy", "allowed", proxy.Allowed.Load(), "refused", proxy.Refused.Load())
		return err
	case "purge":
		for {
			domains, routes, err := e.optout.Sweep(ctx)
			if err != nil {
				if *every == 0 || ctx.Err() != nil {
					return err
				}
				log.Error("purge sweep failed; will retry", "err", err)
			} else {
				log.Info("purge sweep finished", "domains", domains, "routes_removed", routes)
			}
			if *every == 0 {
				return nil
			}
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(*every):
			}
		}
	case "timeline":
		var emb timeline.Embedder
		if u := os.Getenv("VISION_EMBED_URL"); u != "" {
			emb = embed.New(u)
		}
		tl, err := timeline.New(e.pool, emb).Build(ctx, *topicQ, timeline.Options{Days: *days, Join: *join})
		if err != nil {
			return err
		}
		fmt.Printf("%q: %d items in %d events (by meaning: %v)\n", tl.Query, tl.Items, len(tl.Events), tl.ByMeaning)
		for _, ev := range tl.Events {
			fmt.Printf("\n%s to %s  %s  [%d primary, %d commentary, %d corrections]\n", ev.Start.Format("Jan 2"), ev.End.Format("Jan 2"),
				ev.Label, len(ev.Primary), len(ev.Commentary), len(ev.Corrections))
			for _, group := range [][]timeline.Item{ev.Primary, ev.Commentary, ev.Corrections} {
				for _, it := range group {
					fmt.Printf("   %-10s %s  %s (%s)\n", it.Role, it.Published.Format("Jan 2"), it.Title, it.Domain)
				}
			}
		}
		return nil
	case "candidates":
		g := graph.New(e.pool)
		for {
			start := time.Now()
			st, err := g.Generate(ctx)
			if err != nil {
				if *every == 0 || ctx.Err() != nil {
					return err
				}
				log.Error("candidate generation failed; will retry", "err", err)
			} else {
				log.Info("candidates scored", "pairs", st.Pairs, "kept", st.Kept, "removed", st.Removed, "took", time.Since(start).Round(time.Second))
			}
			if *every == 0 {
				return nil
			}
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(*every):
			}
		}
	case "stats":
		if err := printStats(ctx, e.pool, c.Frontier, os.Stdout); err != nil {
			return err
		}
		ms, err := c.Moments.Stats(ctx)
		if err != nil {
			return err
		}
		mkeys := make([]string, 0, len(ms))
		for k := range ms {
			mkeys = append(mkeys, k)
		}
		sort.Strings(mkeys)
		fmt.Fprint(os.Stdout, "moments   ")
		for _, k := range mkeys {
			fmt.Fprintf(os.Stdout, " %s=%d", k, ms[k])
		}
		fmt.Fprintln(os.Stdout)
		es, err := c.Ingest.EmbedStats(ctx)
		if err != nil {
			return err
		}
		keys := make([]string, 0, len(es))
		for k := range es {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		fmt.Fprint(os.Stdout, "embeds    ")
		for _, k := range keys {
			fmt.Fprintf(os.Stdout, " %s=%d", k, es[k])
		}
		fmt.Fprintln(os.Stdout)
	default:
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	return nil
}

// reportStats logs crawl counters every 30 s and once more at the end.
func reportStats(ctx context.Context, log *slog.Logger, c *crawler.Crawler) (stop func()) {
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				log.Info("progress", "stats", c.Stats.String())
			case <-done:
				return
			case <-ctx.Done():
				return
			}
		}
	}()
	return func() {
		close(done)
		<-finished
		log.Info("final", "stats", c.Stats.String())
	}
}

func printStats(ctx context.Context, pool *pgxpool.Pool, fr *frontier.Store, out io.Writer) error {
	st, err := fr.Stats(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "frontier   total=%d due=%d leased=%d failing=%d", st.Total, st.Due, st.Leased, st.Failing)
	for k, v := range st.ByKind {
		fmt.Fprintf(out, " %s=%d", strings.ToLower(k), v)
	}
	fmt.Fprintln(out)

	var routes, alive, domains, web, linked int64
	err = pool.QueryRow(ctx, `
		SELECT count(*), count(*) FILTER (WHERE is_alive), count(DISTINCT source_domain),
		       count(*) FILTER (WHERE w.work_type = 'WEB_VIDEO'),
		       count(*) FILTER (WHERE w.work_type <> 'WEB_VIDEO')
		FROM availability_routes r JOIN canonical_works w ON w.id = r.work_id`).Scan(&routes, &alive, &domains, &web, &linked)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "routes     total=%d alive=%d domains=%d web_videos=%d linked_to_films=%d\n", routes, alive, domains, web, linked)

	rows, err := pool.Query(ctx, `SELECT discovered_via, count(*) FROM availability_routes GROUP BY 1 ORDER BY 2 DESC`)
	if err != nil {
		return err
	}
	defer rows.Close()
	fmt.Fprint(out, "discovered")
	for rows.Next() {
		var via string
		var n int64
		rows.Scan(&via, &n)
		fmt.Fprintf(out, " %s=%d", strings.ToLower(via), n)
	}
	fmt.Fprintln(out)
	var opted int64
	pool.QueryRow(ctx, `SELECT count(*) FROM domain_policies WHERE status <> 'ALLOWED'`).Scan(&opted)
	fmt.Fprintf(out, "registry   rejected_domains=%d\n", opted)
	return rows.Err()
}

// runCheck is the Phase 0 single-URL gate check.
func runCheck(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("check", flag.ExitOnError)
	timeout := fs.Duration("timeout", 30*time.Second, "overall time limit")
	fs.Parse(args)
	if fs.NArg() != 1 {
		return errors.New("usage: crawler check [-timeout 30s] <url>")
	}
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()

	u, err := url.Parse(fs.Arg(0))
	if err != nil {
		return fmt.Errorf("parse url: %w", err)
	}
	gate := netgate.New(netgate.DefaultConfig())
	client := netgate.NewHTTPClient(gate, netgate.DefaultClientOptions())
	if err := gate.CheckURL(u); err != nil {
		fmt.Fprintf(out, "BLOCKED\nreason:      %v\n", err)
		return nil
	}

	var store robots.Store = robots.NewMemoryStore()
	if dsn := os.Getenv("VISION_DATABASE_URL"); dsn != "" {
		pg, err := domainpolicy.Connect(ctx, dsn)
		if err != nil {
			return err
		}
		defer pg.Close()
		if err := pg.CheckAllowed(ctx, u.Hostname()); err != nil {
			if errors.Is(err, domainpolicy.ErrRejected) {
				fmt.Fprintf(out, "REJECTED\nreason:      %v\n", err)
				return nil
			}
			return err
		}
		store = pg
	}
	policy, err := robots.NewChecker(client, store).Policy(ctx, u)
	if err != nil {
		return err
	}
	if !policy.Allowed(u) {
		fmt.Fprintf(out, "DISALLOWED\nreason:      robots.txt disallows %s\n", robots.ProductToken)
		return nil
	}
	if d, ok := policy.CrawlDelay(); ok {
		fmt.Fprintf(out, "crawl-delay: %s\n", d)
	}
	for _, sm := range policy.Sitemaps() {
		fmt.Fprintf(out, "sitemap:     %s\n", sm)
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, netgate.ErrBlocked) {
			fmt.Fprintf(out, "BLOCKED\nreason:      %v\n", err)
			return nil
		}
		return err
	}
	defer resp.Body.Close()
	body, err := netgate.ReadLimited(resp.Body, 5<<20)
	if err != nil {
		fmt.Fprintf(out, "BLOCKED\nreason:      %v\n", err)
		return nil
	}
	fmt.Fprintf(out, "ALLOWED\nfinal-url:   %s\nstatus:      %d\ntype:        %s\nbytes:       %d\n",
		resp.Request.URL, resp.StatusCode, resp.Header.Get("Content-Type"), len(body))
	return nil
}
