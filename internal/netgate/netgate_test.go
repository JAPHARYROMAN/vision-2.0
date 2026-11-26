package netgate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

func defaultGate() *Gate { return New(DefaultConfig()) }

func reasonOf(t *testing.T, err error) Reason {
	t.Helper()
	var be *BlockedError
	if !errors.As(err, &be) {
		t.Fatalf("expected *BlockedError, got %v", err)
	}
	if !errors.Is(err, ErrBlocked) {
		t.Fatalf("BlockedError must match ErrBlocked")
	}
	return be.Reason
}

func TestCheckAddrBlocksEveryReservedRange(t *testing.T) {
	g := defaultGate()
	blockedAddrs := []string{
		"0.0.0.0", "0.1.2.3",
		"10.0.0.1", "10.255.255.255",
		"100.64.0.1", "100.127.255.254",
		"127.0.0.1", "127.255.255.254",
		"169.254.169.254", // cloud metadata
		"172.16.0.1", "172.31.255.255",
		"192.0.0.8", "192.0.2.1", "192.88.99.1",
		"192.168.0.1", "192.168.255.255",
		"198.18.0.1", "198.19.255.255",
		"198.51.100.7", "203.0.113.9",
		"224.0.0.1", "239.255.255.250",
		"240.0.0.1", "255.255.255.255",
		"::", "::1",
		"::ffff:127.0.0.1", "::ffff:10.0.0.1", "::ffff:169.254.169.254", // IPv4-mapped
		"64:ff9b::a00:1", "64:ff9b:1::1",
		"100::1",
		"2001::1", "2001:db8::1",
		"2002:a00:1::1",
		"fc00::1", "fd12:3456::1",
		"fe80::1", "fe80::1%eth0",
		"fec0::1",
		"ff02::1",
	}
	for _, s := range blockedAddrs {
		t.Run(s, func(t *testing.T) {
			err := g.CheckAddr(netip.MustParseAddr(s))
			if err == nil {
				t.Fatalf("%s must be blocked", s)
			}
			if r := reasonOf(t, err); r != ReasonAddress {
				t.Fatalf("reason = %s, want %s", r, ReasonAddress)
			}
		})
	}
}

func TestCheckAddrAllowsPublicAddresses(t *testing.T) {
	g := defaultGate()
	for _, s := range []string{
		"1.1.1.1", "8.8.8.8", "93.184.215.14", "100.63.255.255", "100.128.0.0",
		"172.15.255.255", "172.32.0.0", "192.169.0.1", "198.17.255.255", "198.20.0.0",
		"2606:4700:4700::1111", "2001:4860:4860::8888", "::ffff:8.8.8.8",
	} {
		if err := g.CheckAddr(netip.MustParseAddr(s)); err != nil {
			t.Errorf("%s should be allowed: %v", s, err)
		}
	}
}

func TestCheckAddrRejectsInvalid(t *testing.T) {
	if err := defaultGate().CheckAddr(netip.Addr{}); err == nil {
		t.Fatal("zero Addr must be blocked")
	}
}

