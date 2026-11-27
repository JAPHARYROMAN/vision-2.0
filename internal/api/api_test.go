package api

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"vision/internal/catalog"
	"vision/internal/moments"
	"vision/internal/optout"
	"vision/internal/resolver"
	"vision/internal/rules"
)

const id = "0b2f8a6c-1d2e-4f3a-9b8c-7d6e5f4a3b2c"

type fakeWorks struct {
	lastLimit int
	rules     []rules.Rules // every rule set searched with, in order
}

func (f *fakeWorks) SearchRules(_ context.Context, q string, limit int, r rules.Rules) ([]catalog.Work, error) {
	f.lastLimit = limit
	f.rules = append(f.rules, r)
	if q == "boom" {
		return nil, errors.New("db down")
	}
	return []catalog.Work{{ID: id, Type: "MOVIE", Title: "The <Matrix>", PosterPath: "/p.jpg"}}, nil
}

func (f *fakeWorks) Get(_ context.Context, wid string) (catalog.Work, error) {
	if wid != id {
		return catalog.Work{}, catalog.ErrNotFound
	}
	return catalog.Work{ID: id, Type: "MOVIE", Title: "The Matrix"}, nil
}

type fakeResolver struct {
	gotRegion string
	failMid   bool
}

func (f *fakeResolver) Stream(_ context.Context, wid, region string, emit func(resolver.Event) error) error {
	f.gotRegion = region
	if wid != id {
		return catalog.ErrNotFound
	}
	if err := emit(resolver.Event{Type: "work", Data: catalog.Work{ID: id, Title: "The Matrix", PosterPath: "/p.jpg"}}); err != nil {
		return err
	}
	routes := []resolver.Route{{Tier: resolver.TierCommercial, AccessType: "SUBSCRIPTION", ProviderName: "Netflix", URL: "u"}}
	if err := emit(resolver.Event{Type: "layer", Data: resolver.LayerEvent{
		LayerStatus: resolver.LayerStatus{Tier: resolver.TierCommercial, State: resolver.StateFresh, Routes: 1}, Routes: routes,
	}}); err != nil {
		return err
	}
	if f.failMid {
		return errors.New("tmdb exploded")
	}
	return emit(resolver.Event{Type: "done", Data: resolver.Manifest{WorkID: id, Region: region, Routes: routes}})
}

func newTestServer(res *fakeResolver) (*Server, *fakeWorks) {
	works := &fakeWorks{}
	static := fstest.MapFS{"index.html": {Data: []byte("<!doctype html><title>VISION</title>")}}
	return New(works, res, Config{DefaultRegion: "TZ", Static: static}, slog.New(slog.NewTextHandler(io.Discard, nil))), works
}

func do(t *testing.T, h http.Handler, method, target string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestSearch(t *testing.T) {
	s, works := newTestServer(&fakeResolver{})
	rec := do(t, s, "GET", "/api/v1/search?q=matrix&limit=5", nil)
	if rec.Code != 200 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	var body struct {
		Results []struct {
			ID        string `json:"id"`
			Title     string `json:"title"`
			PosterURL string `json:"posterUrl"`
		} `json:"results"`
	}
	json.Unmarshal(rec.Body.Bytes(), &body)
	if len(body.Results) != 1 || body.Results[0].PosterURL != "https://image.tmdb.org/t/p/w342/p.jpg" || works.lastLimit != 5 {
		t.Fatalf("body = %s", rec.Body)
	}
	if strings.Contains(rec.Body.String(), "<Matrix>") {
		t.Fatal("JSON encoder must escape < and > in titles")
	}
	if do(t, s, "GET", "/api/v1/search?q=", nil).Code != 400 {
		t.Fatal("empty query must be 400")
	}
	if do(t, s, "GET", "/api/v1/search?q=boom", nil).Code != 500 {
		t.Fatal("store error must be 500")
	}
}

func TestWork(t *testing.T) {
	s, _ := newTestServer(&fakeResolver{})
	if rec := do(t, s, "GET", "/api/v1/works/"+id, nil); rec.Code != 200 || !strings.Contains(rec.Body.String(), "The Matrix") {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if rec := do(t, s, "GET", "/api/v1/works/00000000-0000-0000-0000-000000000000", nil); rec.Code != 404 {
		t.Fatalf("unknown work: %d", rec.Code)
	}
}

func TestResolveJSON(t *testing.T) {
	res := &fakeResolver{}
	s, _ := newTestServer(res)

	rec := do(t, s, "GET", "/api/v1/resolve/"+id+"?region=us", nil)
	if rec.Code != 200 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	var m resolver.Manifest
	json.Unmarshal(rec.Body.Bytes(), &m)
	if m.Region != "US" || len(m.Routes) != 1 || res.gotRegion != "US" {
		t.Fatalf("manifest = %+v (region should be upper-cased)", m)
	}

	do(t, s, "GET", "/api/v1/resolve/"+id, nil)
	if res.gotRegion != "TZ" {
		t.Fatalf("default region = %q, want TZ", res.gotRegion)
	}

	for target, want := range map[string]int{
		"/api/v1/resolve/" + id + "?region=USA":                400,
		"/api/v1/resolve/" + id + "?region=1Z":                 400,
		"/api/v1/resolve/not-a-uuid":                           404,
		"/api/v1/resolve/00000000-0000-0000-0000-000000000000": 404,
		"/api/v1/nothing-here":                                 404,
	} {
		if rec := do(t, s, "GET", target, nil); rec.Code != want {
			t.Errorf("%s: status %d, want %d", target, rec.Code, want)
		}
	}
}

type sseEvent struct{ name, data string }

func parseSSE(t *testing.T, body string) []sseEvent {
	t.Helper()
	var out []sseEvent
	var cur sseEvent
	sc := bufio.NewScanner(strings.NewReader(body))
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			cur.name = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			cur.data = strings.TrimPrefix(line, "data: ")
		case line == "":
			out = append(out, cur)
			cur = sseEvent{}
		}
	}
	return out
}

