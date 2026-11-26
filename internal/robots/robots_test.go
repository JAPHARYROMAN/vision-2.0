package robots

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func mustURL(t *testing.T, s string) *url.URL {
	t.Helper()
	u, err := url.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func check(t *testing.T, p *Policy, path string, want bool) {
	t.Helper()
	if got := p.Allowed(mustURL(t, "https://example.com"+path)); got != want {
		t.Errorf("Allowed(%q) = %v, want %v", path, got, want)
	}
}

func TestGroupSelection(t *testing.T) {
	body := []byte(`
User-agent: *
Disallow: /private

User-agent: VISIONBot/1.0
Disallow: /no-vision

User-agent: OtherBot
Disallow: /
`)
	p := Parse(body, ProductToken)
	check(t, p, "/no-vision/x", false)
	check(t, p, "/private", true) // our own group replaces the * group
	check(t, p, "/", true)

	other := Parse(body, "SomeoneElse")
	check(t, other, "/private", false)
	check(t, other, "/no-vision", true)
}

func TestGroupMatchingIsCaseInsensitive(t *testing.T) {
	p := Parse([]byte("User-agent: visionbot\nDisallow: /x\n"), ProductToken)
	check(t, p, "/x", false)
}

func TestMultipleAgentsShareAGroup(t *testing.T) {
	p := Parse([]byte("User-agent: a\nUser-agent: VISIONBot\nUser-agent: b\nDisallow: /shared\n"), ProductToken)
	check(t, p, "/shared", false)
}

func TestGroupsForSameAgentAreCombined(t *testing.T) {
	p := Parse([]byte(`
User-agent: VISIONBot
Disallow: /a

User-agent: other
Disallow: /b

User-agent: VISIONBot
Disallow: /c
`), ProductToken)
	check(t, p, "/a", false)
	check(t, p, "/b", true)
	check(t, p, "/c", false)
}

func TestLongestMatchWinsAndAllowWinsTies(t *testing.T) {
	p := Parse([]byte(`
User-agent: *
Disallow: /videos/
Allow: /videos/public/
Disallow: /tie
Allow: /tie
`), ProductToken)
	check(t, p, "/videos/secret", false)
	check(t, p, "/videos/public/a", true)
	check(t, p, "/tie", true)
}

func TestWildcardsAndAnchors(t *testing.T) {
	p := Parse([]byte(`
User-agent: *
Disallow: /*.mp4$
Disallow: /search*q=
Disallow: /exact$
Allow: /*/public/*.html
Disallow: /*/
`), ProductToken)
	check(t, p, "/clip.mp4", false)
	check(t, p, "/clip.mp4?x=1", true) // $ anchors the full path+query
	check(t, p, "/search?q=cats", false)
	check(t, p, "/searchresults?page=1&q=cats", false)
	check(t, p, "/exact", false)
	check(t, p, "/exactly", true)
	check(t, p, "/a/public/index.html", true) // longer allow beats "/*/"
	check(t, p, "/a/private/index.html", false)
	check(t, p, "/top-level", true)
}

func TestEmptyDisallowAllowsEverything(t *testing.T) {
	p := Parse([]byte("User-agent: *\nDisallow:\n"), ProductToken)
	check(t, p, "/anything", true)
}

func TestNoMatchingGroupAllowsEverything(t *testing.T) {
	p := Parse([]byte("User-agent: OnlyThisBot\nDisallow: /\n"), ProductToken)
	check(t, p, "/anything", true)
}

func TestRobotsTxtIsAlwaysAllowed(t *testing.T) {
	p := Parse([]byte("User-agent: *\nDisallow: /\n"), ProductToken)
	check(t, p, "/robots.txt", true)
	check(t, p, "/other", false)
}

func TestCommentsBOMAndCase(t *testing.T) {
	p := Parse([]byte("\xef\xbb\xbfUSER-AGENT: * # everyone\nDISALLOW: /x # no x\n"), ProductToken)
	check(t, p, "/x", false)
}

func TestPercentEncodingNormalisation(t *testing.T) {
	p := Parse([]byte("User-agent: *\nDisallow: /a%3cb\nDisallow: /café\n"), ProductToken)
	check(t, p, "/a%3Cb", false)
	check(t, p, "/caf%C3%A9", false)
	check(t, p, "/caf%c3%a9", false)
}

func TestCrawlDelayAndSitemaps(t *testing.T) {
	p := Parse([]byte(`
Sitemap: https://example.com/video-sitemap.xml
User-agent: VISIONBot
Crawl-delay: 2.5
Disallow: /x
Sitemap: https://example.com/other.xml
`), ProductToken)
	d, ok := p.CrawlDelay()
	if !ok || d != 2500*time.Millisecond {
		t.Fatalf("crawl delay = %v %v", d, ok)
	}
	if got := p.Sitemaps(); len(got) != 2 {
		t.Fatalf("sitemaps = %v", got)
	}

	capped := Parse([]byte("User-agent: *\nCrawl-delay: 86400\n"), ProductToken)
	if d, _ := capped.CrawlDelay(); d != MaxCrawlDelay {
		t.Fatalf("crawl delay not capped: %v", d)
	}
}

func TestOversizedFileIsTruncatedNotRejected(t *testing.T) {
	var b strings.Builder
	b.WriteString("User-agent: *\nDisallow: /early\n")
	for b.Len() < MaxBytes+1024 {
		b.WriteString("# padding padding padding padding padding padding padding\n")
	}
	b.WriteString("Disallow: /late\n")
	p := Parse([]byte(b.String()), ProductToken)
	check(t, p, "/early", false)
	check(t, p, "/late", true) // beyond the parse limit
}

func TestFromStatus(t *testing.T) {
	u := mustURL(t, "https://example.com/page")
	for _, c := range []struct {
		status int
		want   bool
	}{
		{200, false}, // body disallows /
		{404, true},  // unavailable: allow all
		{403, true},  // RFC 9309: 4xx is "unavailable", including 401/403
		{429, true},
		{500, false}, // unreachable: disallow all
		{503, false},
		{0, false}, // network failure
	} {
		p := FromStatus(c.status, []byte("User-agent: *\nDisallow: /\n"), ProductToken)
		if got := p.Allowed(u); got != c.want {
			t.Errorf("status %d: Allowed = %v, want %v", c.status, got, c.want)
		}
	}
}

func TestCheckerCachesPerOriginAndRespectsTTL(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/robots.txt" {
			t.Errorf("unexpected fetch %s", r.URL.Path)
		}
		hits.Add(1)
		fmt.Fprint(w, "User-agent: *\nDisallow: /blocked\n")
	}))
	defer srv.Close()

	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	c := NewChecker(srv.Client(), NewMemoryStore())
	c.now = func() time.Time { return now }
	ctx := context.Background()

	if ok, err := c.Allowed(ctx, mustURL(t, srv.URL+"/blocked/1")); err != nil || ok {
		t.Fatalf("blocked path: ok=%v err=%v", ok, err)
	}
	if ok, _ := c.Allowed(ctx, mustURL(t, srv.URL+"/open")); !ok {
		t.Fatal("open path should be allowed")
	}
	if n := hits.Load(); n != 1 {
		t.Fatalf("fetched %d times, want 1 (cached)", n)
	}

	now = now.Add(DefaultTTL)
	c.Allowed(ctx, mustURL(t, srv.URL+"/open"))
	if n := hits.Load(); n != 2 {
		t.Fatalf("fetched %d times after TTL, want 2", n)
	}
}

