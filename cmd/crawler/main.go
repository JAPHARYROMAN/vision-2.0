// Command crawler is the VISION crawler entry point. In Phase 0 it exposes a
// single "check" command that runs one URL through every pre-connect gate and,
// if allowed, fetches it:
//
//	crawler check https://example.com/some/video
//
// Set VISION_DATABASE_URL to persist robots.txt and honour opt-outs from
// domain_policies; without it an in-memory store is used.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"time"

	"vision/internal/domainpolicy"
	"vision/internal/netgate"
	"vision/internal/robots"
)

const maxBody = 5 << 20 // 5 MiB is plenty for an HTML page; video bytes are never fetched

func main() {
	if len(os.Args) < 2 || os.Args[1] != "check" {
		fmt.Fprintln(os.Stderr, "usage: crawler check <url>")
		os.Exit(2)
	}
	fs := flag.NewFlagSet("check", flag.ExitOnError)
	timeout := fs.Duration("timeout", 30*time.Second, "overall time limit")
	fs.Parse(os.Args[2:])
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: crawler check [-timeout 30s] <url>")
		os.Exit(2)
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	if err := run(ctx, fs.Arg(0), os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, raw string, out io.Writer) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("parse url: %w", err)
	}

	gate := netgate.New(netgate.DefaultConfig())
	client := netgate.NewHTTPClient(gate, netgate.DefaultClientOptions())

	// Gates 1-2: scheme, port, darknet, gateway (no network I/O).
	if err := gate.CheckURL(u); err != nil {
		return report(out, "BLOCKED", err)
	}

	// Gate 4a: Domain Rejection Registry.
	var store robots.Store = robots.NewMemoryStore()
	if dsn := os.Getenv("VISION_DATABASE_URL"); dsn != "" {
		pg, err := domainpolicy.Connect(ctx, dsn)
		if err != nil {
			return err
		}
		defer pg.Close()
		if err := pg.CheckAllowed(ctx, u.Hostname()); err != nil {
			if errors.Is(err, domainpolicy.ErrRejected) {
				return report(out, "REJECTED", err)
			}
			return err
		}
		store = pg
	}

	// Gate 4b: robots.txt (its own fetch also passes through gate 3).
	checker := robots.NewChecker(client, store)
	policy, err := checker.Policy(ctx, u)
	if err != nil {
		return err
	}
	if !policy.Allowed(u) {
		return report(out, "DISALLOWED", errors.New("robots.txt disallows "+robots.ProductToken))
	}
	if d, ok := policy.CrawlDelay(); ok {
		fmt.Fprintf(out, "crawl-delay: %s\n", d)
	}
	for _, sm := range policy.Sitemaps() {
		fmt.Fprintf(out, "sitemap:     %s\n", sm)
	}

	// Gate 3 runs inside the client's dialer for this fetch and every redirect.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, netgate.ErrBlocked) {
			return report(out, "BLOCKED", err)
		}
		return err
	}
	defer resp.Body.Close()
	body, err := netgate.ReadLimited(resp.Body, maxBody)
	if err != nil {
		return report(out, "BLOCKED", err)
	}

	fmt.Fprintf(out, "ALLOWED\nfinal-url:   %s\nstatus:      %d\ntype:        %s\nbytes:       %d\n",
		resp.Request.URL, resp.StatusCode, resp.Header.Get("Content-Type"), len(body))
	return nil
}

func report(out io.Writer, verdict string, err error) error {
	fmt.Fprintf(out, "%s\nreason:      %v\n", verdict, err)
	return nil
}
