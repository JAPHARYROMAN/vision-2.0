DROP INDEX IF EXISTS moment_windows_unembedded_idx;
DROP INDEX IF EXISTS moment_windows_text_tsv_idx;
ALTER TABLE moment_windows DROP COLUMN IF EXISTS auto_generated, DROP COLUMN IF EXISTS text_tsv;
DROP INDEX IF EXISTS availability_routes_captions_due_idx;
ALTER TABLE availability_routes
    DROP COLUMN IF EXISTS caption_cues,
    DROP COLUMN IF EXISTS captions_status,
    DROP COLUMN IF EXISTS captions_checked_at;
DELETE FROM media_moments WHERE source_kind = 'TTML_CAPTION';
ALTER TABLE media_moments DROP COLUMN IF EXISTS auto_generated;
ALTER TABLE media_moments DROP CONSTRAINT IF EXISTS media_moments_source_kind_check;
ALTER TABLE media_moments
    ADD CONSTRAINT media_moments_source_kind_check CHECK (source_kind IN ('CHAPTER', 'VTT_CAPTION', 'SRT_CAPTION'));
