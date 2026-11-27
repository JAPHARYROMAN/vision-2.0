package embedcheck

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"vision/internal/egress"
	"vision/internal/netgate"
)

func TestFramingAllowed(t *testing.T) {
	cases := []struct {
		hdr  http.Header
		ok   bool
		why  Result
		name string
	}{
		{http.Header{}, true, "", "no headers"},
		{http.Header{"X-Frame-Options": {"DENY"}}, false, XFODeny, "xfo deny"},
		{http.Header{"X-Frame-Options": {"sameorigin"}}, false, XFODeny, "xfo sameorigin"},
		{http.Header{"X-Frame-Options": {"ALLOW-FROM https://a.example"}}, false, XFODeny, "allow-from"},
		{http.Header{"Content-Security-Policy": {"default-src 'self'; frame-ancestors 'none'"}}, false, CSPFrameAncestors, "fa none"},
		{http.Header{"Content-Security-Policy": {"frame-ancestors https://partner.example"}}, false, CSPFrameAncestors, "fa specific"},
		{http.Header{"Content-Security-Policy": {"frame-ancestors *"}}, true, "", "fa star"},
		{http.Header{"Content-Security-Policy": {"script-src 'self'; frame-ancestors 'self' https:"}}, true, "", "fa https"},
		{http.Header{"Content-Security-Policy": {"script-src 'self'"}}, true, "", "csp without fa"},
	}
	for _, c := range cases {
		ok, why := FramingAllowed(c.hdr)
		if ok != c.ok || why != c.why {
			t.Errorf("%s: got %v %q, want %v %q", c.name, ok, why, c.ok, c.why)
		}
	}
}

func TestProbeResultAndModes(t *testing.T) {
	if r, cont := ProbeResult(404, http.Header{}); r != HTTPError || cont {
		t.Fatalf("404: %v %v", r, cont)
	}
	if _, cont := ProbeResult(200, http.Header{}); !cont {
		t.Fatal("200 without framing headers should continue to the browser stage")
	}
	for r, mode := range map[Result]string{
		OK: "INLINE_SANDBOX", XFODeny: "EXTERNAL_HANDOFF", PlayerError: "EXTERNAL_HANDOFF", NoPlayer: "EXTERNAL_HANDOFF",
		Timeout: "", LoadFailed: "", Blocked: "",
	} {
		if got := r.PlaybackMode(); got != mode {
			t.Errorf("%s mode = %q, want %q", r, got, mode)
		}
	}
}

func TestCheckPageEscapesURL(t *testing.T) {
	p := checkPage(`https://x.example/e?a=1&b="><script>`)
	if strings.Contains(p, `"><script>`) || !strings.Contains(p, "&amp;b=&quot;&gt;&lt;script&gt;") {
		t.Fatalf("unescaped: %s", p)
	}
	if !strings.Contains(p, `sandbox="allow-scripts allow-same-origin allow-presentation"`) {
		t.Fatal("check page must use the Viewing Shell's sandbox")
	}
}

// ---------- browser tests (need a local Chrome) ----------

func chromePath() string {
	if p := os.Getenv("VISION_CHROME_PATH"); p != "" {
		return p
	}
	for _, p := range []string{
		`C:\Program Files\Google\Chrome\Application\chrome.exe`,
		`C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe`,
		"/headless-shell/headless-shell",
	} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	for _, n := range []string{"google-chrome", "chromium", "chromium-browser", "chrome"} {
		if p, err := exec.LookPath(n); err == nil {
			return p
		}
	}
	return ""
}

type fakeResolver map[string][]netip.Addr

