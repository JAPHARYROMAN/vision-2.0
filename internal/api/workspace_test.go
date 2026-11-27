package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/jackc/pgx/v5/pgxpool"

	"vision/internal/ingest"
	"vision/internal/resolver"
	"vision/internal/testdb"
	"vision/internal/workspace"
)

// fakeAuth signs a request in as the user named in the X-Test-User header.
type fakeAuth struct{}

func (fakeAuth) Login(w http.ResponseWriter, r *http.Request)    {}
func (fakeAuth) Callback(w http.ResponseWriter, r *http.Request) {}
func (fakeAuth) Logout(w http.ResponseWriter, r *http.Request)   { w.WriteHeader(http.StatusNoContent) }
func (fakeAuth) User(r *http.Request) (string, error)            { return r.Header.Get("X-Test-User"), nil }
func (fakeAuth) ClearSession(w http.ResponseWriter)              {}
func (fakeAuth) IsAdmin(ctx context.Context, uid string) bool {
	return uid == "admin-not-a-uuid" || adminUsers[uid]
}

// adminUsers marks test users as reviewers.
var adminUsers = map[string]bool{}

const wsDom = "api-workspace-test.example"

type wsFixture struct {
	srv   *Server
	works *fakeWorks
	owner *pgxpool.Pool
	ing   *ingest.Store
}

// domainResolver returns routes on two domains, to check filtering.
type domainResolver struct{}

func (domainResolver) Stream(_ context.Context, wid, region string, emit func(resolver.Event) error) error {
	routes := []resolver.Route{{Tier: "OPEN_WEB", URL: "https://good.example/v", Domain: "good.example"},
		{Tier: "OPEN_WEB", URL: "https://video.spam.example/v", Domain: "video.spam.example"}}
	emit(resolver.Event{Type: "layer", Data: resolver.LayerEvent{LayerStatus: resolver.LayerStatus{Tier: "OPEN_WEB", Routes: 2}, Routes: routes}})
	return emit(resolver.Event{Type: "done", Data: resolver.Manifest{WorkID: wid, Region: region, Routes: routes}})
}

