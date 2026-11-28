package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"testing/fstest"

	"vision/internal/auth"
	"vision/internal/graph"
	"vision/internal/ingest"
	"vision/internal/lookup"
	"vision/internal/moments"
)

// fakeCompanions records calls; the token it issues is "vct_test".
type fakeCompanions struct{ revoked []string }

func (f *fakeCompanions) CreateCompanion(_ context.Context, uid, label string) (auth.Companion, string, error) {
	return auth.Companion{ID: "11111111-1111-1111-1111-111111111111", Label: label}, "vct_test", nil
}

func (f *fakeCompanions) Companions(_ context.Context, r *http.Request, uid string) ([]auth.Companion, error) {
	return []auth.Companion{{ID: "11111111-1111-1111-1111-111111111111", Label: "x", Current: auth.HasBearer(r)}}, nil
}

func (f *fakeCompanions) RevokeCompanion(_ context.Context, r *http.Request, uid, id string) error {
	f.revoked = append(f.revoked, id)
	return nil
}

func (f *fakeMoments) SearchRoute(_ context.Context, routeID, q string, emb moments.QueryEmbedder, o moments.SearchOptions) ([]moments.Hit, bool, error) {
	if routeID == "22222222-2222-2222-2222-222222222222" {
		return nil, false, moments.ErrUnknownRoute
	}
	return []moments.Hit{{RouteID: routeID, StartMs: 61000, Snippet: q}}, false, nil
}

func companionSetup(t *testing.T) (wsFixture, *fakeCompanions) {
	f := wsSetup(t)
	fc := &fakeCompanions{}
	f.srv = New(f.works, domainResolver{}, Config{DefaultRegion: "TZ", Static: fstest.MapFS{}, Auth: fakeAuth{},
		Workspace: f.srv.cfg.Workspace, Graph: graph.New(f.owner), Moments: &fakeMoments{},
		Lookup: lookup.New(f.owner), Companions: fc}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	return f, fc
}

const bearer = "Authorization"

func TestCompanionTokenLimits(t *testing.T) {
	f, fc := companionSetup(t)
	u := f.user(t, "companion")
	adminUsers[u] = true
	t.Cleanup(func() { delete(adminUsers, u) })

	// Only a browser session connects an extension, and sees the token once.
	if rec := f.do(t, u, "POST", "/api/v1/me/companions", map[string]string{"label": "Chrome"}, bearer, "Bearer vct_x"); rec.Code != 403 {
		t.Fatalf("companion connecting a companion: %d", rec.Code)
	}
	rec := f.do(t, u, "POST", "/api/v1/me/companions", map[string]string{"label": "Chrome"})
	if rec.Code != 201 || !strings.Contains(rec.Body.String(), `"token":"vct_test"`) || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("connect: %d %s", rec.Code, rec.Body)
	}

	// With a bearer token, cross-site writes are allowed: no cookie is involved.
	if rec := f.do(t, u, "PUT", "/api/v1/me/rules", map[string]any{"blockDomains": []string{"spam.example"}},
		"Sec-Fetch-Site", "cross-site", bearer, "Bearer vct_x"); rec.Code != 200 {
		t.Fatalf("bearer cross-site write: %d %s", rec.Code, rec.Body)
	}
	// Without one they are still refused.
	if rec := f.do(t, u, "PUT", "/api/v1/me/rules", map[string]any{}, "Sec-Fetch-Site", "cross-site"); rec.Code != 403 {
		t.Fatalf("cookie cross-site write: %d", rec.Code)
	}

	// Account-level actions stay on the website.
	for _, c := range []struct{ method, path string }{
		{"GET", "/api/v1/me/export"}, {"DELETE", "/api/v1/me"}, {"GET", "/api/v1/review"},
	} {
		if rec := f.do(t, u, c.method, c.path, map[string]bool{"confirm": true}, bearer, "Bearer vct_x"); rec.Code != 403 {
			t.Errorf("%s %s with a companion token: %d", c.method, c.path, rec.Code)
		}
	}
	if rec := f.do(t, u, "GET", "/api/v1/review", nil); rec.Code != 200 {
		t.Fatalf("review with a session: %d", rec.Code)
	}

	// A companion can disconnect itself, but not other connections.
	if rec := f.do(t, u, "DELETE", "/api/v1/me/companions/11111111-1111-1111-1111-111111111111", map[string]any{}, bearer, "Bearer vct_x"); rec.Code != 403 {
		t.Fatalf("companion revoking another: %d", rec.Code)
	}
	if rec := f.do(t, u, "DELETE", "/api/v1/me/companions/current", map[string]any{}, bearer, "Bearer vct_x"); rec.Code != 204 {
		t.Fatalf("self revoke: %d", rec.Code)
	}
	if rec := f.do(t, u, "DELETE", "/api/v1/me/companions/not-an-id", map[string]any{}); rec.Code != 404 {
		t.Fatalf("bad id: %d", rec.Code)
	}
	if len(fc.revoked) != 1 || fc.revoked[0] != "current" {
		t.Fatalf("revoked = %v", fc.revoked)
	}
	if rec := f.do(t, u, "GET", "/api/v1/me/companions", nil, bearer, "Bearer vct_x"); !strings.Contains(rec.Body.String(), `"current":true`) {
		t.Fatalf("list: %s", rec.Body)
	}
}

