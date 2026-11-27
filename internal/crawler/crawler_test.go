package crawler

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"sync/atomic"
	"testing"
	"time"
	"vision/internal/testdb"

	"github.com/jackc/pgx/v5/pgxpool"

	"vision/internal/domainpolicy"
	"vision/internal/embedcheck"
	"vision/internal/extract"
	"vision/internal/frontier"
	"vision/internal/ingest"
	"vision/internal/moments"
	"vision/internal/netgate"
	"vision/internal/politeness"
	"vision/internal/robots"
)

const site = "crawl-test.example"

type fakeResolver map[string][]netip.Addr

func (f fakeResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	if a, ok := f[host]; ok {
		return a, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

type testSite struct {
	srv        *httptest.Server
	origin     string // http://crawl-test.example:PORT
	watchGone  atomic.Bool
	mediaHits  atomic.Int32
	privateHit atomic.Int32
}

func gz(s string) []byte {
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	w.Write([]byte(s))
	w.Close()
	return b.Bytes()
}

func newTestSite(t *testing.T) *testSite {
	ts := &testSite{}
	mux := http.NewServeMux()
	mux.HandleFunc("/robots.txt", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "User-agent: *\nDisallow: /private/\nSitemap: %s/sitemap_index.xml\n", ts.origin)
	})
	mux.HandleFunc("/sitemap_index.xml", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `<sitemapindex><sitemap><loc>%s/video-sitemap.xml.gz</loc></sitemap>
<sitemap><loc>https://other-site.example/s.xml</loc></sitemap></sitemapindex>`, ts.origin)
	})
	mux.HandleFunc("/video-sitemap.xml.gz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/gzip")
		w.Write(gz(fmt.Sprintf(`<urlset xmlns:video="http://www.google.com/schemas/sitemap-video/1.1">
<url><loc>%[1]s/watch/1</loc><video:video><video:title>Sitemap video</video:title>
  <video:duration>300</video:duration><video:restriction relationship="allow">TZ KE</video:restriction></video:video></url>
<url><loc>%[1]s/private/2</loc><video:video><video:title>Private video</video:title></video:video></url>
<url><loc>%[1]s/page/3</loc></url>
<url><loc>%[1]s/page/4</loc></url>
<url><loc>%[1]s/clip.mp4</loc></url>
<url><loc>https://evil-site.example/x</loc><video:video><video:title>Offsite</video:title></video:video></url>
</urlset>`, ts.origin)))
	})
	mux.HandleFunc("/watch/1", func(w http.ResponseWriter, r *http.Request) {
		if ts.watchGone.Load() {
			w.WriteHeader(http.StatusGone)
			return
		}
		fmt.Fprint(w, "<html><title>Watch</title></html>")
	})
	mux.HandleFunc("/page/3", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<html><head><script type="application/ld+json">
{"@type":"VideoObject","name":"JSON-LD lecture","duration":"PT45M","embedUrl":"https://tube.example/videos/embed/abc12345",
 "caption":{"contentUrl":"/subs/en.vtt","encodingFormat":"text/vtt","inLanguage":"en"}}</script></head></html>`)
	})
	mux.HandleFunc("/page/4", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<html><head><meta name="robots" content="noindex">
<script type="application/ld+json">{"@type":"VideoObject","name":"Hidden","embedUrl":"https://tube.example/videos/embed/zzz99999"}</script></head></html>`)
	})
	mux.HandleFunc("/private/", func(w http.ResponseWriter, r *http.Request) { ts.privateHit.Add(1) })
	mux.HandleFunc("/clip.mp4", func(w http.ResponseWriter, r *http.Request) { ts.mediaHits.Add(1) })
	ts.srv = httptest.NewServer(mux)
	t.Cleanup(ts.srv.Close)
	u, _ := url.Parse(ts.srv.URL)
	ts.origin = "http://" + site + ":" + u.Port()
	return ts
}

