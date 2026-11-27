// Package netgate is VISION's clearnet-only pre-connect gate (spec Section 5,
// BUILD-PLAN A8). Every outbound fetch in VISION must go through a Gate.
//
// It enforces four layers:
//
//  1. Scheme and port restriction (http/https on 80, 443, 8080, 8443).
//  2. Darknet overlay and gateway blocking by hostname.
//  3. Socket-level DNS and CIDR validation with IP pinning: the hostname is
//     resolved once, every resolved address is checked, and the connection is
//     made to the checked address. The HTTP client never resolves the name
//     again, which closes the DNS-rebinding time-of-check/time-of-use gap.
//  4. Redirect re-validation: every redirect hop passes layers 1-3 again.
//
// The explicit site rejection gate (robots.txt and the opt-out registry) lives
// in package robots and the domain policy store, because it needs network I/O
// and persistence.
package netgate

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ErrBlocked is wrapped by every rejection, so callers can test with errors.Is.
var ErrBlocked = errors.New("netgate: blocked")

// Reason classifies why a target was rejected.
type Reason string

const (
	ReasonScheme    Reason = "scheme"
	ReasonPort      Reason = "port"
	ReasonUserinfo  Reason = "userinfo"
	ReasonHost      Reason = "host"
	ReasonDarknet   Reason = "darknet"
	ReasonGateway   Reason = "darknet-gateway"
	ReasonAddress   Reason = "address"
	ReasonRedirects Reason = "redirect-limit"
	ReasonTooLarge  Reason = "response-too-large"
)

// BlockedError describes a rejection. It matches ErrBlocked under errors.Is.
type BlockedError struct {
	Reason Reason
	Detail string
}

func (e *BlockedError) Error() string {
	return fmt.Sprintf("netgate: blocked (%s): %s", e.Reason, e.Detail)
}

func (e *BlockedError) Is(target error) bool { return target == ErrBlocked }

func blocked(r Reason, format string, args ...any) error {
	return &BlockedError{Reason: r, Detail: fmt.Sprintf(format, args...)}
}

// Resolver is the subset of *net.Resolver the gate needs. Tests inject fakes.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// Config controls a Gate. The zero value is not useful; start from DefaultConfig.
type Config struct {
	// AllowedPorts lists the only destination ports that may be contacted.
	AllowedPorts []uint16
	// DialTimeout bounds TCP connection setup.
	DialTimeout time.Duration
	// Resolver resolves hostnames. Nil means net.DefaultResolver.
	Resolver Resolver

	// ExtraAllowedPrefixes punches holes in the blocklist. It exists only so
	// tests can reach an httptest server on loopback. Production code must
	// leave it empty.
	ExtraAllowedPrefixes []netip.Prefix
}

// DefaultConfig returns the production configuration.
func DefaultConfig() Config {
	return Config{
		AllowedPorts: []uint16{80, 443, 8080, 8443},
		DialTimeout:  10 * time.Second,
	}
}

// Gate validates URLs and addresses and dials only to validated addresses.
type Gate struct {
	ports    map[uint16]bool
	resolver Resolver
	dialer   net.Dialer
	allow    []netip.Prefix
}

// New builds a Gate from cfg.
func New(cfg Config) *Gate {
	g := &Gate{
		ports:    make(map[uint16]bool, len(cfg.AllowedPorts)),
		resolver: cfg.Resolver,
		dialer:   net.Dialer{Timeout: cfg.DialTimeout},
		allow:    cfg.ExtraAllowedPrefixes,
	}
	if g.resolver == nil {
		g.resolver = net.DefaultResolver
	}
	for _, p := range cfg.AllowedPorts {
		g.ports[p] = true
	}
	return g
}

// darknetTLDs are overlay-network or non-ICANN pseudo-TLDs (spec Section 5.2),
// plus names that must never leave the host.
var darknetTLDs = map[string]bool{
	"onion":     true, // Tor
	"exit":      true, // Tor exit-node notation
	"i2p":       true, // I2P
	"loki":      true, // Lokinet
	"bit":       true, // Namecoin / ZeroNet
	"zeronet":   true, // listed in the spec
	"local":     true, // mDNS
	"localhost": true,
	"internal":  true,
}

// darknetLabels catch clearnet-to-darknet gateways generically: any host with
// one of these as a non-final label, such as abc.onion.ly or x.i2p.xyz.
var darknetLabels = map[string]bool{
	"onion": true,
	"i2p":   true,
	"loki":  true,
}

