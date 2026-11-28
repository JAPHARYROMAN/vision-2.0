package crawler

import (
	"context"
	"testing"

	"vision/internal/captions"
	"vision/internal/ingest"
	"vision/internal/moments"
)

func TestCaptionGatePausesOnBacklog(t *testing.T) {
	ts := newTestSite(t)
	c, pool := newTestCrawler(t, ts)
	c.Moments = moments.NewStore(pool)
	ctx := context.Background()

	// Other tests may leave windows behind; measure relative to them.
	base, err := c.Moments.PendingAtLeast(ctx, 1_000_000)
	if err != nil {
		t.Fatal(err)
	}
	may := c.captionGate(Backpressure{High: base + 3, Low: base + 1})
	if !may(ctx) {
		t.Fatal("paused before any backlog")
	}

	r, err := ingest.NewStore(pool).Upsert(ctx, ingest.Candidate{PageURL: "https://" + site + "/videos/watch/bp", Title: "Backpressure", Via: ingest.ViaPeerTube})
	if err != nil {
		t.Fatal(err)
	}
	var cues []captions.Cue
	for s := 0; s < 60_000; s += 5_000 {
		cues = append(cues, captions.Cue{StartMs: s, EndMs: s + 4_000, Text: "words spoken in the video"})
	}
	if _, w, err := c.Moments.SaveTrack(ctx, r.RouteID, moments.Track{Kind: "VTT_CAPTION", Lang: "en", Cues: cues}); err != nil || w < 4 {
		t.Fatalf("windows = %d, %v", w, err)
	}
	if may(ctx) {
		t.Fatal("not paused with a full backlog")
	}
	if c.Stats.Snapshot()["caption_pauses"] != 1 {
		t.Fatalf("pauses = %v", c.Stats.Snapshot())
	}

	// Still paused while above Low (hysteresis), resumed once drained.
	embedAll := func(ctx context.Context, texts []string) ([][]float32, error) {
		out := make([][]float32, len(texts))
		for i := range out {
			out[i] = make([]float32, 768)
			out[i][0] = 1
		}
		return out, nil
	}
	if _, err := c.Moments.EmbedPending(ctx, 1_000_000, embedAll); err != nil {
		t.Fatal(err)
	}
	if !may(ctx) {
		t.Fatal("still paused after the backlog drained")
	}

	// Disabled backpressure never pauses.
	if !c.captionGate(Backpressure{})(ctx) {
		t.Fatal("disabled gate paused")
	}
}
