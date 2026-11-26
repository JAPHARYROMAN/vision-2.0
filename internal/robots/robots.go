// Package robots implements the Robots Exclusion Protocol (RFC 9309) for
// VISIONBot: parsing, group selection, longest-match rule evaluation, and the
// fetch-status semantics of section 2.3.1.
package robots

import (
	"bufio"
	"bytes"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ProductToken is the user-agent token VISION matches in robots.txt groups.
const ProductToken = "VISIONBot"

// MaxBytes is how much of a robots.txt file is parsed. RFC 9309 section 2.5
// requires crawlers to parse at least 500 kibibytes.
const MaxBytes = 500 * 1024

// MaxCrawlDelay caps the non-standard Crawl-delay directive so a hostile file
// cannot park a crawler worker indefinitely.
const MaxCrawlDelay = 60 * time.Second

type rule struct {
	allow   bool
	pattern string // already percent-normalised
}

type group struct {
	agents     []string // lowercased product tokens
	rules      []rule
	crawlDelay time.Duration
	hasDelay   bool
}

// Policy is the evaluated robots.txt for one host and one user agent.
type Policy struct {
	mode       mode
	rules      []rule
	crawlDelay time.Duration
	hasDelay   bool
	sitemaps   []string
}

type mode int

const (
	modeRules       mode = iota // a parsed file: evaluate rules
	modeAllowAll                // 4xx: file unavailable, crawl anything
	modeDisallowAll             // 5xx or network error: file unreachable, crawl nothing
)

// AllowAll is the policy for an unavailable robots.txt (HTTP 400-499).
func AllowAll() *Policy { return &Policy{mode: modeAllowAll} }

// DisallowAll is the policy for an unreachable robots.txt (HTTP 500-599 or a
// network failure).
func DisallowAll() *Policy { return &Policy{mode: modeDisallowAll} }

// FromStatus maps a robots.txt fetch result to a policy per RFC 9309 2.3.1.
// Redirects are expected to have been followed by the HTTP client already.
// body is ignored unless status is 2xx.
func FromStatus(status int, body []byte, agent string) *Policy {
	switch {
	case status >= 200 && status < 300:
		return Parse(body, agent)
	case status >= 400 && status < 500:
		return AllowAll()
	default:
		return DisallowAll()
	}
}

// Parse parses a robots.txt body and selects the rules that apply to agent.
func Parse(body []byte, agent string) *Policy {
	if len(body) > MaxBytes {
		body = body[:MaxBytes]
	}
	body = bytes.TrimPrefix(body, []byte("\xef\xbb\xbf")) // UTF-8 BOM

	var (
		groups   []*group
		cur      *group
		inAgents bool // true while reading consecutive user-agent lines
		sitemaps []string
	)

	sc := bufio.NewScanner(bytes.NewReader(body))
	sc.Buffer(make([]byte, 0, 64*1024), MaxBytes)
	for sc.Scan() {
		line := sc.Text()
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = line[:i]
		}
		key, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key = strings.ToLower(strings.TrimSpace(key))
		val = strings.TrimSpace(val)

		switch key {
		case "user-agent":
			if !inAgents {
				cur = &group{}
				groups = append(groups, cur)
				inAgents = true
			}
			cur.agents = append(cur.agents, agentToken(val))
		case "allow", "disallow":
			inAgents = false
			if cur == nil || val == "" {
				// Rules before any user-agent line are ignored; an empty
				// Disallow means "nothing is disallowed" and adds no rule.
				continue
			}
			cur.rules = append(cur.rules, rule{allow: key == "allow", pattern: normalizePattern(val)})
		case "crawl-delay":
			inAgents = false
			if cur == nil {
				continue
			}
			if d, ok := parseDelay(val); ok {
				cur.crawlDelay, cur.hasDelay = d, true
			}
		case "sitemap":
			// Sitemap lines are global and do not end a user-agent run.
			if val != "" {
				sitemaps = append(sitemaps, val)
			}
		default:
			// Unknown keys end a run of user-agent lines, like rules do.
			inAgents = false
		}
	}

	p := &Policy{mode: modeRules, sitemaps: sitemaps}
	want := strings.ToLower(agent)
	selected := selectGroups(groups, want)
	if selected == nil {
		selected = selectGroups(groups, "*")
	}
	for _, g := range selected {
		p.rules = append(p.rules, g.rules...)
		if g.hasDelay && (!p.hasDelay || g.crawlDelay > p.crawlDelay) {
			p.crawlDelay, p.hasDelay = g.crawlDelay, true
		}
	}
	return p
}

