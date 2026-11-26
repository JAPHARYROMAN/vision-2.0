// Package frontier is the crawler's durable work queue (ADR 0005), stored in
// the crawl_frontier table. Workers claim due URLs under a time-limited lease,
// so a crashed worker's URLs become due again when the lease runs out.
// Re-crawl intervals adapt to how often each URL actually changes (BUILD-PLAN A7).
package frontier

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Kinds of frontier entries.
const (
	KindSitemap  = "SITEMAP"
	KindPage     = "PAGE"
	KindPeerTube = "PEERTUBE_INSTANCE"
	KindArchive  = "IA_COLLECTION"
)

// Bounds are the re-crawl interval limits for a kind.
type Bounds struct{ Min, Default, Max time.Duration }

// IntervalBounds keeps every kind fresh within a week (Phase 2 exit criterion).
var IntervalBounds = map[string]Bounds{
	KindSitemap:  {6 * time.Hour, 24 * time.Hour, 3 * 24 * time.Hour},
	KindPage:     {24 * time.Hour, 3 * 24 * time.Hour, 7 * 24 * time.Hour},
	KindPeerTube: {6 * time.Hour, 24 * time.Hour, 3 * 24 * time.Hour},
	KindArchive:  {24 * time.Hour, 3 * 24 * time.Hour, 7 * 24 * time.Hour},
}

// Item is a claimed frontier entry.
type Item struct {
	URL          string
	Domain       string
	Kind         string
	Priority     int
	Interval     time.Duration
	ETag         string
	LastModified string
	ContentHash  []byte
	Cursor       string
	FailCount    int
}

// New describes a URL to enqueue.
type New struct {
	URL            string
	Kind           string
	Priority       int // 0 (most urgent) to 9
	DiscoveredFrom string
}

// Store is the Postgres-backed frontier.
type Store struct {
	db *pgxpool.Pool
	// PageCapPerDomain bounds how many PAGE entries one domain may hold, so a
	// single large site cannot take over the crawl. Zero means 5000.
	PageCapPerDomain int
}

// NewStore wraps a pool.
func NewStore(db *pgxpool.Pool) *Store { return &Store{db: db} }

// Domain returns the lower-cased host of rawURL.
func Domain(rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" {
		return "", fmt.Errorf("frontier: bad url %q", rawURL)
	}
	return strings.TrimSuffix(strings.ToLower(u.Hostname()), "."), nil
}

// Enqueue adds URLs that are not already queued. An existing entry keeps its
// schedule but takes the more urgent priority. It returns how many were new.
func (s *Store) Enqueue(ctx context.Context, items []New) (int, error) {
	if len(items) == 0 {
		return 0, nil
	}
	cap := s.PageCapPerDomain
	if cap <= 0 {
		cap = 5000
	}
	batch := &pgx.Batch{}
	queued := 0
	for _, it := range items {
		b, ok := IntervalBounds[it.Kind]
		if !ok {
			return 0, fmt.Errorf("frontier: unknown kind %q", it.Kind)
		}
		domain, err := Domain(it.URL)
		if err != nil {
			continue
		}
		prio := min(max(it.Priority, 0), 9)
		batch.Queue(`
			INSERT INTO crawl_frontier (url, domain, kind, priority, recrawl_interval_sec, discovered_from)
			SELECT $1, $2, $3, $4, $5, NULLIF($6, '')
			WHERE $3 <> 'PAGE' OR (SELECT count(*) FROM crawl_frontier WHERE domain = $2 AND kind = 'PAGE') < $7
			ON CONFLICT (url) DO UPDATE SET priority = LEAST(crawl_frontier.priority, EXCLUDED.priority)
			RETURNING (xmax = 0) AS inserted`,
			it.URL, domain, it.Kind, prio, int(b.Default/time.Second), it.DiscoveredFrom, cap)
		queued++
	}
	br := s.db.SendBatch(ctx, batch)
	defer br.Close()
	added := 0
	for i := 0; i < queued; i++ {
		var inserted bool
		err := br.QueryRow().Scan(&inserted)
		if errors.Is(err, pgx.ErrNoRows) {
			continue // over the per-domain page cap
		}
		if err != nil {
			return added, fmt.Errorf("frontier: enqueue: %w", err)
		}
		if inserted {
			added++
		}
	}
	return added, nil
}