func TestCheckerTreatsServerErrorsAsDisallowAll(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	c := NewChecker(srv.Client(), NewMemoryStore())
	if ok, err := c.Allowed(context.Background(), mustURL(t, srv.URL+"/x")); err != nil || ok {
		t.Fatalf("5xx must disallow: ok=%v err=%v", ok, err)
	}
}

func TestCheckerTreatsNetworkFailureAsDisallowAll(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	addr := srv.URL
	srv.Close() // nothing listens now

	c := NewChecker(&http.Client{Timeout: 2 * time.Second}, NewMemoryStore())
	if ok, err := c.Allowed(context.Background(), mustURL(t, addr+"/x")); err != nil || ok {
		t.Fatalf("network failure must disallow: ok=%v err=%v", ok, err)
	}
}

func TestCheckerCollapsesConcurrentFetches(t *testing.T) {
	var hits atomic.Int32
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		<-release
		fmt.Fprint(w, "User-agent: *\nAllow: /\n")
	}))
	defer srv.Close()

	c := NewChecker(srv.Client(), NewMemoryStore())
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.Allowed(context.Background(), mustURL(t, srv.URL+"/x"))
		}()
	}
	time.Sleep(100 * time.Millisecond)
	close(release)
	wg.Wait()
	if n := hits.Load(); n != 1 {
		t.Fatalf("fetched %d times, want 1", n)
	}
}

func TestOriginKey(t *testing.T) {
	for in, want := range map[string]string{
		"https://Example.com/a":      "https://example.com:443",
		"http://example.com/a":       "http://example.com:80",
		"https://example.com:8443/a": "https://example.com:8443",
	} {
		if got := originKey(mustURL(t, in)); got != want {
			t.Errorf("originKey(%s) = %s, want %s", in, got, want)
		}
	}
}
