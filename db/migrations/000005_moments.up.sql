-- Phase 4: moment search (spec Pillar 5; BUILD-PLAN A4, A6).

ALTER TABLE media_moments DROP CONSTRAINT IF EXISTS media_moments_source_kind_check;
ALTER TABLE media_moments
    ADD CONSTRAINT media_moments_source_kind_check
        CHECK (source_kind IN ('CHAPTER', 'VTT_CAPTION', 'SRT_CAPTION', 'TTML_CAPTION')),
    ADD COLUMN auto_generated BOOLEAN NOT NULL DEFAULT FALSE;  -- machine transcription (ASR)

-- Caption fetching bookkeeping per route.
ALTER TABLE availability_routes
    ADD COLUMN captions_checked_at TIMESTAMPTZ,
    ADD COLUMN captions_status TEXT CHECK (captions_status IN ('OK', 'NONE', 'ERROR', 'BLOCKED')),
    ADD COLUMN caption_cues INT NOT NULL DEFAULT 0;

CREATE INDEX availability_routes_captions_due_idx
    ON availability_routes (captions_checked_at NULLS FIRST) WHERE is_alive;

-- Windows carry their own lexical index so hybrid ranking works on one unit.
ALTER TABLE moment_windows
    ADD COLUMN text_tsv TSVECTOR GENERATED ALWAYS AS (to_tsvector('simple', text)) STORED,
    ADD COLUMN auto_generated BOOLEAN NOT NULL DEFAULT FALSE;

CREATE INDEX moment_windows_text_tsv_idx ON moment_windows USING GIN (text_tsv);
-- The embedder's queue: windows still waiting for a vector.
CREATE INDEX moment_windows_unembedded_idx ON moment_windows (created_at) WHERE embedding IS NULL;
