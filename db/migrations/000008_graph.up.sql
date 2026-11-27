-- Phase 6: candidate edges between works, reviewed merges, and topic
-- timelines (BUILD-PLAN A9 and Phase 6; ADR 0009).

-- Normalised title key used to group possible duplicates: lower case, no
-- bracketed asides, no quality or upload noise, no trailer words, single
-- spaces. Trailer words are removed so a trailer groups with its film; the
-- scorer looks at the original titles to tell them apart.
CREATE FUNCTION vision_title_key(t TEXT) RETURNS TEXT
    LANGUAGE sql IMMUTABLE PARALLEL SAFE
    AS $$
    SELECT btrim(regexp_replace(
        regexp_replace(
            regexp_replace(lower(t), '[\(\[\{][^\)\]\}]*[\)\]\}]', ' ', 'g'),
            '\m(hd|hq|uhd|4k|8k|2160p|1080p|720p|480p|360p|full movie|full film|official|video|trailer|teaser|remastered|restored)\M', ' ', 'g'),
        '[^[:alnum:]]+', ' ', 'g'))
    $$;

CREATE INDEX canonical_works_title_key_idx ON canonical_works (vision_title_key(title));

-- How a route came to belong to its work when not by its own page: a
-- verified identifier or a reviewed merge. Ingest leaves such routes (and
-- their work's title and metadata) alone on re-crawl.
ALTER TABLE availability_routes
    ADD COLUMN linked_by TEXT CHECK (linked_by IN ('VERIFIED_ID', 'REVIEW'));

-- "Possibly the same work": a scored, explained edge awaiting review. Never
-- merged automatically (A9).
CREATE TABLE work_candidates (
    id                 UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    work_a             UUID NOT NULL REFERENCES canonical_works(id) ON DELETE CASCADE,
    work_b             UUID NOT NULL REFERENCES canonical_works(id) ON DELETE CASCADE,
    score              REAL NOT NULL CHECK (score >= 0 AND score <= 1),
    proposed_relation  TEXT NOT NULL CHECK (proposed_relation IN ('MIRROR_HOST', 'EDITION_VARIANT', 'TRAILER_CLIP', 'COMMENTARY_REVIEW')),
    evidence           JSONB NOT NULL DEFAULT '[]',
    status             TEXT NOT NULL DEFAULT 'PENDING' CHECK (status IN ('PENDING', 'CONFIRMED', 'REJECTED')),
    created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    reviewed_at        TIMESTAMPTZ,
    CHECK (work_a < work_b),
    UNIQUE (work_a, work_b)
);
CREATE INDEX work_candidates_queue_idx ON work_candidates (score DESC) WHERE status = 'PENDING';
CREATE INDEX work_candidates_b_idx ON work_candidates (work_b);

-- A merged-away work points to the work that absorbed it, so old links
-- still resolve, and keeps what is needed to undo the merge.
CREATE TABLE work_aliases (
    old_id      UUID PRIMARY KEY,
    new_id      UUID NOT NULL REFERENCES canonical_works(id) ON DELETE CASCADE,
    undo        JSONB NOT NULL,   -- the absorbed work's row, moved routes and their relations, re-pointed items and notes
    merged_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX work_aliases_new_idx ON work_aliases (new_id);

-- Catch-up checkpoints for timelines.
ALTER TABLE saved_topics ADD COLUMN last_viewed_at TIMESTAMPTZ;