func TestCheckURL(t *testing.T) {
	g := defaultGate()
	cases := []struct {
		raw  string
		want Reason // "" means allowed
	}{
		{"https://example.com/video", ""},
		{"http://example.com/", ""},
		{"http://example.com:8080/", ""},
		{"https://example.com:8443/", ""},
		{"HTTPS://Example.COM./watch", ""},
		{"https://1.1.1.1/", ""},

		{"ftp://example.com/file", ReasonScheme},
		{"file:///etc/passwd", ReasonScheme},
		{"gopher://example.com/", ReasonScheme},
		{"magnet:?xt=urn:btih:abc", ReasonScheme},
		{"javascript:alert(1)", ReasonScheme},

		{"http://example.com:22/", ReasonPort},
		{"http://example.com:6379/", ReasonPort},
		{"https://example.com:99999/", ReasonPort},

		{"https://user:pass@example.com/", ReasonUserinfo},

		{"http://abcdefghijklmnop.onion/", ReasonDarknet},
		{"http://ABCDEF.ONION./", ReasonDarknet},
		{"http://site.i2p/", ReasonDarknet},
		{"http://site.loki/", ReasonDarknet},
		{"http://site.bit/", ReasonDarknet},
		{"http://site.zeronet/", ReasonDarknet},
		{"http://router.local/", ReasonDarknet},
		{"http://localhost/", ReasonDarknet},
		{"http://db.internal/", ReasonDarknet},
		{"http://node.exit/", ReasonDarknet},

		{"https://abcdef.onion.ly/", ReasonGateway},
		{"https://abcdef.onion.ws/", ReasonGateway},
		{"https://site.i2p.xyz/", ReasonGateway},
		{"https://abcdef.onion.some-new-gateway.net/", ReasonGateway},
		{"https://abcdef.tor2web.org/", ReasonGateway},
		{"https://tor2web.org/", ReasonGateway},

		{"http://127.0.0.1/", ReasonAddress},
		{"http://[::1]/", ReasonAddress},
		{"http://[::ffff:192.168.1.1]/", ReasonAddress},
		{"http://169.254.169.254/latest/meta-data/", ReasonAddress},

		{"http:///nohost", ReasonHost},
		{"http://a..b/", ReasonHost},
	}
	for _, c := range cases {
		t.Run(c.raw, func(t *testing.T) {
			u, err := url.Parse(c.raw)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			err = g.CheckURL(u)
			if c.want == "" {
				if err != nil {
					t.Fatalf("expected allowed, got %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected block (%s), got allowed", c.want)
			}
			if r := reasonOf(t, err); r != c.want {
				t.Fatalf("reason = %s, want %s (%v)", r, c.want, err)
			}
		})
	}
}

func TestCheckHostDoesNotOverBlock(t *testing.T) {
	g := defaultGate()
	for _, h := range []string{
		"onionsoup.com", "myonion.net", "i2pfan.org", "lokify.io",
		"archive.org", "peertube.example", "videos.bit-media.com",
	} {
		if err := g.CheckHost(h); err != nil {
			t.Errorf("%s should be allowed: %v", h, err)
		}
	}
}

// fakeResolver maps hostnames to fixed answers and counts lookups.
type fakeResolver struct {
	answers map[string][]netip.Addr
	calls   atomic.Int32
}

func (f *fakeResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	f.calls.Add(1)
	a, ok := f.answers[host]
	if !ok {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	return a, nil
}

func addrs(ss ...string) []netip.Addr {
	out := make([]netip.Addr, len(ss))
	for i, s := range ss {
		out[i] = netip.MustParseAddr(s)
	}
	return out
}

func TestDialRejectsNamesResolvingToPrivateAddresses(t *testing.T) {
	res := &fakeResolver{answers: map[string][]netip.Addr{
		"internal.example": addrs("10.0.0.5"),
		"metadata.example": addrs("169.254.169.254"),
		"mixed.example":    addrs("93.184.215.14", "127.0.0.1"), // rebinding setup
		"mapped.example":   addrs("::ffff:192.168.0.10"),
	}}
	cfg := DefaultConfig()
	cfg.Resolver = res
	g := New(cfg)

	for host := range res.answers {
		t.Run(host, func(t *testing.T) {
			_, err := g.DialContext(context.Background(), "tcp", net.JoinHostPort(host, "443"))
			if err == nil {
				t.Fatal("dial must be blocked")
			}
			if r := reasonOf(t, err); r != ReasonAddress {
				t.Fatalf("reason = %s, want %s", r, ReasonAddress)
			}
		})
	}
}

func TestDialRejectsDisallowedPortAndDarknetBeforeResolving(t *testing.T) {
	res := &fakeResolver{answers: map[string][]netip.Addr{"example.com": addrs("93.184.215.14")}}
	cfg := DefaultConfig()
	cfg.Resolver = res
	g := New(cfg)

	if _, err := g.DialContext(context.Background(), "tcp", "example.com:25"); reasonOf(t, err) != ReasonPort {
		t.Fatalf("want port block, got %v", err)
	}
	if _, err := g.DialContext(context.Background(), "tcp", "abc.onion:443"); reasonOf(t, err) != ReasonDarknet {
		t.Fatalf("want darknet block, got %v", err)
	}
	if n := res.calls.Load(); n != 0 {
		t.Fatalf("resolver called %d times; blocked targets must not reach DNS", n)
	}
}

// testServerGate builds a gate that can reach an httptest server on loopback,
// with the server's port allowed and "video.example" resolving to it.
func testServerGate(t *testing.T, srv *httptest.Server, extraNames map[string][]netip.Addr) (*Gate, *fakeResolver) {
	t.Helper()
	u, _ := url.Parse(srv.URL)
	ap := netip.MustParseAddrPort(u.Host)

	answers := map[string][]netip.Addr{"video.example": {ap.Addr()}}
	for k, v := range extraNames {
		answers[k] = v
	}
	res := &fakeResolver{answers: answers}
	cfg := DefaultConfig()
	cfg.AllowedPorts = append(cfg.AllowedPorts, ap.Port())
	cfg.Resolver = res
	cfg.ExtraAllowedPrefixes = []netip.Prefix{netip.PrefixFrom(ap.Addr(), 32)}
	return New(cfg), res
}

func TestClientConnectsToPinnedAddressAndKeepsHost(t *testing.T) {
	var gotHost, gotUA string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost, gotUA = r.Host, r.UserAgent()
		fmt.Fprint(w, "ok")
	}))
	defer srv.Close()

	g, res := testServerGate(t, srv, nil)
	port := strings.TrimPrefix(srv.URL[strings.LastIndex(srv.URL, ":"):], ":")
	c := NewHTTPClient(g, DefaultClientOptions())

	resp, err := c.Get("http://video.example:" + port + "/watch")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if string(body) != "ok" {
		t.Fatalf("body = %q", body)
	}
	if gotHost != "video.example:"+port {
		t.Fatalf("Host header = %q; the original host must be preserved", gotHost)
	}
	if !strings.HasPrefix(gotUA, "VISIONBot/") {
		t.Fatalf("User-Agent = %q", gotUA)
	}
	if n := res.calls.Load(); n != 1 {
		t.Fatalf("resolver called %d times, want exactly 1 (pinned)", n)
	}
}

