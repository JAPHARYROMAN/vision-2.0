// Package domainpolicy persists per-domain crawl governance in the
// domain_policies table: opt-outs, darknet blocks, cached robots.txt and
// crawl delay. It implements robots.Store and the opt-out half of the spec's
// "Explicit Site Rejection Gate" (Section 5.4).
package domainpolicy

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"vision/internal/robots"
)

// Status values mirror the CHECK constraint on domain_policies.status.
type Status string

const (
	Allowed        Status = "ALLOWED"
	OptedOut       Status = "OPTED_OUT"
	DarknetBlocked Status = "DARKNET_BLOCKED"
)

// ErrRejected is returned by CheckAllowed for opted-out or blocked domains.
var ErrRejected = errors.New("domainpolicy: domain rejected")

// Store reads and writes domain_policies.
//
// domain_policies is keyed by hostname, while RFC 9309 scopes robots.txt to
// scheme+host+port. Almost every site serves one robots.txt for all of them,
// so the store keeps the most recent fetch per hostname. If that ever proves
// wrong for a real site, add a robots_origin column rather than widening the key.
type Store struct {
	db *pgxpool.Pool
}

// New wraps an existing pool.
func New(db *pgxpool.Pool) *Store { return &Store{db: db} }

// Connect opens a pool for databaseURL and verifies it.
func Connect(ctx context.Context, databaseURL string) (*Store, error) {
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		return nil, fmt.Errorf("domainpolicy: connect: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("domainpolicy: ping: %w", err)
	}
	return &Store{db: pool}, nil
}

// Close releases the pool.
func (s *Store) Close() { s.db.Close() }

// Domain normalises a hostname to the domain_policies key.
func Domain(host string) string {
	return strings.TrimSuffix(strings.ToLower(host), ".")
}

// domainFromOrigin turns a robots origin key ("https://host:443") into a domain.
func domainFromOrigin(origin string) (string, error) {
	u, err := url.Parse(origin)
	if err != nil || u.Hostname() == "" {
		return "", fmt.Errorf("domainpolicy: bad origin %q", origin)
	}
	return Domain(u.Hostname()), nil
}

// Parents returns host and each parent domain with at least two labels:
// "a.b.example.com" gives [a.b.example.com b.example.com example.com].
func Parents(host string) []string {
	d := Domain(host)
	labels := strings.Split(d, ".")
	var out []string
	for i := 0; i+1 < len(labels); i++ {
		out = append(out, strings.Join(labels[i:], "."))
	}
	if len(out) == 0 && d != "" {
		out = []string{d}
	}
	return out
}

// Status returns the governance status that applies to host: the status of
// the most specific listed domain among host and its parents that is not
// ALLOWED, so opting out example.com also covers www.example.com.
// Unknown domains are Allowed.
func (s *Store) Status(ctx context.Context, host string) (Status, error) {
	var st string
	err := s.db.QueryRow(ctx, `
		SELECT status FROM domain_policies
		WHERE domain = ANY($1) AND status <> 'ALLOWED'
		ORDER BY length(domain) DESC LIMIT 1`, Parents(host)).Scan(&st)
	if errors.Is(err, pgx.ErrNoRows) {
		return Allowed, nil
	}
	if err != nil {
		return "", fmt.Errorf("domainpolicy: status %s: %w", host, err)
	}
	return Status(st), nil
}

// CheckAllowed returns ErrRejected (wrapped with the reason) unless host and
// all its parent domains are Allowed.
func (s *Store) CheckAllowed(ctx context.Context, host string) error {
	st, err := s.Status(ctx, host)
	if err != nil {
		return err
	}
	if st != Allowed {
		return fmt.Errorf("%w: %s is %s", ErrRejected, Domain(host), st)
	}
	return nil
}

// SetStatus records an opt-out, a darknet block, or a return to Allowed.
// It is the write path for the Domain Rejection Registry.
func (s *Store) SetStatus(ctx context.Context, host string, st Status, reason string) error {
	switch st {
	case Allowed, OptedOut, DarknetBlocked:
	default:
		return fmt.Errorf("domainpolicy: unknown status %q", st)
	}
	_, err := s.db.Exec(ctx, `
		INSERT INTO domain_policies (domain, status, opt_out_reason, updated_at)
		VALUES ($1, $2, NULLIF($3, ''), NOW())
		ON CONFLICT (domain) DO UPDATE
		SET status = EXCLUDED.status,
		    opt_out_reason = EXCLUDED.opt_out_reason,
		    updated_at = NOW()`,
		Domain(host), string(st), reason)
	if err != nil {
		return fmt.Errorf("domainpolicy: set status %s: %w", host, err)
	}
	return nil
}

// Load implements robots.Store.
func (s *Store) Load(ctx context.Context, origin string) (robots.Entry, bool, error) {
	domain, err := domainFromOrigin(origin)
	if err != nil {
		return robots.Entry{}, false, err
	}
	var (
		raw      *string
		status   *int
		cachedAt *time.Time
	)
	err = s.db.QueryRow(ctx, `
		SELECT robots_txt_raw, robots_status, robots_cached_at
		FROM domain_policies WHERE domain = $1`, domain).Scan(&raw, &status, &cachedAt)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && cachedAt == nil) {
		return robots.Entry{}, false, nil
	}
	if err != nil {
		return robots.Entry{}, false, fmt.Errorf("domainpolicy: load %s: %w", domain, err)
	}
	e := robots.Entry{FetchedAt: *cachedAt}
	if status != nil {
		e.Status = *status
	}
	if raw != nil {
		e.Body = []byte(*raw)
	}
	return e, true, nil
}

// Save implements robots.Store. It also refreshes crawl_delay_ms from the
// file's Crawl-delay, never going below the 1 s default politeness floor.
func (s *Store) Save(ctx context.Context, origin string, e robots.Entry) error {
	domain, err := domainFromOrigin(origin)
	if err != nil {
		return err
	}
	delayMs := 1000
	if d, ok := robots.FromStatus(e.Status, e.Body, robots.ProductToken).CrawlDelay(); ok {
		if ms := int(d / time.Millisecond); ms > delayMs {
			delayMs = ms
		}
	}
	// TEXT columns reject invalid UTF-8; robots.txt is meant to be UTF-8, so
	// replacing stray bytes loses nothing the parser could use.
	var raw *string
	if e.Body != nil {
		v := strings.ToValidUTF8(string(e.Body), "�")
		v = strings.ReplaceAll(v, "\x00", "")
		raw = &v
	}
	_, err = s.db.Exec(ctx, `
		INSERT INTO domain_policies (domain, robots_txt_raw, robots_status, robots_cached_at, crawl_delay_ms, updated_at)
		VALUES ($1, $2, $3, $4, $5, NOW())
		ON CONFLICT (domain) DO UPDATE
		SET robots_txt_raw   = EXCLUDED.robots_txt_raw,
		    robots_status    = EXCLUDED.robots_status,
		    robots_cached_at = EXCLUDED.robots_cached_at,
		    crawl_delay_ms   = EXCLUDED.crawl_delay_ms,
		    updated_at       = NOW()`,
		domain, raw, e.Status, e.FetchedAt, delayMs)
	if err != nil {
		return fmt.Errorf("domainpolicy: save %s: %w", domain, err)
	}
	return nil
}

var _ robots.Store = (*Store)(nil)
