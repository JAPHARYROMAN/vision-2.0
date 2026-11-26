package ingest

import (
	"context"
	"net/url"
	"testing"
	"vision/internal/testdb"

	"github.com/jackc/pgx/v5/pgxpool"

	"vision/internal/extract"
)

func TestRuntimeMatches(t *testing.T) {
	cases := []struct {
		dur, rt int
		want    bool
	}{
		{5760, 5760, true}, {5300, 5760, true}, {6300, 5760, true},
		{5100, 5760, false}, {120, 5760, false}, {0, 5760, false}, {5760, 0, false},
	}
	for _, c := range cases {
		if got := RuntimeMatches(c.dur, c.rt); got != c.want {
			t.Errorf("RuntimeMatches(%d, %d) = %v", c.dur, c.rt, got)
		}
	}
}

func TestSeekCapability(t *testing.T) {
	for in, want := range map[[2]string]string{
		{"https://www.youtube.com/embed/abcdefghijk", ""}:                    "URL_PARAM",
		{"https://tube.example/videos/embed/uuid", ""}:                       "URL_PARAM",
		{"", "https://archive.org/details/x"}:                                "URL_PARAM",
		{"https://player.example.com/e/1", "https://player.example.com/w/1"}: "NONE",
	} {
		if got := SeekCapability(in[0], in[1]); got != want {
			t.Errorf("SeekCapability(%v) = %s, want %s", in, got, want)
		}
	}
}

func TestFromPage(t *testing.T) {
	base, _ := url.Parse("https://x.example/w/1")
	p := extract.Page{CanonicalURL: base.String(), Title: "Page title", Video: &extract.Video{EmbedURL: "https://x.example/e/1", Via: extract.ViaIframe}}
	c, ok := FromPage(p)
	if !ok || c.Title != "Page title" || c.PageURL != "https://x.example/w/1" {
		t.Fatalf("candidate = %+v ok=%v", c, ok)
	}
	p.NoIndex = true
	if _, ok := FromPage(p); ok {
		t.Fatal("noindex pages must not produce candidates")
	}
	if _, ok := FromPage(extract.Page{Title: "x"}); ok {
		t.Fatal("pages without video must not produce candidates")
	}
}

// ---------- database tests ----------

const testDomain = "ing-test.example"

func testStore(t *testing.T) (*Store, *pgxpool.Pool) {
	t.Helper()
	dsn := testdb.URL(t)
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	clean := func() {
		ctx := context.Background()
		pool.Exec(ctx, `DELETE FROM availability_routes WHERE source_domain LIKE '%ing-test.example'`)
		pool.Exec(ctx, `DELETE FROM canonical_works WHERE metadata->>'source_domain' LIKE '%ing-test.example' OR external_ids->>'imdb' = 'tt9990001'`)
		pool.Exec(ctx, `DELETE FROM domain_policies WHERE domain LIKE '%ing-test.example'`)
	}
	clean()
	t.Cleanup(func() { clean(); pool.Close() })
	return NewStore(pool), pool
}

