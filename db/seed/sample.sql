-- Sample data for local development without TMDB credentials.
--
-- The provider names are fictional ("Sample ...") so nothing here can be
-- mistaken for real availability. Run `resolver import` with a TMDB token to
-- load real data; it does not touch these rows except where TMDB ids match.
--
-- Apply:
--   docker compose -f deploy/docker-compose.yml exec -T postgres \
--     psql -U vision -d vision < db/seed/sample.sql

BEGIN;

INSERT INTO domain_policies (domain) VALUES ('archive.org') ON CONFLICT DO NOTHING;

INSERT INTO commercial_providers (provider_id, name) VALUES
    (-1, 'Sample Streaming'),
    (-2, 'Sample Video Store'),
    (-3, 'Sample Free TV')
ON CONFLICT (provider_id) DO UPDATE SET name = EXCLUDED.name;

WITH w AS (
    INSERT INTO canonical_works (id, work_type, title, release_year, runtime_sec, external_ids, metadata, popularity)
    VALUES ('11111111-1111-4111-8111-111111111111', 'MOVIE', 'The Matrix', 1999, 8160,
            '{"tmdb": 603, "imdb": "tt0133093"}',
            '{"overview": "Sample entry. A computer hacker learns about the true nature of his reality."}', 80)
    ON CONFLICT (id) DO UPDATE SET title = EXCLUDED.title
    RETURNING id
)
INSERT INTO commercial_availability (work_id, region, provider_id, access_type, display_priority)
SELECT w.id, v.region, v.provider_id, v.access_type, v.prio
FROM w, (VALUES ('US', -1, 'SUBSCRIPTION', 1), ('US', -2, 'RENT', 2), ('US', -2, 'BUY', 2),
                ('TZ', -3, 'AD_SUPPORTED', 1)) AS v(region, provider_id, access_type, prio)
ON CONFLICT DO NOTHING;

INSERT INTO commercial_fetches (work_id, fetched_at, region_links)
VALUES ('11111111-1111-4111-8111-111111111111', NOW(), '{}')
ON CONFLICT (work_id) DO UPDATE SET fetched_at = NOW();

-- A public-domain film with an open-web route (no TMDB id, so the
-- commercial tier is not applicable).
INSERT INTO canonical_works (id, work_type, title, release_year, runtime_sec, external_ids, metadata, popularity)
VALUES ('22222222-2222-4222-8222-222222222222', 'MOVIE', 'Night of the Living Dead', 1968, 5760,
        '{"imdb": "tt0063350"}', '{"overview": "Sample entry. A public-domain horror film."}', 40)
ON CONFLICT (id) DO NOTHING;

INSERT INTO availability_routes (work_id, source_domain, page_url, relation_type, access_type, playback_mode)
VALUES ('22222222-2222-4222-8222-222222222222', 'archive.org',
        'https://archive.org/details/night_of_the_living_dead', 'FULL_WORK', 'PUBLIC_DOMAIN', 'EMBED_UNVERIFIED')
ON CONFLICT (page_url) DO NOTHING;

COMMIT;
