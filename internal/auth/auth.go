// Package auth signs users in with OpenID Connect and keeps server-side
// sessions (BUILD-PLAN Phase 5; ADR 0008).
//
// VISION is a confidential OIDC client using the authorization code flow with
// PKCE (S256), state and nonce, and an exact redirect URI, following RFC 9700.
// Tokens never reach the browser: the server exchanges the code, verifies the
// ID token, keeps only the issuer and subject, and gives the browser an
// opaque, HttpOnly session cookie. Only the SHA-256 of that cookie is stored.
//
// Search, resolve and moment search stay login-free; an account only adds the
// personal workspace.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/oauth2"
)

// Config configures sign-in.
type Config struct {
	Issuer       string // OIDC issuer URL; discovery is at Issuer + "/.well-known/openid-configuration"
	ClientID     string
	ClientSecret string
	RedirectURL  string // exact, registered callback, e.g. https://vision.example/auth/callback
	SessionTTL   time.Duration
	// InsecureCookies drops the Secure attribute and the __Host- prefix, for
	// plain-HTTP development on hosts browsers do not treat as secure.
	InsecureCookies bool
	// HTTPClient reaches the identity provider (discovery, keys, token
	// exchange). The provider is operator-configured, not crawled.
	HTTPClient *http.Client
	// Admins may review candidate merges (ADR 0009). Each entry is the
	// signed-in user's OIDC subject; an entry "issuer|subject" also pins the
	// issuer.
	Admins []string
}

// Service handles sign-in, sign-out and session lookup.
type Service struct {
	db  *pgxpool.Pool // owner role: identity tables only, never user content
	cfg Config
	log *slog.Logger
	now func() time.Time

	mu       sync.Mutex
	provider *oidc.Provider
}

const (
	loginTTL     = 10 * time.Minute
	touchEvery   = 10 * time.Minute
	defaultTTL   = 30 * 24 * time.Hour
	maxReturnLen = 512
)

// New returns a sign-in service. Provider discovery is lazy, so the server
// starts even while the identity provider is down; sign-in then fails cleanly.
func New(db *pgxpool.Pool, cfg Config, log *slog.Logger) (*Service, error) {
	if cfg.Issuer == "" || cfg.ClientID == "" || cfg.RedirectURL == "" {
		return nil, errors.New("auth: issuer, client ID and redirect URL are required")
	}
	if _, err := url.Parse(cfg.RedirectURL); err != nil {
		return nil, fmt.Errorf("auth: redirect URL: %w", err)
	}
	if cfg.SessionTTL <= 0 {
		cfg.SessionTTL = defaultTTL
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 10 * time.Second}
	}
	if log == nil {
		log = slog.Default()
	}
	return &Service{db: db, cfg: cfg, log: log, now: time.Now}, nil
}

func (s *Service) sessionCookie() string {
	if s.cfg.InsecureCookies {
		return "vision_session"
	}
	return "__Host-vision_session"
}

func (s *Service) loginCookie() string {
	if s.cfg.InsecureCookies {
		return "vision_login"
	}
	return "__Host-vision_login"
}

func (s *Service) ctx(ctx context.Context) context.Context {
	return oidc.ClientContext(ctx, s.cfg.HTTPClient)
}

func (s *Service) oidcProvider(ctx context.Context) (*oidc.Provider, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.provider != nil {
		return s.provider, nil
	}
	p, err := oidc.NewProvider(s.ctx(ctx), s.cfg.Issuer)
	if err != nil {
		return nil, fmt.Errorf("auth: discovery: %w", err)
	}
	s.provider = p
	return p, nil
}

func (s *Service) oauth(p *oidc.Provider) *oauth2.Config {
	return &oauth2.Config{
		ClientID:     s.cfg.ClientID,
		ClientSecret: s.cfg.ClientSecret,
		RedirectURL:  s.cfg.RedirectURL,
		Endpoint:     p.Endpoint(),
		Scopes:       []string{oidc.ScopeOpenID, "profile"},
	}
}

func randomToken() string {
	b := make([]byte, 32)
	rand.Read(b) // never fails (crypto/rand panics on failure)
	return base64.RawURLEncoding.EncodeToString(b)
}

func hashToken(t string) []byte {
	h := sha256.Sum256([]byte(t))
	return h[:]
}

// SafeReturn keeps only same-site relative paths, so the login flow cannot be
// used as an open redirect.
func SafeReturn(p string) string {
	if p == "" || len(p) > maxReturnLen || !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") ||
		strings.ContainsAny(p, "\\\r\n") {
		return "/"
	}
	return p
}