// gatewaySuffixes are known gateway domains that do not carry a darknet label.
// Kept as data so the list can grow without code changes elsewhere.
var gatewaySuffixes = []string{
	"tor2web.org",
	"tor2web.io",
	"onion.ly",
	"onion.ws",
	"onion.to",
	"onion.city",
	"onion.cab",
	"onion.link",
	"onion.pet",
	"onion.sh",
	"onion.top",
	"i2p.xyz",
}

// blockedPrefixes are every special-purpose range that is not the public
// internet: loopback, private, CGNAT, link-local, documentation, benchmarking,
// multicast, reserved, and IPv6 transition ranges that can embed an IPv4
// address and smuggle a private target.
var blockedPrefixes = mustPrefixes(
	// IPv4
	"0.0.0.0/8",       // "this network"
	"10.0.0.0/8",      // private
	"100.64.0.0/10",   // carrier-grade NAT
	"127.0.0.0/8",     // loopback
	"169.254.0.0/16",  // link-local (includes cloud metadata 169.254.169.254)
	"172.16.0.0/12",   // private
	"192.0.0.0/24",    // IETF protocol assignments
	"192.0.2.0/24",    // documentation TEST-NET-1
	"192.88.99.0/24",  // deprecated 6to4 relay anycast
	"192.168.0.0/16",  // private
	"198.18.0.0/15",   // benchmarking
	"198.51.100.0/24", // documentation TEST-NET-2
	"203.0.113.0/24",  // documentation TEST-NET-3
	"224.0.0.0/4",     // multicast
	"240.0.0.0/4",     // reserved, includes 255.255.255.255 broadcast
	// IPv6
	"::/128",         // unspecified
	"::1/128",        // loopback
	"64:ff9b::/96",   // NAT64, embeds IPv4
	"64:ff9b:1::/48", // local-use NAT64
	"100::/64",       // discard-only
	"2001::/32",      // Teredo, embeds IPv4
	"2001:db8::/32",  // documentation
	"2002::/16",      // 6to4, embeds IPv4
	"fc00::/7",       // unique local
	"fe80::/10",      // link-local
	"fec0::/10",      // deprecated site-local
	"ff00::/8",       // multicast
)

func mustPrefixes(ss ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(ss))
	for i, s := range ss {
		out[i] = netip.MustParsePrefix(s)
	}
	return out
}

// CheckAddr rejects any address that is not on the public internet.
// IPv4-mapped IPv6 addresses (::ffff:a.b.c.d) are unwrapped and checked as IPv4.
func (g *Gate) CheckAddr(a netip.Addr) error {
	if !a.IsValid() {
		return blocked(ReasonAddress, "invalid address")
	}
	a = a.Unmap().WithZone("")
	for _, p := range g.allow {
		if p.Contains(a) {
			return nil
		}
	}
	for _, p := range blockedPrefixes {
		if p.Contains(a) {
			return blocked(ReasonAddress, "%s is in reserved range %s", a, p)
		}
	}
	return nil
}

// normalizeHost lowercases and strips a trailing dot.
func normalizeHost(h string) string {
	return strings.TrimSuffix(strings.ToLower(h), ".")
}

// CheckHost applies the darknet and gateway rules to a hostname or IP literal.
func (g *Gate) CheckHost(host string) error {
	h := normalizeHost(host)
	if h == "" {
		return blocked(ReasonHost, "empty host")
	}
	if a, err := netip.ParseAddr(h); err == nil {
		return g.CheckAddr(a)
	}
	labels := strings.Split(h, ".")
	for _, l := range labels {
		if l == "" {
			return blocked(ReasonHost, "malformed host %q", host)
		}
	}
	if tld := labels[len(labels)-1]; darknetTLDs[tld] {
		return blocked(ReasonDarknet, "top-level domain .%s", tld)
	}
	for _, l := range labels[:len(labels)-1] {
		if darknetLabels[l] {
			return blocked(ReasonGateway, "darknet label %q in %s", l, h)
		}
	}
	for _, s := range gatewaySuffixes {
		if h == s || strings.HasSuffix(h, "."+s) {
			return blocked(ReasonGateway, "known gateway %s", s)
		}
	}
	return nil
}

