// Package optout is the self-service Domain Rejection Registry (spec Law 1,
// Section 10; BUILD-PLAN Phase 2). A site owner requests an opt-out, proves
// control of the domain with a DNS TXT record or a file under /.well-known/,
// and VISION then stops crawling the domain and its subdomains and purges
// everything already indexed from them.
package optout

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/net/publicsuffix"

	"vision/internal/domainpolicy"
	"vision/internal/netgate"
)

// Errors returned to callers.
var (
	ErrInvalidDomain = errors.New("optout: not a domain VISION can accept")
	ErrNoRequest     = errors.New("optout: no pending request for this domain; request an opt-out first")
)

// Verification locations.
const (
	DNSPrefix     = "_vision-optout."
	WellKnownPath = "/.well-known/vision-optout.txt"
	tokenPrefix   = "vision-optout-"
)

// Purger removes indexed content for a domain. It returns the number of
// routes removed and the works affected (for cache invalidation).
type Purger interface {
	PurgeDomain(ctx context.Context, domain string) (int64, []string, error)
}

// FrontierRemover drops queued URLs for a domain.
type FrontierRemover interface {
	RemoveDomain(ctx context.Context, domain string) (int64, error)
}

// Service runs the registry.
type Service struct {
	DB       *pgxpool.Pool
	Policies *domainpolicy.Store
	Routes   Purger
	Frontier FrontierRemover
	Gate     *netgate.Gate
	Client   *http.Client // netgate client, for the well-known file

	// LookupTXT defaults to net.DefaultResolver.LookupTXT.
	LookupTXT func(ctx context.Context, name string) ([]string, error)
	// WellKnownBase returns the origin for a domain's well-known file;
	// defaults to "https://" + domain. Tests point it at a local server.
	WellKnownBase func(domain string) string
	// Invalidate drops cached manifests for affected works; optional.
	Invalidate func(ctx context.Context, workIDs []string)
}

// Normalize turns user input ("https://www.Example.com/x", "example.com.")
// into a registrable domain or subdomain. Public suffixes, IP addresses and
// anything the clearnet gate rejects are refused.
func (s *Service) Normalize(input string) (string, error) {
	in := strings.TrimSpace(strings.ToLower(input))
	if strings.Contains(in, "://") {
		u, err := url.Parse(in)
		if err != nil {
			return "", ErrInvalidDomain
		}
		in = u.Hostname()
	}
	in = strings.TrimSuffix(strings.SplitN(in, "/", 2)[0], ".")
	if in == "" || len(in) > 253 || strings.ContainsAny(in, " :@_") {
		return "", ErrInvalidDomain
	}
	if _, err := netip.ParseAddr(in); err == nil {
		return "", ErrInvalidDomain
	}
	if s.Gate != nil {
		if err := s.Gate.CheckHost(in); err != nil {
			return "", ErrInvalidDomain
		}
	}
	// Must be at least eTLD+1: "co.uk" or "github.io" alone are refused.
	if _, err := publicsuffix.EffectiveTLDPlusOne(in); err != nil {
		return "", ErrInvalidDomain
	}
	return in, nil
}

// Pending is an opt-out awaiting proof, with instructions for the owner.
type Pending struct {
	Domain      string `json:"domain"`
	Verified    bool   `json:"verified"`
	DNSName     string `json:"dnsName"`
	DNSValue    string `json:"dnsValue"`
	FileURL     string `json:"fileUrl"`
	FileContent string `json:"fileContent"`
}

// Request creates (or returns the existing) opt-out request for a domain.
// Repeating a request keeps the same token, so instructions stay valid.
func (s *Service) Request(ctx context.Context, input, reason string) (Pending, error) {
	domain, err := s.Normalize(input)
	if err != nil {
		return Pending{}, err
	}
	if len(reason) > 1000 {
		reason = reason[:1000]
	}
	tok, err := newToken()
	if err != nil {
		return Pending{}, err
	}
	var token string
	var verified *time.Time
	err = s.DB.QueryRow(ctx, `
		INSERT INTO optout_requests (domain, token, reason) VALUES ($1, $2, NULLIF($3, ''))
		ON CONFLICT (domain) DO UPDATE SET reason = COALESCE(NULLIF(EXCLUDED.reason, ''), optout_requests.reason)
		RETURNING token, verified_at`, domain, tok, strings.TrimSpace(reason)).Scan(&token, &verified)
	if err != nil {
		return Pending{}, fmt.Errorf("optout: request: %w", err)
	}
	return s.pending(domain, token, verified != nil), nil
}

