package tmdb

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const detailsJSON = `{
  "id": 603, "title": "The Matrix", "original_title": "The Matrix", "original_language": "en",
  "overview": "A hacker learns the truth.", "release_date": "1999-03-30", "runtime": 136,
  "poster_path": "/p.jpg", "popularity": 81.5,
  "external_ids": {"imdb_id": "tt0133093", "wikidata_id": "Q83495"},
  "watch/providers": {"results": {
    "US": {"link": "https://www.themoviedb.org/movie/603/watch?locale=US",
           "flatrate": [{"provider_id": 1899, "provider_name": "Max", "logo_path": "/max.jpg", "display_priority": 2}],
           "rent": [{"provider_id": 2, "provider_name": "Apple TV", "logo_path": "/a.jpg", "display_priority": 4}],
           "buy":  [{"provider_id": 2, "provider_name": "Apple TV", "logo_path": "/a.jpg", "display_priority": 4}]},
    "tz": {"link": "https://www.themoviedb.org/movie/603/watch?locale=TZ",
           "ads": [{"provider_id": 300, "provider_name": "Pluto TV", "logo_path": "/pl.jpg", "display_priority": 9}],
           "free": [{"provider_id": 301, "provider_name": "Free Library", "display_priority": 1}]},
    "XYZ": {"link": "ignored"}
  }}
}`

const tvDetailsJSON = `{
  "id": 1396, "name": "Breaking Bad", "original_name": "Breaking Bad", "first_air_date": "2008-01-20",
  "episode_run_time": [47, 45], "popularity": 300,
  "external_ids": {"imdb_id": "tt0903747"}, "watch/providers": {"results": {}}
}`

func newTestClient(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := New(Config{BaseURL: srv.URL, Token: "test-token", HTTP: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	c.sleep = func(context.Context, time.Duration) error { return nil } // no real waiting in tests
	return c
}

func TestNewValidatesCredentials(t *testing.T) {
	if _, err := New(Config{HTTP: http.DefaultClient}); err == nil {
		t.Fatal("no credentials must fail")
	}
	if _, err := New(Config{Token: "a", APIKey: "b", HTTP: http.DefaultClient}); err == nil {
		t.Fatal("both credentials must fail")
	}
	if _, err := New(Config{Token: "a"}); err == nil {
		t.Fatal("missing HTTP client must fail")
	}
}

func TestDetailsMovie(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/movie/603" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if got := r.URL.Query().Get("append_to_response"); got != "external_ids,watch/providers" {
			t.Errorf("append_to_response = %q", got)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
			t.Errorf("Authorization = %q", got)
		}
		fmt.Fprint(w, detailsJSON)
	})
	d, err := c.Details(context.Background(), Movie, 603)
	if err != nil {
		t.Fatal(err)
	}
	if d.Title != "The Matrix" || d.Year() != 1999 || d.RuntimeMinutes != 136 || d.IMDbID != "tt0133093" || d.WikidataID != "Q83495" {
		t.Fatalf("details = %+v", d)
	}
	if len(d.Providers) != 2 {
		t.Fatalf("regions = %v (invalid codes must be dropped, case normalised)", d.Providers)
	}
	us := d.Providers["US"]
	if us.Link == "" || len(us.Offers) != 3 {
		t.Fatalf("US = %+v", us)
	}
	types := map[string]bool{}
	for _, o := range append(us.Offers, d.Providers["TZ"].Offers...) {
		types[o.AccessType] = true
	}
	for _, want := range []string{"SUBSCRIPTION", "RENT", "BUY", "AD_SUPPORTED", "FREE_OPEN"} {
		if !types[want] {
			t.Errorf("missing access type %s", want)
		}
	}
}

func TestDetailsTV(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, tvDetailsJSON) })
	d, err := c.Details(context.Background(), TV, 1396)
	if err != nil {
		t.Fatal(err)
	}
	if d.Title != "Breaking Bad" || d.Year() != 2008 || d.RuntimeMinutes != 47 {
		t.Fatalf("tv details = %+v", d)
	}
}

