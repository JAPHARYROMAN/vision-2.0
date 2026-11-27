package moments

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"vision/internal/captions"
	"vision/internal/ingest"
	"vision/internal/testdb"
)

func TestWindows(t *testing.T) {
	cues := []captions.Cue{
		{StartMs: 1000, EndMs: 3000, Text: "a"},
		{StartMs: 14000, EndMs: 16000, Text: "b"},
		{StartMs: 29000, EndMs: 31000, Text: "c"},
		{StartMs: 47000, EndMs: 48000, Text: "d"},
		{StartMs: 200000, EndMs: 201000, Text: "z"}, // long gap: no empty windows
	}
	got := Windows(cues, 30000, 15000)
	want := []Window{
		{0, 30000, "a b c"},
		{15000, 31000, "c"}, // ends where its last cue ends
		{30000, 48000, "d"},
		{45000, 48000, "d"},
		{180000, 201000, "z"}, // a cue falls in both overlapping windows
		{195000, 201000, "z"},
	}
	if len(got) != len(want) {
		t.Fatalf("windows = %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("window %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	if Windows(nil, 30000, 15000) != nil {
		t.Fatal("no cues, no windows")
	}
}

func TestEveryCueAppearsInAWindow(t *testing.T) {
	var cues []captions.Cue
	for i := 0; i < 500; i++ {
		cues = append(cues, captions.Cue{StartMs: i * 3700, EndMs: i*3700 + 3000, Text: "w" + string(rune('a'+i%26))})
	}
	wins := Windows(cues, WindowMs, StrideMs)
	for _, c := range cues {
		found := false
		for _, w := range wins {
			if c.StartMs >= w.StartMs && c.StartMs < w.StartMs+WindowMs && strings.Contains(w.Text, c.Text) {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("cue at %d ms is in no window", c.StartMs)
		}
	}
}

func TestVectorLiteral(t *testing.T) {
	if got := VectorLiteral([]float32{0.5, -1, 0.125}); got != "[0.5,-1,0.125]" {
		t.Fatalf("literal = %s", got)
	}
}

// ---------- database ----------

const dom = "moments-test.example"

func setup(t *testing.T) (*Store, *ingest.Store, *pgxpool.Pool) {
	t.Helper()
	pool, err := pgxpool.New(context.Background(), testdb.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	clean := func() {
		ctx := context.Background()
		pool.Exec(ctx, `DELETE FROM availability_routes WHERE source_domain = $1`, dom)
		pool.Exec(ctx, `DELETE FROM canonical_works WHERE metadata->>'source_domain' = $1`, dom)
		pool.Exec(ctx, `DELETE FROM domain_policies WHERE domain = $1`, dom)
	}
	clean()
	t.Cleanup(func() { clean(); pool.Close() })
	return NewStore(pool), ingest.NewStore(pool), pool
}

func TestSaveTrackReplacesAndWindows(t *testing.T) {
	s, ing, pool := setup(t)
	ctx := context.Background()
	r, err := ing.Upsert(ctx, ingest.Candidate{PageURL: "https://" + dom + "/videos/watch/abc", Title: "Talk", Via: ingest.ViaPeerTube})
	if err != nil {
		t.Fatal(err)
	}
	cues := []captions.Cue{
		{StartMs: 0, EndMs: 2000, Text: "hello world"},
		{StartMs: 0, EndMs: 2500, Text: "again"}, // same start: merged
		{StartMs: 40000, EndMs: 42000, Text: "photosynthesis converts light"},
	}
	n, w, err := s.SaveTrack(ctx, r.RouteID, Track{Kind: "VTT_CAPTION", Lang: "EN", Auto: true, SourceURL: "https://x/en.vtt", Cues: cues})
	if err != nil || n != 2 || w != 3 {
		t.Fatalf("save: cues=%d windows=%d err=%v", n, w, err)
	}
	var text string
	pool.QueryRow(ctx, `SELECT text FROM media_moments WHERE route_id = $1 AND start_ms = 0`, r.RouteID).Scan(&text)
	if text != "hello world again" {
		t.Fatalf("merged cue = %q", text)
	}
	var hits int
	pool.QueryRow(ctx, `SELECT count(*) FROM moment_windows WHERE route_id = $1 AND text_tsv @@ plainto_tsquery('simple', 'photosynthesis')`, r.RouteID).Scan(&hits)
	if hits == 0 {
		t.Fatal("window full-text index does not match")
	}

	// Saving again replaces rather than duplicates.
	if _, _, err := s.SaveTrack(ctx, r.RouteID, Track{Kind: "VTT_CAPTION", Lang: "en", Cues: cues[:1]}); err != nil {
		t.Fatal(err)
	}
	var total int
	pool.QueryRow(ctx, `SELECT count(*) FROM media_moments WHERE route_id = $1`, r.RouteID).Scan(&total)
	if total != 1 {
		t.Fatalf("cues after replace = %d", total)
	}

	// Embedding queue and vectors.
	pending, err := s.Unembedded(ctx, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var mine []PendingWindow
	for _, p := range pending {
		var rid string
		pool.QueryRow(ctx, `SELECT route_id::text FROM moment_windows WHERE id = $1`, p.ID).Scan(&rid)
		if rid == r.RouteID {
			mine = append(mine, p)
		}
	}
	if len(mine) != 1 {
		t.Fatalf("pending = %d", len(mine))
	}
	vec := make([]float32, 768)
	vec[0] = 1
	if err := s.SetEmbeddings(ctx, []string{mine[0].ID}, [][]float32{vec}); err != nil {
		t.Fatal(err)
	}
	var embedded bool
	pool.QueryRow(ctx, `SELECT embedding IS NOT NULL FROM moment_windows WHERE id = $1`, mine[0].ID).Scan(&embedded)
	if !embedded {
		t.Fatal("embedding not stored")
	}
}

func TestCaptionsDueAndRecord(t *testing.T) {
	s, ing, _ := setup(t)
	ctx := context.Background()
	pt, _ := ing.Upsert(ctx, ingest.Candidate{PageURL: "https://" + dom + "/videos/watch/p1", Title: "PT", Via: ingest.ViaPeerTube})
	_, _ = ing.Upsert(ctx, ingest.Candidate{PageURL: "https://" + dom + "/plain", Title: "No source", Via: "JSON_LD"})

	due := func() map[string]bool {
		rs, err := s.CaptionsDue(ctx, 30*24*time.Hour, 10000)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]bool{}
		for _, r := range rs {
			if r.Domain == dom {
				out[r.PageURL] = true
			}
		}
		return out
	}
	d := due()
	if !d["https://"+dom+"/videos/watch/p1"] || d["https://"+dom+"/plain"] {
		t.Fatalf("due = %v (only routes with a caption source)", d)
	}
	if err := s.RecordCaptions(ctx, pt.RouteID, StatusNone, 0, 30*24*time.Hour, time.Hour); err != nil {
		t.Fatal(err)
	}
	if due()["https://"+dom+"/videos/watch/p1"] {
		t.Fatal("a checked route must not be due again immediately")
	}
}

func TestWindowsSkipPunctuationOnly(t *testing.T) {
	got := Windows([]captions.Cue{{StartMs: 0, EndMs: 1000, Text: "."}, {StartMs: 40000, EndMs: 41000, Text: "word"}}, 30000, 15000)
	for _, w := range got {
		if !hasWordChar(w.Text) {
			t.Fatalf("punctuation-only window kept: %+v", got)
		}
	}
	if len(got) == 0 {
		t.Fatal("no windows")
	}
}

// Concurrent workers never embed the same window twice.
func TestEmbedPendingConcurrentWorkersDoNotOverlap(t *testing.T) {
	s, ing, pool := setup(t)
	ctx := context.Background()
	r, _ := ing.Upsert(ctx, ingest.Candidate{PageURL: "https://" + dom + "/videos/watch/par", Title: "Parallel", Via: ingest.ViaPeerTube})
	var cues []captions.Cue
	for i := 0; i < 40; i++ {
		cues = append(cues, captions.Cue{StartMs: i * 20000, EndMs: i*20000 + 2000, Text: "line"})
	}
	if _, _, err := s.SaveTrack(ctx, r.RouteID, Track{Kind: "VTT_CAPTION", Lang: "en", Cues: cues}); err != nil {
		t.Fatal(err)
	}
	var before int
	pool.QueryRow(ctx, `SELECT count(*) FROM moment_windows WHERE embedding IS NULL`).Scan(&before)
	embed := func(_ context.Context, texts []string) ([][]float32, error) {
		time.Sleep(20 * time.Millisecond) // hold the claim while the others try
		out := make([][]float32, len(texts))
		for i := range texts {
			out[i] = make([]float32, 768)
			out[i][0] = 1
		}
		return out, nil
	}
	var claimed atomic.Int64
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				n, err := s.EmbedPending(ctx, 5, embed)
				if err != nil {
					t.Error(err)
					return
				}
				if n == 0 {
					return
				}
				claimed.Add(int64(n))
			}
		}()
	}
	wg.Wait()
	var left int
	pool.QueryRow(ctx, `SELECT count(*) FROM moment_windows WHERE embedding IS NULL`).Scan(&left)
	// Every claimed window was embedded exactly once: claims add up to the
	// windows that went from unembedded to embedded.
	if left != 0 || claimed.Load() != int64(before) {
		t.Fatalf("claimed %d, %d were pending, %d left", claimed.Load(), before, left)
	}
}