func (f fakeResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	if a, ok := f[host]; ok {
		return a, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

func TestBrowserCheck(t *testing.T) {
	if testing.Short() {
		t.Skip("browser test")
	}
	chrome := chromePath()
	if chrome == "" {
		t.Skip("no Chrome found; set VISION_CHROME_PATH")
	}

	var mediaHits, secretHits atomic.Int32
	secret := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { secretHits.Add(1) }))
	defer secret.Close()

	mux := http.NewServeMux()
	mux.HandleFunc("/ok", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<html><body><video controls width="640" height="360" src="/v.mp4"></video></body></html>`)
	})
	mux.HandleFunc("/error", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<html><body><div class="video-js"><div class="vjs-error-display" style="width:300px;height:40px">This video is unavailable</div></div></body></html>`)
	})
	mux.HandleFunc("/late-error", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<html><body><video width="640" height="360"></video>
<script>setTimeout(() => { document.body.insertAdjacentHTML('beforeend', '<div class="ytp-error" style="width:300px;height:40px">Video unavailable</div>'); }, 1500)</script></body></html>`)
	})
	mux.HandleFunc("/shadow", func(w http.ResponseWriter, r *http.Request) {
		// A web-component player with its <video> inside an open shadow root.
		fmt.Fprint(w, `<html><body><media-box></media-box><script>
const root = document.querySelector('media-box').attachShadow({mode: 'open'});
root.innerHTML = '<video width="640" height="360"></video>';
</script></body></html>`)
	})
	mux.HandleFunc("/shadow-error", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<html><body><media-box></media-box><script>
const root = document.querySelector('media-box').attachShadow({mode: 'open'});
root.innerHTML = '<video width="640" height="360"></video><p>This item is no longer available.</p>';
</script></body></html>`)
	})
	mux.HandleFunc("/xfo", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Frame-Options", "DENY")
		fmt.Fprint(w, `<html><body><video width="640" height="360"></video></body></html>`)
	})
	mux.HandleFunc("/empty", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<html><body><p>No player here.</p></body></html>`)
	})
	mux.HandleFunc("/sneaky", func(w http.ResponseWriter, r *http.Request) {
		// A hostile embed trying to reach a local service directly.
		fmt.Fprintf(w, `<html><body><video width="640" height="360"></video><img src="%s/steal"></body></html>`, secret.URL)
	})
	mux.HandleFunc("/v.mp4", func(w http.ResponseWriter, r *http.Request) { mediaHits.Add(1) })
	mux.HandleFunc("/tracks", func(w http.ResponseWriter, r *http.Request) {
		// A player that loads its captions with JavaScript (BUILD-PLAN A4). A
		// declarative <track> is not fetched here: Chrome waits for media
		// metadata, and verification blocks media.
		fmt.Fprint(w, `<html><body><video controls width="640" height="360" src="/v.mp4"></video>
<script>fetch('/subs/en.vtt').then(r => r.text());</script></body></html>`)
	})
	mux.HandleFunc("/subs/en.vtt", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/vtt")
		fmt.Fprint(w, `WEBVTT

00:00:01.000 --> 00:00:02.000
hello
`)
	})
	srv := httptest.NewTLSServer(mux)
	defer srv.Close()

	u, _ := url.Parse(srv.URL)
	ap := netip.MustParseAddrPort(u.Host)
	cfg := netgate.DefaultConfig()
	cfg.AllowedPorts = append(cfg.AllowedPorts, ap.Port())
	cfg.ExtraAllowedPrefixes = []netip.Prefix{netip.PrefixFrom(ap.Addr(), 32)}
	cfg.Resolver = fakeResolver{"player.example": {ap.Addr()}}
	proxy, err := egress.Start(netgate.New(cfg), egress.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()

	ctx := context.Background()
	b, err := NewBrowser(ctx, BrowserOptions{ExecPath: chrome, ProxyURL: proxy.URL(), InsecureTLSForTests: true,
		MinWait: 2500 * time.Millisecond, MaxWait: 6 * time.Second})
	if err != nil {
		t.Fatalf("start chrome: %v", err)
	}
	defer b.Close()

	base := fmt.Sprintf("https://player.example:%d", ap.Port())
	for path, want := range map[string]Result{
		"/ok":           OK,
		"/error":        PlayerError,
		"/late-error":   PlayerError, // an error appearing after the player must win
		"/xfo":          LoadFailed,  // the probe stage normally catches this first
		"/empty":        NoPlayer,
		"/shadow":       OK,
		"/shadow-error": PlayerError,
		"/sneaky":       OK,
	} {
		if got := b.Check(ctx, base+path); got != want {
			t.Errorf("%s: %s, want %s", path, got, want)
		}
	}
	res, captured := b.CheckDetailed(ctx, base+"/tracks")
	if res != OK || len(captured) != 1 || !strings.HasSuffix(captured[0], "/subs/en.vtt") {
		t.Errorf("caption capture: result=%s captured=%v", res, captured)
	}
	if mediaHits.Load() != 0 {
		t.Errorf("the media file was requested %d times; media must be aborted in the browser", mediaHits.Load())
	}
	if secretHits.Load() != 0 {
		t.Errorf("an embed reached a loopback service %d times; loopback must go through the gate", secretHits.Load())
	}
	if proxy.Refused.Load() == 0 {
		t.Error("the proxy should have refused the loopback request")
	}

	// A plain-HTTP embed cannot play inside the HTTPS shell (mixed content).
	if got := b.Check(ctx, strings.Replace(base, "https://", "http://", 1)+"/ok"); got == OK {
		t.Error("a plain-HTTP embed must not be reported playable")
	}

	if _, err := NewBrowser(ctx, BrowserOptions{ExecPath: chrome}); err != ErrNoProxy {
		t.Fatalf("starting without a proxy must fail: %v", err)
	}
}

func TestIsCaptionRequest(t *testing.T) {
	for _, c := range []struct {
		typ, url string
		want     bool
	}{
		{"TextTrack", "https://a.example/x", true},
		{"XHR", "https://a.example/subs/en.vtt?token=1", true},
		{"Fetch", "https://a.example/s.SRT", true},
		{"Script", "https://a.example/app.js", false},
		{"TextTrack", "http://a.example/en.vtt", false}, // HTTPS only
	} {
		if got := IsCaptionRequest(c.typ, c.url); got != c.want {
			t.Errorf("IsCaptionRequest(%s, %s) = %v", c.typ, c.url, got)
		}
	}
}