// Claim leases up to n due entries for lease, taking at most perDomain per
// domain so one site cannot monopolise the workers.
func (s *Store) Claim(ctx context.Context, n, perDomain int, lease time.Duration) ([]Item, error) {
	// Two steps: pick candidates (window functions cannot be combined with
	// FOR UPDATE), then lease them with a guarded UPDATE that skips any row a
	// concurrent claimer leased in between.
	rows, err := s.db.Query(ctx, `
		SELECT url FROM (
			SELECT url, priority, next_fetch_at,
			       row_number() OVER (PARTITION BY domain ORDER BY priority, next_fetch_at) AS rn
			FROM crawl_frontier
			WHERE next_fetch_at <= NOW() AND (lease_until IS NULL OR lease_until < NOW())
			ORDER BY priority, next_fetch_at
			LIMIT $1
		) c WHERE rn <= $2`, n*4, perDomain)
	if err != nil {
		return nil, fmt.Errorf("frontier: candidates: %w", err)
	}
	var urls []string
	for rows.Next() {
		var u string
		if err := rows.Scan(&u); err != nil {
			rows.Close()
			return nil, err
		}
		urls = append(urls, u)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(urls) > n {
		urls = urls[:n]
	}
	if len(urls) == 0 {
		return nil, nil
	}

	rows, err = s.db.Query(ctx, `
		UPDATE crawl_frontier SET lease_until = NOW() + make_interval(secs => $2)
		WHERE url = ANY($1) AND (lease_until IS NULL OR lease_until < NOW())
		RETURNING url, domain, kind, priority, recrawl_interval_sec,
		          COALESCE(etag, ''), COALESCE(last_modified, ''), content_hash, COALESCE(cursor, ''), fail_count`,
		urls, lease.Seconds())
	if err != nil {
		return nil, fmt.Errorf("frontier: lease: %w", err)
	}
	defer rows.Close()
	var out []Item
	for rows.Next() {
		var it Item
		var secs int
		if err := rows.Scan(&it.URL, &it.Domain, &it.Kind, &it.Priority, &secs,
			&it.ETag, &it.LastModified, &it.ContentHash, &it.Cursor, &it.FailCount); err != nil {
			return nil, err
		}
		it.Interval = time.Duration(secs) * time.Second
		out = append(out, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// UPDATE ... RETURNING does not preserve order; restore priority order.
	rank := make(map[string]int, len(urls))
	for i, u := range urls {
		rank[u] = i
	}
	sort.Slice(out, func(i, j int) bool { return rank[out[i].URL] < rank[out[j].URL] })
	return out, nil
}

// Result describes a successful visit.
type Result struct {
	Status       int
	ETag         string
	LastModified string
	ContentHash  []byte // nil when unknown (for example a 304)
	Cursor       string // next page for paginated sources; "" when finished
	// Again schedules the next visit immediately (more pages to read)
	// instead of after the adaptive interval.
	Again bool
}

// NextInterval adapts the re-crawl interval: halve it when content changed,
// double it when it did not, within the kind's bounds.
func NextInterval(kind string, cur time.Duration, changed bool) time.Duration {
	b := IntervalBounds[kind]
	if cur <= 0 {
		cur = b.Default
	}
	next := cur * 2
	if changed {
		next = cur / 2
	}
	return min(max(next, b.Min), b.Max)
}

// Complete records a successful visit and schedules the next one.
func (s *Store) Complete(ctx context.Context, it Item, r Result) error {
	changed := r.ContentHash != nil && !bytes.Equal(r.ContentHash, it.ContentHash)
	interval := NextInterval(it.Kind, it.Interval, changed)
	hash := r.ContentHash
	if hash == nil {
		hash = it.ContentHash
	}
	delay := interval
	if r.Again {
		delay = 0
	}
	_, err := s.db.Exec(ctx, `
		UPDATE crawl_frontier
		SET lease_until = NULL, last_fetched_at = NOW(), last_status = $2,
		    etag = NULLIF($3, ''), last_modified = NULLIF($4, ''), content_hash = $5,
		    cursor = NULLIF($6, ''), recrawl_interval_sec = $7,
		    next_fetch_at = NOW() + make_interval(secs => $8), fail_count = 0
		WHERE url = $1`,
		it.URL, r.Status, r.ETag, r.LastModified, hash, r.Cursor,
		int(interval/time.Second), delay.Seconds())
	if err != nil {
		return fmt.Errorf("frontier: complete %s: %w", it.URL, err)
	}
	return nil
}

// Backoff is the retry delay after the nth consecutive failure: 1 h, 2 h,
// 4 h ... capped at 7 days.
func Backoff(failures int) time.Duration {
	d := time.Hour << min(max(failures-1, 0), 10)
	return min(d, 7*24*time.Hour)
}

// MaxFailures is how many consecutive failures remove an entry.
const MaxFailures = 8

// Fail records a failed visit. After MaxFailures the entry is removed.
func (s *Store) Fail(ctx context.Context, it Item, status int) error {
	n := it.FailCount + 1
	if n >= MaxFailures {
		return s.Remove(ctx, it.URL)
	}
	_, err := s.db.Exec(ctx, `
		UPDATE crawl_frontier
		SET lease_until = NULL, last_fetched_at = NOW(), last_status = NULLIF($2, 0), fail_count = $3,
		    next_fetch_at = NOW() + make_interval(secs => $4)
		WHERE url = $1`, it.URL, status, n, Backoff(n).Seconds())
	if err != nil {
		return fmt.Errorf("frontier: fail %s: %w", it.URL, err)
	}
	return nil
}

// Release returns a claimed entry unchanged, due immediately. Use it when a
// visit was interrupted by shutdown rather than by the site.
func (s *Store) Release(ctx context.Context, rawURL string) error {
	_, err := s.db.Exec(ctx, `UPDATE crawl_frontier SET lease_until = NULL WHERE url = $1`, rawURL)
	return err
}

// Remove deletes an entry.
func (s *Store) Remove(ctx context.Context, rawURL string) error {
	_, err := s.db.Exec(ctx, `DELETE FROM crawl_frontier WHERE url = $1`, rawURL)
	return err
}

// RemoveDomain deletes every entry for a domain and its subdomains.
func (s *Store) RemoveDomain(ctx context.Context, domain string) (int64, error) {
	tag, err := s.db.Exec(ctx, `DELETE FROM crawl_frontier WHERE domain = $1 OR right(domain, length($1) + 1) = '.' || $1`, domain)
	return tag.RowsAffected(), err
}

// Stats summarises the frontier.
type Stats struct {
	Total, Due, Leased, Failing int64
	ByKind                      map[string]int64
}

// Stats returns frontier counts.
func (s *Store) Stats(ctx context.Context) (Stats, error) {
	st := Stats{ByKind: map[string]int64{}}
	err := s.db.QueryRow(ctx, `
		SELECT count(*),
		       count(*) FILTER (WHERE next_fetch_at <= NOW() AND (lease_until IS NULL OR lease_until < NOW())),
		       count(*) FILTER (WHERE lease_until >= NOW()),
		       count(*) FILTER (WHERE fail_count > 0)
		FROM crawl_frontier`).Scan(&st.Total, &st.Due, &st.Leased, &st.Failing)
	if err != nil {
		return st, err
	}
	rows, err := s.db.Query(ctx, `SELECT kind, count(*) FROM crawl_frontier GROUP BY kind`)
	if err != nil {
		return st, err
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		var n int64
		if err := rows.Scan(&k, &n); err != nil {
			return st, err
		}
		st.ByKind[k] = n
	}
	return st, rows.Err()
}
