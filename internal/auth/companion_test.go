package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCompanionTokens(t *testing.T) {
	s, p, pool := setup(t)
	ctx := context.Background()
	sc := cookie(signIn(t, s, p, "/", nil), "__Host-vision_session")
	withCookie := httptest.NewRequest("GET", "/", nil)
	withCookie.AddCookie(sc)
	uid, _ := s.User(withCookie)

	c, token, err := s.CreateCompanion(ctx, uid, "  Firefox\x07 on laptop ")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(token, companionPrefix) || c.Label != "Firefox on laptop" || !c.ExpiresAt.After(c.CreatedAt) {
		t.Fatalf("companion = %+v, token prefix %q", c, token[:4])
	}
	var clear int
	pool.QueryRow(ctx, `SELECT count(*) FROM companion_tokens WHERE token_hash = convert_to($1, 'UTF8')`, token).Scan(&clear)
	if clear != 0 {
		t.Fatal("companion token stored in clear")
	}

	bearerReq := func(tok string, withSession bool) *http.Request {
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("Authorization", "Bearer "+tok)
		if withSession {
			r.AddCookie(sc)
		}
		return r
	}
	if got, _ := s.User(bearerReq(token, false)); got != uid {
		t.Fatalf("bearer user = %q", got)
	}
	// A bad bearer token signs the request out even with a valid session
	// cookie: bearer requests never fall back to cookies.
	if got, _ := s.User(bearerReq("vct_wrong", true)); got != "" {
		t.Fatal("bad bearer fell back to the session cookie")
	}
	if got, _ := s.User(bearerReq("not-a-companion-token", false)); got != "" {
		t.Fatal("foreign token accepted")
	}

	list, err := s.Companions(ctx, bearerReq(token, false), uid)
	if err != nil || len(list) != 1 || !list[0].Current {
		t.Fatalf("list = %+v, %v", list, err)
	}
	if list, _ := s.Companions(ctx, withCookie, uid); list[0].Current {
		t.Fatal("cookie request marked a companion current")
	}

	// Another user cannot revoke it.
	other, _ := s.upsertUser(ctx, p.srv.URL, "someone-else", "")
	if err := s.RevokeCompanion(ctx, withCookie, other, c.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign revoke: %v", err)
	}
	// "current" revokes the calling token.
	if err := s.RevokeCompanion(ctx, bearerReq(token, false), uid, "current"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.User(bearerReq(token, false)); got != "" {
		t.Fatal("revoked token still works")
	}

	// Expired tokens stop working and are swept.
	_, t2, _ := s.CreateCompanion(ctx, uid, "")
	pool.Exec(ctx, `UPDATE companion_tokens SET expires_at = NOW() - interval '1 minute' WHERE user_id = $1`, uid)
	if got, _ := s.User(bearerReq(t2, false)); got != "" {
		t.Fatal("expired token accepted")
	}
	if n, err := s.SweepCompanions(ctx); err != nil || n < 1 {
		t.Fatalf("sweep: %d %v", n, err)
	}

	// The per-user cap holds.
	for i := 0; i < MaxCompanions; i++ {
		if _, _, err := s.CreateCompanion(ctx, uid, "x"); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := s.CreateCompanion(ctx, uid, "x"); !errors.Is(err, ErrCompanionLimit) {
		t.Fatalf("cap: %v", err)
	}
}

func TestHasBearer(t *testing.T) {
	for h, want := range map[string]bool{"Bearer vct_x": true, "bearer vct_x": true, "Basic abc": false, "": false, "Bearer": false} {
		r := httptest.NewRequest("GET", "/", nil)
		if h != "" {
			r.Header.Set("Authorization", h)
		}
		if HasBearer(r) != want {
			t.Errorf("HasBearer(%q) != %v", h, want)
		}
	}
}
