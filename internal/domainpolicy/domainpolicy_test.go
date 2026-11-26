package domainpolicy

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
	"vision/internal/testdb"

	"vision/internal/robots"
)

// These tests need a migrated database. They run when VISION_TEST_DATABASE_URL
// is set (CI sets it; locally, start deploy/docker-compose.yml) and are skipped
// otherwise.
func testStore(t *testing.T) *Store {
	t.Helper()
	dsn := testdb.URL(t)
	s, err := Connect(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s.db.Exec(context.Background(), `DELETE FROM domain_policies WHERE domain LIKE '%.dp-test.example'`)
		s.Close()
	})
	return s
}

func TestDomainNormalisation(t *testing.T) {
	if got := Domain("Video.Example.COM."); got != "video.example.com" {
		t.Fatalf("Domain = %q", got)
	}
	if d, err := domainFromOrigin("https://Video.Example.com:443"); err != nil || d != "video.example.com" {
		t.Fatalf("domainFromOrigin = %q %v", d, err)
	}
	if _, err := domainFromOrigin("not a url"); err == nil {
		t.Fatal("expected error for bad origin")
	}
}

func TestStatusLifecycle(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	host := "site.dp-test.example"

	if err := s.CheckAllowed(ctx, host); err != nil {
		t.Fatalf("unknown domain should be allowed: %v", err)
	}
	if err := s.SetStatus(ctx, host, OptedOut, "owner request"); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckAllowed(ctx, "SITE.dp-test.example."); !errors.Is(err, ErrRejected) {
		t.Fatalf("opted-out domain must be rejected, got %v", err)
	}
	if err := s.SetStatus(ctx, host, Allowed, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckAllowed(ctx, host); err != nil {
		t.Fatalf("re-allowed domain: %v", err)
	}
	if err := s.SetStatus(ctx, host, Status("BOGUS"), ""); err == nil {
		t.Fatal("unknown status must be refused")
	}
}

func TestParents(t *testing.T) {
	got := strings.Join(Parents("A.b.Example.com."), ",")
	if got != "a.b.example.com,b.example.com,example.com" {
		t.Fatalf("Parents = %s", got)
	}
	if got := strings.Join(Parents("localhost"), ","); got != "localhost" {
		t.Fatalf("single label = %s", got)
	}
}

func TestOptOutCoversSubdomains(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	if err := s.SetStatus(ctx, "parent.dp-test.example", OptedOut, "test"); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckAllowed(ctx, "www.parent.dp-test.example"); !errors.Is(err, ErrRejected) {
		t.Fatalf("subdomain of an opted-out domain must be rejected, got %v", err)
	}
	if err := s.CheckAllowed(ctx, "otherparent.dp-test.example"); err != nil {
		t.Fatalf("sibling must stay allowed: %v", err)
	}
}

func TestRobotsRoundTrip(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	origin := "https://robots.dp-test.example:443"

	if _, ok, err := s.Load(ctx, origin); err != nil || ok {
		t.Fatalf("empty load: ok=%v err=%v", ok, err)
	}

	at := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	body := []byte("User-agent: *\nCrawl-delay: 3\nDisallow: /x\n\xff\x00")
	if err := s.Save(ctx, origin, robots.Entry{Status: 200, Body: body, FetchedAt: at}); err != nil {
		t.Fatal(err)
	}
	e, ok, err := s.Load(ctx, origin)
	if err != nil || !ok {
		t.Fatalf("load: ok=%v err=%v", ok, err)
	}
	if e.Status != 200 || !e.FetchedAt.Equal(at) {
		t.Fatalf("entry = %+v", e)
	}
	var delay int
	s.db.QueryRow(ctx, `SELECT crawl_delay_ms FROM domain_policies WHERE domain = 'robots.dp-test.example'`).Scan(&delay)
	if delay != 3000 {
		t.Fatalf("crawl_delay_ms = %d, want 3000", delay)
	}
}
