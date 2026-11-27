package egress

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"

	"vision/internal/netgate"
)

type fakeResolver map[string][]netip.Addr

func (f fakeResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	if a, ok := f[host]; ok {
		return a, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

// setup starts an upstream server on loopback, a gate that allows exactly
// that address and port, and the proxy.
func setup(t *testing.T, tlsServer bool) (*Proxy, *httptest.Server, string) {
	t.Helper()
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/movie" {
			w.Header().Set("Content-Type", "video/mp4")
		}
		fmt.Fprint(w, "hello from upstream")
	})
	var srv *httptest.Server
	if tlsServer {
		srv = httptest.NewTLSServer(h)
	} else {
		srv = httptest.NewServer(h)
	}
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	ap := netip.MustParseAddrPort(u.Host)

	cfg := netgate.DefaultConfig()
	cfg.AllowedPorts = append(cfg.AllowedPorts, ap.Port())
	cfg.ExtraAllowedPrefixes = []netip.Prefix{netip.PrefixFrom(ap.Addr(), 32)}
	cfg.Resolver = fakeResolver{
		"player.example":   {ap.Addr()},
		"internal.example": {netip.MustParseAddr("10.0.0.7")},
	}
	p, err := Start(netgate.New(cfg), Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	return p, srv, fmt.Sprintf("player.example:%d", ap.Port())
}

func client(p *Proxy, insecure bool) *http.Client {
	pu, _ := url.Parse(p.URL())
	return &http.Client{Transport: &http.Transport{
		Proxy:           http.ProxyURL(pu),
		TLSClientConfig: &tls.Config{InsecureSkipVerify: insecure}, // test certificate
	}}
}

func TestConnectTunnelToAllowedHost(t *testing.T) {
	p, _, hostport := setup(t, true)
	resp, err := client(p, true).Get("https://" + hostport + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "hello from upstream" || p.Allowed.Load() != 1 {
		t.Fatalf("body=%q allowed=%d", body, p.Allowed.Load())
	}
}

// rawConnect sends a CONNECT and returns the proxy's status line.
func rawConnect(t *testing.T, p *Proxy, target string) string {
	t.Helper()
	conn, err := net.Dial("tcp", strings.TrimPrefix(p.URL(), "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
	line, _ := bufio.NewReader(conn).ReadString('\n')
	return strings.TrimSpace(line)
}

func TestConnectRefusals(t *testing.T) {
	p, srv, _ := setup(t, true)
	u, _ := url.Parse(srv.URL)
	for _, target := range []string{
		"internal.example:443",       // resolves to a private address
		"127.0.0.2:443",              // loopback, not allowed
		"169.254.169.254:443",        // cloud metadata
		"abcdefghijklmnop.onion:443", // darknet
		"player.example:22",          // port not allowed
		"[::1]:443",                  // IPv6 loopback
		"10.0.0.1:" + u.Port(),       // private, even on the allowed port
	} {
		if got := rawConnect(t, p, target); !strings.Contains(got, "403") {
			t.Errorf("CONNECT %s: %q, want 403", target, got)
		}
	}
	if p.Refused.Load() != 7 {
		t.Fatalf("refused = %d", p.Refused.Load())
	}
}

func TestPlainHTTPForwardAndRefusals(t *testing.T) {
	p, _, hostport := setup(t, false)
	c := client(p, false)

	resp, err := c.Get("http://" + hostport + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "hello from upstream" {
		t.Fatalf("forward: %d %q", resp.StatusCode, body)
	}

	for _, target := range []string{"http://internal.example/", "http://169.254.169.254/latest/meta-data/", "http://" + hostport + "/movie"} {
		resp, err := c.Get(target)
		if err != nil {
			t.Fatalf("%s: %v", target, err)
		}
		resp.Body.Close()
		if resp.StatusCode != 403 {
			t.Errorf("%s: status %d, want 403", target, resp.StatusCode)
		}
	}
}
