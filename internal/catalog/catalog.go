// Package catalog stores canonical works and their commercial availability,
// and imports both from TMDB.
package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"vision/internal/rules"
	"vision/internal/tmdb"
)

// ErrNotFound is returned for unknown work ids.
var ErrNotFound = errors.New("catalog: work not found")

var (
	uuidRE   = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	regionRE = regexp.MustCompile(`^[A-Z]{2}$`)
)

// ValidID reports whether s looks like a work id (UUID).
func ValidID(s string) bool { return uuidRE.MatchString(s) }

// ValidRegion reports whether s is an upper-case ISO 3166-1 alpha-2 code.
func ValidRegion(s string) bool { return regionRE.MatchString(s) }

// Work is a canonical work as shown to users.
type Work struct {
	ID           string         `json:"id"`
	Type         string         `json:"type"` // MOVIE, SERIES, EPISODE, WEB_VIDEO
	Title        string         `json:"title"`
	Year         int            `json:"year,omitempty"`
	RuntimeSec   int            `json:"runtimeSec,omitempty"`
	Overview     string         `json:"overview,omitempty"`
	PosterPath   string         `json:"posterPath,omitempty"`   // TMDB image path, e.g. "/abc.jpg"
	ThumbnailURL string         `json:"thumbnailUrl,omitempty"` // full URL, for open-web videos
	Popularity   float64        `json:"-"`
	ExternalIDs  map[string]any `json:"externalIds"`
}

// TMDBRef returns the TMDB namespace and id for a work, if it has one.
func (w Work) TMDBRef() (tmdb.Kind, int, bool) {
	var id int
	switch v := w.ExternalIDs["tmdb"].(type) {
	case float64:
		id = int(v)
	case json.Number:
		n, _ := v.Int64()
		id = int(n)
	case string:
		id, _ = strconv.Atoi(v)
	}
	if id <= 0 {
		return "", 0, false
	}
	switch w.Type {
	case "MOVIE":
		return tmdb.Movie, id, true
	case "SERIES":
		return tmdb.TV, id, true
	}
	return "", 0, false
}

// Offer is one commercial way to watch a work in a region.
type Offer struct {
	ProviderID      int    `json:"providerId"`
	ProviderName    string `json:"providerName"`
	LogoPath        string `json:"logoPath,omitempty"`
	AccessType      string `json:"accessType"`
	DisplayPriority int    `json:"-"`
}

// Commercial is the cached commercial availability of a work in one region.
type Commercial struct {
	Offers    []Offer
	Link      string // TMDB watch page for the region (JustWatch-attributed)
	FetchedAt time.Time
}

// OpenRoute is an open-web availability route from the crawler's index.
type OpenRoute struct {
	ID           string   `json:"id"`
	Domain       string   `json:"domain"`
	PageURL      string   `json:"pageUrl"`
	EmbedURL     string   `json:"embedUrl,omitempty"`
	RelationType string   `json:"relationType"`
	AccessType   string   `json:"accessType"`
	PlaybackMode string   `json:"playbackMode"`
	Seek         string   `json:"seekCapability"`
	AudioLangs   []string `json:"audioLangs,omitempty"`
	SubLangs     []string `json:"subtitleLangs,omitempty"`
}

// Repo reads and writes the catalog tables.
type Repo struct{ db *pgxpool.Pool }

// NewRepo wraps a pool.
func NewRepo(db *pgxpool.Pool) *Repo { return &Repo{db: db} }

const workColumns = `id::text, work_type, title, COALESCE(release_year, 0), COALESCE(runtime_sec, 0),
	COALESCE(metadata->>'overview', ''), COALESCE(metadata->>'poster_path', ''),
	COALESCE(metadata->>'thumbnail_url', ''), popularity, external_ids`

func scanWork(row pgx.Row) (Work, error) {
	var w Work
	var ext []byte
	err := row.Scan(&w.ID, &w.Type, &w.Title, &w.Year, &w.RuntimeSec, &w.Overview, &w.PosterPath, &w.ThumbnailURL, &w.Popularity, &ext)
	if err != nil {
		return Work{}, err
	}
	dec := json.NewDecoder(strings.NewReader(string(ext)))
	dec.UseNumber()
	if err := dec.Decode(&w.ExternalIDs); err != nil {
		return Work{}, fmt.Errorf("catalog: external_ids: %w", err)
	}
	return w, nil
}