func TestResolveSSE(t *testing.T) {
	s, _ := newTestServer(&fakeResolver{})
	rec := do(t, s, "GET", "/api/v1/resolve/"+id+"?region=US", map[string]string{"Accept": "text/event-stream"})
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "text/event-stream" {
		t.Fatalf("status %d type %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	events := parseSSE(t, rec.Body.String())
	var names []string
	for _, e := range events {
		names = append(names, e.name)
		if !json.Valid([]byte(e.data)) {
			t.Fatalf("event %s has invalid JSON: %s", e.name, e.data)
		}
	}
	if strings.Join(names, ",") != "work,layer,done" {
		t.Fatalf("events = %v", names)
	}
	if !strings.Contains(events[0].data, `"posterUrl":"https://image.tmdb.org/t/p/w342/p.jpg"`) {
		t.Fatalf("work event should carry posterUrl: %s", events[0].data)
	}
	if !strings.Contains(events[1].data, `"routeList"`) {
		t.Fatalf("layer event should carry routes: %s", events[1].data)
	}
}

func TestResolveSSENotFoundIsPlain404(t *testing.T) {
	s, _ := newTestServer(&fakeResolver{})
	rec := do(t, s, "GET", "/api/v1/resolve/00000000-0000-0000-0000-000000000000", map[string]string{"Accept": "text/event-stream"})
	if rec.Code != 404 || strings.Contains(rec.Header().Get("Content-Type"), "event-stream") {
		t.Fatalf("status %d type %q", rec.Code, rec.Header().Get("Content-Type"))
	}
}

func TestResolveSSEMidStreamFailureSendsErrorEvent(t *testing.T) {
	s, _ := newTestServer(&fakeResolver{failMid: true})
	rec := do(t, s, "GET", "/api/v1/resolve/"+id, map[string]string{"Accept": "text/event-stream"})
	events := parseSSE(t, rec.Body.String())
	last := events[len(events)-1]
	if last.name != "error" || strings.Contains(last.data, "tmdb exploded") {
		t.Fatalf("last event = %+v (must be a generic error, no internals)", last)
	}
}

func TestSecurityHeadersAndStatic(t *testing.T) {
	s, _ := newTestServer(&fakeResolver{})
	rec := do(t, s, "GET", "/", nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "VISION") {
		t.Fatalf("index: %d %s", rec.Code, rec.Body)
	}
	csp := rec.Header().Get("Content-Security-Policy")
	for _, want := range []string{"default-src 'self'", "script-src 'self'", "frame-ancestors 'none'", "img-src 'self' https:", "frame-src https:", "object-src 'none'"} {
		if !strings.Contains(csp, want) {
			t.Errorf("CSP missing %q: %s", want, csp)
		}
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Error("missing nosniff")
	}
	if rec := do(t, s, "GET", "/healthz", nil); rec.Code != 200 {
		t.Fatalf("healthz %d", rec.Code)
	}
}

type fakeOptOut struct{}

func (fakeOptOut) Request(_ context.Context, domain, _ string) (optout.Pending, error) {
	if domain == "co.uk" {
		return optout.Pending{}, optout.ErrInvalidDomain
	}
	return optout.Pending{Domain: domain, DNSName: "_vision-optout." + domain, DNSValue: "vision-optout-x"}, nil
}

func (fakeOptOut) Verify(_ context.Context, domain string) (optout.Outcome, error) {
	if domain == "unknown.example" {
		return optout.Outcome{}, optout.ErrNoRequest
	}
	return optout.Outcome{Domain: domain, Verified: true, Method: "DNS_TXT", RoutesPurged: 3}, nil
}

func postJSON(t *testing.T, h http.Handler, path, body, ctype, ip string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("POST", path, strings.NewReader(body))
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	req.RemoteAddr = ip + ":1234"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestOptOutEndpoints(t *testing.T) {
	s := New(&fakeWorks{}, &fakeResolver{}, Config{OptOut: fakeOptOut{}}, slog.New(slog.NewTextHandler(io.Discard, nil)))

	rec := postJSON(t, s, "/api/v1/optout", `{"domain":"example.com","reason":"x"}`, "application/json", "10.0.0.1")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"dnsName":"_vision-optout.example.com"`) {
		t.Fatalf("request: %d %s", rec.Code, rec.Body)
	}
	if rec := postJSON(t, s, "/api/v1/optout", `{"domain":"co.uk"}`, "application/json; charset=utf-8", "10.0.0.1"); rec.Code != 400 {
		t.Fatalf("public suffix: %d", rec.Code)
	}
	if rec := postJSON(t, s, "/api/v1/optout", `domain=example.com`, "application/x-www-form-urlencoded", "10.0.0.1"); rec.Code != 415 {
		t.Fatalf("form posts must be refused: %d", rec.Code)
	}
	if rec := postJSON(t, s, "/api/v1/optout", `{bad`, "application/json", "10.0.0.1"); rec.Code != 400 {
		t.Fatalf("bad JSON: %d", rec.Code)
	}
	if rec := postJSON(t, s, "/api/v1/optout/verify", `{"domain":"example.com"}`, "application/json", "10.0.0.2"); rec.Code != 200 ||
		!strings.Contains(rec.Body.String(), `"routesPurged":3`) {
		t.Fatalf("verify: %d %s", rec.Code, rec.Body)
	}
	if rec := postJSON(t, s, "/api/v1/optout/verify", `{"domain":"unknown.example"}`, "application/json", "10.0.0.2"); rec.Code != 404 {
		t.Fatalf("verify unknown: %d", rec.Code)
	}
	if rec := do(t, s, "GET", "/api/v1/optout", nil); rec.Code == 200 {
		t.Fatal("GET must not be routed to the opt-out handler")
	}
}

func TestOptOutRateLimit(t *testing.T) {
	s := New(&fakeWorks{}, &fakeResolver{}, Config{OptOut: fakeOptOut{}}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	codes := map[int]int{}
	for i := 0; i < 12; i++ {
		codes[postJSON(t, s, "/api/v1/optout", `{"domain":"example.com"}`, "application/json", "10.9.9.9").Code]++
	}
	if codes[200] != 10 || codes[429] != 2 {
		t.Fatalf("codes = %v, want 10x200 then 429", codes)
	}
	if rec := postJSON(t, s, "/api/v1/optout", `{"domain":"example.com"}`, "application/json", "10.9.9.8"); rec.Code != 200 {
		t.Fatal("another client must not be limited")
	}
}

func TestWebVideoThumbnailBecomesPosterURL(t *testing.T) {
	d := toDTO(catalog.Work{Type: "WEB_VIDEO", ThumbnailURL: "https://tube.example/t.jpg"})
	if d.PosterURL != "https://tube.example/t.jpg" {
		t.Fatalf("posterUrl = %q", d.PosterURL)
	}
	if d := toDTO(catalog.Work{ThumbnailURL: "http://insecure.example/t.jpg"}); d.PosterURL != "" {
		t.Fatal("non-HTTPS thumbnails must not be used")
	}
}

type fakeMoments struct {
	gotRegion string
	gotEmb    bool
}

func (f *fakeMoments) Search(_ context.Context, q string, emb moments.QueryEmbedder, o moments.SearchOptions) ([]moments.Hit, bool, error) {
	f.gotRegion, f.gotEmb = o.Region, emb != nil
	if q == "nothing" {
		return nil, false, nil
	}
	return []moments.Hit{{Title: "Plant <biology>", StartMs: 95000, Snippet: "photosynthesis turns", MatchedBy: "text"}}, false, nil
}

func TestMomentsEndpoint(t *testing.T) {
	fm := &fakeMoments{}
	s := New(&fakeWorks{}, &fakeResolver{}, Config{DefaultRegion: "TZ", Moments: fm}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	rec := do(t, s, "GET", "/api/v1/moments?q=photosynthesis", nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"startMs":95000`) || fm.gotRegion != "TZ" || fm.gotEmb {
		t.Fatalf("status %d body %s region %s", rec.Code, rec.Body, fm.gotRegion)
	}
	if strings.Contains(rec.Body.String(), "<biology>") {
		t.Fatal("titles must be JSON-escaped")
	}
	if rec := do(t, s, "GET", "/api/v1/moments?q=nothing", nil); !strings.Contains(rec.Body.String(), `"results":[]`) {
		t.Fatalf("empty results must be [] not null: %s", rec.Body)
	}
	if do(t, s, "GET", "/api/v1/moments?q=", nil).Code != 400 || do(t, s, "GET", "/api/v1/moments?q=x&region=USA", nil).Code != 400 {
		t.Fatal("bad input must be 400")
	}
}
