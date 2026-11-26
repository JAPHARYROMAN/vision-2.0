package frontier

import (
	"context"
	"sync"
	"testing"
	"time"
	"vision/internal/testdb"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestNextInterval(t *testing.T) {
	b := IntervalBounds[KindPage]
	if got := NextInterval(KindPage, 2*24*time.Hour, true); got != b.Min {
		t.Errorf("changed: %v, want clamp to %v", got, b.Min)
	}
	if got := NextInterval(KindPage, 2*24*time.Hour, false); got != 4*24*time.Hour {
		t.Errorf("unchanged: %v", got)
	}
	if got := NextInterval(KindPage, 6*24*time.Hour, false); got != b.Max {
		t.Errorf("max clamp: %v", got)
	}
	if got := NextInterval(KindSitemap, 0, false); got != 48*time.Hour {
		t.Errorf("zero uses default: %v", got)
	}
}

func TestBackoff(t *testing.T) {
	for n, want := range map[int]time.Duration{1: time.Hour, 2: 2 * time.Hour, 4: 8 * time.Hour, 20: 7 * 24 * time.Hour} {
		if got := Backoff(n); got != want {
			t.Errorf("Backoff(%d) = %v, want %v", n, got, want)
		}
	}
}

func TestDomain(t *testing.T) {
	if d, err := Domain("https://Video.Example.ORG./x"); err != nil || d != "video.example.org" {
		t.Fatalf("%q %v", d, err)
	}
	if _, err := Domain("not a url"); err == nil {
		t.Fatal("expected error")
	}
}

func testStore(t *testing.T) *Store {
	t.Helper()
	dsn := testdb.URL(t)
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	clean := func() {
		pool.Exec(context.Background(), `DELETE FROM crawl_frontier WHERE domain LIKE '%.ft-test.example' OR domain = 'ft-test.example'`)
	}
	clean()
	t.Cleanup(func() { clean(); pool.Close() })
	return NewStore(pool)
}

func TestEnqueueClaimComplete(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()

	added, err := s.Enqueue(ctx, []New{
		{URL: "https://a.ft-test.example/sitemap.xml", Kind: KindSitemap, Priority: 1},
		{URL: "https://a.ft-test.example/p1", Kind: KindPage, Priority: 5},
		{URL: "https://b.ft-test.example/p1", Kind: KindPage, Priority: 5},
	})
	if err != nil || added != 3 {
		t.Fatalf("added=%d err=%v", added, err)
	}
	// Re-enqueue: not new, but priority can only rise.
	added, _ = s.Enqueue(ctx, []New{{URL: "https://a.ft-test.example/p1", Kind: KindPage, Priority: 0}})
	if added != 0 {
		t.Fatalf("duplicate counted as new")
	}

	items, err := s.Claim(ctx, 10, 1, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	mine := filter(items)
	if len(mine) != 2 {
		t.Fatalf("claimed %d, want 2 (one per domain)", len(mine))
	}
	if mine[0].URL != "https://a.ft-test.example/p1" {
		t.Fatalf("first claim = %s; re-enqueue at priority 0 should put it first", mine[0].URL)
	}
	if again := filter(mustClaim(t, s)); len(again) != 1 || again[0].URL != "https://a.ft-test.example/sitemap.xml" {
		t.Fatalf("leased items must not be claimed again; got %+v", again)
	}

	if err := s.Complete(ctx, mine[0], Result{Status: 200, ETag: `"x"`, ContentHash: []byte("h1")}); err != nil {
		t.Fatal(err)
	}
	var etag string
	var interval int
	var due bool
	s.db.QueryRow(ctx, `SELECT etag, recrawl_interval_sec, next_fetch_at <= NOW() FROM crawl_frontier WHERE url = $1`, mine[0].URL).Scan(&etag, &interval, &due)
	if etag != `"x"` || due || interval != int(IntervalBounds[KindPage].Default/2/time.Second) {
		t.Fatalf("after complete: etag=%q interval=%d due=%v", etag, interval, due)
	}
}

func filter(items []Item) []Item {
	var out []Item
	for _, it := range items {
		if d := it.Domain; len(d) > len("ft-test.example") && d[len(d)-len("ft-test.example"):] == "ft-test.example" {
			out = append(out, it)
		}
	}
	return out
}

func mustClaim(t *testing.T, s *Store) []Item {
	t.Helper()
	items, err := s.Claim(context.Background(), 10, 5, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	return items
}

func TestCompleteAgainAndFailBackoffAndRemoval(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	s.Enqueue(ctx, []New{{URL: "https://c.ft-test.example/api", Kind: KindPeerTube}})
	it := filter(mustClaim(t, s))[0]

	s.Complete(ctx, it, Result{Status: 200, Cursor: "100", Again: true})
	again := filter(mustClaim(t, s))
	if len(again) != 1 || again[0].Cursor != "100" {
		t.Fatalf("Again should make it due immediately with its cursor: %+v", again)
	}

	it = again[0]
	it.FailCount = MaxFailures - 2
	if err := s.Fail(ctx, it, 503); err != nil {
		t.Fatal(err)
	}
	var fails int
	var due bool
	s.db.QueryRow(ctx, `SELECT fail_count, next_fetch_at <= NOW() FROM crawl_frontier WHERE url = $1`, it.URL).Scan(&fails, &due)
	if fails != MaxFailures-1 || due {
		t.Fatalf("fail_count=%d due=%v", fails, due)
	}
	it.FailCount = MaxFailures - 1
	s.Fail(ctx, it, 503)
	var n int
	s.db.QueryRow(ctx, `SELECT count(*) FROM crawl_frontier WHERE url = $1`, it.URL).Scan(&n)
	if n != 0 {
		t.Fatal("entry should be removed after MaxFailures")
	}
}

func TestPageCapPerDomain(t *testing.T) {
	s := testStore(t)
	s.PageCapPerDomain = 2
	ctx := context.Background()
	added, _ := s.Enqueue(ctx, []New{
		{URL: "https://d.ft-test.example/1", Kind: KindPage},
		{URL: "https://d.ft-test.example/2", Kind: KindPage},
		{URL: "https://d.ft-test.example/3", Kind: KindPage},
		{URL: "https://d.ft-test.example/sitemap.xml", Kind: KindSitemap},
	})
	if added != 3 {
		t.Fatalf("added = %d, want 3 (2 pages + sitemap; the cap applies to pages only)", added)
	}
}

func TestConcurrentClaimsNeverOverlap(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	var items []New
	for i := 0; i < 40; i++ {
		items = append(items, New{URL: "https://e" + string(rune('a'+i%20)) + ".ft-test.example/" + string(rune('a'+i)), Kind: KindPage})
	}
	s.Enqueue(ctx, items)

	var mu sync.Mutex
	seen := map[string]int{}
	var wg sync.WaitGroup
	for w := 0; w < 6; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := s.Claim(ctx, 10, 2, time.Minute)
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			for _, it := range filter(got) {
				seen[it.URL]++
			}
			mu.Unlock()
		}()
	}
	wg.Wait()
	for u, n := range seen {
		if n > 1 {
			t.Fatalf("%s claimed %d times", u, n)
		}
	}
	if len(seen) == 0 {
		t.Fatal("nothing claimed")
	}
}

func TestRemoveDomainIncludesSubdomains(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	s.Enqueue(ctx, []New{
		{URL: "https://ft-test.example/a", Kind: KindPage},
		{URL: "https://www.ft-test.example/b", Kind: KindPage},
		{URL: "https://notft-test.example/c", Kind: KindPage},
	})
	defer s.db.Exec(ctx, `DELETE FROM crawl_frontier WHERE domain = 'notft-test.example'`)
	n, err := s.RemoveDomain(ctx, "ft-test.example")
	if err != nil || n != 2 {
		t.Fatalf("removed %d err=%v (must not touch notft-test.example)", n, err)
	}
}
