// Command resolver runs the VISION availability API and web app, and imports
// catalogue data from TMDB.
//
//	resolver serve                         start the HTTP server
//	resolver import [-movies N] [-tv N]    import N pages of popular titles each
//
// Environment:
//
//	VISION_DATABASE_URL    Postgres URL (required)
//	VISION_REDIS_URL       Redis/Valkey URL for the L1 cache (optional; in-memory if unset)
//	TMDB_API_TOKEN         TMDB API Read Access Token (or TMDB_API_KEY for a v3 key);
//	                       required for import, optional for serve
//	VISION_ADDR            listen address, default 127.0.0.1:8080
//	VISION_DEFAULT_REGION  region used when a request has none, default US
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"vision/internal/api"
	"vision/internal/catalog"
	"vision/internal/domainpolicy"
	"vision/internal/embed"
	"vision/internal/frontier"
	"vision/internal/ingest"
	"vision/internal/moments"
	"vision/internal/netgate"
	"vision/internal/optout"
	"vision/internal/resolver"
	"vision/internal/tmdb"
	"vision/web"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if len(os.Args) < 2 {
		usage()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch os.Args[1] {
	case "serve":
		err = serve(ctx, log)
	case "import":
		err = runImport(ctx, log, os.Args[2:])
	default:
		usage()
	}
	if err != nil {
		log.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: resolver serve | resolver import [-movies N] [-tv N]")
	os.Exit(2)
}

func env(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func connectDB(ctx context.Context) (*pgxpool.Pool, error) {
	dsn := env("VISION_DATABASE_URL", "")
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
	return pool, nil
}

// newTMDB returns nil when no credentials are configured. TMDB traffic goes
// through the clearnet gate like every other outbound request (ADR 0003).
func newTMDB() (*tmdb.Client, error) {
	token, key := env("TMDB_API_TOKEN", ""), env("TMDB_API_KEY", "")
	if token == "" && key == "" {
		return nil, nil
	}
	if token != "" {
		key = "" // prefer the bearer token when both are set
	}
	gate := netgate.New(netgate.DefaultConfig())
	opts := netgate.DefaultClientOptions()
	opts.Timeout = 15 * time.Second
	return tmdb.New(tmdb.Config{Token: token, APIKey: key, HTTP: netgate.NewHTTPClient(gate, opts)})
}

func serve(ctx context.Context, log *slog.Logger) error {
	pool, err := connectDB(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()
	repo := catalog.NewRepo(pool)

	var cache resolver.Cache
	if url := env("VISION_REDIS_URL", ""); url != "" {
		rc, err := resolver.NewRedisCache(ctx, url)
		if err != nil {
			return err
		}
		defer rc.Close()
		cache = rc
	} else {
		log.Warn("VISION_REDIS_URL not set; using an in-memory L1 cache")
		cache = resolver.NewMemoryCache()
	}

	var src resolver.ProviderSource // stays a nil interface without credentials
	client, err := newTMDB()
	if err != nil {
		return err
	}
	if client != nil {
		src = client
	} else {
		log.Warn("no TMDB credentials; commercial availability will only come from previously cached data")
	}

	res := resolver.New(repo, src, cache, resolver.Config{}, log)
	region := strings.ToUpper(env("VISION_DEFAULT_REGION", "US"))
	if !catalog.ValidRegion(region) {
		return fmt.Errorf("VISION_DEFAULT_REGION %q is not a two-letter country code", region)
	}
	gate := netgate.New(netgate.DefaultConfig())
	optOut := &optout.Service{
		DB:       pool,
		Policies: domainpolicy.New(pool),
		Routes:   ingest.NewStore(pool),
		Frontier: frontier.NewStore(pool),
		Gate:     gate,
		Client:   netgate.NewHTTPClient(gate, netgate.DefaultClientOptions()),
	}
	if inv, ok := cache.(resolver.Invalidator); ok {
		optOut.Invalidate = func(ctx context.Context, ids []string) {
			for _, id := range ids {
				if err := inv.InvalidateWork(ctx, id); err != nil {
					log.Warn("cache invalidation failed", "work", id, "err", err)
				}
			}
		}
	}
	apiCfg := api.Config{DefaultRegion: region, Static: web.Static(), OptOut: optOut, Moments: moments.NewStore(pool)}
	if u := env("VISION_EMBED_URL", ""); u != "" {
		apiCfg.Embedder = embed.New(u) // semantic moment search
	} else {
		log.Warn("VISION_EMBED_URL not set; moment search is text-only")
	}
	handler := api.New(repo, res, apiCfg, log)

	srv := &http.Server{
		Addr:              env("VISION_ADDR", "127.0.0.1:8080"),
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      60 * time.Second, // covers a full SSE resolution
		IdleTimeout:       120 * time.Second,
	}
	errc := make(chan error, 1)
	go func() {
		log.Info("listening", "addr", srv.Addr)
		errc <- srv.ListenAndServe()
	}()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	}
}

func runImport(ctx context.Context, log *slog.Logger, args []string) error {
	fs := flag.NewFlagSet("import", flag.ExitOnError)
	movies := fs.Int("movies", 5, "pages of popular movies to import (20 titles per page)")
	tv := fs.Int("tv", 5, "pages of popular series to import (20 titles per page)")
	fs.Parse(args)

	client, err := newTMDB()
	if err != nil {
		return err
	}
	if client == nil {
		return errors.New("set TMDB_API_TOKEN (or TMDB_API_KEY) to import from TMDB")
	}
	pool, err := connectDB(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()

	im := &catalog.Importer{
		Source: client,
		Store:  catalog.NewRepo(pool),
		Progress: func(k tmdb.Kind, title string) {
			log.Info("imported", "kind", k, "title", title)
		},
	}
	for _, job := range []struct {
		kind  tmdb.Kind
		pages int
	}{{tmdb.Movie, *movies}, {tmdb.TV, *tv}} {
		if job.pages <= 0 {
			continue
		}
		st, err := im.ImportPopular(ctx, job.kind, job.pages)
		log.Info("import finished", "kind", job.kind, "listed", st.Listed, "imported", st.Imported, "skipped", st.Skipped)
		if err != nil {
			return err
		}
	}
	return nil
}
