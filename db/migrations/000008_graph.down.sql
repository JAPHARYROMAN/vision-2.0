ALTER TABLE saved_topics DROP COLUMN IF EXISTS last_viewed_at;
DROP TABLE IF EXISTS work_aliases, work_candidates;
ALTER TABLE availability_routes DROP COLUMN IF EXISTS linked_by;
DROP INDEX IF EXISTS canonical_works_title_key_idx;
DROP FUNCTION IF EXISTS vision_title_key(TEXT);
