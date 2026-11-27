// Package workspace stores each user's personal media workspace: saved rules,
// saved topics, the watch queue, collections and timestamped notes (spec
// Pillars 3 and 8; BUILD-PLAN Phase 5; ADR 0008).
//
// The store connects as the vision_app role. Every call runs in a transaction
// that names its user with set_config('vision.user_id', ..., true), and the
// row-level security policies from migration 000007 limit every query to that
// user's rows. A query that forgets a user filter therefore still cannot read
// another user's data.
package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"vision/internal/catalog"
	"vision/internal/rules"
)

// Errors.
var (
	ErrNotFound = errors.New("workspace: not found")
	ErrInvalid  = errors.New("workspace: invalid")
	ErrLimit    = errors.New("workspace: limit reached")
)

// Limits per user.
const (
	MaxTopics      = 200
	MaxCollections = 100
	MaxItems       = 1000 // per collection
	MaxNotes       = 5000
)

// Store is the workspace store.
type Store struct{ db *pgxpool.Pool }

// New returns a store. db must be connected as vision_app (not the owner, and
// not a superuser), or row-level security does not apply.
func New(db *pgxpool.Pool) *Store { return &Store{db: db} }

// CheckRole fails when the pool's role would bypass row-level security.
func (s *Store) CheckRole(ctx context.Context) error {
	var super, bypass bool
	var role string
	err := s.db.QueryRow(ctx, `SELECT rolname, rolsuper, rolbypassrls FROM pg_roles WHERE rolname = current_user`).Scan(&role, &super, &bypass)
	if err != nil {
		return err
	}
	if super || bypass {
		return fmt.Errorf("workspace: database role %q bypasses row-level security; connect as vision_app", role)
	}
	return nil
}

func (s *Store) tx(ctx context.Context, userID string, fn func(pgx.Tx) error) error {
	return s.txWith(ctx, userID, pgx.TxOptions{}, fn)
}

func (s *Store) txWith(ctx context.Context, userID string, opts pgx.TxOptions, fn func(pgx.Tx) error) error {
	if !catalog.ValidID(userID) {
		return ErrNotFound
	}
	tx, err := s.db.BeginTx(ctx, opts)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT set_config('vision.user_id', $1, true)`, userID); err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ---------- profile and saved rules ----------

// Profile is what the user sees about their own account.
type Profile struct {
	DisplayName string      `json:"displayName,omitempty"`
	Rules       rules.Rules `json:"rules"`
	CreatedAt   time.Time   `json:"createdAt"`
}

// Profile returns the user's profile.
func (s *Store) Profile(ctx context.Context, userID string) (Profile, error) {
	var p Profile
	err := s.tx(ctx, userID, func(tx pgx.Tx) error {
		return loadProfile(ctx, tx, &p)
	})
	return p, err
}

func loadProfile(ctx context.Context, tx pgx.Tx, p *Profile) error {
	var name *string
	var raw []byte
	err := tx.QueryRow(ctx, `SELECT display_name, rules, created_at FROM users`).Scan(&name, &raw, &p.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if name != nil {
		p.DisplayName = *name
	}
	return json.Unmarshal(raw, &p.Rules)
}

// SetRules saves the user's default rules, applied to every search they run.
func (s *Store) SetRules(ctx context.Context, userID string, r rules.Rules) (rules.Rules, error) {
	r, err := r.Normalize()
	if err != nil {
		return r, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	raw, _ := json.Marshal(r)
	err = s.tx(ctx, userID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE users SET rules = $1`, raw)
		if err == nil && tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return err
	})
	return r, err
}

// ---------- saved topics ----------

// Topic is a saved search with its own rules.
type Topic struct {
	ID        string      `json:"id"`
	Name      string      `json:"name"`
	Query     string      `json:"query"`
	Search    string      `json:"search"` // titles or moments
	Rules     rules.Rules `json:"rules"`
	CreatedAt time.Time   `json:"createdAt"`
	UpdatedAt time.Time   `json:"updatedAt"`
	// LastViewedAt is when the topic's timeline was last opened: the
	// catch-up checkpoint.
	LastViewedAt *time.Time `json:"lastViewedAt,omitempty"`
}

func (t *Topic) clean() error {
	t.Name, t.Query = strings.TrimSpace(t.Name), strings.TrimSpace(t.Query)
	if t.Name == "" {
		t.Name = t.Query
	}
	if t.Query == "" || len([]rune(t.Query)) > 300 || len([]rune(t.Name)) > 200 {
		return fmt.Errorf("%w: a topic needs a query of at most 300 characters and a name of at most 200", ErrInvalid)
	}
	if t.Search == "" {
		t.Search = "titles"
	}
	if t.Search != "titles" && t.Search != "moments" {
		return fmt.Errorf("%w: search must be titles or moments", ErrInvalid)
	}
	r, err := t.Rules.Normalize()
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	t.Rules = r
	return nil
}

// Topics lists saved topics, newest first.
func (s *Store) Topics(ctx context.Context, userID string) ([]Topic, error) {
	var out []Topic
	err := s.tx(ctx, userID, func(tx pgx.Tx) error {
		var err error
		out, err = loadTopics(ctx, tx)
		return err
	})
	return out, err
}