func (s *Service) pending(domain, token string, verified bool) Pending {
	return Pending{
		Domain: domain, Verified: verified,
		DNSName: DNSPrefix + domain, DNSValue: token,
		FileURL: "https://" + domain + WellKnownPath, FileContent: token,
	}
}

func newToken() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return tokenPrefix + hex.EncodeToString(b), nil
}

// Outcome is the result of a verification attempt.
type Outcome struct {
	Domain          string `json:"domain"`
	Verified        bool   `json:"verified"`
	Method          string `json:"method,omitempty"` // DNS_TXT or WELL_KNOWN_FILE
	RoutesPurged    int64  `json:"routesPurged"`
	FrontierRemoved int64  `json:"frontierRemoved"`
}

// Verify checks the proof for a pending request. On success the domain is
// marked OPTED_OUT and purged immediately; the 24-hour promise in the spec is
// a ceiling, not a delay.
func (s *Service) Verify(ctx context.Context, input string) (Outcome, error) {
	domain, err := s.Normalize(input)
	if err != nil {
		return Outcome{}, err
	}
	var token, reason string
	var verified *time.Time
	err = s.DB.QueryRow(ctx, `SELECT token, COALESCE(reason, ''), verified_at FROM optout_requests WHERE domain = $1`, domain).
		Scan(&token, &reason, &verified)
	if errors.Is(err, pgx.ErrNoRows) {
		return Outcome{}, ErrNoRequest
	}
	if err != nil {
		return Outcome{}, err
	}

	out := Outcome{Domain: domain}
	switch {
	case s.dnsHasToken(ctx, domain, token):
		out.Method = "DNS_TXT"
	case s.fileHasToken(ctx, domain, token):
		out.Method = "WELL_KNOWN_FILE"
	default:
		return out, nil // not verified yet; nothing changes
	}
	out.Verified = true

	if _, err := s.DB.Exec(ctx, `UPDATE optout_requests SET verified_at = NOW(), method = $2 WHERE domain = $1`, domain, out.Method); err != nil {
		return out, err
	}
	if reason == "" {
		reason = "verified owner opt-out"
	}
	if err := s.Policies.SetStatus(ctx, domain, domainpolicy.OptedOut, reason); err != nil {
		return out, err
	}
	routes, _, frontier, err := s.purge(ctx, domain)
	out.RoutesPurged, out.FrontierRemoved = routes, frontier
	return out, err
}

func (s *Service) purge(ctx context.Context, domain string) (routes int64, works []string, frontier int64, err error) {
	routes, works, err = s.Routes.PurgeDomain(ctx, domain)
	if err != nil {
		return 0, nil, 0, fmt.Errorf("optout: purge routes: %w", err)
	}
	if s.Frontier != nil {
		if frontier, err = s.Frontier.RemoveDomain(ctx, domain); err != nil {
			return routes, works, 0, fmt.Errorf("optout: purge frontier: %w", err)
		}
	}
	if s.Invalidate != nil && len(works) > 0 {
		s.Invalidate(ctx, works)
	}
	return routes, works, frontier, nil
}

// Sweep purges every domain currently marked OPTED_OUT or DARKNET_BLOCKED.
// It is the safety net behind the 24-hour purge promise: content that slipped
// in between an opt-out and a crawler noticing it is removed on the next run.
func (s *Service) Sweep(ctx context.Context) (domains int, routes int64, err error) {
	rows, err := s.DB.Query(ctx, `SELECT domain FROM domain_policies WHERE status <> 'ALLOWED'`)
	if err != nil {
		return 0, 0, err
	}
	var list []string
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			rows.Close()
			return 0, 0, err
		}
		list = append(list, d)
	}
	rows.Close()
	for _, d := range list {
		r, _, _, err := s.purge(ctx, d)
		if err != nil {
			return domains, routes, err
		}
		domains++
		routes += r
	}
	return domains, routes, nil
}

func (s *Service) dnsHasToken(ctx context.Context, domain, token string) bool {
	lookup := s.LookupTXT
	if lookup == nil {
		lookup = net.DefaultResolver.LookupTXT
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	records, err := lookup(ctx, DNSPrefix+domain)
	if err != nil {
		return false
	}
	for _, r := range records {
		if strings.TrimSpace(r) == token {
			return true
		}
	}
	return false
}

func (s *Service) fileHasToken(ctx context.Context, domain, token string) bool {
	if s.Client == nil {
		return false
	}
	base := "https://" + domain
	if s.WellKnownBase != nil {
		base = s.WellKnownBase(domain)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+WellKnownPath, nil)
	if err != nil {
		return false
	}
	resp, err := s.Client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	body, err := netgate.ReadLimited(resp.Body, 4096)
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(body), "\n") {
		if strings.TrimSpace(line) == token {
			return true
		}
	}
	return false
}
