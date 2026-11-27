-- Phase 5: accounts, the intent engine's saved rules, and the personal
-- workspace (spec Pillars 3 and 8; BUILD-PLAN Phase 5; ADR 0008).
--
-- Row-level security: request handlers reach user content through the
-- vision_app role, which is not a superuser and has no BYPASSRLS, so the
-- policies below bind every query it runs. Each transaction names its user
-- with set_config('vision.user_id', ...). Table owners and superusers bypass
-- RLS, which is why the app must not use the owner role for user content.

DO $$
BEGIN
    IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'vision_app') THEN
        -- Development password only; production sets its own with ALTER ROLE.
        CREATE ROLE vision_app LOGIN PASSWORD 'vision-app-dev-only'
            NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE;
    END IF;
END
$$;

CREATE FUNCTION vision_current_user() RETURNS UUID
    LANGUAGE sql STABLE
    AS $$ SELECT NULLIF(current_setting('vision.user_id', true), '')::uuid $$;

-- Identity. Only the OIDC issuer and subject identify a user; no email is stored.
CREATE TABLE users (
    id             UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    issuer         TEXT NOT NULL,
    subject        TEXT NOT NULL,
    display_name   TEXT,
    rules          JSONB NOT NULL DEFAULT '{}',   -- saved default exclusions (internal/rules)
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_login_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (issuer, subject)
);

-- Server-side sessions: the cookie holds a random token; only its SHA-256 is stored.
CREATE TABLE sessions (
    token_hash    BYTEA PRIMARY KEY,
    user_id       UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_seen_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at    TIMESTAMPTZ NOT NULL
);
CREATE INDEX sessions_user_idx ON sessions (user_id);
CREATE INDEX sessions_expiry_idx ON sessions (expires_at);

-- In-flight sign-ins (authorization code + PKCE), valid for minutes.
CREATE TABLE auth_requests (
    state          TEXT PRIMARY KEY,
    code_verifier  TEXT NOT NULL,
    nonce          TEXT NOT NULL,
    return_to      TEXT NOT NULL DEFAULT '/',
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE saved_topics (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id     UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    name        TEXT NOT NULL CHECK (length(name) BETWEEN 1 AND 200),
    query       TEXT NOT NULL CHECK (length(query) BETWEEN 1 AND 300),
    search      TEXT NOT NULL DEFAULT 'titles' CHECK (search IN ('titles', 'moments')),
    rules       JSONB NOT NULL DEFAULT '{}',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX saved_topics_user_idx ON saved_topics (user_id);

CREATE TABLE collections (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id     UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    kind        TEXT NOT NULL CHECK (kind IN ('QUEUE', 'COLLECTION')),
    name        TEXT NOT NULL CHECK (length(name) BETWEEN 1 AND 200),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX collections_user_idx ON collections (user_id);
CREATE UNIQUE INDEX collections_one_queue ON collections (user_id) WHERE kind = 'QUEUE';

-- Items and notes keep a snapshot (title, page URL, domain) and point at the
-- canonical work, so they survive when a route dies or is removed: the
-- route reference is cleared and a live route of the same work is found on
-- read (spec Pillar 8).
CREATE TABLE collection_items (
    id             UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    collection_id  UUID NOT NULL REFERENCES collections(id) ON DELETE CASCADE,
    user_id        UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    position       INT NOT NULL,
    work_id        UUID REFERENCES canonical_works(id) ON DELETE SET NULL,
    route_id       UUID REFERENCES availability_routes(id) ON DELETE SET NULL,
    title          TEXT NOT NULL CHECK (length(title) <= 500),
    page_url       TEXT NOT NULL CHECK (length(page_url) <= 2048),
    domain         TEXT NOT NULL,
    start_ms       INT CHECK (start_ms >= 0),
    added_at       TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX collection_items_collection_idx ON collection_items (collection_id, position);
CREATE INDEX collection_items_user_idx ON collection_items (user_id);
CREATE INDEX collection_items_route_idx ON collection_items (route_id);
CREATE INDEX collection_items_work_idx ON collection_items (work_id);

CREATE TABLE notes (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id     UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    work_id     UUID REFERENCES canonical_works(id) ON DELETE SET NULL,
    route_id    UUID REFERENCES availability_routes(id) ON DELETE SET NULL,
    title       TEXT NOT NULL CHECK (length(title) <= 500),
    page_url    TEXT NOT NULL CHECK (length(page_url) <= 2048),
    domain      TEXT NOT NULL,
    start_ms    INT CHECK (start_ms >= 0),
    body        TEXT NOT NULL CHECK (length(body) BETWEEN 1 AND 10000),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX notes_user_idx ON notes (user_id, created_at);
CREATE INDEX notes_work_idx ON notes (work_id);
CREATE INDEX notes_route_idx ON notes (route_id);

-- Row-level security on every user table. It binds vision_app; the owner
-- role (migrations, crawler, the sign-in service's session lookups) is not
-- subject to it, and must never serve user content to requests.
ALTER TABLE users            ENABLE ROW LEVEL SECURITY;
ALTER TABLE sessions         ENABLE ROW LEVEL SECURITY;
ALTER TABLE saved_topics     ENABLE ROW LEVEL SECURITY;
ALTER TABLE collections      ENABLE ROW LEVEL SECURITY;
ALTER TABLE collection_items ENABLE ROW LEVEL SECURITY;
ALTER TABLE notes            ENABLE ROW LEVEL SECURITY;

CREATE POLICY own_row ON users        TO vision_app USING (id = vision_current_user()) WITH CHECK (id = vision_current_user());
CREATE POLICY own_row ON sessions     TO vision_app USING (user_id = vision_current_user());
CREATE POLICY own_row ON saved_topics TO vision_app USING (user_id = vision_current_user()) WITH CHECK (user_id = vision_current_user());
CREATE POLICY own_row ON collections  TO vision_app USING (user_id = vision_current_user()) WITH CHECK (user_id = vision_current_user());
CREATE POLICY own_row ON notes        TO vision_app USING (user_id = vision_current_user()) WITH CHECK (user_id = vision_current_user());
-- An item must belong to the user and sit in one of the user's collections.
CREATE POLICY own_row ON collection_items TO vision_app
    USING (user_id = vision_current_user())
    WITH CHECK (user_id = vision_current_user()
                AND EXISTS (SELECT 1 FROM collections c WHERE c.id = collection_id AND c.user_id = vision_current_user()));

GRANT SELECT, UPDATE, DELETE ON users TO vision_app;
GRANT SELECT, DELETE ON sessions TO vision_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON saved_topics, collections, collection_items, notes TO vision_app;
-- Read-only catalogue access, to re-resolve items and notes to live routes.
GRANT SELECT ON canonical_works, availability_routes TO vision_app;
GRANT EXECUTE ON FUNCTION vision_current_user() TO vision_app;