func seedMovie(t *testing.T, pool *pgxpool.Pool, runtimeSec int) string {
	t.Helper()
	var id string
	err := pool.QueryRow(context.Background(), `
		INSERT INTO canonical_works (work_type, title, runtime_sec, external_ids)
		VALUES ('MOVIE', 'Ingest Test Movie', $1, '{"tmdb": 9990001, "imdb": "tt9990001", "wikidata": "Q9990001"}')
		RETURNING id::text`, runtimeSec).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func routeRow(t *testing.T, pool *pgxpool.Pool, page string) (workID, relation, workType, playback, via string) {
	t.Helper()
	err := pool.QueryRow(context.Background(), `
		SELECT r.work_id::text, r.relation_type, w.work_type, r.playback_mode, r.discovered_via
		FROM availability_routes r JOIN canonical_works w ON w.id = r.work_id WHERE r.page_url = $1`, page).
		Scan(&workID, &relation, &workType, &playback, &via)
	if err != nil {
		t.Fatalf("route %s: %v", page, err)
	}
	return
}

func TestUnlinkedVideoBecomesWebVideo(t *testing.T) {
	s, pool := testStore(t)
	ctx := context.Background()
	page := "https://www." + testDomain + "/talk/1"
	r, err := s.Upsert(ctx, Candidate{
		PageURL: page, EmbedURL: "https://www." + testDomain + "/videos/embed/1", Title: "A Talk",
		DurationSec: 1800, UploadDate: "2025-06-01", Via: extract.ViaJSONLD,
		ExternalIDs: map[string]string{"imdb": "tt0000000"}, // unknown id: must not link
		Captions:    []extract.Caption{{URL: "https://www." + testDomain + "/en.vtt", Lang: "en", Kind: "captions"}},
	})
	if err != nil || !r.Created || r.Linked {
		t.Fatalf("result = %+v err = %v", r, err)
	}
	_, rel, typ, playback, via := routeRow(t, pool, page)
	if rel != "FULL_WORK" || typ != "WEB_VIDEO" || playback != "EMBED_UNVERIFIED" || via != "JSON_LD" {
		t.Fatalf("route: rel=%s type=%s playback=%s via=%s", rel, typ, playback, via)
	}
	var year int
	var claimed, captions string
	pool.QueryRow(ctx, `SELECT w.release_year, w.metadata->>'claimed_ids', r.caption_tracks::text
		FROM canonical_works w JOIN availability_routes r ON r.work_id = w.id WHERE r.page_url = $1`, page).Scan(&year, &claimed, &captions)
	if year != 2025 || claimed == "" || captions == "[]" {
		t.Fatalf("year=%d claimed=%q captions=%s", year, claimed, captions)
	}

	// Re-ingest updates in place.
	r2, err := s.Upsert(ctx, Candidate{PageURL: page, Title: "A Talk (updated)", Via: extract.ViaJSONLD})
	if err != nil || r2.Created || r2.WorkID != r.WorkID {
		t.Fatalf("re-ingest = %+v err = %v", r2, err)
	}
	if _, _, _, playback, _ := routeRow(t, pool, page); playback != "EXTERNAL_HANDOFF" {
		t.Fatalf("losing the embed URL must switch to EXTERNAL_HANDOFF, got %s", playback)
	}
}

func TestVerifiedFullWorkLinks(t *testing.T) {
	s, pool := testStore(t)
	movie := seedMovie(t, pool, 5760)
	page := "https://" + testDomain + "/films/1"
	r, err := s.Upsert(context.Background(), Candidate{
		PageURL: page, Title: "Ingest Test Movie (1968)", DurationSec: 5700, Via: extract.ViaJSONLD,
		ExternalIDs: map[string]string{"imdb": "tt9990001"}, AccessType: AccessPublicDomain,
	})
	if err != nil || !r.Linked || r.WorkID != movie {
		t.Fatalf("result = %+v err = %v", r, err)
	}
	if _, rel, typ, _, _ := routeRow(t, pool, page); rel != "FULL_WORK" || typ != "MOVIE" {
		t.Fatalf("rel=%s type=%s", rel, typ)
	}
}

func TestVerifiedIDButWrongLengthDoesNotLink(t *testing.T) {
	s, pool := testStore(t)
	seedMovie(t, pool, 5760)
	r, err := s.Upsert(context.Background(), Candidate{
		PageURL: "https://" + testDomain + "/review/1", Title: "My review", DurationSec: 600,
		ExternalIDs: map[string]string{"wikidata": "Q9990001"},
	})
	if err != nil || r.Linked {
		t.Fatalf("a 10-minute video about a 96-minute film must not link: %+v %v", r, err)
	}
}

func TestTrailerLinksAsTrailerClip(t *testing.T) {
	s, pool := testStore(t)
	movie := seedMovie(t, pool, 5760)
	page := "https://" + testDomain + "/trailer/1"
	r, err := s.Upsert(context.Background(), Candidate{
		PageURL: page, Title: "Official trailer", DurationSec: 140, Trailer: true,
		ExternalIDs: map[string]string{"tmdb_movie": "9990001"},
	})
	if err != nil || r.WorkID != movie {
		t.Fatalf("result = %+v err = %v", r, err)
	}
	if _, rel, _, _, _ := routeRow(t, pool, page); rel != "TRAILER_CLIP" {
		t.Fatalf("relation = %s", rel)
	}
}

func TestLaterVerifiedLinkReplacesWebVideoAndCleansUp(t *testing.T) {
	s, pool := testStore(t)
	ctx := context.Background()
	page := "https://" + testDomain + "/films/2"
	first, _ := s.Upsert(ctx, Candidate{PageURL: page, Title: "Unknown film", DurationSec: 5760})
	movie := seedMovie(t, pool, 5760)
	second, err := s.Upsert(ctx, Candidate{PageURL: page, Title: "Unknown film", DurationSec: 5760,
		ExternalIDs: map[string]string{"imdb": "tt9990001"}})
	if err != nil || second.WorkID != movie {
		t.Fatalf("second = %+v err = %v", second, err)
	}
	var n int
	pool.QueryRow(ctx, `SELECT count(*) FROM canonical_works WHERE id = $1`, first.WorkID).Scan(&n)
	if n != 0 {
		t.Fatal("the orphaned WEB_VIDEO work should be deleted")
	}
}

func TestDeletePageAndPurgeDomain(t *testing.T) {
	s, pool := testStore(t)
	ctx := context.Background()
	a, _ := s.Upsert(ctx, Candidate{PageURL: "https://" + testDomain + "/v/a", Title: "A"})
	s.Upsert(ctx, Candidate{PageURL: "https://sub." + testDomain + "/v/b", Title: "B"})
	s.Upsert(ctx, Candidate{PageURL: "https://other-ing-test.example/v/c", Title: "C"})

	ids, err := s.DeletePage(ctx, "https://"+testDomain+"/v/a")
	if err != nil || len(ids) != 1 || ids[0] != a.WorkID {
		t.Fatalf("delete page: %v %v", ids, err)
	}
	var n int
	pool.QueryRow(ctx, `SELECT count(*) FROM canonical_works WHERE id = $1`, a.WorkID).Scan(&n)
	if n != 0 {
		t.Fatal("orphan work survived DeletePage")
	}

	routes, works, err := s.PurgeDomain(ctx, testDomain)
	if err != nil || routes != 1 || len(works) != 1 {
		t.Fatalf("purge: routes=%d works=%v err=%v (subdomain only; other-ing-test.example untouched)", routes, works, err)
	}
	pool.QueryRow(ctx, `SELECT count(*) FROM availability_routes WHERE source_domain = 'other-ing-test.example'`).Scan(&n)
	if n != 1 {
		t.Fatal("purge removed an unrelated domain")
	}
}

func TestInvalidCandidates(t *testing.T) {
	s, _ := testStore(t)
	for _, c := range []Candidate{
		{PageURL: "ftp://" + testDomain + "/x", Title: "t"},
		{PageURL: "https://" + testDomain + "/x", Title: "   "},
	} {
		if _, err := s.Upsert(context.Background(), c); err == nil {
			t.Errorf("accepted %+v", c)
		}
	}
}