// Login starts sign-in: GET /auth/login?return=/path.
func (s *Service) Login(w http.ResponseWriter, r *http.Request) {
	p, err := s.oidcProvider(r.Context())
	if err != nil {
		s.log.Error("sign-in unavailable", "err", err)
		http.Error(w, "Sign-in is unavailable right now. Search and playback still work.", http.StatusServiceUnavailable)
		return
	}
	state, nonce, verifier := randomToken(), randomToken(), oauth2.GenerateVerifier()
	ctx := r.Context()
	// Expired attempts are cleared here, so no sweeper is needed.
	if _, err := s.db.Exec(ctx, `DELETE FROM auth_requests WHERE created_at < $1`, s.now().Add(-loginTTL)); err != nil {
		s.log.Warn("auth request sweep failed", "err", err)
	}
	if _, err := s.db.Exec(ctx, `INSERT INTO auth_requests (state, code_verifier, nonce, return_to) VALUES ($1, $2, $3, $4)`,
		state, verifier, nonce, SafeReturn(r.URL.Query().Get("return"))); err != nil {
		s.log.Error("auth request insert failed", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	// Binding state to this browser stops an attacker from completing a
	// sign-in they started in someone else's browser (login CSRF).
	s.setCookie(w, s.loginCookie(), state, int(loginTTL.Seconds()), "/")
	http.Redirect(w, r, s.oauth(p).AuthCodeURL(state, oauth2.S256ChallengeOption(verifier), oidc.Nonce(nonce)), http.StatusFound)
}

// Callback finishes sign-in: GET /auth/callback?code=...&state=...
func (s *Service) Callback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	fail := func(status int, msg string, err error) {
		if err != nil {
			s.log.Warn("sign-in failed", "reason", msg, "err", err)
		}
		s.clearCookie(w, s.loginCookie())
		http.Error(w, msg, status)
	}
	if e := q.Get("error"); e != "" {
		fail(http.StatusBadRequest, "Sign-in was cancelled or refused.", nil)
		return
	}
	state := q.Get("state")
	c, err := r.Cookie(s.loginCookie())
	if state == "" || err != nil || c.Value != state {
		fail(http.StatusBadRequest, "Sign-in expired or was started in another browser. Please try again.", nil)
		return
	}
	ctx := r.Context()
	var verifier, nonce, returnTo string
	err = s.db.QueryRow(ctx, `DELETE FROM auth_requests WHERE state = $1 AND created_at >= $2
		RETURNING code_verifier, nonce, return_to`, state, s.now().Add(-loginTTL)).Scan(&verifier, &nonce, &returnTo)
	if errors.Is(err, pgx.ErrNoRows) {
		fail(http.StatusBadRequest, "Sign-in expired. Please try again.", nil)
		return
	}
	if err != nil {
		fail(http.StatusInternalServerError, "internal error", err)
		return
	}
	p, err := s.oidcProvider(ctx)
	if err != nil {
		fail(http.StatusServiceUnavailable, "Sign-in is unavailable right now.", err)
		return
	}
	tok, err := s.oauth(p).Exchange(s.ctx(ctx), q.Get("code"), oauth2.VerifierOption(verifier))
	if err != nil {
		fail(http.StatusBadRequest, "Sign-in failed.", err)
		return
	}
	raw, _ := tok.Extra("id_token").(string)
	if raw == "" {
		fail(http.StatusBadRequest, "Sign-in failed.", errors.New("no id_token in token response"))
		return
	}
	idt, err := p.Verifier(&oidc.Config{ClientID: s.cfg.ClientID, Now: s.now}).Verify(s.ctx(ctx), raw)
	if err != nil {
		fail(http.StatusBadRequest, "Sign-in failed.", err)
		return
	}
	if idt.Nonce != nonce {
		fail(http.StatusBadRequest, "Sign-in failed.", errors.New("nonce mismatch"))
		return
	}
	var claims struct {
		Name              string `json:"name"`
		PreferredUsername string `json:"preferred_username"`
	}
	_ = idt.Claims(&claims)
	name := claims.Name
	if name == "" {
		name = claims.PreferredUsername
	}
	if len([]rune(name)) > 100 {
		name = string([]rune(name)[:100])
	}
	userID, err := s.upsertUser(ctx, idt.Issuer, idt.Subject, name)
	if err != nil {
		fail(http.StatusInternalServerError, "internal error", err)
		return
	}
	token := randomToken()
	if _, err := s.db.Exec(ctx, `INSERT INTO sessions (token_hash, user_id, expires_at) VALUES ($1, $2, $3)`,
		hashToken(token), userID, s.now().Add(s.cfg.SessionTTL)); err != nil {
		fail(http.StatusInternalServerError, "internal error", err)
		return
	}
	s.clearCookie(w, s.loginCookie())
	s.setCookie(w, s.sessionCookie(), token, int(s.cfg.SessionTTL.Seconds()), "/")
	http.Redirect(w, r, SafeReturn(returnTo), http.StatusFound)
}

func (s *Service) upsertUser(ctx context.Context, issuer, subject, name string) (string, error) {
	var id string
	err := s.db.QueryRow(ctx, `
		INSERT INTO users (issuer, subject, display_name) VALUES ($1, $2, NULLIF($3, ''))
		ON CONFLICT (issuer, subject) DO UPDATE
		   SET last_login_at = NOW(), display_name = COALESCE(NULLIF($3, ''), users.display_name)
		RETURNING id::text`, issuer, subject, name).Scan(&id)
	return id, err
}

// Logout ends the session: POST /auth/logout. Callers must check the request
// is same-origin (see SameOrigin).
func (s *Service) Logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(s.sessionCookie()); err == nil {
		if _, err := s.db.Exec(r.Context(), `DELETE FROM sessions WHERE token_hash = $1`, hashToken(c.Value)); err != nil {
			s.log.Error("logout failed", "err", err)
		}
	}
	s.clearCookie(w, s.sessionCookie())
	w.WriteHeader(http.StatusNoContent)
}

