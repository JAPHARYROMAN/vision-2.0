-- Phase 1: title search and the commercial-registry tier of the resolver
-- (spec Section 7, "Commercial Registries", 6 hour TTL).

CREATE EXTENSION IF NOT EXISTS pg_trgm;

-- One canonical work per TMDB id and type. TMDB movie and TV ids are separate
-- namespaces, so the type is part of the key.
CREATE UNIQUE INDEX canonical_works_tmdb_uidx
    ON canonical_works (work_type, (external_ids->>'tmdb'))
    WHERE external_ids ? 'tmdb';

-- Fuzzy title search.
CREATE INDEX canonical_works_title_trgm_idx
    ON canonical_works USING GIN (lower(title) gin_trgm_ops);

-- Ranking signal for search and catalogue imports.
ALTER TABLE canonical_works
    ADD COLUMN popularity REAL NOT NULL DEFAULT 0;

-- Streaming services, rental stores and broadcasters, as listed by TMDB.
CREATE TABLE commercial_providers (
    provider_id   INT PRIMARY KEY,                -- TMDB provider id
    name          TEXT NOT NULL,
    logo_path     TEXT,                           -- path on image.tmdb.org
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- Where a work is available commercially, per region and access type.
CREATE TABLE commercial_availability (
    work_id          UUID NOT NULL REFERENCES canonical_works(id) ON DELETE CASCADE,
    region           TEXT NOT NULL CHECK (region ~ '^[A-Z]{2}$'),
    provider_id      INT NOT NULL REFERENCES commercial_providers(provider_id),
    access_type      TEXT NOT NULL
                     CHECK (access_type IN ('SUBSCRIPTION', 'AD_SUPPORTED', 'FREE_OPEN', 'RENT', 'BUY')),
    display_priority INT NOT NULL DEFAULT 0,
    PRIMARY KEY (work_id, region, provider_id, access_type)
);

CREATE INDEX commercial_availability_region_idx ON commercial_availability (work_id, region);

-- One row per work: when its provider data was last fetched (the 6 h cache
-- clock), and TMDB's per-region watch page links, which carry the required
-- JustWatch attribution.
CREATE TABLE commercial_fetches (
    work_id      UUID PRIMARY KEY REFERENCES canonical_works(id) ON DELETE CASCADE,
    fetched_at   TIMESTAMPTZ NOT NULL,
    region_links JSONB NOT NULL DEFAULT '{}'      -- {"US": "https://www.themoviedb.org/movie/603-the-matrix/watch?locale=US", ...}
);
