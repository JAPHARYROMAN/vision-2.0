// Package egress is a local HTTP proxy that dials every connection through
// the clearnet gate (ADR 0003, ADR 0006). The headless browser used for embed
// verification is pointed at it, so a page cannot reach private addresses,
// darknet hosts or unusual ports, however it tries.
//
// It supports CONNECT tunnels (HTTPS, WSS) and absolute-form plain HTTP.
package egress

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"vision/internal/netgate"
)

// Proxy is a running egress proxy.
type Proxy struct {
	gate     *netgate.Gate
	ln       net.Listener
	srv      *http.Server
	tr       *http.Transport
	conns    sync.WaitGroup
	Allowed  atomic.Int64 // tunnels and requests let through
	Refused  atomic.Int64 // refused by the gate
	maxBytes int64
	idle     time.Duration
}

// Options tunes a Proxy.
type Options struct {
	// MaxBytesPerConn caps traffic per tunnel in each direction; default 64 MiB.
	MaxBytesPerConn int64
	// IdleTimeout closes tunnels with no traffic; default 60 s.
	IdleTimeout time.Duration
}

// Start listens on 127.0.0.1 on a free port.
func Start(gate *netgate.Gate, opts Options) (*Proxy, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	p := &Proxy{gate: gate, ln: ln, maxBytes: opts.MaxBytesPerConn, idle: opts.IdleTimeout}
	if p.maxBytes <= 0 {
		p.maxBytes = 64 << 20
	}
	if p.idle <= 0 {
		p.idle = 60 * time.Second
	}
	p.tr = &http.Transport{
		Proxy:                 nil,
		DialContext:           gate.DialContext,
		ResponseHeaderTimeout: 20 * time.Second,
		IdleConnTimeout:       30 * time.Second,
	}
	p.srv = &http.Server{Handler: p, ReadHeaderTimeout: 10 * time.Second}
	go p.srv.Serve(ln)
	return p, nil
}

// URL is the proxy address for browser configuration.
func (p *Proxy) URL() string { return "http://" + p.ln.Addr().String() }

// Close stops the proxy and waits for open tunnels to finish.
func (p *Proxy) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := p.srv.Shutdown(ctx)
	p.tr.CloseIdleConnections()
	return err
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		p.tunnel(w, r)
		return
	}
	p.forward(w, r)
}

func (p *Proxy) refuse(w http.ResponseWriter, err error) {
	p.Refused.Add(1)
	status := http.StatusForbidden
	if !errors.Is(err, netgate.ErrBlocked) {
		status = http.StatusBadGateway
	}
	http.Error(w, "egress refused", status)
}

// tunnel handles CONNECT host:port. The gate's dialer checks the port, the
// host name and every resolved address, and pins the connection to it.
func (p *Proxy) tunnel(w http.ResponseWriter, r *http.Request) {
	host, port, err := net.SplitHostPort(r.Host)
	if err != nil {
		p.refuse(w, netgate.ErrBlocked)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	upstream, err := p.gate.DialContext(ctx, "tcp", net.JoinHostPort(host, port))
	cancel()
	if err != nil {
		p.refuse(w, err)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		upstream.Close()
		http.Error(w, "hijack unsupported", http.StatusInternalServerError)
		return
	}
	client, buf, err := hj.Hijack()
	if err != nil {
		upstream.Close()
		return
	}
	p.Allowed.Add(1)
	if _, err := client.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		client.Close()
		upstream.Close()
		return
	}
	// Bytes the client sent after the CONNECT header are already buffered.
	var src io.Reader = client
	if n := buf.Reader.Buffered(); n > 0 {
		pending, _ := buf.Reader.Peek(n)
		src = io.MultiReader(strings.NewReader(string(pending)), client)
	}
	p.conns.Add(2)
	go p.pipe(upstream, src, client, upstream)
	go p.pipe(client, upstream, upstream, client)
}

// pipe copies src to dst with a byte cap and an idle timeout, then closes both ends.
func (p *Proxy) pipe(dst io.Writer, src io.Reader, a, b net.Conn) {
	defer p.conns.Done()
	defer a.Close()
	defer b.Close()
	buf := make([]byte, 32<<10)
	var total int64
	for {
		a.SetDeadline(time.Now().Add(p.idle))
		b.SetDeadline(time.Now().Add(p.idle))
		n, err := src.Read(buf)
		if n > 0 {
			total += int64(n)
			if total > p.maxBytes {
				return
			}
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

var hopHeaders = []string{"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate",
	"Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade"}

// forward handles absolute-form plain HTTP requests.
func (p *Proxy) forward(w http.ResponseWriter, r *http.Request) {
	u, err := url.Parse(r.RequestURI)
	if err != nil || !u.IsAbs() {
		http.Error(w, "absolute URL required", http.StatusBadRequest)
		return
	}
	if err := p.gate.CheckURL(u); err != nil {
		p.refuse(w, err)
		return
	}
	out := r.Clone(r.Context())
	out.RequestURI = ""
	out.URL = u
	out.Host = u.Host
	for _, h := range hopHeaders {
		out.Header.Del(h)
	}
	resp, err := p.tr.RoundTrip(out)
	if err != nil {
		p.refuse(w, err)
		return
	}
	defer resp.Body.Close()
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.HasPrefix(ct, "video/") || strings.HasPrefix(ct, "audio/") {
		p.Refused.Add(1)
		http.Error(w, "media refused (Law 3)", http.StatusForbidden)
		return
	}
	p.Allowed.Add(1)
	for _, h := range hopHeaders {
		resp.Header.Del(h)
	}
	for k, vs := range resp.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, io.LimitReader(resp.Body, p.maxBytes))
}