// User returns the signed-in user's ID for a request, or "" when signed out.
// A request with a bearer token is authenticated by that token only; its
// cookies are ignored (see companion.go).
func (s *Service) User(r *http.Request) (string, error) {
	if t, ok := bearer(r); ok {
		return s.companionUser(r, t)
	}
	c, err := r.Cookie(s.sessionCookie())
	if err != nil || c.Value == "" || len(c.Value) > 100 {
		return "", nil
	}
	var userID string
	var lastSeen time.Time
	err = s.db.QueryRow(r.Context(), `SELECT user_id::text, last_seen_at FROM sessions
		WHERE token_hash = $1 AND expires_at > $2`, hashToken(c.Value), s.now()).Scan(&userID, &lastSeen)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if s.now().Sub(lastSeen) > touchEvery {
		s.db.Exec(r.Context(), `UPDATE sessions SET last_seen_at = $2 WHERE token_hash = $1`, hashToken(c.Value), s.now())
	}
	return userID, nil
}

// IsAdmin reports whether a signed-in user may review the canonical graph.
func (s *Service) IsAdmin(ctx context.Context, userID string) bool {
	if userID == "" || len(s.cfg.Admins) == 0 {
		return false
	}
	var issuer, subject string
	if err := s.db.QueryRow(ctx, `SELECT issuer, subject FROM users WHERE id = $1`, userID).Scan(&issuer, &subject); err != nil {
		return false
	}
	for _, a := range s.cfg.Admins {
		a = strings.TrimSpace(a)
		if a != "" && (a == subject || a == issuer+"|"+subject) {
			return true
		}
	}
	return false
}

// SweepSessions deletes expired sessions.
func (s *Service) SweepSessions(ctx context.Context) (int64, error) {
	tag, err := s.db.Exec(ctx, `DELETE FROM sessions WHERE expires_at <= $1`, s.now())
	if err != nil {
		return 0, err
	}
	n, err := s.SweepCompanions(ctx)
	return tag.RowsAffected() + n, err
}

// ClearSession removes the session cookie (after account deletion).
func (s *Service) ClearSession(w http.ResponseWriter) { s.clearCookie(w, s.sessionCookie()) }

func (s *Service) setCookie(w http.ResponseWriter, name, value string, maxAge int, path string) {
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: value, Path: path, MaxAge: maxAge,
		HttpOnly: true, Secure: !s.cfg.InsecureCookies, SameSite: http.SameSiteLaxMode,
	})
}

func (s *Service) clearCookie(w http.ResponseWriter, name string) {
	s.setCookie(w, name, "", -1, "/")
}

// SameOrigin reports whether a state-changing request comes from VISION's own
// pages. Browsers send Sec-Fetch-Site; older ones send Origin. Requests with
// neither are not from a browser, so they cannot carry a victim's cookie.
// This is defence in depth on top of SameSite=Lax cookies and JSON-only bodies.
func SameOrigin(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "same-origin":
		return true
	case "":
	default:
		return false
	}
	o := r.Header.Get("Origin")
	if o == "" {
		return true
	}
	u, err := url.Parse(o)
	return err == nil && u.Host == r.Host
}
