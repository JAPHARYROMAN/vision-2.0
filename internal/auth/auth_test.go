package auth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/jackc/pgx/v5/pgxpool"

	"vision/internal/testdb"
)

// testIdP is a minimal OpenID provider: discovery, keys, and a token endpoint
// that checks the PKCE verifier against the challenge from the authorize URL.
type testIdP struct {
	srv  *httptest.Server
	key  *rsa.PrivateKey
	mu   sync.Mutex
	code map[string]codeGrant // code -> grant
	// overrides for negative tests
	badNonce bool
	sub      string
}

type codeGrant struct{ challenge, nonce string }

func newIdP(t *testing.T) *testIdP {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	p := &testIdP{key: key, code: map[string]codeGrant{}, sub: "user-123"}
	mux := http.NewServeMux()
	p.srv = httptest.NewServer(mux)
	t.Cleanup(p.srv.Close)
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"issuer": p.srv.URL, "authorization_endpoint": p.srv.URL + "/authorize", "token_endpoint": p.srv.URL + "/token",
			"jwks_uri": p.srv.URL + "/keys", "id_token_signing_alg_values_supported": []string{"RS256"},
			"response_types_supported": []string{"code"}, "subject_types_supported": []string{"public"},
		})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		p.mu.Lock()
		g, ok := p.code[r.Form.Get("code")]
		delete(p.code, r.Form.Get("code"))
		p.mu.Unlock()
		sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
		if !ok || base64.RawURLEncoding.EncodeToString(sum[:]) != g.challenge {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant"})
			return
		}
		nonce := g.nonce
		if p.badNonce {
			nonce = "something-else"
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"access_token": "at", "token_type": "Bearer", "expires_in": 300,
			"id_token": p.sign(t, map[string]any{"iss": p.srv.URL, "sub": p.sub, "aud": "vision", "nonce": nonce,
				"exp": time.Now().Add(5 * time.Minute).Unix(), "iat": time.Now().Unix(), "name": "Test User"})})
	})
	return p
}

func (p *testIdP) sign(t *testing.T, claims map[string]any) string {
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: p.key}, (&jose.SignerOptions{}).WithHeader("kid", "k1"))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(claims)
	obj, err := signer.Sign(b)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := obj.CompactSerialize()
	return s
}

// authorize plays the provider's sign-in page: it records the grant for the
// PKCE challenge and nonce from the authorize URL and returns a code.
func (p *testIdP) authorize(t *testing.T, location string) (code, state string) {
	u, err := url.Parse(location)
	if err != nil || !strings.HasPrefix(location, p.srv.URL+"/authorize") {
		t.Fatalf("redirect to %q", location)
	}
	q := u.Query()
	if q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" || q.Get("nonce") == "" ||
		q.Get("response_type") != "code" || !strings.Contains(q.Get("scope"), "openid") || q.Get("redirect_uri") != "https://vision.test/auth/callback" {
		t.Fatalf("authorize request lacks PKCE, nonce or exact redirect: %s", u.RawQuery)
	}
	code = "code-" + q.Get("state")[:8]
	p.mu.Lock()
	p.code[code] = codeGrant{challenge: q.Get("code_challenge"), nonce: q.Get("nonce")}
	p.mu.Unlock()
	return code, q.Get("state")
}

