DROP INDEX IF EXISTS availability_routes_embed_due_idx;
ALTER TABLE availability_routes
    DROP COLUMN IF EXISTS embed_check_result,
    DROP COLUMN IF EXISTS embed_checked_at;
