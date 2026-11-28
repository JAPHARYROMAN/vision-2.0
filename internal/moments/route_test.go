package moments

import (
	"context"
	"errors"
	"testing"

	"vision/internal/captions"
	"vision/internal/ingest"
)

func TestSearchRoute(t *testing.T) {
	s, ing, pool := setup(t)
	ctx := context.Background()

	a, _ := ing.Upsert(ctx, ingest.Candidate{PageURL: "https://" + dom + "/videos/watch/route-a", Title: "Volcano lecture", Via: ingest.ViaPeerTube})
	b, _ := ing.Upsert(ctx, ingest.Candidate{PageURL: "https://" + dom + "/videos/watch/route-b", Title: "Other volcano video", Via: ingest.ViaPeerTube})
	// The route is dead and region-locked: inside one video neither matters.
	pool.Exec(ctx, `UPDATE availability_routes SET is_alive = false, regions = '{FR}' WHERE id = $1`, a.RouteID)
	for _, r := range []string{a.RouteID, b.RouteID} {
		if _, _, err := s.SaveTrack(ctx, r, Track{Kind: "VTT_CAPTION", Lang: "en", Cues: []captions.Cue{
			{StartMs: 1000, EndMs: 4000, Text: "Welcome to the lecture."},
			{StartMs: 40000, EndMs: 44000, Text: "Lava flows downhill from the crater."},
			{StartMs: 90000, EndMs: 94000, Text: "Ash clouds can travel very far."},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	// Meaning: the ash window points along axis 3, everything else along axis 4.
	rows, _ := pool.Query(ctx, `SELECT w.id::text, w.text FROM moment_windows w WHERE w.route_id = ANY($1::uuid[])`, []string{a.RouteID, b.RouteID})
	var ids []string
	var vecs [][]float32
	for rows.Next() {
		var id, text string
		rows.Scan(&id, &text)
		ids = append(ids, id)
		if text == "Ash clouds can travel very far." {
			vecs = append(vecs, unit(3))
		} else {
			vecs = append(vecs, unit(4))
		}
	}
	rows.Close()
	if err := s.SetEmbeddings(ctx, ids, vecs); err != nil {
		t.Fatal(err)
	}

	hits, _, err := s.SearchRoute(ctx, a.RouteID, "lava", nil, SearchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) == 0 || hits[0].RouteID != a.RouteID || hits[0].StartMs != 40000 {
		t.Fatalf("lexical hits = %+v", hits)
	}
	for _, h := range hits {
		if h.RouteID != a.RouteID {
			t.Fatalf("hit from another video: %+v", h)
		}
	}

	// A meaning-only match, found by an exact scan of this video's windows.
	hits, semantic, err := s.SearchRoute(ctx, a.RouteID, "volcanic dust", fakeQuery(unit(3)), SearchOptions{})
	if err != nil || !semantic {
		t.Fatalf("semantic: %v %v", semantic, err)
	}
	found := false
	for _, h := range hits {
		if h.RouteID != a.RouteID {
			t.Fatalf("semantic hit from another video: %+v", h)
		}
		if h.StartMs == 90000 && h.MatchedBy == "meaning" {
			found = true
		}
	}
	if !found {
		t.Fatalf("semantic hits = %+v", hits)
	}

	if _, _, err := s.SearchRoute(ctx, "00000000-0000-0000-0000-000000000000", "lava", nil, SearchOptions{}); !errors.Is(err, ErrUnknownRoute) {
		t.Fatalf("unknown route: %v", err)
	}
}
