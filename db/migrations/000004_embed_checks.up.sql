-- Phase 3: embed verification (BUILD-PLAN A2, ADR 0006).

ALTER TABLE availability_routes
    ADD COLUMN embed_checked_at   TIMESTAMPTZ,
    ADD COLUMN embed_check_result TEXT
        CHECK (embed_check_result IN ('OK', 'XFO_DENY', 'CSP_FRAME_ANCESTORS', 'HTTP_ERROR', 'LOAD_FAILED',
                                      'PLAYER_ERROR', 'NO_PLAYER', 'TIMEOUT', 'BLOCKED', 'INSECURE'));

-- Routes waiting for a first check, and verified routes due for a re-check.
CREATE INDEX availability_routes_embed_due_idx
    ON availability_routes (embed_checked_at NULLS FIRST)
    WHERE embed_url IS NOT NULL AND is_alive;
