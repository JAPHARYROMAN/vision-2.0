DROP TABLE IF EXISTS optout_requests;
DROP INDEX IF EXISTS canonical_works_wikidata_idx;
DROP INDEX IF EXISTS canonical_works_imdb_idx;
DROP INDEX IF EXISTS availability_routes_verify_idx;
ALTER TABLE availability_routes
    DROP COLUMN IF EXISTS caption_tracks,
    DROP COLUMN IF EXISTS last_failure_at,
    DROP COLUMN IF EXISTS first_seen_at,
    DROP COLUMN IF EXISTS discovered_via;
DROP TABLE IF EXISTS crawl_frontier;