// Get returns one work.
func (r *Repo) Get(ctx context.Context, id string) (Work, error) {
	if !ValidID(id) {
		return Work{}, ErrNotFound
	}
	w, err := scanWork(r.db.QueryRow(ctx, `SELECT `+workColumns+` FROM canonical_works WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		// A work merged into another (ADR 0009) answers as the survivor; the
		// returned ID differs from the one asked for.
		w, err = scanWork(r.db.QueryRow(ctx, `SELECT `+workColumns+` FROM canonical_works
			WHERE id = (SELECT new_id FROM work_aliases WHERE old_id = $1)`, id))
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return Work{}, ErrNotFound
	}
	if err != nil {
		return Work{}, fmt.Errorf("catalog: get %s: %w", id, err)
	}
	return w, nil
}

// Search finds works by title: substring matches first, then fuzzy trigram
// matches, ranked by similarity and popularity.
func (r *Repo) Search(ctx context.Context, q string, limit int) ([]Work, error) {
	return r.SearchRules(ctx, q, limit, rules.Rules{})
}

// SearchRules is Search with the intent engine's rules applied in SQL, before
// ranking (internal/rules).
func (r *Repo) SearchRules(ctx context.Context, q string, limit int, rs rules.Rules) ([]Work, error) {
	q = strings.TrimSpace(q)
	if q == "" {
		return nil, nil
	}
	if len(q) > 200 {
		q = q[:200]
	}
	if limit <= 0 || limit > 50 {
		limit = 20
	}
	lq := strings.ToLower(q)
	like := "%" + escapeLike(lq) + "%"
	a := rules.NewArgs(like, lq, limit)
	rows, err := r.db.Query(ctx, `
		SELECT `+workColumns+`
		FROM canonical_works w
		WHERE (lower(title) LIKE $1 OR lower(title) % $2)
		  AND `+rules.WorkFilter(rs, a, "w", "")+`
		ORDER BY (lower(title) = $2) DESC,
		         (lower(title) LIKE $1) DESC,
		         similarity(lower(title), $2) DESC,
		         popularity DESC
		LIMIT $3`, a.Values...)
	if err != nil {
		return nil, fmt.Errorf("catalog: search: %w", err)
	}
	defer rows.Close()
	var out []Work
	for rows.Next() {
		w, err := scanWork(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

func workType(k tmdb.Kind) string {
	if k == tmdb.TV {
		return "SERIES"
	}
	return "MOVIE"
}

// UpsertTMDB stores a TMDB title as a canonical work (matched on TMDB id and
// type, per BUILD-PLAN A9: merge only on verified ids) and saves its
// provider data. It returns the work id.
func (r *Repo) UpsertTMDB(ctx context.Context, d tmdb.Details, fetchedAt time.Time) (string, error) {
	ext := map[string]any{"tmdb": d.ID}
	if d.IMDbID != "" {
		ext["imdb"] = d.IMDbID
	}
	if d.WikidataID != "" {
		ext["wikidata"] = d.WikidataID
	}
	meta := map[string]any{
		"overview":          d.Overview,
		"poster_path":       d.PosterPath,
		"original_title":    d.OriginalTitle,
		"original_language": d.OriginalLanguage,
		"release_date":      d.ReleaseDate,
	}
	extJSON, _ := json.Marshal(ext)
	metaJSON, _ := json.Marshal(meta)

	var year, runtime *int
	if y := d.Year(); y > 0 {
		year = &y
	}
	if d.RuntimeMinutes > 0 {
		s := d.RuntimeMinutes * 60
		runtime = &s
	}

	tx, err := r.db.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)

	var id string
	err = tx.QueryRow(ctx, `
		INSERT INTO canonical_works (work_type, title, release_year, runtime_sec, external_ids, metadata, popularity)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (work_type, (external_ids->>'tmdb')) WHERE external_ids ? 'tmdb'
		DO UPDATE SET title = EXCLUDED.title,
		              release_year = EXCLUDED.release_year,
		              runtime_sec = EXCLUDED.runtime_sec,
		              external_ids = canonical_works.external_ids || EXCLUDED.external_ids,
		              metadata = canonical_works.metadata || EXCLUDED.metadata,
		              popularity = EXCLUDED.popularity
		RETURNING id::text`,
		workType(d.Kind), d.Title, year, runtime, extJSON, metaJSON, d.Popularity).Scan(&id)
	if err != nil {
		return "", fmt.Errorf("catalog: upsert %s %d: %w", d.Kind, d.ID, err)
	}
	if err := saveProviders(ctx, tx, id, d.Providers, fetchedAt); err != nil {
		return "", err
	}
	return id, tx.Commit(ctx)
}

// SaveProviders replaces a work's commercial availability for all regions.
func (r *Repo) SaveProviders(ctx context.Context, workID string, p tmdb.Providers, fetchedAt time.Time) error {
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := saveProviders(ctx, tx, workID, p, fetchedAt); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func saveProviders(ctx context.Context, tx pgx.Tx, workID string, p tmdb.Providers, fetchedAt time.Time) error {
	links := map[string]string{}
	batch := &pgx.Batch{}
	batch.Queue(`DELETE FROM commercial_availability WHERE work_id = $1`, workID)
	seen := map[int]bool{}
	for region, rp := range p {
		if !ValidRegion(region) {
			continue
		}
		if rp.Link != "" {
			links[region] = rp.Link
		}
		for _, o := range rp.Offers {
			if !seen[o.ProviderID] {
				seen[o.ProviderID] = true
				batch.Queue(`
					INSERT INTO commercial_providers (provider_id, name, logo_path, updated_at)
					VALUES ($1, $2, NULLIF($3, ''), NOW())
					ON CONFLICT (provider_id) DO UPDATE
					SET name = EXCLUDED.name, logo_path = COALESCE(EXCLUDED.logo_path, commercial_providers.logo_path),
					    updated_at = NOW()`, o.ProviderID, o.ProviderName, o.LogoPath)
			}
			batch.Queue(`
				INSERT INTO commercial_availability (work_id, region, provider_id, access_type, display_priority)
				VALUES ($1, $2, $3, $4, $5)
				ON CONFLICT DO NOTHING`, workID, region, o.ProviderID, o.AccessType, o.DisplayPriority)
		}
	}
	linksJSON, _ := json.Marshal(links)
	batch.Queue(`
		INSERT INTO commercial_fetches (work_id, fetched_at, region_links) VALUES ($1, $2, $3)
		ON CONFLICT (work_id) DO UPDATE SET fetched_at = EXCLUDED.fetched_at, region_links = EXCLUDED.region_links`,
		workID, fetchedAt, linksJSON)
	if err := tx.SendBatch(ctx, batch).Close(); err != nil {
		return fmt.Errorf("catalog: save providers %s: %w", workID, err)
	}
	return nil
}

// LoadCommercial returns cached availability for one region. ok is false when
// the work's providers have never been fetched.
func (r *Repo) LoadCommercial(ctx context.Context, workID, region string) (Commercial, bool, error) {
	var c Commercial
	err := r.db.QueryRow(ctx, `
		SELECT fetched_at, COALESCE(region_links->>$2, '') FROM commercial_fetches WHERE work_id = $1`,
		workID, region).Scan(&c.FetchedAt, &c.Link)
	if errors.Is(err, pgx.ErrNoRows) {
		return Commercial{}, false, nil
	}
	if err != nil {
		return Commercial{}, false, fmt.Errorf("catalog: load commercial: %w", err)
	}
	rows, err := r.db.Query(ctx, `
		SELECT a.provider_id, p.name, COALESCE(p.logo_path, ''), a.access_type, a.display_priority
		FROM commercial_availability a JOIN commercial_providers p USING (provider_id)
		WHERE a.work_id = $1 AND a.region = $2
		ORDER BY a.display_priority, p.name`, workID, region)
	if err != nil {
		return Commercial{}, false, fmt.Errorf("catalog: load offers: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var o Offer
		if err := rows.Scan(&o.ProviderID, &o.ProviderName, &o.LogoPath, &o.AccessType, &o.DisplayPriority); err != nil {
			return Commercial{}, false, err
		}
		c.Offers = append(c.Offers, o)
	}
	return c, true, rows.Err()
}

// OpenWebRoutes returns live open-web routes for a work that are available in
// region (or globally). The table fills up from Phase 2's crawler onward.
func (r *Repo) OpenWebRoutes(ctx context.Context, workID, region string) ([]OpenRoute, error) {
	rows, err := r.db.Query(ctx, `
		SELECT id::text, source_domain, page_url, COALESCE(embed_url, ''), relation_type, access_type, playback_mode, seek_capability,
		       audio_langs, subtitle_langs
		FROM availability_routes
		WHERE work_id = $1 AND is_alive AND (regions @> ARRAY[$2]::text[] OR regions @> ARRAY['GLOBAL'])
		ORDER BY (relation_type = 'FULL_WORK') DESC, (playback_mode = 'INLINE_SANDBOX') DESC, last_verified_at DESC
		LIMIT 100`, workID, region)
	if err != nil {
		return nil, fmt.Errorf("catalog: open routes: %w", err)
	}
	defer rows.Close()
	var out []OpenRoute
	for rows.Next() {
		var o OpenRoute
		if err := rows.Scan(&o.ID, &o.Domain, &o.PageURL, &o.EmbedURL, &o.RelationType, &o.AccessType, &o.PlaybackMode, &o.Seek, &o.AudioLangs, &o.SubLangs); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}