// CheckURL applies layers 1 and 2 to a URL without any network I/O.
func (g *Gate) CheckURL(u *url.URL) error {
	switch u.Scheme {
	case "http", "https":
	default:
		return blocked(ReasonScheme, "scheme %q", u.Scheme)
	}
	if u.User != nil {
		return blocked(ReasonUserinfo, "credentials in URL")
	}
	port, err := urlPort(u)
	if err != nil {
		return err
	}
	if !g.ports[port] {
		return blocked(ReasonPort, "port %d", port)
	}
	return g.CheckHost(u.Hostname())
}

func urlPort(u *url.URL) (uint16, error) {
	p := u.Port()
	if p == "" {
		if u.Scheme == "https" {
			return 443, nil
		}
		return 80, nil
	}
	n, err := strconv.ParseUint(p, 10, 16)
	if err != nil {
		return 0, blocked(ReasonPort, "invalid port %q", p)
	}
	return uint16(n), nil
}

// DialContext resolves addr's host once, rejects the dial if any resolved
// address is blocked, and connects to a checked address. Use it as the
// DialContext of an http.Transport.
func (g *Gate) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, blocked(ReasonHost, "bad address %q", addr)
	}
	port, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil || !g.ports[uint16(port)] {
		return nil, blocked(ReasonPort, "port %s", portStr)
	}
	if err := g.CheckHost(host); err != nil {
		return nil, err
	}

	var addrs []netip.Addr
	if a, err := netip.ParseAddr(host); err == nil {
		addrs = []netip.Addr{a}
	} else {
		addrs, err = g.resolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, fmt.Errorf("netgate: resolve %s: %w", host, err)
		}
		if len(addrs) == 0 {
			return nil, fmt.Errorf("netgate: resolve %s: no addresses", host)
		}
	}
	// Reject the whole name if any answer is private. A name that resolves to
	// both public and internal addresses is a rebinding setup, not a real site.
	for _, a := range addrs {
		if err := g.CheckAddr(a); err != nil {
			return nil, err
		}
	}

	var lastErr error
	for _, a := range addrs {
		target := netip.AddrPortFrom(a.Unmap(), uint16(port)).String()
		conn, err := g.dialer.DialContext(ctx, network, target)
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

// ClientOptions tunes NewHTTPClient.
type ClientOptions struct {
	Timeout      time.Duration // whole request, including body read
	MaxRedirects int
	UserAgent    string // sent on every request when non-empty
	// TLS overrides the TLS configuration. Tests use it to trust a local
	// test certificate; production leaves it nil.
	TLS *tls.Config
}

// DefaultClientOptions are the crawler defaults.
func DefaultClientOptions() ClientOptions {
	return ClientOptions{
		Timeout:      30 * time.Second,
		MaxRedirects: 5,
		UserAgent:    "VISIONBot/0.1",
	}
}

// NewHTTPClient returns an HTTP client whose every connection and redirect is
// validated by g. Environment proxies are ignored on purpose: a proxy would
// make the gate check the proxy's address instead of the real destination.
func NewHTTPClient(g *Gate, opts ClientOptions) *http.Client {
	tr := &http.Transport{
		Proxy:                 nil,
		DialContext:           g.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 15 * time.Second,
		TLSClientConfig:       opts.TLS,
	}
	var rt http.RoundTripper = tr
	if opts.UserAgent != "" {
		rt = uaTransport{ua: opts.UserAgent, next: tr}
	}
	return &http.Client{
		Transport: gatedTransport{gate: g, next: rt},
		Timeout:   opts.Timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= opts.MaxRedirects {
				return blocked(ReasonRedirects, "more than %d redirects", opts.MaxRedirects)
			}
			return g.CheckURL(req.URL)
		},
	}
}

// gatedTransport checks the URL before any connection is attempted, so the
// first request gets the same scheme/userinfo checks as redirects.
type gatedTransport struct {
	gate *Gate
	next http.RoundTripper
}

func (t gatedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := t.gate.CheckURL(req.URL); err != nil {
		return nil, err
	}
	return t.next.RoundTrip(req)
}

type uaTransport struct {
	ua   string
	next http.RoundTripper
}

func (t uaTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Header.Get("User-Agent") == "" {
		req = req.Clone(req.Context())
		req.Header.Set("User-Agent", t.ua)
	}
	return t.next.RoundTrip(req)
}

// ReadLimited reads all of r but fails with a ReasonTooLarge block if more than
// max bytes are available.
func ReadLimited(r io.Reader, max int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, blocked(ReasonTooLarge, "body exceeds %d bytes", max)
	}
	return b, nil
}
