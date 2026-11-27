package ingest

import (
	"context"
	"testing"
	"time"
)

func TestEmbedCheckLifecycle(t *testing.T) {
	s, pool := testStore(t)
	ctx := context.Background()
	page := "https://" + testDomain + "/embed/1"
	r, err := s.Upsert(ctx, Candidate{PageURL: page, Title: "E", EmbedURL: "https://" + testDomain + "/videos/embed/a"})
	if err != nil {
		t.Fatal(err)
	}

	mine := func() []EmbedRoute {
		due, err := s.EmbedsDue(ctx, EmbedRecheck, 10000)
		if err != nil {
			t.Fatal(err)
		}
		var out []EmbedRoute
		for _, d := range due {
			if d.ID == r.RouteID {
				out = append(out, d)
			}
		}
		return out
	}
	if d := mine(); len(d) != 1 || d[0].PlaybackMode != "EMBED_UNVERIFIED" {
		t.Fatalf("a new embed must be due and unverified: %+v", d)
	}

	// Inconclusive keeps the mode and retries after a day.
	s.RecordEmbedCheck(ctx, r.RouteID, "TIMEOUT", "", EmbedRecheck, 24*time.Hour)
	if len(mine()) != 0 {
		t.Fatal("an inconclusive check must not be due again immediately")
	}
	var mode, result string
	pool.QueryRow(ctx, `SELECT playback_mode, embed_check_result FROM availability_routes WHERE id = $1`, r.RouteID).Scan(&mode, &result)
	if mode != "EMBED_UNVERIFIED" || result != "TIMEOUT" {
		t.Fatalf("after inconclusive: mode=%s result=%s", mode, result)
	}

	// Conclusive OK makes it playable inline.
	s.RecordEmbedCheck(ctx, r.RouteID, "OK", "INLINE_SANDBOX", EmbedRecheck, 0)
	pool.QueryRow(ctx, `SELECT playback_mode FROM availability_routes WHERE id = $1`, r.RouteID).Scan(&mode)
	if mode != "INLINE_SANDBOX" {
		t.Fatalf("mode = %s", mode)
	}

	// Re-crawling with the same embed keeps the verification...
	s.Upsert(ctx, Candidate{PageURL: page, Title: "E", EmbedURL: "https://" + testDomain + "/videos/embed/a"})
	pool.QueryRow(ctx, `SELECT playback_mode FROM availability_routes WHERE id = $1`, r.RouteID).Scan(&mode)
	if mode != "INLINE_SANDBOX" {
		t.Fatalf("unchanged embed lost its verification: %s", mode)
	}
	// ...a different embed URL resets it...
	s.Upsert(ctx, Candidate{PageURL: page, Title: "E", EmbedURL: "https://" + testDomain + "/videos/embed/b"})
	var checked *time.Time
	pool.QueryRow(ctx, `SELECT playback_mode, embed_checked_at FROM availability_routes WHERE id = $1`, r.RouteID).Scan(&mode, &checked)
	if mode != "EMBED_UNVERIFIED" || checked != nil {
		t.Fatalf("changed embed: mode=%s checked=%v", mode, checked)
	}
	// ...and losing the embed hands off to the host.
	s.Upsert(ctx, Candidate{PageURL: page, Title: "E"})
	pool.QueryRow(ctx, `SELECT playback_mode FROM availability_routes WHERE id = $1`, r.RouteID).Scan(&mode)
	if mode != "EXTERNAL_HANDOFF" {
		t.Fatalf("no embed: mode=%s", mode)
	}

	st, err := s.EmbedStats(ctx)
	if err != nil || st["mode_external_handoff"] < 1 {
		t.Fatalf("stats = %v err = %v", st, err)
	}
}

func TestAddCaptionTracks(t *testing.T) {
	s, pool := testStore(t)
	ctx := context.Background()
	r, _ := s.Upsert(ctx, Candidate{PageURL: "https://" + testDomain + "/cap/1", Title: "C"})
	pool.Exec(ctx, `UPDATE availability_routes SET captions_checked_at = NOW() WHERE id = $1`, r.RouteID)

	n, err := s.AddCaptionTracks(ctx, r.RouteID, []string{"https://x.example/a.vtt", "https://x.example/a.vtt", "https://x.example/b.vtt"})
	if err != nil || n != 2 {
		t.Fatalf("added %d err=%v", n, err)
	}
	var checked *time.Time
	pool.QueryRow(ctx, `SELECT captions_checked_at FROM availability_routes WHERE id = $1`, r.RouteID).Scan(&checked)
	if checked != nil {
		t.Fatal("new tracks must make the route due for caption fetching")
	}
	pool.Exec(ctx, `UPDATE availability_routes SET captions_checked_at = NOW() WHERE id = $1`, r.RouteID)
	if n, _ := s.AddCaptionTracks(ctx, r.RouteID, []string{"https://x.example/b.vtt"}); n != 0 {
		t.Fatalf("known track added again: %d", n)
	}
	pool.QueryRow(ctx, `SELECT captions_checked_at FROM availability_routes WHERE id = $1`, r.RouteID).Scan(&checked)
	if checked == nil {
		t.Fatal("nothing new: the route must not be re-queued")
	}
}
