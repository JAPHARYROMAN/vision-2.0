package optout

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"vision/internal/testdb"

	"github.com/jackc/pgx/v5/pgxpool"

	"vision/internal/domainpolicy"
	"vision/internal/frontier"
	"vision/internal/ingest"
	"vision/internal/netgate"
)

func TestNormalize(t *testing.T) {
	s := &Service{Gate: netgate.New(netgate.DefaultConfig())}
	ok := map[string]string{
		"Example.com":                      "example.com",
		"https://www.Example.com/videos/1": "www.example.com",
		"example.com.":                     "example.com",
		"videos.example.co.uk/":            "videos.example.co.uk",
	}
	for in, want := range ok {
		if got, err := s.Normalize(in); err != nil || got != want {
			t.Errorf("Normalize(%q) = %q %v, want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "com", "co.uk", "github.io", "1.2.3.4", "abc.onion", "localhost",
		"user@example.com", "exa mple.com", "example.com:8080", "under_score.example.com"} {
		if got, err := s.Normalize(in); !errors.Is(err, ErrInvalidDomain) {
			t.Errorf("Normalize(%q) = %q, want ErrInvalidDomain", in, got)
		}
	}
}

// ---------- database tests ----------

const dom = "optout-test.example.com"

type fixture struct {
	svc         *Service
	pool        *pgxpool.Pool
	txt         map[string][]string
	file        string
	invalidated []string
}

func setup(t *testing.T) *fixture {
	t.Helper()
	dsn := testdb.URL(t)
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	clean := func() {
		ctx := context.Background()
		pool.Exec(ctx, `DELETE FROM availability_routes WHERE source_domain LIKE '%optout-test.example.com'`)
		pool.Exec(ctx, `DELETE FROM canonical_works WHERE metadata->>'source_domain' LIKE '%optout-test.example.com'`)
		pool.Exec(ctx, `DELETE FROM crawl_frontier WHERE domain LIKE '%optout-test.example.com'`)
		pool.Exec(ctx, `DELETE FROM domain_policies WHERE domain LIKE '%optout-test.example.com'`)
		pool.Exec(ctx, `DELETE FROM optout_requests WHERE domain LIKE '%optout-test.example.com'`)
	}
	clean()

	f := &fixture{pool: pool, txt: map[string][]string{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != WellKnownPath || f.file == "" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, f.file)
	}))
	t.Cleanup(func() { srv.Close(); clean(); pool.Close() })

	f.svc = &Service{
		DB:       pool,
		Policies: domainpolicy.New(pool),
		Routes:   ingest.NewStore(pool),
		Frontier: frontier.NewStore(pool),
		Gate:     netgate.New(netgate.DefaultConfig()),
		Client:   srv.Client(),
		LookupTXT: func(_ context.Context, name string) ([]string, error) {
			if v, ok := f.txt[name]; ok {
				return v, nil
			}
			return nil, fmt.Errorf("no such record")
		},
		WellKnownBase: func(string) string { return srv.URL },
		Invalidate:    func(_ context.Context, ids []string) { f.invalidated = append(f.invalidated, ids...) },
	}
	return f
}

func (f *fixture) seedContent(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	st := ingest.NewStore(f.pool)
	for _, u := range []string{"https://" + dom + "/v/1", "https://www." + dom + "/v/2"} {
		if _, err := st.Upsert(ctx, ingest.Candidate{PageURL: u, Title: "Video"}); err != nil {
			t.Fatal(err)
		}
	}
	frontier.NewStore(f.pool).Enqueue(ctx, []frontier.New{{URL: "https://" + dom + "/sitemap.xml", Kind: frontier.KindSitemap}})
}

func TestRequestIsStable(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	a, err := f.svc.Request(ctx, "https://"+dom+"/", "please stop")
	if err != nil {
		t.Fatal(err)
	}
	if a.Domain != dom || a.DNSName != "_vision-optout."+dom || !strings.HasPrefix(a.DNSValue, "vision-optout-") ||
		a.FileURL != "https://"+dom+"/.well-known/vision-optout.txt" || a.Verified {
		t.Fatalf("pending = %+v", a)
	}
	b, _ := f.svc.Request(ctx, dom, "")
	if b.DNSValue != a.DNSValue {
		t.Fatal("repeating a request must keep the same token")
	}
}

func TestVerifyWithoutProofChangesNothing(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	f.seedContent(t)
	f.svc.Request(ctx, dom, "")
	f.txt["_vision-optout."+dom] = []string{"vision-optout-wrongtoken"}

	out, err := f.svc.Verify(ctx, dom)
	if err != nil || out.Verified {
		t.Fatalf("outcome = %+v err = %v", out, err)
	}
	if err := domainpolicy.New(f.pool).CheckAllowed(ctx, dom); err != nil {
		t.Fatal("an unverified request must not opt the domain out")
	}
	if _, err := f.svc.Verify(ctx, "never-requested.example.com"); !errors.Is(err, ErrNoRequest) {
		t.Fatalf("err = %v", err)
	}
}

func TestVerifyByDNSPurgesEverything(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	f.seedContent(t)
	p, _ := f.svc.Request(ctx, dom, "owner request")
	f.txt[p.DNSName] = []string{"v=spf1 -all", p.DNSValue}

	out, err := f.svc.Verify(ctx, dom)
	if err != nil || !out.Verified || out.Method != "DNS_TXT" {
		t.Fatalf("outcome = %+v err = %v", out, err)
	}
	if out.RoutesPurged != 2 || out.FrontierRemoved != 1 || len(f.invalidated) != 2 {
		t.Fatalf("purge: routes=%d frontier=%d invalidated=%v (subdomain content included)", out.RoutesPurged, out.FrontierRemoved, f.invalidated)
	}
	if err := domainpolicy.New(f.pool).CheckAllowed(ctx, "www."+dom); !errors.Is(err, domainpolicy.ErrRejected) {
		t.Fatalf("subdomain must now be rejected: %v", err)
	}
	again, _ := f.svc.Request(ctx, dom, "")
	if !again.Verified {
		t.Fatal("request status should show verified")
	}
}

func TestVerifyByWellKnownFile(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	p, _ := f.svc.Request(ctx, dom, "")
	f.file = "# VISION opt-out\n" + p.FileContent + "\n"

	out, err := f.svc.Verify(ctx, dom)
	if err != nil || !out.Verified || out.Method != "WELL_KNOWN_FILE" {
		t.Fatalf("outcome = %+v err = %v", out, err)
	}
}

func TestSweepPurgesContentAddedAfterOptOut(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	domainpolicy.New(f.pool).SetStatus(ctx, dom, domainpolicy.OptedOut, "test")
	f.seedContent(t) // e.g. ingested by a crawler that had not seen the opt-out yet

	domains, routes, err := f.svc.Sweep(ctx)
	if err != nil || domains < 1 || routes < 2 {
		t.Fatalf("sweep: domains=%d routes=%d err=%v", domains, routes, err)
	}
	var n int
	f.pool.QueryRow(ctx, `SELECT count(*) FROM availability_routes WHERE source_domain LIKE '%optout-test.example.com'`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d routes survived the sweep", n)
	}
}