func TestPageLookup(t *testing.T) {
	f, _ := companionSetup(t)
	ctx := context.Background()
	page := "https://" + wsDom + "/videos/watch/002225e1-f1c5-4687-812f-1e9c23048cd8"
	res, err := f.ing.Upsert(ctx, ingest.Candidate{PageURL: page, Title: "Companion lecture", Via: ingest.ViaPeerTube, Creator: "prof@" + wsDom})
	if err != nil {
		t.Fatal(err)
	}
	get := func(user, pageURL string) pageLookupDTO {
		t.Helper()
		rec := f.do(t, user, "GET", "/api/v1/pages/lookup?url="+url.QueryEscape(pageURL), nil)
		if rec.Code != 200 {
			t.Fatalf("lookup %s: %d %s", pageURL, rec.Code, rec.Body)
		}
		var out pageLookupDTO
		json.Unmarshal(rec.Body.Bytes(), &out)
		return out
	}
	// Signed out: the short PeerTube address finds the indexed video.
	out := get("", "https://"+wsDom+"/w/11XpPaHhqSgLfkGRexAYCQ")
	if !out.Known || out.Route.RouteID != res.RouteID || out.Blocked {
		t.Fatalf("signed out: %+v", out)
	}
	// Unknown pages report their domain.
	if out := get("", "https://unknown.example/v/1"); out.Known || out.Domain != "unknown.example" {
		t.Fatalf("unknown: %+v", out)
	}
	// Saved rules mark blocked creators and domains.
	u := f.user(t, "lookup")
	f.do(t, u, "PUT", "/api/v1/me/rules", map[string]any{"blockCreators": []string{"prof@" + wsDom}, "blockDomains": []string{"blocked.example"}})
	if out := get(u, page); !out.Blocked || !strings.Contains(out.Reason, "creator") {
		t.Fatalf("creator block: %+v", out)
	}
	if out := get(u, "https://www.blocked.example/watch/9"); !out.Blocked || out.Known {
		t.Fatalf("domain block: %+v", out)
	}
	for _, bad := range []string{"", "javascript:alert(1)", "ftp://x.example/a"} {
		if rec := f.do(t, "", "GET", "/api/v1/pages/lookup?url="+url.QueryEscape(bad), nil); rec.Code != 400 {
			t.Errorf("lookup %q: %d", bad, rec.Code)
		}
	}
}

func TestMomentsInOneVideo(t *testing.T) {
	f, _ := companionSetup(t)
	rec := f.do(t, "", "GET", "/api/v1/moments?q=lava&route=33333333-3333-3333-3333-333333333333", nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"startMs":61000`) {
		t.Fatalf("route search: %d %s", rec.Code, rec.Body)
	}
	if rec := f.do(t, "", "GET", "/api/v1/moments?q=lava&route=22222222-2222-2222-2222-222222222222", nil); rec.Code != 404 {
		t.Fatalf("unknown route: %d", rec.Code)
	}
	if rec := f.do(t, "", "GET", "/api/v1/moments?q=lava&route="+url.QueryEscape("x' OR 1=1"), nil); rec.Code != 404 {
		t.Fatalf("bad route id: %d", rec.Code)
	}
}
