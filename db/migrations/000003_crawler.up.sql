-- Phase 2: open-web crawler, liveness checks and the domain opt-out registry.

-- Durable crawl frontier (ADR 0005). Claimed with row locks and a lease, so
-- crashed workers release their URLs automatically when the lease expires.
CREATE TABLE crawl_frontier (
    url                  TEXT PRIMARY KEY,
    domain               TEXT NOT NULL,
    kind                 TEXT NOT NULL
                         CHECK (kind IN ('SITEMAP', 'PAGE', 'PEERTUBE_INSTANCE', 'IA_COLLECTION')),
    priority             SMALLINT NOT NULL DEFAULT 5 CHECK (priority BETWEEN 0 AND 9), -- 0 = most urgent
    next_fetch_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    lease_until          TIMESTAMPTZ,
    recrawl_interval_sec INT NOT NULL DEFAULT 86400 CHECK (recrawl_interval_sec > 0),
    last_fetched_at      TIMESTAMPTZ,
    last_status          INT,
    etag                 TEXT,
    last_modified        TEXT,
    content_hash         BYTEA,
    cursor               TEXT,          -- pagination state for API sources
    fail_count           INT NOT NULL DEFAULT 0,
    discovered_from      TEXT,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX crawl_frontier_due_idx    ON crawl_frontier (priority, next_fetch_at);
CREATE INDEX crawl_frontier_domain_idx ON crawl_frontier (domain);

-- Route provenance and liveness bookkeeping.
ALTER TABLE availability_routes
    ADD COLUMN discovered_via TEXT NOT NULL DEFAULT 'UNKNOWN'
        CHECK (discovered_via IN ('UNKNOWN', 'JSON_LD', 'OPEN_GRAPH', 'VIDEO_TAG', 'IFRAME', 'OEMBED',
                                  'VIDEO_SITEMAP', 'PEERTUBE_API', 'IA_API')),
    ADD COLUMN first_seen_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    ADD COLUMN last_failure_at TIMESTAMPTZ,
    -- Public caption/subtitle files seen at crawl time: [{"url": ..., "lang": ..., "kind": ...}].
    -- Phase 4 parses them into media_moments.
    ADD COLUMN caption_tracks JSONB NOT NULL DEFAULT '[]';

CREATE INDEX availability_routes_verify_idx ON availability_routes (last_verified_at) WHERE is_alive;

-- One WEB_VIDEO work per page when nothing verified links it to a canonical work.
CREATE INDEX canonical_works_imdb_idx     ON canonical_works ((external_ids->>'imdb'))     WHERE external_ids ? 'imdb';
CREATE INDEX canonical_works_wikidata_idx ON canonical_works ((external_ids->>'wikidata')) WHERE external_ids ? 'wikidata';

-- Domain Rejection Registry: self-service opt-out requests awaiting proof of
-- control (DNS TXT record or a file under /.well-known/).
CREATE TABLE optout_requests (
    domain       TEXT PRIMARY KEY,
    token        TEXT NOT NULL,
    reason       TEXT,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    verified_at  TIMESTAMPTZ,
    method       TEXT CHECK (method IN ('DNS_TXT', 'WELL_KNOWN_FILE'))
);
