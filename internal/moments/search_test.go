package moments

import (
	"context"
	"errors"
	"strings"
	"testing"

	"vision/internal/captions"
	"vision/internal/ingest"
	"vision/internal/rules"
)

func TestDeepLink(t *testing.T) {
	for in, want := range map[string]string{
		"https://www.youtube.com/watch?v=abc":           "https://www.youtube.com/watch?t=95s&v=abc",
		"https://vimeo.com/76979871":                    "https://vimeo.com/76979871#t=95s",
		"https://tube.example/w/s3WH3wgB9qJu7tK94uqNWd": "https://tube.example/w/s3WH3wgB9qJu7tK94uqNWd?start=95",
		"https://archive.org/details/AfricaScreams":     "https://archive.org/details/AfricaScreams#start/95",
		"https://unknown.example/video/1":               "https://unknown.example/video/1",
	} {
		if got := DeepLink(in, 95); got != want {
			t.Errorf("DeepLink(%s) = %s, want %s", in, got, want)
		}
	}
	if DeepLink("https://tube.example/w/x12345678", 0) != "https://tube.example/w/x12345678" {
		t.Error("start 0 must not add a parameter")
	}
}

// fakeQuery returns a fixed vector.
type fakeQuery []float32

func (f fakeQuery) Query(context.Context, string) ([]float32, error) { return f, nil }

func unit(i int) []float32 {
	v := make([]float32, 768)
	v[i] = 1
	return v
}

