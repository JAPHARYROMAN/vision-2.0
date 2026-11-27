-- The vision_app role is cluster-wide (shared with other databases), so it is
-- left in place; only this database's objects and grants are removed.
REVOKE SELECT ON canonical_works, availability_routes FROM vision_app;
DROP TABLE IF EXISTS notes, collection_items, collections, saved_topics, auth_requests, sessions, users;
DROP FUNCTION IF EXISTS vision_current_user();