func TestPopularAndAPIKeyAuth(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/tv/popular" || r.URL.Query().Get("page") != "2" || r.URL.Query().Get("api_key") != "k" {
			t.Errorf("request = %s", r.URL)
		}
		if r.Header.Get("Authorization") != "" {
			t.Error("api-key mode must not send a bearer token")
		}
		fmt.Fprint(w, `{"page":2,"total_pages":7,"results":[{"id":1,"name":"Show","first_air_date":"2020-01-01","popularity":5}]}`)
	}))
	defer srv.Close()
	c, _ := New(Config{BaseURL: srv.URL, APIKey: "k", HTTP: srv.Client()})

	items, pages, err := c.Popular(context.Background(), TV, 2)
	if err != nil {
		t.Fatal(err)
	}
	if pages != 7 || len(items) != 1 || items[0].Title != "Show" || items[0].ReleaseDate != "2020-01-01" || items[0].Kind != TV {
		t.Fatalf("items=%+v pages=%d", items, pages)
	}
}

func TestWatchProvidersEndpoint(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/tv/1396/watch/providers" {
			t.Errorf("path = %s", r.URL.Path)
		}
		fmt.Fprint(w, `{"results":{"GB":{"link":"l","flatrate":[{"provider_id":8,"provider_name":"Netflix"}]}}}`)
	})
	p, err := c.WatchProviders(context.Background(), TV, 1396)
	if err != nil {
		t.Fatal(err)
	}
	if p["GB"].Offers[0].ProviderName != "Netflix" {
		t.Fatalf("providers = %+v", p)
	}
}

func TestNotFoundAndUnauthorized(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/404") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	})
	if _, err := c.Details(context.Background(), Movie, 404); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
	if _, err := c.Details(context.Background(), Movie, 1); err == nil || !strings.Contains(err.Error(), "unauthorized") {
		t.Fatalf("want unauthorized error, got %v", err)
	}
}

func TestRetriesOn429And5xx(t *testing.T) {
	var calls atomic.Int32
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
		case 2:
			w.WriteHeader(http.StatusBadGateway)
		default:
			fmt.Fprint(w, tvDetailsJSON)
		}
	})
	if _, err := c.Details(context.Background(), TV, 1396); err != nil {
		t.Fatalf("should succeed after retries: %v", err)
	}
	if n := calls.Load(); n != 3 {
		t.Fatalf("calls = %d, want 3", n)
	}
}

func TestGivesUpAfterMaxRetries(t *testing.T) {
	var calls atomic.Int32
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	if _, err := c.Details(context.Background(), TV, 1); err == nil {
		t.Fatal("expected error")
	}
	if n := calls.Load(); n != 4 { // first attempt + 3 retries
		t.Fatalf("calls = %d, want 4", n)
	}
}

func TestRateLimiterSpacesRequests(t *testing.T) {
	c, _ := New(Config{Token: "t", HTTP: http.DefaultClient, RequestsPerSecond: 10})
	now := time.Unix(0, 0)
	c.now = func() time.Time { return now }
	var waits []time.Duration
	c.sleep = func(_ context.Context, d time.Duration) error { waits = append(waits, d); return nil }

	for i := 0; i < 3; i++ {
		c.wait(context.Background())
	}
	want := []time.Duration{0, 100 * time.Millisecond, 200 * time.Millisecond}
	for i := range want {
		if waits[i] != want[i] {
			t.Fatalf("waits = %v, want %v", waits, want)
		}
	}
}

func TestRetryAfter(t *testing.T) {
	cases := map[string]time.Duration{"2": 2 * time.Second, "999": 10 * time.Second}
	for h, want := range cases {
		if got := retryAfter(h, 0); got != want {
			t.Errorf("retryAfter(%q) = %v, want %v", h, got, want)
		}
	}
	if got := retryAfter("", 2); got != 4*time.Second {
		t.Errorf("backoff attempt 2 = %v", got)
	}
	if got := retryAfter("", 10); got != 10*time.Second {
		t.Errorf("backoff cap = %v", got)
	}
}