func TestClientBlocksRedirectsToForbiddenTargets(t *testing.T) {
	targets := map[string]Reason{
		"/to-private":  ReasonAddress,
		"/to-onion":    ReasonDarknet,
		"/to-ftp":      ReasonScheme,
		"/to-badport":  ReasonPort,
		"/to-rebind":   ReasonAddress,
		"/to-userinfo": ReasonUserinfo,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/to-private":
			http.Redirect(w, r, "http://10.1.2.3/", http.StatusFound)
		case "/to-onion":
			http.Redirect(w, r, "http://abcdef.onion/", http.StatusMovedPermanently)
		case "/to-ftp":
			http.Redirect(w, r, "ftp://example.com/x", http.StatusFound)
		case "/to-badport":
			http.Redirect(w, r, "http://example.com:6379/", http.StatusTemporaryRedirect)
		case "/to-rebind":
			http.Redirect(w, r, "http://rebind.example/", http.StatusPermanentRedirect)
		case "/to-userinfo":
			http.Redirect(w, r, "http://a:b@example.com/", http.StatusFound)
		}
	}))
	defer srv.Close()

	g, _ := testServerGate(t, srv, map[string][]netip.Addr{
		"rebind.example": addrs("192.168.1.1"),
	})
	port := srv.URL[strings.LastIndex(srv.URL, ":")+1:]
	c := NewHTTPClient(g, DefaultClientOptions())

	for path, want := range targets {
		t.Run(path, func(t *testing.T) {
			resp, err := c.Get("http://video.example:" + port + path)
			if err == nil {
				resp.Body.Close()
				t.Fatal("redirect must be blocked")
			}
			if r := reasonOf(t, err); r != want {
				t.Fatalf("reason = %s, want %s (%v)", r, want, err)
			}
		})
	}
}

func TestClientEnforcesRedirectLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, r.URL.Path+"x", http.StatusFound)
	}))
	defer srv.Close()

	g, _ := testServerGate(t, srv, nil)
	port := srv.URL[strings.LastIndex(srv.URL, ":")+1:]
	c := NewHTTPClient(g, DefaultClientOptions())

	_, err := c.Get("http://video.example:" + port + "/loop")
	if reasonOf(t, err) != ReasonRedirects {
		t.Fatalf("want redirect-limit block, got %v", err)
	}
}

func TestClientIgnoresEnvironmentProxy(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://10.0.0.1:8080")
	t.Setenv("HTTPS_PROXY", "http://10.0.0.1:8080")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "direct")
	}))
	defer srv.Close()

	g, _ := testServerGate(t, srv, nil)
	port := srv.URL[strings.LastIndex(srv.URL, ":")+1:]
	resp, err := NewHTTPClient(g, DefaultClientOptions()).Get("http://video.example:" + port + "/")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	resp.Body.Close()
}

func TestReadLimited(t *testing.T) {
	if b, err := ReadLimited(strings.NewReader("12345"), 5); err != nil || string(b) != "12345" {
		t.Fatalf("exact size: %q %v", b, err)
	}
	_, err := ReadLimited(strings.NewReader("123456"), 5)
	if reasonOf(t, err) != ReasonTooLarge {
		t.Fatalf("want too-large, got %v", err)
	}
}
