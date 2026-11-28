-- Phase 7: the browser companion (BUILD-PLAN Phase 7; ADR 0010).
--
-- The extension cannot rely on the session cookie: requests from an extension
-- are cross-site to VISION, and cookies would make them forgeable. Instead a
-- signed-in user connects the extension once and it receives its own bearer
-- token. As with sessions, only the token's SHA-256 is stored. Tokens are
-- identity data, reached through the owner role like sessions, and are
-- deleted with the account.
CREATE TABLE companion_tokens (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    token_hash    BYTEA NOT NULL UNIQUE,
    user_id       UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    label         TEXT NOT NULL CHECK (length(label) BETWEEN 1 AND 80),
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_used_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at    TIMESTAMPTZ NOT NULL
);
CREATE INDEX companion_tokens_user_idx ON companion_tokens (user_id);
CREATE INDEX companion_tokens_expiry_idx ON companion_tokens (expires_at);
