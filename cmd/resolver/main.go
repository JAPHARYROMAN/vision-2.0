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
//
// Accounts and the personal workspace (ADR 0008) are enabled when all of
// these are set; without them VISION stays login-free with no workspace:
//
//	VISION_APP_DATABASE_URL    Postgres URL for the vision_app role (row-level security applies)
//	VISION_OIDC_ISSUER         OpenID Connect issuer URL
//	VISION_OIDC_CLIENT_ID      client ID registered with the provider
//	VISION_OIDC_CLIENT_SECRET  client secret
//	VISION_OIDC_REDIRECT_URL   exact callback URL, e.g. https://vision.example/auth/callback
//	VISION_INSECURE_COOKIES    "1" drops the Secure cookie flag, for plain-HTTP development only
//	VISION_ADMIN_SUBJECTS      comma-separated OIDC subjects ("subject" or "issuer|subject") who may
//	                           review candidate merges (ADR 0009)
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
	"vision/internal/auth"
	"vision/internal/catalog"
	"vision/internal/domainpolicy"
	"vision/internal/embed"
	"vision/internal/frontier"
	"vision/internal/graph"
	"vision/internal/ingest"
	"vision/internal/lookup"
	"vision/internal/moments"
	"vision/internal/netgate"
	"vision/internal/optout"
	"vision/internal/rerank"
	"vision/internal/resolver"
	"vision/internal/timeline"
	"vision/internal/tmdb"
	"vision/internal/workspace"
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
	apiCfg := api.Config{DefaultRegion: region, Static: web.Static(), OptOut: optOut, Moments: moments.NewStore(pool),
		Graph: graph.New(pool), Invalidate: optOut.Invalidate, Lookup: lookup.New(pool)}
	var timelineEmb timeline.Embedder
	if u := env("VISION_EMBED_URL", ""); u != "" {
		client := embed.New(u)
		apiCfg.Embedder = client // semantic moment search
		timelineEmb = client     // timelines cluster by meaning
	} else {
		log.Warn("VISION_EMBED_URL not set; moment search is text-only and timelines cluster by title words")
	}
	if u := env("VISION_RERANK_URL", ""); u != "" {
		apiCfg.Reranker = rerank.New(u) // cross-encoder reranking of moment candidates
	}
	apiCfg.Timeline = timeline.New(pool, timelineEmb)
	if err := configureAccounts(ctx, pool, &apiCfg, log); err != nil {
		return err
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

// configureAccounts enables sign-in and the workspace when configured. It
// refuses a workspace database role that would bypass row-level security.
func configureAccounts(ctx context.Context, owner *pgxpool.Pool, cfg *api.Config, log *slog.Logger) error {
	issuer, appDSN := env("VISION_OIDC_ISSUER", ""), env("VISION_APP_DATABASE_URL", "")
	if issuer == "" && appDSN == "" {
		log.Info("accounts disabled (VISION_OIDC_ISSUER and VISION_APP_DATABASE_URL unset); VISION is login-free")
		return nil
	}
	if issuer == "" || appDSN == "" {
		return errors.New("accounts need both VISION_OIDC_ISSUER and VISION_APP_DATABASE_URL")
	}
	appPool, err := pgxpool.New(ctx, appDSN)
	if err != nil {
		return err
	}
	ws := workspace.New(appPool)
	if err := ws.CheckRole(ctx); err != nil {
		appPool.Close()
		return err
	}
	svc, err := auth.New(owner, auth.Config{
		Issuer:          issuer,
		ClientID:        env("VISION_OIDC_CLIENT_ID", ""),
		ClientSecret:    env("VISION_OIDC_CLIENT_SECRET", ""),
		RedirectURL:     env("VISION_OIDC_REDIRECT_URL", ""),
		InsecureCookies: env("VISION_INSECURE_COOKIES", "") == "1",
		Admins:          strings.Split(env("VISION_ADMIN_SUBJECTS", ""), ","),
	}, log)
	if err != nil {
		appPool.Close()
		return err
	}
	cfg.Auth, cfg.Workspace, cfg.Companions = svc, ws, svc
	go func() { // expired sessions and companion tokens are swept hourly
		defer appPool.Close()
		t := time.NewTicker(time.Hour)
		defer t.Stop()
		for {
			if n, err := svc.SweepSessions(ctx); err != nil {
				log.Warn("session sweep failed", "err", err)
			} else if n > 0 {
				log.Info("expired sessions removed", "n", n)
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	log.Info("accounts enabled", "issuer", issuer)
	return nil
}
