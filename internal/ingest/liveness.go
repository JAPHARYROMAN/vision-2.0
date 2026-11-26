package ingest

import (
	"context"
	"fmt"
	"time"
)

// Liveness bookkeeping (BUILD-PLAN A3): a route is only marked dead after
// repeated failures spread over time, never on one bad answer.
const (
	// FailureSpacing is the minimum gap between two counted failures.
	FailureSpacing = 6 * time.Hour
	// DeadAfterDefinitive is the failure count that kills a route when the
	// answer came from an authoritative API (oEmbed, metadata API).
	DeadAfterDefinitive = 2
	// DeadAfterHeuristic is the count when the answer was a page heuristic.
	DeadAfterHeuristic = 3
)

// DueRoute is a route waiting for a liveness check.
type DueRoute struct {
	ID       string
	WorkID   string
	PageURL  string
	EmbedURL string
}

// RoutesDue returns live routes last verified before olderThan ago, oldest first.
func (s *Store) RoutesDue(ctx context.Context, olderThan time.Duration, limit int) ([]DueRoute, error) {
	rows, err := s.db.Query(ctx, `
		SELECT id::text, work_id::text, page_url, COALESCE(embed_url, '')
		FROM availability_routes
		WHERE is_alive AND last_verified_at < NOW() - make_interval(secs => $1)
		ORDER BY last_verified_at
		LIMIT $2`, olderThan.Seconds(), limit)
	if err != nil {
		return nil, fmt.Errorf("ingest: routes due: %w", err)
	}
	defer rows.Close()
	var out []DueRoute
	for rows.Next() {
		var r DueRoute
		if err := rows.Scan(&r.ID, &r.WorkID, &r.PageURL, &r.EmbedURL); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// RecordAlive resets a route's failure count.
func (s *Store) RecordAlive(ctx context.Context, routeID string) error {
	_, err := s.db.Exec(ctx, `
		UPDATE availability_routes SET consecutive_failures = 0, last_verified_at = NOW() WHERE id = $1`, routeID)
	return err
}

// RecordFailure counts a failed check. Failures closer together than
// FailureSpacing count once. It reports whether the route is now dead.
func (s *Store) RecordFailure(ctx context.Context, routeID string, definitive bool) (dead bool, err error) {
	threshold := DeadAfterHeuristic
	if definitive {
		threshold = DeadAfterDefinitive
	}
	var alive bool
	err = s.db.QueryRow(ctx, `
		WITH counted AS (
			SELECT id,
			       (last_failure_at IS NULL OR last_failure_at < NOW() - make_interval(secs => $2)) AS counts
			FROM availability_routes WHERE id = $1
		)
		UPDATE availability_routes r
		SET consecutive_failures = r.consecutive_failures + CASE WHEN c.counts THEN 1 ELSE 0 END,
		    last_failure_at      = CASE WHEN c.counts THEN NOW() ELSE r.last_failure_at END,
		    last_verified_at     = NOW(),
		    is_alive             = (r.consecutive_failures + CASE WHEN c.counts THEN 1 ELSE 0 END) < $3
		FROM counted c WHERE r.id = c.id
		RETURNING r.is_alive`, routeID, FailureSpacing.Seconds(), threshold).Scan(&alive)
	if err != nil {
		return false, fmt.Errorf("ingest: record failure: %w", err)
	}
	return !alive, nil
}

// RecordUnknown retries an inconclusive check after retryIn instead of
// waiting for the full verification interval.
func (s *Store) RecordUnknown(ctx context.Context, routeID string, verifyEvery, retryIn time.Duration) error {
	_, err := s.db.Exec(ctx, `
		UPDATE availability_routes
		SET last_verified_at = NOW() - make_interval(secs => $2) + make_interval(secs => $3)
		WHERE id = $1`, routeID, verifyEvery.Seconds(), retryIn.Seconds())
	return err
}