func newTestCrawler(t *testing.T, ts *testSite) (*Crawler, *pgxpool.Pool) {
	t.Helper()
	dsn := testdb.URL(t)
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	clean := func() {
		ctx := context.Background()
		pool.Exec(ctx, `DELETE FROM availability_routes WHERE source_domain = $1`, site)
		pool.Exec(ctx, `DELETE FROM canonical_works WHERE metadata->>'source_domain' = $1`, site)
		pool.Exec(ctx, `DELETE FROM crawl_frontier WHERE domain IN ($1, 'other-site.example', 'evil-site.example')`, site)
		pool.Exec(ctx, `DELETE FROM domain_policies WHERE domain = $1`, site)
	}
	clean()
	t.Cleanup(func() { clean(); pool.Close() })

	u, _ := url.Parse(ts.srv.URL)
	ap := netip.MustParseAddrPort(u.Host)
	cfg := netgate.DefaultConfig()
	cfg.AllowedPorts = append(cfg.AllowedPorts, ap.Port())
	cfg.ExtraAllowedPrefixes = []netip.Prefix{netip.PrefixFrom(ap.Addr(), 32)}
	cfg.Resolver = fakeResolver{site: {ap.Addr()}}
	gate := netgate.New(cfg)
	client := netgate.NewHTTPClient(gate, netgate.DefaultClientOptions())

	c := &Crawler{
		Gate:     gate,
		Client:   client,
		Robots:   robots.NewChecker(client, robots.NewMemoryStore()),
		Policies: domainpolicy.New(pool),
		Frontier: frontier.NewStore(pool),
		Ingest:   ingest.NewStore(pool),
		Limiter:  politeness.New(),
		Log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		Stats:    NewStats(),
		Cfg:      Config{Workers: 4, MinDelay: -1, Idle: 10 * time.Millisecond},
	}
	return c, pool
}

// drain runs batches until no work for the test site remains due.
func drain(t *testing.T, c *Crawler) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for i := 0; i < 50; i++ {
		n, err := c.RunBatch(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			return
		}
	}
	t.Fatal("frontier did not drain")
}

type routeInfo struct {
	via, playback, regions, title, captions string
}

