package catalog

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"vision/internal/tmdb"
)

func TestValidators(t *testing.T) {
	if !ValidID("0b2f8a6c-1d2e-4f3a-9b8c-7d6e5f4a3b2c") || ValidID("x") || ValidID("0b2f8a6c-1d2e-4f3a-9b8c-7d6e5f4a3b2c'--") {
		t.Fatal("ValidID")
	}
	if !ValidRegion("TZ") || ValidRegion("tz") || ValidRegion("USA") || ValidRegion("") {
		t.Fatal("ValidRegion")
	}
}

func TestTMDBRef(t *testing.T) {
	k, id, ok := Work{Type: "SERIES", ExternalIDs: map[string]any{"tmdb": float64(1396)}}.TMDBRef()
	if !ok || k != tmdb.TV || id != 1396 {
		t.Fatalf("got %v %d %v", k, id, ok)
	}
	if _, _, ok := (Work{Type: "WEB_VIDEO", ExternalIDs: map[string]any{"tmdb": float64(1)}}).TMDBRef(); ok {
		t.Fatal("web videos have no TMDB ref")
	}
	if _, _, ok := (Work{Type: "MOVIE", ExternalIDs: map[string]any{}}).TMDBRef(); ok {
		t.Fatal("missing id")
	}
}

func TestEscapeLike(t *testing.T) {
	if got := escapeLike(`50%_off\`); got != `50\%\_off\\` {
		t.Fatalf("escapeLike = %q", got)
	}
}

// fakeSource and fakeStore test the importer without a database.
type fakeSource struct {
	pages   map[int][]tmdb.Summary
	total   int
	missing map[int]bool
}

func (f fakeSource) Popular(_ context.Context, _ tmdb.Kind, page int) ([]tmdb.Summary, int, error) {
	return f.pages[page], f.total, nil
}

func (f fakeSource) Details(_ context.Context, k tmdb.Kind, id int) (tmdb.Details, error) {
	if f.missing[id] {
		return tmdb.Details{}, tmdb.ErrNotFound
	}
	return tmdb.Details{ID: id, Kind: k, Title: "t"}, nil
}

type fakeStore struct{ ids []int }

func (f *fakeStore) UpsertTMDB(_ context.Context, d tmdb.Details, _ time.Time) (string, error) {
	f.ids = append(f.ids, d.ID)
	return "id", nil
}

func TestImporterStopsAtLastPageAndSkipsMissing(t *testing.T) {
	src := fakeSource{
		pages:   map[int][]tmdb.Summary{1: {{ID: 1}, {ID: 2}}, 2: {{ID: 3}}},
		total:   2,
		missing: map[int]bool{2: true},
	}
	store := &fakeStore{}
	st, err := (&Importer{Source: src, Store: store}).ImportPopular(context.Background(), tmdb.Movie, 10)
	if err != nil {
		t.Fatal(err)
	}
	if st.Listed != 3 || st.Imported != 2 || st.Skipped != 1 || len(store.ids) != 2 {
		t.Fatalf("stats = %+v ids = %v", st, store.ids)
	}
}

// Database tests: run with VISION_TEST_DATABASE_URL pointing at a migrated database.
func testRepo(t *testing.T) *Repo {
	t.Helper()
	dsn := os.Getenv("VISION_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("VISION_TEST_DATABASE_URL not set")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	cleanup := func() {
		pool.Exec(context.Background(), `DELETE FROM canonical_works WHERE external_ids->>'tmdb' IN ('990001', '990002')`)
		pool.Exec(context.Background(), `DELETE FROM commercial_providers WHERE provider_id BETWEEN 990100 AND 990199`)
	}
	cleanup()
	t.Cleanup(func() { cleanup(); pool.Close() })
	return NewRepo(pool)
}

func matrix() tmdb.Details {
	return tmdb.Details{
		ID: 990001, Kind: tmdb.Movie, Title: "The Matrix Test Edition", ReleaseDate: "1999-03-30",
		RuntimeMinutes: 136, PosterPath: "/p.jpg", Overview: "A hacker.", Popularity: 80, IMDbID: "tt0133093",
		Providers: tmdb.Providers{
			"US": {Link: "https://www.themoviedb.org/movie/603/watch?locale=US", Offers: []tmdb.Offer{
				{ProviderID: 990101, ProviderName: "TestFlix", AccessType: "SUBSCRIPTION", DisplayPriority: 1},
				{ProviderID: 990102, ProviderName: "TestStore", AccessType: "RENT", DisplayPriority: 3},
				{ProviderID: 990102, ProviderName: "TestStore", AccessType: "BUY", DisplayPriority: 3},
			}},
			"TZ": {Offers: []tmdb.Offer{{ProviderID: 990103, ProviderName: "TestAds", AccessType: "AD_SUPPORTED"}}},
		},
	}
}

func TestUpsertGetAndCommercial(t *testing.T) {
	r := testRepo(t)
	ctx := context.Background()
	at := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)

	id, err := r.UpsertTMDB(ctx, matrix(), at)
	if err != nil {
		t.Fatal(err)
	}
	w, err := r.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if w.Title != "The Matrix Test Edition" || w.Year != 1999 || w.RuntimeSec != 136*60 || w.Type != "MOVIE" || w.PosterPath != "/p.jpg" {
		t.Fatalf("work = %+v", w)
	}
	if k, tid, ok := w.TMDBRef(); !ok || k != tmdb.Movie || tid != 990001 {
		t.Fatalf("TMDBRef = %v %d %v", k, tid, ok)
	}

	c, ok, err := r.LoadCommercial(ctx, id, "US")
	if err != nil || !ok {
		t.Fatalf("load: ok=%v err=%v", ok, err)
	}
	if len(c.Offers) != 3 || c.Link == "" || !c.FetchedAt.Equal(at) {
		t.Fatalf("commercial = %+v", c)
	}
	tz, _, _ := r.LoadCommercial(ctx, id, "TZ")
	if len(tz.Offers) != 1 || tz.Offers[0].AccessType != "AD_SUPPORTED" || tz.Link != "" {
		t.Fatalf("TZ = %+v", tz)
	}
	none, ok, _ := r.LoadCommercial(ctx, id, "FR")
	if !ok || len(none.Offers) != 0 {
		t.Fatalf("FR should be fetched-but-empty: ok=%v %+v", ok, none)
	}

	// Re-import: same id, providers replaced, ids merged.
	d := matrix()
	d.Title = "The Matrix Test Edition (Remastered)"
	d.WikidataID = "Q83495"
	d.Providers = tmdb.Providers{"US": {Offers: []tmdb.Offer{{ProviderID: 990101, ProviderName: "TestFlix", AccessType: "SUBSCRIPTION"}}}}
	id2, err := r.UpsertTMDB(ctx, d, at.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if id2 != id {
		t.Fatalf("re-import created a new work: %s vs %s", id2, id)
	}
	w, _ = r.Get(ctx, id)
	if w.ExternalIDs["imdb"] != "tt0133093" || w.ExternalIDs["wikidata"] != "Q83495" {
		t.Fatalf("external ids not merged: %v", w.ExternalIDs)
	}
	c, _, _ = r.LoadCommercial(ctx, id, "US")
	if len(c.Offers) != 1 {
		t.Fatalf("providers not replaced: %+v", c.Offers)
	}
	if tz, _, _ := r.LoadCommercial(ctx, id, "TZ"); len(tz.Offers) != 0 {
		t.Fatalf("stale TZ offers survived: %+v", tz.Offers)
	}
}

func TestSameTMDBIdDifferentTypeIsDifferentWork(t *testing.T) {
	r := testRepo(t)
	ctx := context.Background()
	movie := tmdb.Details{ID: 990002, Kind: tmdb.Movie, Title: "Shared Id Movie"}
	show := tmdb.Details{ID: 990002, Kind: tmdb.TV, Title: "Shared Id Show"}
	a, err := r.UpsertTMDB(ctx, movie, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	b, err := r.UpsertTMDB(ctx, show, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if a == b {
		t.Fatal("movie and TV with the same TMDB id must be separate works")
	}
}

func TestSearch(t *testing.T) {
	r := testRepo(t)
	ctx := context.Background()
	if _, err := r.UpsertTMDB(ctx, matrix(), time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"matrix test", "MATRIX TEST EDITION", "Matrx Test Editon"} {
		got, err := r.Search(ctx, q, 5)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, w := range got {
			if w.Title == "The Matrix Test Edition" {
				found = true
			}
		}
		if !found {
			t.Errorf("search %q did not find the work: %+v", q, got)
		}
	}
	if got, _ := r.Search(ctx, "%", 5); len(got) != 0 {
		for _, w := range got {
			if w.Title == "The Matrix Test Edition" {
				t.Fatal("a bare % must not act as a wildcard")
			}
		}
	}
	if got, _ := r.Search(ctx, "   ", 5); got != nil {
		t.Fatal("blank query must return nothing")
	}
}

func TestGetUnknown(t *testing.T) {
	r := testRepo(t)
	if _, err := r.Get(context.Background(), "00000000-0000-0000-0000-000000000000"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
	if _, err := r.Get(context.Background(), "not-a-uuid"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound for bad id, got %v", err)
	}
}