func setup(t *testing.T) (*Service, *testIdP, *pgxpool.Pool) {
	t.Helper()
	p := newIdP(t)
	pool, err := pgxpool.New(context.Background(), testdb.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Exec(context.Background(), `DELETE FROM users WHERE issuer = $1`, p.srv.URL)
		pool.Close()
	})
	s, err := New(pool, Config{Issuer: p.srv.URL, ClientID: "vision", ClientSecret: "s", RedirectURL: "https://vision.test/auth/callback",
		HTTPClient: p.srv.Client()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return s, p, pool
}

func cookie(rec *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

// signIn runs the whole flow and returns the callback response.
func signIn(t *testing.T, s *Service, p *testIdP, returnTo string, tamper func(r *http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	s.Login(rec, httptest.NewRequest("GET", "/auth/login?return="+url.QueryEscape(returnTo), nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("login: %d %s", rec.Code, rec.Body)
	}
	login := cookie(rec, "__Host-vision_login")
	if login == nil || !login.HttpOnly || !login.Secure || login.SameSite != http.SameSiteLaxMode {
		t.Fatalf("login cookie = %+v", login)
	}
	code, state := p.authorize(t, rec.Header().Get("Location"))
	req := httptest.NewRequest("GET", "/auth/callback?code="+code+"&state="+state, nil)
	req.AddCookie(login)
	if tamper != nil {
		tamper(req)
	}
	rec = httptest.NewRecorder()
	s.Callback(rec, req)
	return rec
}

func TestSignInCreatesSession(t *testing.T) {
	s, p, pool := setup(t)
	rec := signIn(t, s, p, "/#/me", nil)
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/#/me" {
		t.Fatalf("callback: %d %s %s", rec.Code, rec.Header().Get("Location"), rec.Body)
	}
	sc := cookie(rec, "__Host-vision_session")
	if sc == nil || !sc.HttpOnly || !sc.Secure || sc.Path != "/" || sc.SameSite != http.SameSiteLaxMode || sc.MaxAge <= 0 {
		t.Fatalf("session cookie = %+v", sc)
	}
	req := httptest.NewRequest("GET", "/api/v1/me", nil)
	req.AddCookie(sc)
	uid, err := s.User(req)
	if err != nil || uid == "" {
		t.Fatalf("user = %q, %v", uid, err)
	}
	// Only the issuer, subject and name are kept; the token is stored hashed.
	var sub, name string
	pool.QueryRow(context.Background(), `SELECT subject, display_name FROM users WHERE id = $1`, uid).Scan(&sub, &name)
	if sub != "user-123" || name != "Test User" {
		t.Fatalf("user row: %s %s", sub, name)
	}
	var raw int
	pool.QueryRow(context.Background(), `SELECT count(*) FROM sessions WHERE token_hash = convert_to($1, 'UTF8')`, sc.Value).Scan(&raw)
	if raw != 0 {
		t.Fatal("session token stored in clear")
	}

	// Signing in again maps to the same user.
	rec2 := signIn(t, s, p, "/", nil)
	req2 := httptest.NewRequest("GET", "/", nil)
	req2.AddCookie(cookie(rec2, "__Host-vision_session"))
	if uid2, _ := s.User(req2); uid2 != uid {
		t.Fatalf("second sign-in made a new user: %s vs %s", uid2, uid)
	}

	// Logout deletes the session server-side.
	lrec := httptest.NewRecorder()
	s.Logout(lrec, req)
	if got, _ := s.User(req); got != "" {
		t.Fatal("session survived logout")
	}
}

func TestSignInRefusals(t *testing.T) {
	s, p, _ := setup(t)
	// The login cookie must match state: a code started in another browser fails.
	rec := signIn(t, s, p, "/", func(r *http.Request) {
		r.Header.Del("Cookie")
		r.AddCookie(&http.Cookie{Name: "__Host-vision_login", Value: "attacker"})
	})
	if rec.Code != http.StatusBadRequest || cookie(rec, "__Host-vision_session") != nil {
		t.Fatalf("mismatched state: %d", rec.Code)
	}
	// A provider error ends the flow.
	r := httptest.NewRequest("GET", "/auth/callback?error=access_denied&state=x", nil)
	rec = httptest.NewRecorder()
	s.Callback(rec, r)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("provider error: %d", rec.Code)
	}
	// A wrong nonce in the ID token is refused.
	p.badNonce = true
	rec = signIn(t, s, p, "/", nil)
	if rec.Code != http.StatusBadRequest || cookie(rec, "__Host-vision_session") != nil {
		t.Fatalf("bad nonce: %d", rec.Code)
	}
	p.badNonce = false

	// A state can be used once: replaying a finished callback fails.
	rec = httptest.NewRecorder()
	s.Login(rec, httptest.NewRequest("GET", "/auth/login", nil))
	login := cookie(rec, "__Host-vision_login")
	code, state := p.authorize(t, rec.Header().Get("Location"))
	cb := func() int {
		req := httptest.NewRequest("GET", "/auth/callback?code="+code+"&state="+state, nil)
		req.AddCookie(login)
		rec := httptest.NewRecorder()
		s.Callback(rec, req)
		return rec.Code
	}
	if c := cb(); c != http.StatusFound {
		t.Fatalf("first callback: %d", c)
	}
	if c := cb(); c != http.StatusBadRequest {
		t.Fatalf("replayed callback: %d", c)
	}
}

func TestExpiredSessionsAndSweep(t *testing.T) {
	s, p, pool := setup(t)
	rec := signIn(t, s, p, "/", nil)
	sc := cookie(rec, "__Host-vision_session")
	req := httptest.NewRequest("GET", "/", nil)
	req.AddCookie(sc)
	uid, _ := s.User(req)
	pool.Exec(context.Background(), `UPDATE sessions SET expires_at = NOW() - interval '1 minute' WHERE user_id = $1`, uid)
	if got, _ := s.User(req); got != "" {
		t.Fatal("expired session accepted")
	}
	if n, err := s.SweepSessions(context.Background()); err != nil || n < 1 {
		t.Fatalf("sweep: %d %v", n, err)
	}
}

func TestSafeReturn(t *testing.T) {
	for in, want := range map[string]string{
		"/#/me": "/#/me", "": "/", "https://evil.example/": "/", "//evil.example/": "/", "/\\evil.example": "/",
		"/ok?x=1": "/ok?x=1", "javascript:alert(1)": "/", "/a\r\nSet-Cookie: x": "/",
	} {
		if got := SafeReturn(in); got != want {
			t.Errorf("SafeReturn(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSameOrigin(t *testing.T) {
	mk := func(h ...string) *http.Request {
		r := httptest.NewRequest("POST", "https://vision.test/x", nil)
		for i := 0; i+1 < len(h); i += 2 {
			r.Header.Set(h[i], h[i+1])
		}
		return r
	}
	cases := []struct {
		r    *http.Request
		want bool
	}{
		{mk("Sec-Fetch-Site", "same-origin"), true},
		{mk("Sec-Fetch-Site", "cross-site"), false},
		{mk("Sec-Fetch-Site", "same-site"), false},
		{mk("Origin", "https://vision.test"), true},
		{mk("Origin", "https://evil.example"), false},
		{mk(), true}, // not a browser: cannot carry a victim's cookie
	}
	for i, c := range cases {
		if SameOrigin(c.r) != c.want {
			t.Errorf("case %d: want %v", i, c.want)
		}
	}
}

func TestDiscoveryFailureIsClean(t *testing.T) {
	pool, err := pgxpool.New(context.Background(), testdb.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	s, _ := New(pool, Config{Issuer: "http://127.0.0.1:1", ClientID: "vision", RedirectURL: "https://vision.test/auth/callback"}, nil)
	rec := httptest.NewRecorder()
	s.Login(rec, httptest.NewRequest("GET", "/auth/login", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("login with the provider down: %d", rec.Code)
	}
}
