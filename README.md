# VISION

A neutral, clearnet-only media index and universal availability resolver.

- Product and architecture spec: [docs/VISION-2.0-Founding-Architecture.md](docs/VISION-2.0-Founding-Architecture.md)
- Technical review and build plan: [docs/BUILD-PLAN.md](docs/BUILD-PLAN.md)
- Decision records: [docs/adr/](docs/adr/)

## Status

Phases 0 and 1 of the build plan are done.

| Piece | Where |
|---|---|
| Clearnet gate: scheme/port rules, darknet and gateway blocking, DNS + CIDR validation with IP pinning, redirect re-checks | `internal/netgate` |
| robots.txt per RFC 9309, cached for 24 hours | `internal/robots` |
| Domain policy store: opt-outs, darknet blocks, persisted robots.txt | `internal/domainpolicy` |
| Schema migrations | `db/migrations` |
| TMDB client: popular titles, details, watch providers | `internal/tmdb` |
| Catalog: canonical works, title search, commercial availability, TMDB import | `internal/catalog` |
| Availability resolver: Redis L1 cache, 6 h commercial tier, open-web tier, streaming | `internal/resolver` |
| HTTP API with Server-Sent Events, plus the web app | `internal/api`, `web/` |
| Server and importer | `cmd/resolver` |
| One-URL gate check and fetch | `cmd/crawler` |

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

API:

```sh
curl "http://127.0.0.1:8080/api/v1/search?q=matrix"
curl "http://127.0.0.1:8080/api/v1/resolve/<work-id>?region=TZ"
curl -N -H "Accept: text/event-stream" "http://127.0.0.1:8080/api/v1/resolve/<work-id>?region=TZ"
```

### Tests

```sh
go test ./...
```

Database and cache tests are skipped unless these are set:

```sh
export VISION_TEST_DATABASE_URL="$VISION_DATABASE_URL"
export VISION_TEST_REDIS_URL="$VISION_REDIS_URL"
```

### Crawler gate check

```sh
go run ./cmd/crawler check https://archive.org/details/movies
```
