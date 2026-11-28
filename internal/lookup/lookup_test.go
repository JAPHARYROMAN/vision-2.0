package lookup

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"vision/internal/ingest"
	"vision/internal/testdb"
)

func TestPeerTubeShortUUID(t *testing.T) {
	// A real pair from fediverse.tv's API (uuid, shortUUID).
	if got := peerTubeUUID("11XpPaHhqSgLfkGRexAYCQ"); got != "002225e1-f1c5-4687-812f-1e9c23048cd8" {
		t.Fatalf("short id decoded to %q", got)
	}
	if got := peerTubeUUID("002225E1F1C546878 12F1E9C23048CD8"); got != "" {
		t.Fatalf("garbage accepted: %q", got)
	}
	if got := peerTubeUUID("002225E1-F1C5-4687-812F-1E9C23048CD8"); got != "002225e1-f1c5-4687-812f-1e9c23048cd8" {
		t.Fatalf("uuid not normalised: %q", got)
	}
}

func TestCandidates(t *testing.T) {
	for raw, want := range map[string]string{
		"https://www.youtube.com/watch?v=dQw4w9WgXcQ&t=42s&si=abc":                        "https://www.youtube.com/watch?v=dQw4w9WgXcQ",
		"https://youtu.be/dQw4w9WgXcQ?t=3":                                                "https://www.youtube.com/watch?v=dQw4w9WgXcQ",
		"https://m.youtube.com/shorts/dQw4w9WgXcQ":                                        "https://www.youtube.com/watch?v=dQw4w9WgXcQ",
		"https://archive.org/details/night_of_the_living_dead/x.mp4":                      "https://archive.org/details/night_of_the_living_dead",
		"https://fediverse.tv/w/11XpPaHhqSgLfkGRexAYCQ":                                   "https://fediverse.tv/videos/watch/002225e1-f1c5-4687-812f-1e9c23048cd8",
		"https://Fediverse.tv/videos/embed/002225e1-f1c5-4687-812f-1e9c23048cd8?start=30": "https://fediverse.tv/videos/watch/002225e1-f1c5-4687-812f-1e9c23048cd8",
		"https://example.org/video/7/?utm_source=x#frag":                                  "https://example.org/video/7",
	} {
		if got := Candidates(raw); !slices.Contains(got, want) {
			t.Errorf("Candidates(%s) = %v, missing %s", raw, got, want)
		}
	}
	for _, bad := range []string{"", "javascript:alert(1)", "file:///etc/passwd", "https://user:pw@example.org/v", "chrome://settings"} {
		if got := Candidates(bad); got != nil {
			t.Errorf("Candidates(%q) = %v, want nil", bad, got)
		}
	}
}

func TestRoute(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, testdb.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	const dom = "lookup-test.example"
	clean := func() {
		pool.Exec(ctx, `DELETE FROM availability_routes WHERE source_domain = $1`, dom)
		pool.Exec(ctx, `DELETE FROM canonical_works WHERE metadata->>'source_domain' = $1`, dom)
	}
	clean()
	t.Cleanup(func() { clean(); pool.Close() })

	page := "https://" + dom + "/videos/watch/002225e1-f1c5-4687-812f-1e9c23048cd8"
	res, err := ingest.NewStore(pool).Upsert(ctx, ingest.Candidate{PageURL: page, Title: "Lookup lecture", Via: ingest.ViaPeerTube, Creator: "prof@" + dom})
	if err != nil {
		t.Fatal(err)
	}
	s := New(pool)
	r, err := s.Route(ctx, "https://"+dom+"/w/11XpPaHhqSgLfkGRexAYCQ?start=12")
	if err != nil {
		t.Fatal(err)
	}
	if r.RouteID != res.RouteID || r.Title != "Lookup lecture" || r.Domain != dom || r.Creator != "prof@"+dom || !r.Alive {
		t.Fatalf("route = %+v", r)
	}
	if _, err := s.Route(ctx, "https://"+dom+"/w/unknown"); !errors.Is(err, ErrNotIndexed) {
		t.Fatalf("unknown page: %v", err)
	}
}
