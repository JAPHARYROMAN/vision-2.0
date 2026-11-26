DROP TABLE IF EXISTS commercial_fetches;
DROP TABLE IF EXISTS commercial_availability;
DROP TABLE IF EXISTS commercial_providers;
ALTER TABLE canonical_works DROP COLUMN IF EXISTS popularity;
DROP INDEX IF EXISTS canonical_works_title_trgm_idx;
DROP INDEX IF EXISTS canonical_works_tmdb_uidx;