func routes(t *testing.T, pool *pgxpool.Pool) map[string]routeInfo {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
		SELECT r.page_url, r.discovered_via, r.playback_mode, array_to_string(r.regions, ','), w.title, r.caption_tracks::text
		FROM availability_routes r JOIN canonical_works w ON w.id = r.work_id WHERE r.source_domain = $1`, site)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]routeInfo{}
	for rows.Next() {
		var page string
		var ri routeInfo
		rows.Scan(&page, &ri.via, &ri.playback, &ri.regions, &ri.title, &ri.captions)
		out[page] = ri
	}
	return out
}

func TestCrawlEndToEnd(t *testing.T) {
	ts := newTestSite(t)
	c, pool := newTestCrawler(t, ts)
	ctx := context.Background()

	if n, err := c.SeedSite(ctx, ts.origin+"/"); err != nil || n != 1 {
		t.Fatalf("seed: n=%d err=%v", n, err)
	}
	drain(t, c)

	got := routes(t, pool)
	w1, ok := got[ts.origin+"/watch/1"]
	if !ok || w1.via != "VIDEO_SITEMAP" || w1.title != "Sitemap video" || w1.regions != "TZ,KE" || w1.playback != "EXTERNAL_HANDOFF" {
		t.Errorf("sitemap route = %+v ok=%v", w1, ok)
	}
	p3, ok := got[ts.origin+"/page/3"]
	if !ok || p3.via != "JSON_LD" || p3.playback != "EMBED_UNVERIFIED" || p3.captions == "[]" {
		t.Errorf("JSON-LD route = %+v ok=%v", p3, ok)
	}
	for _, bad := range []string{"/private/2", "/page/4", "/clip.mp4"} {
		if _, ok := got[ts.origin+bad]; ok {
			t.Errorf("%s must not be indexed", bad)
		}
	}
	if len(got) != 2 {
		t.Errorf("routes = %d, want 2: %v", len(got), got)
	}
	if ts.privateHit.Load() != 0 || ts.mediaHits.Load() != 0 {
		t.Errorf("fetched disallowed=%d media=%d; both must be zero", ts.privateHit.Load(), ts.mediaHits.Load())
	}
	var offsite int
	pool.QueryRow(ctx, `SELECT count(*) FROM crawl_frontier WHERE domain IN ('other-site.example', 'evil-site.example')`).Scan(&offsite)
	if offsite != 0 {
		t.Error("off-site URLs from a sitemap must not be queued")
	}
	snap := c.Stats.Snapshot()
	if snap["blocked_robots"] < 1 || snap["noindex"] != 1 || snap["refused_media"] != 1 {
		t.Errorf("stats = %s", c.Stats)
	}

	// Liveness: alive, then gone (heuristic: counted, not yet dead).
	pool.Exec(ctx, `UPDATE availability_routes SET last_verified_at = NOW() - interval '10 days' WHERE source_domain = $1`, site)
	if n, err := c.VerifyBatch(ctx, 100); err != nil || n < 2 {
		t.Fatalf("verify: n=%d err=%v", n, err)
	}
	ts.watchGone.Store(true)
	pool.Exec(ctx, `UPDATE availability_routes SET last_verified_at = NOW() - interval '10 days' WHERE source_domain = $1`, site)
	c.VerifyBatch(ctx, 100)
	var failures int
	var alive bool
	pool.QueryRow(ctx, `SELECT consecutive_failures, is_alive FROM availability_routes WHERE page_url = $1`, ts.origin+"/watch/1").Scan(&failures, &alive)
	if failures != 1 || !alive {
		t.Errorf("after one 410: failures=%d alive=%v (needs repeated, spaced failures)", failures, alive)
	}

	// Opt-out: the verifier de-indexes the site's pages.
	domainpolicy.New(pool).SetStatus(ctx, site, domainpolicy.OptedOut, "test")
	pool.Exec(ctx, `UPDATE availability_routes SET last_verified_at = NOW() - interval '10 days' WHERE source_domain = $1`, site)
	c.VerifyBatch(ctx, 100)
	if left := routes(t, pool); len(left) != 0 {
		t.Errorf("opted-out routes survived verification: %v", left)
	}
}

func TestRobotsDisallowLaterDeIndexesPage(t *testing.T) {
	ts := newTestSite(t)
	c, pool := newTestCrawler(t, ts)
	ctx := context.Background()
	// A page indexed earlier now sits under a disallowed path.
	if _, err := c.Ingest.Upsert(ctx, ingest.Candidate{PageURL: ts.origin + "/private/9", Title: "Old"}); err != nil {
		t.Fatal(err)
	}
	c.Frontier.Enqueue(ctx, []frontier.New{{URL: ts.origin + "/private/9", Kind: frontier.KindPage}})
	drain(t, c)
	if _, ok := routes(t, pool)[ts.origin+"/private/9"]; ok {
		t.Fatal("a robots-disallowed page must be de-indexed")
	}
	if ts.privateHit.Load() != 0 {
		t.Fatal("the disallowed page must not be fetched")
	}
}

func TestShutdownReleasesInsteadOfFailing(t *testing.T) {
	ts := newTestSite(t)
	c, pool := newTestCrawler(t, ts)
	ctx := context.Background()
	page := ts.origin + "/page/3"
	c.Frontier.Enqueue(ctx, []frontier.New{{URL: page, Kind: frontier.KindPage}})
	items, err := c.Frontier.Claim(ctx, 10, 5, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	var it frontier.Item
	for _, i := range items {
		if i.URL == page {
			it = i
		}
	}
	if it.URL == "" {
		t.Fatal("test page not claimed")
	}

	stopped, cancel := context.WithCancel(ctx)
	cancel() // the crawl is shutting down
	c.process(stopped, it)

	var fails int
	var leased, due bool
	pool.QueryRow(ctx, `SELECT fail_count, lease_until IS NOT NULL, next_fetch_at <= NOW() FROM crawl_frontier WHERE url = $1`, page).
		Scan(&fails, &leased, &due)
	if fails != 0 || leased || !due {
		t.Fatalf("after shutdown: fail_count=%d leased=%v due=%v; want 0, false, true", fails, leased, due)
	}
	if c.Stats.Snapshot()["interrupted"] != 1 {
		t.Fatalf("stats = %s", c.Stats)
	}
}

type fakeBrowser struct{ calls atomic.Int32 }

func (f *fakeBrowser) Check(context.Context, string) embedcheck.Result {
	f.calls.Add(1)
	return embedcheck.OK
}

func TestEmbedVerification(t *testing.T) {
	ts := newTestSite(t) // only for the database fixture
	c, pool := newTestCrawler(t, ts)
	ctx := context.Background()

	embeds := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/robots.txt":
			http.NotFound(w, r)
		case "/videos/embed/ok":
			fmt.Fprint(w, "<html>player</html>")
		case "/videos/embed/xfo":
			w.Header().Set("X-Frame-Options", "SAMEORIGIN")
			fmt.Fprint(w, "<html>player</html>")
		default:
			http.NotFound(w, r)
		}
	}))
	defer embeds.Close()
	eu, _ := url.Parse(embeds.URL)
	eap := netip.MustParseAddrPort(eu.Host)

	// Rebuild the gate so it also admits the embed host, and trust its test certificate.
	su, _ := url.Parse(ts.srv.URL)
	sap := netip.MustParseAddrPort(su.Host)
	cfg := netgate.DefaultConfig()
	cfg.AllowedPorts = append(cfg.AllowedPorts, sap.Port(), eap.Port())
	cfg.ExtraAllowedPrefixes = []netip.Prefix{netip.PrefixFrom(sap.Addr(), 32)}
	cfg.Resolver = fakeResolver{site: {sap.Addr()}, "embed-" + site: {eap.Addr()}}
	c.Gate = netgate.New(cfg)
	opts := netgate.DefaultClientOptions()
	opts.TLS = embeds.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	opts.TLS.ServerName = "example.com" // the httptest certificate's name
	c.Client = netgate.NewHTTPClient(c.Gate, opts)
	c.Robots = robots.NewChecker(c.Client, robots.NewMemoryStore())
	defer pool.Exec(ctx, `DELETE FROM domain_policies WHERE domain = $1`, "embed-"+site)

	embedBase := fmt.Sprintf("https://embed-%s:%d/videos/embed/", site, eap.Port())
	pages := map[string]string{
		"ok":   embedBase + "ok",
		"xfo":  embedBase + "xfo",
		"gone": embedBase + "gone",
		"http": fmt.Sprintf("http://embed-%s:%d/videos/embed/ok", site, eap.Port()),
	}
	for name, embed := range pages {
		if _, err := c.Ingest.Upsert(ctx, ingest.Candidate{PageURL: ts.origin + "/watch/" + name, Title: name, EmbedURL: embed}); err != nil {
			t.Fatal(err)
		}
	}

	browser := &fakeBrowser{}
	// Batches take at most 3 embeds per domain, so this one domain needs two.
	total := 0
	for i := 0; i < 5; i++ {
		n, err := c.EmbedBatch(ctx, browser, 100)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 && n != 3 {
			t.Fatalf("first batch took %d embeds from one domain, want 3", n)
		}
		if n == 0 {
			break
		}
		total += n
	}
	if total != 4 {
		t.Fatalf("checked %d embeds, want 4", total)
	}
	want := map[string][2]string{
		"ok":   {"INLINE_SANDBOX", "OK"},
		"xfo":  {"EXTERNAL_HANDOFF", "XFO_DENY"},
		"gone": {"EXTERNAL_HANDOFF", "HTTP_ERROR"},
		"http": {"EXTERNAL_HANDOFF", "INSECURE"},
	}
	for name, w := range want {
		var mode, result string
		pool.QueryRow(ctx, `SELECT playback_mode, embed_check_result FROM availability_routes WHERE page_url = $1`,
			ts.origin+"/watch/"+name).Scan(&mode, &result)
		if mode != w[0] || result != w[1] {
			t.Errorf("%s: mode=%s result=%s, want %s %s", name, mode, result, w[0], w[1])
		}
	}
	if n := browser.calls.Load(); n != 1 {
		t.Errorf("browser ran %d times; only the embed that passed the probe should reach it", n)
	}
	if n, _ := c.EmbedBatch(ctx, browser, 100); n != 0 {
		t.Errorf("%d embeds due again immediately after conclusive checks", n)
	}
}

func TestCaptionIngestion(t *testing.T) {
	ts := newTestSite(t)
	c, pool := newTestCrawler(t, ts)
	ctx := context.Background()
	c.Moments = moments.NewStore(pool)

	var mediaHits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/robots.txt", func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	mux.HandleFunc("/subs/en.vtt", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "WEBVTT\n\n00:00:01.000 --> 00:00:03.000\nPhotosynthesis turns light into sugar.\n\n00:01:00.000 --> 00:01:02.000\nChlorophyll absorbs red and blue light.\n")
	})
	mux.HandleFunc("/hls/master.m3u8", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		fmt.Fprint(w, "#EXTM3U\n#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID=\"s\",LANGUAGE=\"sw\",NAME=\"Kiswahili\",URI=\"subs.m3u8\"\n#EXT-X-STREAM-INF:BANDWIDTH=1,SUBTITLES=\"s\"\nvideo.m3u8\n")
	})
	mux.HandleFunc("/hls/subs.m3u8", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		fmt.Fprint(w, "#EXTM3U\n#EXTINF:6,\ns0.vtt\n#EXTINF:6,\ns1.vtt\n#EXT-X-ENDLIST\n")
	})
	mux.HandleFunc("/hls/s0.vtt", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "WEBVTT\nX-TIMESTAMP-MAP=MPEGTS:0,LOCAL:00:00:00.000\n\n00:00:01.000 --> 00:00:02.000\nHabari za asubuhi\n")
	})
	mux.HandleFunc("/hls/s1.vtt", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "WEBVTT\nX-TIMESTAMP-MAP=MPEGTS:540000,LOCAL:00:00:00.000\n\n00:00:00.500 --> 00:00:01.500\nKaribu darasani\n")
	})
	mux.HandleFunc("/hls/video.m3u8", func(w http.ResponseWriter, r *http.Request) { mediaHits.Add(1) })
	srv := httptest.NewServer(mux)
	defer srv.Close()

	su, _ := url.Parse(ts.srv.URL)
	sap := netip.MustParseAddrPort(su.Host)
	cu, _ := url.Parse(srv.URL)
	cap := netip.MustParseAddrPort(cu.Host)
	cfg := netgate.DefaultConfig()
	cfg.AllowedPorts = append(cfg.AllowedPorts, sap.Port(), cap.Port())
	cfg.ExtraAllowedPrefixes = []netip.Prefix{netip.PrefixFrom(sap.Addr(), 32)}
	cfg.Resolver = fakeResolver{site: {sap.Addr()}, "subs-" + site: {cap.Addr()}}
	c.Gate = netgate.New(cfg)
	c.Client = netgate.NewHTTPClient(c.Gate, netgate.DefaultClientOptions())
	c.Robots = robots.NewChecker(c.Client, robots.NewMemoryStore())
	defer pool.Exec(ctx, `DELETE FROM domain_policies WHERE domain = $1`, "subs-"+site)

	subs := fmt.Sprintf("http://subs-%s:%d", site, cap.Port())
	r, err := c.Ingest.Upsert(ctx, ingest.Candidate{
		PageURL: ts.origin + "/lecture/1", Title: "Plant biology", Via: "JSON_LD",
		Captions: []extract.Caption{
			{URL: subs + "/subs/en.vtt", Lang: "en", Kind: "captions"},
			{URL: subs + "/hls/master.m3u8", Lang: "", Kind: "subtitles"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	if n, err := c.CaptionBatch(ctx, 100); err != nil || n < 1 {
		t.Fatalf("CaptionBatch: n=%d err=%v", n, err)
	}
	var status string
	var cues int
	pool.QueryRow(ctx, `SELECT captions_status, caption_cues FROM availability_routes WHERE id = $1`, r.RouteID).Scan(&status, &cues)
	if status != "OK" || cues != 4 {
		t.Fatalf("status=%s cues=%d, want OK 4", status, cues)
	}
	var swStart int
	pool.QueryRow(ctx, `SELECT start_ms FROM media_moments WHERE route_id = $1 AND lang = 'sw' AND text = 'Karibu darasani'`, r.RouteID).Scan(&swStart)
	if swStart != 6500 {
		t.Errorf("HLS segment cue at %d ms, want 6500 (timestamp map applied)", swStart)
	}
	var hits int
	pool.QueryRow(ctx, `SELECT count(*) FROM moment_windows WHERE route_id = $1 AND text_tsv @@ plainto_tsquery('simple', 'chlorophyll')`, r.RouteID).Scan(&hits)
	if hits == 0 {
		t.Error("caption text is not searchable in moment windows")
	}
	if mediaHits.Load() != 0 {
		t.Errorf("a video playlist was fetched %d times", mediaHits.Load())
	}
}

func TestCaptionStatusFromHTTPErrors(t *testing.T) {
	ts := newTestSite(t)
	c, pool := newTestCrawler(t, ts)
	ctx := context.Background()
	c.Moments = moments.NewStore(pool)

	mux := http.NewServeMux()
	mux.HandleFunc("/robots.txt", func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	mux.HandleFunc("/denied.vtt", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusForbidden) })
	mux.HandleFunc("/broken.vtt", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusBadGateway) })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	su, _ := url.Parse(ts.srv.URL)
	sap := netip.MustParseAddrPort(su.Host)
	cu, _ := url.Parse(srv.URL)
	cap := netip.MustParseAddrPort(cu.Host)
	cfg := netgate.DefaultConfig()
	cfg.AllowedPorts = append(cfg.AllowedPorts, sap.Port(), cap.Port())
	cfg.ExtraAllowedPrefixes = []netip.Prefix{netip.PrefixFrom(sap.Addr(), 32)}
	cfg.Resolver = fakeResolver{site: {sap.Addr()}, "subs-" + site: {cap.Addr()}}
	c.Gate = netgate.New(cfg)
	c.Client = netgate.NewHTTPClient(c.Gate, netgate.DefaultClientOptions())
	c.Robots = robots.NewChecker(c.Client, robots.NewMemoryStore())
	defer pool.Exec(ctx, `DELETE FROM domain_policies WHERE domain = $1`, "subs-"+site)
	subs := fmt.Sprintf("http://subs-%s:%d", site, cap.Port())

	for name, path := range map[string]string{"denied": "/denied.vtt", "broken": "/broken.vtt", "missing": "/missing.vtt"} {
		if _, err := c.Ingest.Upsert(ctx, ingest.Candidate{PageURL: ts.origin + "/cap/" + name, Title: name, Via: "JSON_LD",
			Captions: []extract.Caption{{URL: subs + path, Lang: "en"}}}); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 3; i++ {
		if n, _ := c.CaptionBatch(ctx, 100); n == 0 {
			break
		}
	}
	for name, want := range map[string]string{"denied": "BLOCKED", "broken": "ERROR", "missing": "NONE"} {
		var status string
		pool.QueryRow(ctx, `SELECT captions_status FROM availability_routes WHERE page_url = $1`, ts.origin+"/cap/"+name).Scan(&status)
		if status != want {
			t.Errorf("%s: status %s, want %s", name, status, want)
		}
	}
}