// selectGroups returns every group naming token; RFC 9309 2.2.1 says groups
// for the same agent are combined.
func selectGroups(groups []*group, token string) []*group {
	var out []*group
	for _, g := range groups {
		for _, a := range g.agents {
			if a == token {
				out = append(out, g)
				break
			}
		}
	}
	return out
}

// agentToken reduces a user-agent line value to a lowercased product token:
// "VISIONBot/1.0 (+https://...)" becomes "visionbot".
func agentToken(v string) string {
	v = strings.ToLower(strings.TrimSpace(v))
	if i := strings.IndexAny(v, "/ \t"); i >= 0 {
		v = v[:i]
	}
	return v
}

func parseDelay(v string) (time.Duration, bool) {
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || f < 0 {
		return 0, false
	}
	d := time.Duration(f * float64(time.Second))
	if d > MaxCrawlDelay {
		d = MaxCrawlDelay
	}
	return d, true
}

// Allowed reports whether agent may fetch u under this policy.
// /robots.txt itself is always allowed (RFC 9309 2.2.2).
func (p *Policy) Allowed(u *url.URL) bool {
	switch p.mode {
	case modeAllowAll:
		return true
	case modeDisallowAll:
		return false
	}
	path := matchTarget(u)
	if path == "/robots.txt" {
		return true
	}
	best, bestLen, found := true, -1, false
	for _, r := range p.rules {
		if !match(r.pattern, path) {
			continue
		}
		n := len(r.pattern)
		// Longest match wins; on a tie, allow wins (RFC 9309 2.2.2).
		if n > bestLen || (n == bestLen && r.allow && !best) {
			best, bestLen, found = r.allow, n, true
		}
	}
	if !found {
		return true
	}
	return best
}

// CrawlDelay returns the Crawl-delay for the selected group, if any.
func (p *Policy) CrawlDelay() (time.Duration, bool) { return p.crawlDelay, p.hasDelay }

// Sitemaps returns every Sitemap URL listed in the file.
func (p *Policy) Sitemaps() []string { return append([]string(nil), p.sitemaps...) }

// matchTarget is the path plus query, percent-normalised the same way as rule
// patterns so that "/a%2fb" and "/a%2Fb" compare equal.
func matchTarget(u *url.URL) string {
	path := u.EscapedPath()
	if path == "" {
		path = "/"
	}
	if u.RawQuery != "" {
		path += "?" + u.RawQuery
	}
	return normalizePercent(path)
}

// normalizePattern percent-encodes non-ASCII and uppercases percent escapes,
// leaving the wildcards * and $ intact.
func normalizePattern(p string) string {
	if !strings.HasPrefix(p, "/") && !strings.HasPrefix(p, "*") {
		p = "/" + p
	}
	var b strings.Builder
	for i := 0; i < len(p); i++ {
		c := p[i]
		if c >= 0x80 || c <= 0x20 {
			b.WriteString("%" + strings.ToUpper(strconv.FormatInt(int64(c), 16)))
			continue
		}
		b.WriteByte(c)
	}
	return normalizePercent(b.String())
}

// normalizePercent uppercases the hex digits of every %XX escape.
func normalizePercent(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	b := []byte(s)
	for i := 0; i+2 < len(b); i++ {
		if b[i] == '%' && isHex(b[i+1]) && isHex(b[i+2]) {
			b[i+1], b[i+2] = upperHex(b[i+1]), upperHex(b[i+2])
			i += 2
		}
	}
	return string(b)
}

func isHex(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func upperHex(c byte) byte {
	if c >= 'a' && c <= 'f' {
		return c - 'a' + 'A'
	}
	return c
}

// match reports whether pattern matches the start of path. '*' matches any
// sequence of characters and a trailing '$' anchors the end (RFC 9309 2.2.3).
func match(pattern, path string) bool {
	anchored := strings.HasSuffix(pattern, "$")
	if anchored {
		pattern = pattern[:len(pattern)-1]
	}
	parts := strings.Split(pattern, "*")

	// The first part must be a prefix of path.
	if !strings.HasPrefix(path, parts[0]) {
		return false
	}
	pos := len(parts[0])
	if len(parts) == 1 {
		return !anchored || pos == len(path)
	}
	// Middle parts must appear in order; take the earliest occurrence.
	for _, part := range parts[1 : len(parts)-1] {
		i := strings.Index(path[pos:], part)
		if i < 0 {
			return false
		}
		pos += i + len(part)
	}
	last := parts[len(parts)-1]
	if anchored {
		// The last part must end the path, after pos.
		return len(path)-len(last) >= pos && strings.HasSuffix(path, last)
	}
	return strings.Contains(path[pos:], last)
}
