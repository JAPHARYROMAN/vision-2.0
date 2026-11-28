# VISION

A neutral, clearnet-only media index and universal availability resolver.

- Product and architecture spec: [docs/VISION-2.0-Founding-Architecture.md](docs/VISION-2.0-Founding-Architecture.md)
- Technical review and build plan: [docs/BUILD-PLAN.md](docs/BUILD-PLAN.md)
- Decision records: [docs/adr/](docs/adr/)

## Status

Phases 0 to 7 of the build plan are done. Phase 8 (scale-out by measured need) is in progress: see [ADR 0011](docs/adr/0011-scale-out-measurements.md).

| Piece | Where |
|---|---|
| Clearnet gate: scheme/port rules, darknet and gateway blocking, DNS + CIDR validation with IP pinning, redirect re-checks | `internal/netgate` |
| robots.txt per RFC 9309, cached for 24 hours | `internal/robots` |
| Domain policy store: opt-outs (covering subdomains), darknet blocks, persisted robots.txt | `internal/domainpolicy` |
| Schema migrations | `db/migrations` |
| TMDB client: popular titles, details, watch providers | `internal/tmdb` |
| Catalog: canonical works, title search, commercial availability, TMDB import | `internal/catalog` |
| Availability resolver: Redis L1 cache, 6 h commercial tier, open-web tier, streaming | `internal/resolver` |
| HTTP API with Server-Sent Events, plus the web app | `internal/api`, `web/` |
| Server and importer | `cmd/resolver` |
| Page extraction: JSON-LD, OpenGraph, `<video>`, player iframes, oEmbed links, robots meta | `internal/extract` |
| Sitemaps and video sitemaps, gzip, sitemap indexes | `internal/sitemap` |
| Durable crawl frontier with leases and adaptive re-crawl | `internal/frontier` |
| Per-domain politeness, Tier 1 fetcher (never downloads media) | `internal/politeness`, `internal/fetch` |
| PeerTube and Internet Archive sources | `internal/sources` |
| Route ingest, verified-ID linking only (A9), liveness bookkeeping | `internal/ingest` |
| Per-host liveness rules (A3) | `internal/hosts` |
| Domain opt-out registry with DNS or file proof, purge | `internal/optout`, `/optout.html` |
| Crawler, verifier, seeding | `internal/crawler`, `cmd/crawler` |
| Gated egress proxy for the headless browser | `internal/egress` |
| Embed verification in headless Chrome (header probe, player detection, media never fetched) | `internal/embedcheck` |
| Caption parsing: WebVTT, SRT, TTML, HLS and DASH subtitle tracks | `internal/captions` |
| Moment storage, windows, hybrid search (text + meaning, RRF), evaluation | `internal/moments` |
| Local multilingual embeddings client (Text Embeddings Inference) | `internal/embed` |
| Cross-encoder reranker client for moment search (Text Embeddings Inference `/rerank`) | `internal/rerank` |
| Viewing Shell: sandboxed player, YouTube/Vimeo controls, start-time seeking, queue, keyboard and screen-reader support | `web/static/shell.js`, `adapters.js`, `queue.js` |
| Intent engine rules: vetoes (sites, creators) and relaxable requirements (languages, kinds, years) with fallback bands | `internal/rules` |
| Sign-in: OpenID Connect, authorization code + PKCE, server-side sessions | `internal/auth` |
| Personal workspace with row-level security: rules, topics, queue, collections, timestamped notes, export, account deletion | `internal/workspace`, `web/static/workspace.js` |
| Canonical graph: scored "possibly the same work" candidates, reviewed and undoable merges, aliases | `internal/graph`, `#/review` |
| Topic timelines: events by meaning and date, primary sources vs commentary, catch-up since last visit | `internal/timeline`, `web/static/graph.js` |
| Browser companion (Manifest V3): where to watch a highlighted title, search inside the current video, queue, notes, site blocks; revocable bearer tokens; page lookup by address | `extension/` ([install](extension/README.md)), `internal/lookup`, `internal/auth/companion.go` |

## Development

Requires Go 1.25+ and Docker (for Postgres with pgvector, and Valkey).

### 1. Start the database and cache

```sh
docker compose -f deploy/docker-compose.yml up -d
docker compose -f deploy/docker-compose.yml run --rm migrate
```

Postgres listens on 55432 and Valkey on 56379 by default to avoid clashing with local installs. Override with `VISION_PG_PORT` and `VISION_REDIS_PORT`. The credentials are for local development only, and the ports are bound to 127.0.0.1. On Git Bash for Windows, prefix docker commands with `MSYS_NO_PATHCONV=1` if a container path gets rewritten.

```sh
export VISION_DATABASE_URL="postgres://vision:vision-dev-only@localhost:55432/vision?sslmode=disable"
export VISION_REDIS_URL="redis://localhost:56379/0"
```

### 2. Load data

**Real data** needs a free TMDB account and its API Read Access Token (TMDB settings, API section). TMDB's non-commercial terms apply.

```sh
export TMDB_API_TOKEN="..."
go run ./cmd/resolver import -movies 5 -tv 5    # 20 titles per page
```

**Without a token**, load the sample data. Its provider names are fictional.

```sh
docker compose -f deploy/docker-compose.yml exec -T postgres psql -U vision -d vision < db/seed/sample.sql
```

### 3. Run the server

```sh
go run ./cmd/resolver serve       # http://127.0.0.1:8080
```

Without `TMDB_API_TOKEN` the server still runs and serves cached provider data. With it, provider data older than six hours is refreshed on request. `VISION_ADDR` and `VISION_DEFAULT_REGION` change the listen address and the fallback region.

Accounts are optional; search, resolve and playback never need one. To try them locally, start the development identity provider (`docker compose -f deploy/docker-compose.yml up -d dex`) and set:

```sh
export VISION_APP_DATABASE_URL="postgres://vision_app:vision-app-dev-only@localhost:55432/vision?sslmode=disable"
export VISION_OIDC_ISSUER="http://127.0.0.1:55556/dex"
export VISION_OIDC_CLIENT_ID="vision" VISION_OIDC_CLIENT_SECRET="vision-dev-client-secret"
export VISION_OIDC_REDIRECT_URL="http://127.0.0.1:8080/auth/callback"
```

Then choose "Sign in" and use the test account in `deploy/dex/config.yaml`. To review candidate merges (`#/review`), list reviewers' OIDC subjects in `VISION_ADMIN_SUBJECTS`; the `graph` Compose service scores candidates daily, or run `go run ./cmd/crawler candidates` (ADR 0009). The workspace (`#/me`) holds your rules, saved topics, queue, collections and notes, with JSON and Markdown export and account deletion. `vision_app` is a non-superuser role so row-level security applies; the server refuses to start with a role that bypasses it (ADR 0008).

API:

```sh
curl "http://127.0.0.1:8080/api/v1/search?q=matrix"
curl "http://127.0.0.1:8080/api/v1/resolve/<work-id>?region=TZ"
curl -N -H "Accept: text/event-stream" "http://127.0.0.1:8080/api/v1/resolve/<work-id>?region=TZ"
curl "http://127.0.0.1:8080/api/v1/search?q=matrix&lang=sw&block_domain=example.com"   # ad-hoc rules, with fallback bands
```

### Tests

```sh
go test ./...
```

Database and cache tests are skipped unless these are set. Tests need their **own** database, whose name must contain "test": some of them claim or delete rows broadly, and the test helper refuses any other database. Create it once:

```sh
docker compose -f deploy/docker-compose.yml exec -T postgres psql -U vision -d vision -c "CREATE DATABASE vision_test OWNER vision;"
MSYS_NO_PATHCONV=1 docker compose -f deploy/docker-compose.yml run --rm migrate   -path=/migrations -database="postgres://vision:vision-dev-only@postgres:5432/vision_test?sslmode=disable" up
```

```sh
export VISION_TEST_DATABASE_URL="postgres://vision:vision-dev-only@localhost:55432/vision_test?sslmode=disable"
export VISION_TEST_REDIS_URL="$VISION_REDIS_URL"
go test -p 1 ./...
```

### 4. Crawl the open web

```sh
go run ./cmd/crawler seed-peertube -limit 20     # largest healthy PeerTube instances
go run ./cmd/crawler seed-archive                # Internet Archive moving-image collections
go run ./cmd/crawler seed-site https://example.org   # a site's sitemaps, from its robots.txt
go run ./cmd/crawler crawl -workers 16           # until interrupted; add -for 10m to stop
go run ./cmd/crawler verify                      # liveness re-checks for routes due
go run ./cmd/crawler purge                       # sweep opted-out domains
go run ./cmd/crawler stats
go run ./cmd/crawler check https://archive.org/details/movies   # one URL through every gate
```

Every request the crawler makes, including sitemap, API and liveness requests, passes the clearnet gate, the opt-out registry, robots.txt for `VISIONBot`, and per-domain politeness (one request in flight, `Crawl-delay` or 1 s). Audio and video files are never downloaded. Set `VISION_REDIS_URL` so removals clear cached results immediately.

Site owners can opt out at `/optout.html` on the server.

### 5. Run the crawler continuously

The crawler, the liveness verifier and the opt-out sweep run as containers that restart after crashes and reboots (with Docker Desktop set to start on login):

```sh
docker compose -f deploy/docker-compose.yml --profile crawler up -d --build
docker compose -f deploy/docker-compose.yml logs -f crawler          # progress every 30 s
docker compose -f deploy/docker-compose.yml --profile crawler run --rm --no-deps crawler stats
docker compose -f deploy/docker-compose.yml --profile crawler stop crawler verifier sweeper embedcheck moments embeddings reranker
```

The `embedcheck` service verifies embeds in headless Chrome so that only embeds that render are offered as "Play here" (ADR 0006). To verify locally instead, and to measure how many embeds marked playable still pass:

```sh
export VISION_CHROME_PATH="C:/Program Files/Google/Chrome/Application/chrome.exe"   # any Chrome or Chromium
go run ./cmd/crawler embeds -for 10m        # verify embeds that are due
go run ./cmd/crawler embeds -audit 100      # re-check 100 playable embeds; prints the pass rate
```

The `moments` service fetches captions (PeerTube, Internet Archive, page and player tracks) and embeds 15-second windows with the local `embeddings` service (multilingual-e5-base, on an NVIDIA GPU; add `-f deploy/docker-compose.cpu.yml` on machines without one). Search results include "Moments inside videos" that play from the matching second. To run it locally and to score it:

```sh
export VISION_EMBED_URL="http://127.0.0.1:58080"   # the embeddings service
go run ./cmd/crawler moments -for 10m             # fetch captions, embed windows
go run ./cmd/crawler moments-eval                 # score docs/eval/moments.json (text-only vs hybrid)
```

Start the web server with `VISION_EMBED_URL` set to enable search by meaning; without it, moment search is text-only. Set `VISION_RERANK_URL="http://127.0.0.1:58081"` (the `reranker` service, a multilingual cross-encoder on the GPU) to rerank the best candidates; `moments-eval` then also prints a reranked run. Without it, results keep the fused order.

Seed commands work the same way inside the container, for example `... run --rm --no-deps crawler seed-peertube -limit 100`. Set `VISION_CRAWL_WORKERS` to change crawl concurrency (default 16). Logs are capped at 50 MB per service.