func TestHybridSearch(t *testing.T) {
	s, ing, pool := setup(t)
	ctx := context.Background()

	bio, _ := ing.Upsert(ctx, ingest.Candidate{PageURL: "https://" + dom + "/videos/watch/bio", Title: "Plant biology", Via: ingest.ViaPeerTube})
	fr, _ := ing.Upsert(ctx, ingest.Candidate{PageURL: "https://" + dom + "/videos/watch/fr", Title: "Cours de biologie", Via: ingest.ViaPeerTube,
		Regions: []string{"FR"}})
	if _, _, err := s.SaveTrack(ctx, bio.RouteID, Track{Kind: "VTT_CAPTION", Lang: "en", Cues: []captions.Cue{
		{StartMs: 5000, EndMs: 8000, Text: "Welcome to the course."},
		{StartMs: 95000, EndMs: 99000, Text: "Photosynthesis turns sunlight into chemical energy."},
		{StartMs: 101000, EndMs: 104000, Text: "Chlorophyll absorbs red and blue light."},
	}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.SaveTrack(ctx, fr.RouteID, Track{Kind: "VTT_CAPTION", Lang: "fr", Auto: true, Cues: []captions.Cue{
		{StartMs: 42000, EndMs: 45000, Text: "La photosynthèse transforme la lumière en sucre."},
	}}); err != nil {
		t.Fatal(err)
	}
	// Give every window a vector: the French one points along axis 1, the rest along axis 2.
	rows, _ := pool.Query(ctx, `SELECT w.id::text, w.route_id::text FROM moment_windows w JOIN availability_routes r ON r.id = w.route_id WHERE r.source_domain = $1`, dom)
	var ids []string
	var vecs [][]float32
	for rows.Next() {
		var id, rid string
		rows.Scan(&id, &rid)
		ids = append(ids, id)
		if rid == fr.RouteID {
			vecs = append(vecs, unit(1))
		} else {
			vecs = append(vecs, unit(2))
		}
	}
	rows.Close()
	if err := s.SetEmbeddings(ctx, ids, vecs); err != nil {
		t.Fatal(err)
	}

	mine := func(hits []Hit) []Hit {
		var out []Hit
		for _, h := range hits {
			if h.Domain == dom {
				out = append(out, h)
			}
		}
		return out
	}

	// Lexical: exact word, exact moment, highlighted.
	hits, sem, err := s.Search(ctx, "chlorophyll", nil, SearchOptions{Region: "TZ"})
	hits = mine(hits)
	if err != nil || sem || len(hits) != 1 {
		t.Fatalf("lexical: hits=%+v sem=%v err=%v", hits, sem, err)
	}
	h := hits[0]
	if h.StartMs != 101000 || h.MatchedBy != "text" || !strings.Contains(h.Snippet, MarkStart+"Chlorophyll"+MarkEnd) {
		t.Fatalf("lexical hit = %+v", h)
	}
	if h.DeepLink != "https://"+dom+"/videos/watch/bio?start=101" {
		t.Fatalf("deep link = %s", h.DeepLink)
	}
	if h.EmbedURL != "" {
		t.Fatal("an unverified route must not expose an embed")
	}

	// Semantic: an English query near the French window's vector finds it,
	// but only in a region where that video is available.
	hits, sem, err = s.Search(ctx, "how do plants make sugar", fakeQuery(unit(1)), SearchOptions{Region: "FR"})
	if err != nil {
		t.Fatalf("semantic search: %v", err)
	}
	hits = mine(hits)
	if !sem || len(hits) != 1 || hits[0].Title != "Cours de biologie" || hits[0].MatchedBy != "meaning" || !hits[0].Auto || hits[0].StartMs != 42000 {
		t.Fatalf("semantic FR: %+v", hits)
	}
	if strings.Contains(hits[0].Snippet, MarkStart) || hits[0].Snippet != "La photosynthèse transforme la lumière en sucre." {
		t.Fatalf("a meaning-only match must show its caption line unhighlighted: %q", hits[0].Snippet)
	}
	hits, _, err = s.Search(ctx, "how do plants make sugar", fakeQuery(unit(1)), SearchOptions{Region: "TZ"})
	if err != nil {
		t.Fatal(err)
	}
	if len(mine(hits)) != 0 {
		t.Fatalf("a FR-only video must not appear in TZ: %+v", mine(hits))
	}

	// A far-away vector matches nothing semantically (the distance floor).
	hits, _, err = s.Search(ctx, "zzzz", fakeQuery(unit(7)), SearchOptions{Region: "FR"})
	if err != nil {
		t.Fatal(err)
	}
	if len(mine(hits)) != 0 {
		t.Fatalf("unrelated query matched: %+v", mine(hits))
	}

	// Both lists agree: matched by both, and overlapping windows collapse to one hit.
	hits, _, err = s.Search(ctx, "photosynthesis", fakeQuery(unit(2)), SearchOptions{Region: "TZ"})
	if err != nil {
		t.Fatal(err)
	}
	hits = mine(hits)
	if len(hits) == 0 || hits[0].MatchedBy != "both" || hits[0].StartMs != 95000 {
		t.Fatalf("both: %+v", hits)
	}
	seen := map[string]int{}
	for _, x := range hits {
		seen[x.RouteID]++
	}
	if seen[bio.RouteID] > 2 {
		t.Fatalf("per-route cap exceeded: %v", seen)
	}
	for i := range hits {
		for j := i + 1; j < len(hits); j++ {
			if hits[i].RouteID == hits[j].RouteID && abs(hits[i].StartMs-hits[j].StartMs) < 5000 {
				t.Fatalf("duplicate moments: %+v %+v", hits[i], hits[j])
			}
		}
	}

	// Empty query.
	if hits, _, _ := s.Search(ctx, "   ", nil, SearchOptions{}); hits != nil {
		t.Fatal("blank query must return nothing")
	}
}

// A zero-length cue at the very end of its window (start = end = window end)
// must still give the moment its timestamp, not fall back to the window start.
func TestSearchFindsZeroLengthCueAtWindowEnd(t *testing.T) {
	s, ing, _ := setup(t)
	ctx := context.Background()
	r, _ := ing.Upsert(ctx, ingest.Candidate{PageURL: "https://" + dom + "/videos/watch/zero", Title: "Zero", Via: ingest.ViaPeerTube})
	if _, _, err := s.SaveTrack(ctx, r.RouteID, Track{Kind: "VTT_CAPTION", Lang: "en", Cues: []captions.Cue{
		{StartMs: 10000, EndMs: 12000, Text: "opening words"},
		{StartMs: 41740, EndMs: 41740, Text: "zeroduration marker"},
	}}); err != nil {
		t.Fatal(err)
	}
	hits, _, err := s.Search(ctx, "zeroduration", nil, SearchOptions{Region: "TZ"})
	if err != nil || len(hits) == 0 {
		t.Fatalf("hits=%v err=%v", hits, err)
	}
	if hits[0].StartMs != 41740 {
		t.Fatalf("start = %d, want 41740", hits[0].StartMs)
	}
}

// Vetoes and requirements apply before ranking, in both result lists.
func TestSearchAppliesRules(t *testing.T) {
	s, ing, pool := setup(t)
	ctx := context.Background()
	sw, _ := ing.Upsert(ctx, ingest.Candidate{PageURL: "https://" + dom + "/videos/watch/sw", Title: "Kiswahili", Language: "sw", Via: ingest.ViaPeerTube})
	en, _ := ing.Upsert(ctx, ingest.Candidate{PageURL: "https://" + dom + "/videos/watch/en", Title: "English", Language: "en", Via: ingest.ViaPeerTube})
	for _, r := range []ingest.Result{sw, en} {
		s.SaveTrack(ctx, r.RouteID, Track{Kind: "VTT_CAPTION", Lang: "und", Cues: []captions.Cue{{StartMs: 1000, EndMs: 3000, Text: "volcano eruption footage"}}})
	}
	// Every window points the same way, so both are semantic matches too.
	pool.Exec(ctx, `UPDATE moment_windows w SET embedding = $1::halfvec FROM availability_routes r
		WHERE r.id = w.route_id AND r.source_domain = $2`, VectorLiteral(unit(3)), dom)

	pages := func(o SearchOptions) map[string]bool {
		o.Region = "TZ"
		hits, _, err := s.Search(ctx, "volcano", fakeQuery(unit(3)), o)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]bool{}
		for _, h := range hits {
			out[h.PageURL] = true
		}
		return out
	}
	swURL, enURL := "https://"+dom+"/videos/watch/sw", "https://"+dom+"/videos/watch/en"
	if p := pages(SearchOptions{}); !p[swURL] || !p[enURL] {
		t.Fatalf("no rules: %v", p)
	}
	if p := pages(SearchOptions{Rules: rules.Rules{Languages: []string{"sw"}}}); !p[swURL] || p[enURL] {
		t.Fatalf("language requirement: %v", p)
	}
	if p := pages(SearchOptions{Rules: rules.Rules{BlockDomains: []string{"moments-test.example"}}}); len(p) != 0 {
		t.Fatalf("blocked domain still returned: %v", p)
	}
	pool.Exec(ctx, `UPDATE canonical_works SET metadata = metadata || '{"creator":"troll@`+dom+`"}' WHERE id = $1`, en.WorkID)
	if p := pages(SearchOptions{Rules: rules.Rules{BlockCreators: []string{"troll@" + dom}}}); !p[swURL] || p[enURL] {
		t.Fatalf("blocked creator: %v", p)
	}
}

// fakeReranker scores each text by the first keyword it contains.
type fakeReranker struct {
	keywords map[string]float64
	err      error
	calls    int
	got      []string
}

func (f *fakeReranker) Scores(_ context.Context, q string, texts []string) ([]float64, error) {
	f.calls++
	f.got = texts
	if f.err != nil {
		return nil, f.err
	}
	out := make([]float64, len(texts))
	for i, t := range texts {
		out[i] = -10
		for k, v := range f.keywords {
			if strings.Contains(t, k) {
				out[i] = v
			}
		}
	}
	return out, nil
}

// The cross-encoder reorders the fused candidates: a meaning-only French
// moment can outrank an English text match, and a failing reranker falls
// back to the fused order.
func TestSearchReranks(t *testing.T) {
	s, ing, pool := setup(t)
	ctx := context.Background()
	en, _ := ing.Upsert(ctx, ingest.Candidate{PageURL: "https://" + dom + "/videos/watch/en", Title: "Volcano news", Via: ingest.ViaPeerTube})
	fr, _ := ing.Upsert(ctx, ingest.Candidate{PageURL: "https://" + dom + "/videos/watch/fr", Title: "Volcans", Via: ingest.ViaPeerTube})
	s.SaveTrack(ctx, en.RouteID, Track{Kind: "VTT_CAPTION", Lang: "en", Cues: []captions.Cue{{StartMs: 1000, EndMs: 3000, Text: "a volcano eruption in the news"}}})
	s.SaveTrack(ctx, fr.RouteID, Track{Kind: "VTT_CAPTION", Lang: "fr", Cues: []captions.Cue{{StartMs: 60000, EndMs: 63000, Text: "le volcan est entré en éruption"}}})
	// Only the French window is near the query vector.
	pool.Exec(ctx, `UPDATE moment_windows w SET embedding = $1::halfvec FROM availability_routes r
		WHERE r.id = w.route_id AND r.source_domain = $2 AND w.lang = 'fr'`, VectorLiteral(unit(4)), dom)
	pool.Exec(ctx, `UPDATE moment_windows w SET embedding = $1::halfvec FROM availability_routes r
		WHERE r.id = w.route_id AND r.source_domain = $2 AND w.lang = 'en'`, VectorLiteral(unit(5)), dom)

	search := func(rr Reranker) []Hit {
		hits, _, err := s.Search(ctx, "volcano eruption", fakeQuery(unit(4)), SearchOptions{Region: "TZ", Reranker: rr})
		if err != nil {
			t.Fatal(err)
		}
		var out []Hit
		for _, h := range hits {
			if h.Domain == dom {
				out = append(out, h)
			}
		}
		return out
	}
	// Without a reranker the two lists tie on rank 1; the order is by id, so
	// only check both are found.
	if hits := search(nil); len(hits) != 2 {
		t.Fatalf("fused: %+v", hits)
	}

	rr := &fakeReranker{keywords: map[string]float64{"volcan est": 4, "volcano": -1}}
	hits := search(rr)
	if rr.calls != 1 || len(rr.got) == 0 || len(rr.got) > RerankTop {
		t.Fatalf("reranker calls=%d texts=%d", rr.calls, len(rr.got))
	}
	if len(hits) != 2 || hits[0].Title != "Volcans" || hits[1].Title != "Volcano news" {
		t.Fatalf("reranked order: %+v", hits)
	}
	if hits[0].MatchedBy != "meaning" || hits[0].Score <= hits[1].Score || hits[0].Score >= 1 {
		t.Fatalf("reranked hit: %+v", hits[0])
	}

	rr = &fakeReranker{keywords: map[string]float64{"volcan est": -3, "volcano": 2}}
	if hits := search(rr); len(hits) != 2 || hits[0].Title != "Volcano news" {
		t.Fatalf("reranked order: %+v", hits)
	}

	failing := &fakeReranker{err: errors.New("down")}
	if hits := search(failing); failing.calls != 1 || len(hits) != 2 {
		t.Fatalf("failing reranker must fall back to fused results: %+v", hits)
	}
}

// A route that vanishes between ranking and hydration is dropped without
// shifting the other hits' scores or match kinds (it used to index past the
// shortened slice).
func TestSearchDropsVanishedRoute(t *testing.T) {
	s, ing, _ := setup(t)
	ctx := context.Background()
	a, _ := ing.Upsert(ctx, ingest.Candidate{PageURL: "https://" + dom + "/videos/watch/a", Title: "A", Via: ingest.ViaPeerTube})
	b, _ := ing.Upsert(ctx, ingest.Candidate{PageURL: "https://" + dom + "/videos/watch/b", Title: "B", Via: ingest.ViaPeerTube})
	for _, r := range []ingest.Result{a, b} {
		s.SaveTrack(ctx, r.RouteID, Track{Kind: "VTT_CAPTION", Lang: "en", Cues: []captions.Cue{{StartMs: 1000, EndMs: 3000, Text: "lava flows"}}})
	}
	picked := []*candidate{
		{id: "1", routeID: a.RouteID, lang: "en", startMs: 0, endMs: 15000, lexRank: 1, text: "lava flows"},
		{id: "2", routeID: "00000000-0000-0000-0000-000000000000", lang: "en", startMs: 0, endMs: 15000, semRank: 1, text: "gone"},
		{id: "3", routeID: b.RouteID, lang: "en", startMs: 0, endMs: 15000, semRank: 2, text: "lava flows"},
	}
	hits, err := s.hydrateAll(ctx, picked, "lava")
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 3 || hits[1].PageURL != "" {
		t.Fatalf("hydrateAll must stay aligned with picked: %+v", hits)
	}
	scores := map[string]float64{"1": 0.9, "2": 0.5, "3": 0.1}
	out := finish(hits, picked, func(c *candidate) float64 { return scores[c.id] })
	if len(out) != 2 || out[0].Title != "A" || out[0].Score != 0.9 || out[0].MatchedBy != "text" ||
		out[1].Title != "B" || out[1].Score != 0.1 || out[1].MatchedBy != "meaning" {
		t.Fatalf("finish: %+v", out)
	}
}
