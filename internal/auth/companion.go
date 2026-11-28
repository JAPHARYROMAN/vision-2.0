package auth

// Browser companion tokens (BUILD-PLAN Phase 7; ADR 0010).
//
// A signed-in user connects the extension from a VISION page; the server
// issues a random bearer token, shown once and stored only as its SHA-256.
// Requests that carry "Authorization: Bearer" are authenticated by that token
// alone: the session cookie is ignored, so a forged cross-site request cannot
// borrow a cookie, and handlers may skip the same-origin check for them.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
)

const (
	companionPrefix = "vct_"
	companionTTL    = 180 * 24 * time.Hour
	// MaxCompanions caps connected extensions per user.
	MaxCompanions = 10
)

// ErrCompanionLimit means the user already has MaxCompanions connections.
var ErrCompanionLimit = errors.New("auth: too many connected companions; disconnect one first")

// ErrNotFound means no such companion connection exists for the user.
var ErrNotFound = errors.New("auth: not found")

// Companion is one connected browser extension.
type Companion struct {
	ID         string    `json:"id"`
	Label      string    `json:"label"`
	CreatedAt  time.Time `json:"createdAt"`
	LastUsedAt time.Time `json:"lastUsedAt"`
	ExpiresAt  time.Time `json:"expiresAt"`
	Current    bool      `json:"current,omitempty"` // the token making this request
}

// HasBearer reports whether a request authenticates with a bearer token.
func HasBearer(r *http.Request) bool {
	_, ok := bearer(r)
	return ok
}

func bearer(r *http.Request) (string, bool) {
	h := r.Header.Get("Authorization")
	if len(h) < 7 || !strings.EqualFold(h[:7], "bearer ") {
		return "", false
	}
	return strings.TrimSpace(h[7:]), true
}

func cleanLabel(l string) string {
	l = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.TrimSpace(l))
	if l == "" {
		l = "Browser companion"
	}
	if r := []rune(l); len(r) > 80 {
		l = string(r[:80])
	}
	return l
}

// CreateCompanion connects a new extension and returns its token, which is
// not stored and cannot be shown again.
func (s *Service) CreateCompanion(ctx context.Context, userID, label string) (Companion, string, error) {
	var c Companion
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return c, "", err
	}
	defer tx.Rollback(ctx)
	// Lock the user row so concurrent connects cannot pass the cap together.
	if _, err := tx.Exec(ctx, `SELECT 1 FROM users WHERE id = $1 FOR UPDATE`, userID); err != nil {
		return c, "", err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM companion_tokens WHERE user_id = $1 AND expires_at <= $2`, userID, s.now()); err != nil {
		return c, "", err
	}
	var n int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM companion_tokens WHERE user_id = $1`, userID).Scan(&n); err != nil {
		return c, "", err
	}
	if n >= MaxCompanions {
		return c, "", ErrCompanionLimit
	}
	token := companionPrefix + randomToken()
	now := s.now()
	err = tx.QueryRow(ctx, `INSERT INTO companion_tokens (token_hash, user_id, label, created_at, last_used_at, expires_at)
		VALUES ($1, $2, $3, $4, $4, $5) RETURNING id::text, label, created_at, last_used_at, expires_at`,
		hashToken(token), userID, cleanLabel(label), now, now.Add(companionTTL)).
		Scan(&c.ID, &c.Label, &c.CreatedAt, &c.LastUsedAt, &c.ExpiresAt)
	if err != nil {
		return c, "", fmt.Errorf("auth: create companion: %w", err)
	}
	return c, token, tx.Commit(ctx)
}

// Companions lists a user's connected extensions, newest first. The one
// whose token made the request, if any, is marked Current.
func (s *Service) Companions(ctx context.Context, r *http.Request, userID string) ([]Companion, error) {
	var current []byte
	if t, ok := bearer(r); ok {
		current = hashToken(t)
	}
	rows, err := s.db.Query(ctx, `SELECT id::text, label, created_at, last_used_at, expires_at, token_hash = $3
		FROM companion_tokens WHERE user_id = $1 AND expires_at > $2 ORDER BY created_at DESC`, userID, s.now(), current)
	if err != nil {
		return nil, err
	}
	out := []Companion{}
	for rows.Next() {
		var c Companion
		var cur *bool
		if err := rows.Scan(&c.ID, &c.Label, &c.CreatedAt, &c.LastUsedAt, &c.ExpiresAt, &cur); err != nil {
			rows.Close()
			return nil, err
		}
		c.Current = cur != nil && *cur
		out = append(out, c)
	}
	rows.Close()
	return out, rows.Err()
}

// RevokeCompanion disconnects one of the user's extensions. The id
// "current" names the token making the request.
func (s *Service) RevokeCompanion(ctx context.Context, r *http.Request, userID, id string) error {
	var err error
	var n int64
	if id == "current" {
		t, ok := bearer(r)
		if !ok {
			return ErrNotFound
		}
		tag, e := s.db.Exec(ctx, `DELETE FROM companion_tokens WHERE user_id = $1 AND token_hash = $2`, userID, hashToken(t))
		n, err = tag.RowsAffected(), e
	} else {
		tag, e := s.db.Exec(ctx, `DELETE FROM companion_tokens WHERE user_id = $1 AND id::text = $2`, userID, id)
		n, err = tag.RowsAffected(), e
	}
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// companionUser looks up a bearer token. Unknown, malformed and expired
// tokens are simply "signed out".
func (s *Service) companionUser(r *http.Request, token string) (string, error) {
	if !strings.HasPrefix(token, companionPrefix) || len(token) > 100 {
		return "", nil
	}
	var userID string
	var lastUsed time.Time
	err := s.db.QueryRow(r.Context(), `SELECT user_id::text, last_used_at FROM companion_tokens
		WHERE token_hash = $1 AND expires_at > $2`, hashToken(token), s.now()).Scan(&userID, &lastUsed)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if s.now().Sub(lastUsed) > touchEvery {
		s.db.Exec(r.Context(), `UPDATE companion_tokens SET last_used_at = $2 WHERE token_hash = $1`, hashToken(token), s.now())
	}
	return userID, nil
}

// SweepCompanions deletes expired companion tokens.
func (s *Service) SweepCompanions(ctx context.Context) (int64, error) {
	tag, err := s.db.Exec(ctx, `DELETE FROM companion_tokens WHERE expires_at <= $1`, s.now())
	return tag.RowsAffected(), err
}
