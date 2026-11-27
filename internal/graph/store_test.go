package graph

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"vision/internal/captions"
	"vision/internal/catalog"
	"vision/internal/ingest"
	"vision/internal/moments"
	"vision/internal/testdb"
)

const domA, domB = "graph-a-test.example", "graph-b-test.example"

func setup(t *testing.T) (*Store, *ingest.Store, *pgxpool.Pool) {
	t.Helper()
	pool, err := pgxpool.New(context.Background(), testdb.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	clean := func() {
		ctx := context.Background()
		pool.Exec(ctx, `DELETE FROM users WHERE issuer = 'https://idp.graph-test.example'`)
		pool.Exec(ctx, `DELETE FROM work_aliases WHERE undo->'work'->'metadata'->>'source_domain' IN ($1, $2)`, domA, domB)
		pool.Exec(ctx, `DELETE FROM availability_routes WHERE source_domain IN ($1, $2)`, domA, domB)
		pool.Exec(ctx, `DELETE FROM canonical_works WHERE metadata->>'source_domain' IN ($1, $2)`, domA, domB)
		pool.Exec(ctx, `DELETE FROM domain_policies WHERE domain IN ($1, $2)`, domA, domB)
	}
	clean()
	t.Cleanup(func() { clean(); pool.Close() })
	return New(pool), ingest.NewStore(pool), pool
}

const talk = "welcome to this lecture on tidal energy where we look at turbines placed in narrow straits and how much power they deliver across a full lunar month of spring and neap tides"

// Two copies of one lecture on different sites, with the same speech, and an
// unrelated video that only shares the title.
func TestGenerateConfirmUnmerge(t *testing.T) {
	g, ing, pool := setup(t)
	ctx := context.Background()
	mk := func(dom, slug, title string, dur int) ingest.Result {
		r, err := ing.Upsert(ctx, ingest.Candidate{PageURL: "https://" + dom + "/videos/watch/" + slug, Title: title, DurationSec: dur, Via: ingest.ViaPeerTube})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	a := mk(domA, "1", "Tidal Energy Lecture", 3600)
	b := mk(domB, "2", "Tidal energy lecture [HD]", 3601)
	other := mk(domB, "3", "Tidal energy lecture", 900) // different length
	ms := moments.NewStore(pool)
	for _, r := range []ingest.Result{a, b} {
		var cues []captions.Cue
		for i := 0; i < 8; i++ {
			cues = append(cues, captions.Cue{StartMs: i * 5000, EndMs: i*5000 + 4000, Text: talk})
		}
		if _, _, err := ms.SaveTrack(ctx, r.RouteID, moments.Track{Kind: "VTT_CAPTION", Lang: "en", Cues: cues}); err != nil {
			t.Fatal(err)
		}
		pool.Exec(ctx, `UPDATE availability_routes SET caption_cues = 8 WHERE id = $1`, r.RouteID)
	}
	// A user had queued and annotated the copy that will be absorbed.
	var uid string
	pool.QueryRow(ctx, `INSERT INTO users (issuer, subject) VALUES ('https://idp.graph-test.example', 'u') RETURNING id::text`).Scan(&uid)
	var col string
	pool.QueryRow(ctx, `INSERT INTO collections (user_id, kind, name) VALUES ($1, 'QUEUE', 'Queue') RETURNING id::text`, uid).Scan(&col)
	pool.Exec(ctx, `INSERT INTO notes (user_id, work_id, route_id, title, page_url, domain, body) VALUES ($1, $2, $3, 't', 'https://x/', 'x', 'n')`, uid, b.WorkID, b.RouteID)

	st, err := g.Generate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cands, _, err := g.Queue(ctx, 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	var cand *Candidate
	for i, c := range cands {
		ids := c.A.ID + c.B.ID
		if strings.Contains(ids, other.WorkID) {
			t.Fatalf("the 15-minute video was proposed: %+v", c)
		}
		if strings.Contains(ids, a.WorkID) && strings.Contains(ids, b.WorkID) {
			cand = &cands[i]
		}
	}
	if cand == nil || cand.Score < ShowAbove || cand.Relation != RelMirror {
		t.Fatalf("copies not proposed (stats %+v): %+v", st, cands)
	}
	if ps, _ := g.PossiblySame(ctx, a.WorkID); len(ps) != 1 || ps[0].A.ID != a.WorkID {
		t.Fatalf("possibly same = %+v", ps)
	}

	m, err := g.Confirm(ctx, cand.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.Confirm(ctx, cand.ID, ""); !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrReviewed) {
		t.Fatalf("second confirm: %v", err)
	}
	var n int
	pool.QueryRow(ctx, `SELECT count(*) FROM availability_routes WHERE work_id = $1`, m.Survivor).Scan(&n)
	if n != 2 || m.Routes != 1 {
		t.Fatalf("routes on survivor = %d, moved %d", n, m.Routes)
	}
	var rel, linked string
	pool.QueryRow(ctx, `SELECT relation_type, linked_by FROM availability_routes WHERE work_id = $1 AND linked_by IS NOT NULL`, m.Survivor).Scan(&rel, &linked)
	if rel != RelMirror || linked != "REVIEW" {
		t.Fatalf("moved route: %s %s", rel, linked)
	}
	// The old id still resolves, to the survivor.
	cat := catalog.NewRepo(pool)
	w, err := cat.Get(ctx, m.Absorbed)
	if err != nil || w.ID != m.Survivor {
		t.Fatalf("alias: %+v %v", w, err)
	}
	var noteWork string
	pool.QueryRow(ctx, `SELECT work_id::text FROM notes WHERE user_id = $1`, uid).Scan(&noteWork)
	if noteWork != m.Survivor {
		t.Fatal("note not re-pointed")
	}

	// Re-crawling the absorbed page neither undoes the merge nor rewrites
	// the survivor's title.
	survivorTitle := ""
	pool.QueryRow(ctx, `SELECT title FROM canonical_works WHERE id = $1`, m.Survivor).Scan(&survivorTitle)
	absorbedPage := "https://" + domB + "/videos/watch/2"
	if m.Absorbed == a.WorkID {
		absorbedPage = "https://" + domA + "/videos/watch/1"
	}
	again, err := ing.Upsert(ctx, ingest.Candidate{PageURL: absorbedPage, Title: "Renamed upload", DurationSec: 3601, Via: ingest.ViaPeerTube})
	if err != nil || again.WorkID != m.Survivor {
		t.Fatalf("re-crawl: %+v %v", again, err)
	}
	var titleNow, relNow string
	pool.QueryRow(ctx, `SELECT w.title, r.relation_type FROM availability_routes r JOIN canonical_works w ON w.id = r.work_id WHERE r.page_url = $1`, absorbedPage).Scan(&titleNow, &relNow)
	if titleNow != survivorTitle || relNow != RelMirror {
		t.Fatalf("re-crawl rewrote the merge: title %q relation %s", titleNow, relNow)
	}

	// Undo.
	if _, err := g.Unmerge(ctx, m.Absorbed); err != nil {
		t.Fatal(err)
	}
	if w, err := cat.Get(ctx, m.Absorbed); err != nil || w.ID != m.Absorbed {
		t.Fatalf("restored work: %+v %v", w, err)
	}
	pool.QueryRow(ctx, `SELECT count(*) FROM availability_routes WHERE work_id = $1`, m.Absorbed).Scan(&n)
	if n != 1 {
		t.Fatalf("routes back on the restored work = %d", n)
	}
	pool.QueryRow(ctx, `SELECT work_id::text FROM notes WHERE user_id = $1`, uid).Scan(&noteWork)
	if noteWork != m.Absorbed {
		t.Fatal("note not moved back")
	}
	// The pair is now rejected, and generation does not propose it again.
	g.Generate(ctx)
	cands, _, _ = g.Queue(ctx, 100, 0)
	for _, c := range cands {
		if strings.Contains(c.A.ID+c.B.ID, a.WorkID) && strings.Contains(c.A.ID+c.B.ID, b.WorkID) {
			t.Fatal("an undone merge was proposed again")
		}
	}
}

func TestReject(t *testing.T) {
	g, ing, _ := setup(t)
	ctx := context.Background()
	desc := strings.Repeat("A recording of the spring concert by the town choir, with soloists and the brass band. ", 2)
	for i, dom := range []string{domA, domB} {
		ing.Upsert(ctx, ingest.Candidate{PageURL: "https://" + dom + "/v/" + string(rune('a'+i)), Title: "Spring concert 2024",
			Description: desc, DurationSec: 4000, Via: ingest.ViaPeerTube})
	}
	g.Generate(ctx)
	cands, _, _ := g.Queue(ctx, 100, 0)
	var id string
	for _, c := range cands {
		if c.A.Title == "Spring concert 2024" {
			id = c.ID
		}
	}
	if id == "" {
		t.Fatalf("not proposed: %+v", cands)
	}
	if err := g.Reject(ctx, id); err != nil {
		t.Fatal(err)
	}
	g.Generate(ctx)
	cands, _, _ = g.Queue(ctx, 100, 0)
	for _, c := range cands {
		if c.ID == id {
			t.Fatal("rejected pair back in the queue")
		}
	}
}
