-- VISION 2.0 core schema.
-- Source: docs/VISION-2.0-Founding-Architecture.md Section 8, with the Phase 0
-- additions from docs/BUILD-PLAN.md (A2, A3, A5, A6).

CREATE EXTENSION IF NOT EXISTS vector;

-- 1. Domain Governance (Clearnet Opt-Outs, Darknet Blocks & Politeness)
CREATE TABLE domain_policies (
    domain            TEXT PRIMARY KEY,
    status            TEXT NOT NULL DEFAULT 'ALLOWED'
                      CHECK (status IN ('ALLOWED', 'OPTED_OUT', 'DARKNET_BLOCKED')),
    robots_txt_raw    TEXT,
    robots_status     INT,                          -- HTTP status of the last robots.txt fetch (RFC 9309 section 2.3.1)
    robots_cached_at  TIMESTAMPTZ,
    crawl_delay_ms    INT NOT NULL DEFAULT 1000 CHECK (crawl_delay_ms >= 0),
    opt_out_reason    TEXT,
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- 2. Canonical Media Works (Movies, Series, Episodes & Web Videos)
CREATE TABLE canonical_works (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    work_type         TEXT NOT NULL
                      CHECK (work_type IN ('MOVIE', 'SERIES', 'EPISODE', 'WEB_VIDEO')),
    title             TEXT NOT NULL,
    release_year      INT,
    runtime_sec       INT,
    external_ids      JSONB NOT NULL DEFAULT '{}',  -- {"imdb": "tt...", "tmdb": 12345, "wikidata": "Q..."}
    metadata          JSONB NOT NULL DEFAULT '{}',
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX canonical_works_external_ids_idx ON canonical_works USING GIN (external_ids);

-- 3. Discovered Surface-Web Availability Routes & Embed Endpoints
CREATE TABLE availability_routes (
    id                   UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    work_id              UUID NOT NULL REFERENCES canonical_works(id) ON DELETE CASCADE,
    source_domain        TEXT NOT NULL REFERENCES domain_policies(domain),
    page_url             TEXT NOT NULL UNIQUE,
    embed_url            TEXT,
    relation_type        TEXT NOT NULL
                         CHECK (relation_type IN ('FULL_WORK', 'MIRROR_HOST', 'EDITION_VARIANT',
                                                  'TRAILER_CLIP', 'COMMENTARY_REVIEW')),
    access_type          TEXT NOT NULL
                         CHECK (access_type IN ('FREE_OPEN', 'PUBLIC_DOMAIN', 'CREATOR_DIRECT',
                                                'AD_SUPPORTED', 'SUBSCRIPTION', 'RENT', 'BUY')),
    -- BUILD-PLAN A2: header probing alone cannot prove an embed plays.
    playback_mode        TEXT NOT NULL DEFAULT 'EMBED_UNVERIFIED'
                         CHECK (playback_mode IN ('INLINE_SANDBOX', 'EXTERNAL_HANDOFF', 'EMBED_UNVERIFIED')),
    -- BUILD-PLAN A5: how the shell can jump to a timestamp on this route.
    seek_capability      TEXT NOT NULL DEFAULT 'NONE'
                         CHECK (seek_capability IN ('URL_PARAM', 'PLAYER_API', 'NONE')),
    regions              TEXT[] NOT NULL DEFAULT '{GLOBAL}',
    price_info           JSONB,
    audio_langs          TEXT[] NOT NULL DEFAULT '{}',
    subtitle_langs       TEXT[] NOT NULL DEFAULT '{}',
    is_alive             BOOLEAN NOT NULL DEFAULT TRUE,
    -- BUILD-PLAN A3: only mark dead after repeated failures spread over time.
    consecutive_failures INT NOT NULL DEFAULT 0 CHECK (consecutive_failures >= 0),
    last_verified_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX availability_routes_work_idx   ON availability_routes (work_id) WHERE is_alive;
CREATE INDEX availability_routes_domain_idx ON availability_routes (source_domain);

-- 4. Moment-Level Caption & Chapter Segments (No Video Storage)
-- Columns after start_ms are the drafted completion of the truncated source table.
CREATE TABLE media_moments (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    route_id          UUID NOT NULL REFERENCES availability_routes(id) ON DELETE CASCADE,
    source_kind       TEXT NOT NULL CHECK (source_kind IN ('CHAPTER', 'VTT_CAPTION', 'SRT_CAPTION')),
    lang              TEXT NOT NULL,
    start_ms          INT NOT NULL CHECK (start_ms >= 0),
    end_ms            INT,
    text              TEXT NOT NULL,
    segment_index     INT NOT NULL,
    source_url        TEXT,
    text_tsv          TSVECTOR GENERATED ALWAYS AS (to_tsvector('simple', text)) STORED,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (end_ms IS NULL OR end_ms >= start_ms),
    UNIQUE (route_id, source_kind, lang, start_ms)
);

CREATE INDEX media_moments_route_time_idx ON media_moments (route_id, start_ms);
CREATE INDEX media_moments_text_tsv_idx   ON media_moments USING GIN (text_tsv);

-- 5. Moment windows for semantic search (BUILD-PLAN A6).
-- Embeddings live on ~30 s overlapping windows, not on single caption lines.
CREATE TABLE moment_windows (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    route_id          UUID NOT NULL REFERENCES availability_routes(id) ON DELETE CASCADE,
    lang              TEXT NOT NULL,
    start_ms          INT NOT NULL CHECK (start_ms >= 0),
    end_ms            INT NOT NULL,
    text              TEXT NOT NULL,
    embedding         HALFVEC(384),                 -- NULL until the embedder runs; dimension follows the model
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (end_ms >= start_ms),
    UNIQUE (route_id, lang, start_ms)
);

CREATE INDEX moment_windows_route_time_idx ON moment_windows (route_id, start_ms);
CREATE INDEX moment_windows_embedding_idx  ON moment_windows USING hnsw (embedding halfvec_cosine_ops);
