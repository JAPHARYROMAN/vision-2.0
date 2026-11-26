# VISION

A neutral, clearnet-only media index and universal availability resolver.

- Product and architecture spec: [docs/VISION-2.0-Founding-Architecture.md](docs/VISION-2.0-Founding-Architecture.md)
- Technical review and build plan: [docs/BUILD-PLAN.md](docs/BUILD-PLAN.md)
- Decision records: [docs/adr/](docs/adr/)

## Status

Phase 0 (foundations) of the build plan.

| Piece | Where |
|---|---|
| Clearnet gate: scheme/port rules, darknet and gateway blocking, DNS + CIDR validation with IP pinning, redirect re-checks | `internal/netgate` |
| robots.txt per RFC 9309, cached for 24 hours | `internal/robots` |
| Domain policy store: opt-outs, darknet blocks, persisted robots.txt | `internal/domainpolicy` |
| Core schema, including the drafted `media_moments` columns and `moment_windows` | `db/migrations` |
| One-URL gate check and fetch | `cmd/crawler` |

## Development

Requires Go 1.25+. Docker is needed only for the database.

Run the tests (database tests are skipped without a database):

```sh
go test ./...
```

Check a single URL against every gate:

```sh
go run ./cmd/crawler check https://archive.org/details/movies
```

Start Postgres (with pgvector) and Valkey, then apply migrations:

```sh
docker compose -f deploy/docker-compose.yml up -d
docker compose -f deploy/docker-compose.yml run --rm migrate
```

Run the database tests and use the database from the crawler:

```sh
export VISION_TEST_DATABASE_URL="postgres://vision:vision-dev-only@localhost:55432/vision?sslmode=disable"
export VISION_DATABASE_URL="$VISION_TEST_DATABASE_URL"
go test ./...
```

The credentials in `deploy/docker-compose.yml` are for local development only, and the ports are bound to 127.0.0.1. Postgres listens on 55432 and Valkey on 56379 by default to avoid clashing with local installs; override with `VISION_PG_PORT` and `VISION_REDIS_PORT`.
