package ingest

import (
	"context"
	"fmt"
	"time"
)

// EmbedRecheck is how often verified embeds are checked again (ADR 0006).
const EmbedRecheck = 14 * 24 * time.Hour

// EmbedRoute is a route whose embed needs (re)verification.
type EmbedRoute struct {
	ID           string
	WorkID       string
	EmbedURL     string
	PlaybackMode string
}

// EmbedsDue returns live routes with an embed URL that were never checked or
// were checked longer than recheck ago; never-checked routes come first.
func (s *Store) EmbedsDue(ctx context.Context, recheck time.Duration, limit int) ([]EmbedRoute, error) {
	// At most 3 per domain per batch: checks on one host are serialised by
	// politeness, so a batch from a single host would idle the other tabs.
	rows, err := s.db.Query(ctx, `
		SELECT id::text, work_id::text, embed_url, playback_mode FROM (
			SELECT id, work_id, embed_url, playback_mode, embed_checked_at,
			       row_number() OVER (PARTITION BY source_domain ORDER BY embed_checked_at NULLS FIRST) AS rn
			FROM availability_routes
			WHERE embed_url IS NOT NULL AND is_alive
			  AND (embed_checked_at IS NULL OR embed_checked_at < NOW() - make_interval(secs => $1))
		) due
		WHERE rn <= 3
		ORDER BY embed_checked_at NULLS FIRST
		LIMIT $2`, recheck.Seconds(), limit)
	if err != nil {
		return nil, fmt.Errorf("ingest: embeds due: %w", err)
	}
	defer rows.Close()
	var out []EmbedRoute
	for rows.Next() {
		var r EmbedRoute
		if err := rows.Scan(&r.ID, &r.WorkID, &r.EmbedURL, &r.PlaybackMode); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// RecordEmbedCheck stores a check result. mode is the new playback mode; an
// empty mode means inconclusive: the mode is kept and the route becomes due
// again after retryIn rather than after the full re-check interval.
func (s *Store) RecordEmbedCheck(ctx context.Context, routeID, result, mode string, recheck, retryIn time.Duration) error {
	var err error
	if mode == "" {
		_, err = s.db.Exec(ctx, `
			UPDATE availability_routes
			SET embed_check_result = $2,
			    embed_checked_at = NOW() - make_interval(secs => $3) + make_interval(secs => $4)
			WHERE id = $1`, routeID, result, recheck.Seconds(), retryIn.Seconds())
	} else {
		_, err = s.db.Exec(ctx, `
			UPDATE availability_routes
			SET embed_check_result = $2, playback_mode = $3, embed_checked_at = NOW()
			WHERE id = $1`, routeID, result, mode)
	}
	if err != nil {
		return fmt.Errorf("ingest: record embed check: %w", err)
	}
	return nil
}

// EmbedStats counts routes by playback mode, and verified routes by last result.
func (s *Store) EmbedStats(ctx context.Context) (map[string]int64, error) {
	rows, err := s.db.Query(ctx, `
		SELECT 'mode_' || lower(playback_mode), count(*) FROM availability_routes WHERE is_alive GROUP BY playback_mode
		UNION ALL
		SELECT 'result_' || lower(embed_check_result), count(*) FROM availability_routes
		WHERE embed_check_result IS NOT NULL GROUP BY embed_check_result`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var k string
		var n int64
		if err := rows.Scan(&k, &n); err != nil {
			return nil, err
		}
		out[k] = n
	}
	return out, rows.Err()
}

// InlineSample returns a random sample of routes currently marked playable
// inline, for auditing that verified embeds still play.
func (s *Store) InlineSample(ctx context.Context, limit int) ([]EmbedRoute, error) {
	rows, err := s.db.Query(ctx, `
		SELECT id::text, work_id::text, embed_url, playback_mode
		FROM availability_routes
		WHERE playback_mode = 'INLINE_SANDBOX' AND embed_url IS NOT NULL AND is_alive
		ORDER BY random() LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("ingest: inline sample: %w", err)
	}
	defer rows.Close()
	var out []EmbedRoute
	for rows.Next() {
		var r EmbedRoute
		if err := rows.Scan(&r.ID, &r.WorkID, &r.EmbedURL, &r.PlaybackMode); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