func loadTopics(ctx context.Context, tx pgx.Tx) ([]Topic, error) {
	rows, err := tx.Query(ctx, `SELECT id::text, name, query, search, rules, created_at, updated_at, last_viewed_at FROM saved_topics ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Topic{}
	for rows.Next() {
		var t Topic
		var raw []byte
		if err := rows.Scan(&t.ID, &t.Name, &t.Query, &t.Search, &raw, &t.CreatedAt, &t.UpdatedAt, &t.LastViewedAt); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &t.Rules); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// SaveTopic creates a topic, or updates it when t.ID is set.
func (s *Store) SaveTopic(ctx context.Context, userID string, t Topic) (Topic, error) {
	if err := t.clean(); err != nil {
		return t, err
	}
	raw, _ := json.Marshal(t.Rules)
	err := s.tx(ctx, userID, func(tx pgx.Tx) error {
		if t.ID == "" {
			if err := checkCount(ctx, tx, `SELECT count(*) FROM saved_topics`, MaxTopics); err != nil {
				return err
			}
			return tx.QueryRow(ctx, `INSERT INTO saved_topics (user_id, name, query, search, rules)
				VALUES (vision_current_user(), $1, $2, $3, $4) RETURNING id::text, created_at, updated_at`,
				t.Name, t.Query, t.Search, raw).Scan(&t.ID, &t.CreatedAt, &t.UpdatedAt)
		}
		if !catalog.ValidID(t.ID) {
			return ErrNotFound
		}
		err := tx.QueryRow(ctx, `UPDATE saved_topics SET name = $2, query = $3, search = $4, rules = $5, updated_at = NOW()
			WHERE id = $1 RETURNING created_at, updated_at`, t.ID, t.Name, t.Query, t.Search, raw).Scan(&t.CreatedAt, &t.UpdatedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	})
	return t, err
}

// Topic returns one topic.
func (s *Store) Topic(ctx context.Context, userID, id string) (Topic, error) {
	ts, err := s.Topics(ctx, userID)
	if err != nil {
		return Topic{}, err
	}
	for _, t := range ts {
		if t.ID == id {
			return t, nil
		}
	}
	return Topic{}, ErrNotFound
}

// TouchTopic moves a topic's catch-up checkpoint to now.
func (s *Store) TouchTopic(ctx context.Context, userID, id string) error {
	return s.execOne(ctx, userID, `UPDATE saved_topics SET last_viewed_at = NOW() WHERE id = $1`, id)
}

// DeleteTopic deletes a topic.
func (s *Store) DeleteTopic(ctx context.Context, userID, id string) error {
	return s.execOne(ctx, userID, `DELETE FROM saved_topics WHERE id = $1`, id)
}

func (s *Store) execOne(ctx context.Context, userID, sql, id string) error {
	if !catalog.ValidID(id) {
		return ErrNotFound
	}
	return s.tx(ctx, userID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, sql, id)
		if err == nil && tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return err
	})
}

func checkCount(ctx context.Context, tx pgx.Tx, sql string, max int, args ...any) error {
	var n int
	if err := tx.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
		return err
	}
	if n >= max {
		return fmt.Errorf("%w (%d)", ErrLimit, max)
	}
	return nil
}

// ---------- targets: what an item or note points at ----------

// Target says what an item or note refers to. RouteID is preferred: the
// server then takes the title, page and domain from the index rather than
// trusting the client. Otherwise WorkID and/or PageURL (a commercial
// provider's page, say) with a Title.
type Target struct {
	RouteID string `json:"routeId,omitempty"`
	WorkID  string `json:"workId,omitempty"`
	PageURL string `json:"pageUrl,omitempty"`
	Title   string `json:"title,omitempty"`
	StartMs *int   `json:"startMs,omitempty"`
}

type snapshot struct {
	workID, routeID *string
	title, pageURL  string
	domain          string
	startMs         *int
}

func (s *Store) resolveTarget(ctx context.Context, tx pgx.Tx, t Target) (snapshot, error) {
	var sn snapshot
	if t.StartMs != nil && (*t.StartMs < 0 || *t.StartMs > 100*3600*1000) {
		return sn, fmt.Errorf("%w: startMs", ErrInvalid)
	}
	sn.startMs = t.StartMs
	if t.RouteID == "" && t.PageURL != "" {
		// A page the index knows is saved as that route, so it can be
		// re-resolved through its work later.
		var id string
		err := tx.QueryRow(ctx, `SELECT id::text FROM availability_routes WHERE page_url = $1`, t.PageURL).Scan(&id)
		if err == nil {
			t.RouteID = id
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return sn, err
		}
	}
	if t.RouteID != "" {
		if !catalog.ValidID(t.RouteID) {
			return sn, fmt.Errorf("%w: routeId", ErrInvalid)
		}
		var work, route string
		err := tx.QueryRow(ctx, `SELECT r.id::text, r.work_id::text, w.title, r.page_url, r.source_domain
			FROM availability_routes r JOIN canonical_works w ON w.id = r.work_id WHERE r.id = $1`, t.RouteID).
			Scan(&route, &work, &sn.title, &sn.pageURL, &sn.domain)
		if errors.Is(err, pgx.ErrNoRows) {
			return sn, fmt.Errorf("%w: unknown route", ErrInvalid)
		}
		if err != nil {
			return sn, err
		}
		sn.workID, sn.routeID = &work, &route
		return sn, nil
	}
	if t.WorkID != "" {
		if !catalog.ValidID(t.WorkID) {
			return sn, fmt.Errorf("%w: workId", ErrInvalid)
		}
		var work string
		err := tx.QueryRow(ctx, `SELECT id::text, title FROM canonical_works WHERE id = $1`, t.WorkID).Scan(&work, &sn.title)
		if errors.Is(err, pgx.ErrNoRows) {
			return sn, fmt.Errorf("%w: unknown work", ErrInvalid)
		}
		if err != nil {
			return sn, err
		}
		sn.workID = &work
	}
	if t.PageURL != "" {
		u, err := url.Parse(t.PageURL)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || len(t.PageURL) > 2048 || u.User != nil {
			return sn, fmt.Errorf("%w: pageUrl must be an http(s) address", ErrInvalid)
		}
		sn.pageURL = u.String()
		sn.domain = strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
	}
	if sn.pageURL == "" && sn.workID != nil {
		// A note on a title: anchor it to the work's best live route, if any.
		var route string
		err := tx.QueryRow(ctx, `SELECT id::text, page_url, source_domain FROM availability_routes
			WHERE work_id = $1 AND is_alive ORDER BY playback_mode = 'INLINE_SANDBOX' DESC, relation_type = 'FULL_WORK' DESC LIMIT 1`,
			*sn.workID).Scan(&route, &sn.pageURL, &sn.domain)
		if err == nil {
			sn.routeID = &route
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return sn, err
		}
	}
	if sn.pageURL == "" && sn.workID == nil {
		return sn, fmt.Errorf("%w: give a routeId, workId or pageUrl", ErrInvalid)
	}
	if title := strings.TrimSpace(t.Title); title != "" && sn.title == "" {
		sn.title = title
	}
	if sn.title == "" {
		sn.title = sn.domain
	}
	if len([]rune(sn.title)) > 500 {
		sn.title = string([]rune(sn.title)[:500])
	}
	return sn, nil
}

// Live is the route an item or note plays from now. When the saved route has
// died or been removed, a live route of the same canonical work replaces it
// (Replaced is then true); Dead means none is left, and the saved snapshot is
// all there is.
type Live struct {
	RouteID        string `json:"routeId,omitempty"`
	PageURL        string `json:"pageUrl,omitempty"`
	Domain         string `json:"domain,omitempty"`
	EmbedURL       string `json:"embedUrl,omitempty"`
	PlaybackMode   string `json:"playbackMode,omitempty"`
	SeekCapability string `json:"seekCapability,omitempty"`
	Replaced       bool   `json:"replaced"`
	Dead           bool   `json:"dead"`
	// Blocked means the saved route is alive but on a site the user blocked,
	// and no other route is allowed.
	Blocked bool `json:"blocked"`
}

// liveJoin re-resolves a row (alias x, with route_id and work_id) to a live
// route: the saved route while alive, else the best live route of the same
// work, never on a domain the user has blocked. Embed URLs are exposed only
// for verified inline routes (ADR 0006).
func liveJoin(x string, blocked []string, a *rules.Args) string {
	return `LEFT JOIN LATERAL (
		SELECT r.id::text AS id, r.page_url, r.source_domain,
		       CASE WHEN r.playback_mode = 'INLINE_SANDBOX' THEN r.embed_url END AS embed_url,
		       r.playback_mode, r.seek_capability
		FROM availability_routes r
		WHERE r.is_alive AND (r.id = ` + x + `.route_id OR r.work_id = ` + x + `.work_id)
		  AND ` + rules.RouteFilter(rules.Rules{BlockDomains: blocked}, a, "r") + `
		ORDER BY (r.id = ` + x + `.route_id) DESC NULLS LAST, (r.playback_mode = 'INLINE_SANDBOX') DESC,
		         r.relation_type = 'FULL_WORK' DESC, r.last_verified_at DESC
		LIMIT 1) lr ON TRUE`
}

// savedAlive is a select expression: whether row x's saved route still lives.
func savedAlive(x string) string {
	return `EXISTS (SELECT 1 FROM availability_routes sr WHERE sr.id = ` + x + `.route_id AND sr.is_alive)`
}

func scanLive(routeID *string, savedAlive bool, id, page, domain, embed, mode, seek *string) Live {
	if id == nil {
		if savedAlive {
			return Live{Blocked: true}
		}
		return Live{Dead: true}
	}
	l := Live{RouteID: *id, PageURL: deref(page), Domain: deref(domain), EmbedURL: deref(embed),
		PlaybackMode: deref(mode), SeekCapability: deref(seek)}
	l.Replaced = routeID == nil || *routeID != *id
	return l
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// DB exposes the store's pool (vision_app), for tests.
func (s *Store) DB() *pgxpool.Pool { return s.db }