func wsSetup(t *testing.T) wsFixture {
	t.Helper()
	ctx := context.Background()
	owner, err := pgxpool.New(ctx, testdb.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(testdb.URL(t))
	u.User = url.UserPassword("vision_app", "vision-app-dev-only")
	app, err := pgxpool.New(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	clean := func() {
		owner.Exec(ctx, `DELETE FROM users WHERE issuer = 'https://idp.api-test.example'`)
		owner.Exec(ctx, `DELETE FROM availability_routes WHERE source_domain = $1`, wsDom)
		owner.Exec(ctx, `DELETE FROM canonical_works WHERE metadata->>'source_domain' = $1`, wsDom)
		owner.Exec(ctx, `DELETE FROM domain_policies WHERE domain = $1`, wsDom)
	}
	clean()
	t.Cleanup(func() { clean(); app.Close(); owner.Close() })
	works := &fakeWorks{}
	static := fstest.MapFS{"index.html": {Data: []byte("<!doctype html>")}}
	srv := New(works, domainResolver{}, Config{DefaultRegion: "TZ", Static: static, Auth: fakeAuth{}, Workspace: workspace.New(app)},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	return wsFixture{srv: srv, works: works, owner: owner, ing: ingest.NewStore(owner)}
}

func (f wsFixture) user(t *testing.T, sub string) string {
	var uid string
	if err := f.owner.QueryRow(context.Background(), `INSERT INTO users (issuer, subject) VALUES ('https://idp.api-test.example', $1) RETURNING id::text`, sub).Scan(&uid); err != nil {
		t.Fatal(err)
	}
	return uid
}

// do sends a same-origin JSON request as user (or signed out when "").
func (f wsFixture) do(t *testing.T, user, method, path string, body any, hdr ...string) *httptest.ResponseRecorder {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	if user != "" {
		req.Header.Set("X-Test-User", user)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	f.srv.ServeHTTP(rec, req)
	return rec
}

func TestWorkspaceRequiresSignInAndSameOrigin(t *testing.T) {
	f := wsSetup(t)
	u := f.user(t, "a")
	if rec := f.do(t, "", "GET", "/api/v1/collections", nil); rec.Code != 401 {
		t.Fatalf("signed out: %d", rec.Code)
	}
	if rec := f.do(t, u, "POST", "/api/v1/topics", map[string]string{"query": "x"}, "Sec-Fetch-Site", "cross-site"); rec.Code != 403 {
		t.Fatalf("cross-site write: %d", rec.Code)
	}
	if rec := f.do(t, u, "POST", "/api/v1/topics", map[string]string{"query": "x"}, "Content-Type", "text/plain"); rec.Code != 415 {
		t.Fatalf("form-encodable write: %d", rec.Code)
	}
	if rec := f.do(t, u, "POST", "/auth/logout", nil, "Sec-Fetch-Site", "cross-site"); rec.Code != 403 {
		t.Fatalf("cross-site logout: %d", rec.Code)
	}
	rec := f.do(t, u, "GET", "/api/v1/collections", nil)
	if rec.Code != 200 || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("signed in: %d %q", rec.Code, rec.Header().Get("Cache-Control"))
	}
	if rec := f.do(t, "", "GET", "/api/v1/me", nil); !strings.Contains(rec.Body.String(), `"signedIn":false`) {
		t.Fatalf("me signed out: %s", rec.Body)
	}
}

// The Phase 5 exit, over HTTP: build a cross-site queue with notes, export
// it, delete the account, and confirm nothing remains.
func TestQueueNotesExportDelete(t *testing.T) {
	f := wsSetup(t)
	ctx := context.Background()
	u := f.user(t, "exit")
	r1, _ := f.ing.Upsert(ctx, ingest.Candidate{PageURL: "https://" + wsDom + "/videos/watch/1", Title: "Lecture one", Via: ingest.ViaPeerTube})

	if rec := f.do(t, u, "POST", "/api/v1/collections/queue/items", map[string]any{"routeId": r1.RouteID}); rec.Code != 201 {
		t.Fatalf("add route: %d %s", rec.Code, rec.Body)
	}
	if rec := f.do(t, u, "POST", "/api/v1/collections/queue/items", map[string]any{"pageUrl": "https://provider.example/title/1", "title": "Elsewhere"}); rec.Code != 201 {
		t.Fatalf("add external: %d %s", rec.Code, rec.Body)
	}
	if rec := f.do(t, u, "POST", "/api/v1/notes", map[string]any{"routeId": r1.RouteID, "startMs": 90000, "body": "Main claim here"}); rec.Code != 201 {
		t.Fatalf("note: %d %s", rec.Code, rec.Body)
	}
	if rec := f.do(t, u, "POST", "/api/v1/notes", map[string]any{"routeId": r1.RouteID, "body": "x", "extra": 1}); rec.Code != 400 {
		t.Fatalf("unknown field accepted: %d", rec.Code)
	}
	var q workspace.Collection
	json.Unmarshal(f.do(t, u, "GET", "/api/v1/collections/queue", nil).Body.Bytes(), &q)
	if len(q.Items) != 2 || q.Items[0].Domain != wsDom || q.Items[1].Domain != "provider.example" {
		t.Fatalf("queue = %+v", q)
	}

	rec := f.do(t, u, "GET", "/api/v1/me/export?format=markdown", nil)
	if rec.Code != 200 || !strings.Contains(rec.Header().Get("Content-Disposition"), ".md") ||
		!strings.Contains(rec.Body.String(), "Main claim here") || !strings.Contains(rec.Body.String(), "Lecture one") {
		t.Fatalf("markdown export: %d %s", rec.Code, rec.Body)
	}
	rec = f.do(t, u, "GET", "/api/v1/me/export", nil)
	var e workspace.Export
	if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil || len(e.Notes) != 1 || len(e.Collections) != 1 {
		t.Fatalf("json export: %v %+v", err, e)
	}

	if rec := f.do(t, u, "DELETE", "/api/v1/me", map[string]bool{"confirm": false}); rec.Code != 400 {
		t.Fatalf("unconfirmed delete: %d", rec.Code)
	}
	if rec := f.do(t, u, "DELETE", "/api/v1/me", map[string]bool{"confirm": true}); rec.Code != 204 {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	var left int
	f.owner.QueryRow(ctx, `SELECT (SELECT count(*) FROM users WHERE id = $1) + (SELECT count(*) FROM collections WHERE user_id = $1) +
		(SELECT count(*) FROM collection_items WHERE user_id = $1) + (SELECT count(*) FROM notes WHERE user_id = $1)`, u).Scan(&left)
	if left != 0 {
		t.Fatalf("%d rows remain", left)
	}
}

func TestSavedRulesApplyToSearchAndResolve(t *testing.T) {
	f := wsSetup(t)
	u := f.user(t, "rules")
	if rec := f.do(t, u, "PUT", "/api/v1/me/rules", map[string]any{"blockDomains": []string{"spam.example"}, "languages": []string{"sw"}}); rec.Code != 200 {
		t.Fatalf("save rules: %d %s", rec.Code, rec.Body)
	}
	if rec := f.do(t, u, "PUT", "/api/v1/me/rules", map[string]any{"languages": []string{"klingon"}}); rec.Code != 400 {
		t.Fatalf("bad rules accepted: %d", rec.Code)
	}

	// Signed-in search carries the saved rules plus ad-hoc ones; one result
	// is sparse, so the language requirement is retried relaxed.
	f.works.rules = nil
	rec := f.do(t, u, "GET", "/api/v1/search?q=matrix&block_domain=other.example", nil)
	if rec.Code != 200 || len(f.works.rules) != 2 {
		t.Fatalf("search: %d, %d runs", rec.Code, len(f.works.rules))
	}
	strict, relaxed := f.works.rules[0], f.works.rules[1]
	if len(strict.BlockDomains) != 2 || len(strict.Languages) != 1 || len(relaxed.Languages) != 0 || len(relaxed.BlockDomains) != 2 {
		t.Fatalf("strict %+v relaxed %+v", strict, relaxed)
	}
	if !strings.Contains(rec.Body.String(), `"fallback":[]`) {
		t.Fatalf("a band repeating strict results should be dropped: %s", rec.Body)
	}

	// Signed out, nothing saved applies.
	f.works.rules = nil
	f.do(t, "", "GET", "/api/v1/search?q=matrix", nil)
	if len(f.works.rules) != 1 || !f.works.rules[0].IsZero() {
		t.Fatalf("signed-out rules = %+v", f.works.rules)
	}

	// Resolution drops routes on blocked domains, subdomains included.
	rec = f.do(t, u, "GET", "/api/v1/resolve/"+id+"?region=TZ", nil)
	if strings.Contains(rec.Body.String(), "spam.example") || !strings.Contains(rec.Body.String(), "good.example") {
		t.Fatalf("resolve: %s", rec.Body)
	}
	rec = f.do(t, u, "GET", "/api/v1/resolve/"+id+"?region=TZ", nil, "Accept", "text/event-stream")
	if strings.Contains(rec.Body.String(), "spam.example") || !strings.Contains(rec.Body.String(), "good.example") {
		t.Fatalf("stream: %s", rec.Body)
	}
}
