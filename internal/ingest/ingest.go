// Package ingest turns discovered videos into availability routes.
//
// Linking follows BUILD-PLAN A9: a page is attached to an existing canonical
// work only on verified identifiers (IMDb, Wikidata, TMDB) AND clear evidence
// of what it is: an explicit trailer, or a running time within 10% of the
// work's. Everything else becomes its own WEB_VIDEO work, with any claimed
// identifiers kept in metadata for Phase 6 candidate matching.
package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"vision/internal/extract"
)

// Discovery sources not covered by the extract package.
const (
	ViaVideoSitemap = "VIDEO_SITEMAP"
	ViaPeerTube     = "PEERTUBE_API"
	ViaArchive      = "IA_API"
)

// Access types for open-web routes.
const (
	AccessFree          = "FREE_OPEN"
	AccessPublicDomain  = "PUBLIC_DOMAIN"
	AccessCreatorDirect = "CREATOR_DIRECT"
)

// Candidate is a video found on the open web.
type Candidate struct {
	PageURL      string // canonical watch page; the route's identity
	EmbedURL     string
	Title        string
	Description  string
	DurationSec  int
	UploadDate   string // ISO date or date-time
	ThumbnailURL string
	Language     string
	// Creator identifies who published the video, for creator blocks
	// (internal/rules): a federated handle "channel@host" on PeerTube, the
	// creator field on the Internet Archive. Stored lower-cased.
	Creator        string
	CreatorName    string            // display name
	ExternalIDs    map[string]string // imdb, wikidata, tmdb_movie, tmdb_tv
	AccessType     string            // default FREE_OPEN
	Trailer        bool
	Via            string
	Regions        []string // ISO codes the video is limited to; empty = GLOBAL
	FamilyFriendly *bool
	Captions       []extract.Caption
}

// FromPage builds a candidate from an extracted page, or returns false when
// the page has no usable video.
func FromPage(p extract.Page) (Candidate, bool) {
	v := p.Video
	if v == nil || p.NoIndex {
		return Candidate{}, false
	}
	c := Candidate{
		PageURL: p.CanonicalURL, EmbedURL: v.EmbedURL, Title: v.Title, Description: v.Description,
		DurationSec: v.DurationSec, UploadDate: v.UploadDate, ThumbnailURL: v.ThumbnailURL,
		Language: v.Language, ExternalIDs: v.ExternalIDs, Trailer: v.Trailer, Via: v.Via, Captions: v.Captions,
	}
	if c.Title == "" {
		c.Title = p.Title
	}
	return c, c.Title != ""
}

// Result reports what Upsert did.
type Result struct {
	RouteID string
	WorkID  string
	Linked  bool // attached to an existing film/series by verified id
	Created bool // a new route
}

// Store writes routes and works.
type Store struct{ db *pgxpool.Pool }

// NewStore wraps a pool.
func NewStore(db *pgxpool.Pool) *Store { return &Store{db: db} }

var errInvalid = errors.New("ingest: invalid candidate")

// Upsert stores or refreshes the route for c.PageURL.
func (s *Store) Upsert(ctx context.Context, c Candidate) (Result, error) {
	page, err := url.Parse(c.PageURL)
	if err != nil || (page.Scheme != "http" && page.Scheme != "https") || page.Hostname() == "" {
		return Result{}, fmt.Errorf("%w: page url %q", errInvalid, c.PageURL)
	}
	c.Title = strings.TrimSpace(c.Title)
	if c.Title == "" {
		return Result{}, fmt.Errorf("%w: no title for %s", errInvalid, c.PageURL)
	}
	if c.AccessType == "" {
		c.AccessType = AccessFree
	}
	if c.Via == "" {
		c.Via = "UNKNOWN"
	}
	domain := strings.TrimSuffix(strings.ToLower(page.Hostname()), ".")

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return Result{}, err
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, `INSERT INTO domain_policies (domain) VALUES ($1) ON CONFLICT DO NOTHING`, domain); err != nil {
		return Result{}, err
	}

	target, relation, err := link(ctx, tx, c)
	if err != nil {
		return Result{}, err
	}

	var (
		res          Result
		existingWork string
		existingType string
		linkedBy     *string
	)
	err = tx.QueryRow(ctx, `
		SELECT r.id::text, r.work_id::text, w.work_type, r.linked_by
		FROM availability_routes r JOIN canonical_works w ON w.id = r.work_id
		WHERE r.page_url = $1 FOR UPDATE OF r`, c.PageURL).Scan(&res.RouteID, &existingWork, &existingType, &linkedBy)
	exists := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return Result{}, err
	}

	switch {
	case target != "":
		res.WorkID, res.Linked = target, true
	case exists && (existingType != "WEB_VIDEO" || linkedBy != nil):
		// Linked earlier on verified evidence or by a reviewed merge (ADR
		// 0009); a page that later omits its identifiers keeps that link
		// rather than flapping, and does not rewrite the work it joined.
		res.WorkID, res.Linked = existingWork, true
		relation = ""
	case exists:
		res.WorkID = existingWork
	}

	meta := webMetadata(c, domain)
	if res.WorkID == "" {
		err = tx.QueryRow(ctx, `
			INSERT INTO canonical_works (work_type, title, release_year, runtime_sec, external_ids, metadata)
			VALUES ('WEB_VIDEO', $1, $2, $3, '{}', $4) RETURNING id::text`,
			c.Title, year(c.UploadDate), nullIfZero(c.DurationSec), meta).Scan(&res.WorkID)
		if err != nil {
			return Result{}, fmt.Errorf("ingest: create work: %w", err)
		}
		relation = "FULL_WORK"
	} else if !res.Linked {
		if _, err := tx.Exec(ctx, `
			UPDATE canonical_works SET title = $2, release_year = $3, runtime_sec = $4, metadata = metadata || $5
			WHERE id = $1 AND work_type = 'WEB_VIDEO'`,
			res.WorkID, c.Title, year(c.UploadDate), nullIfZero(c.DurationSec), meta); err != nil {
			return Result{}, fmt.Errorf("ingest: update work: %w", err)
		}
		relation = "FULL_WORK"
	}

	captions, _ := json.Marshal(captionJSON(c.Captions))
	playback := "EMBED_UNVERIFIED"
	if c.EmbedURL == "" {
		playback = "EXTERNAL_HANDOFF"
	}
	regions := c.Regions
	if len(regions) == 0 {
		regions = []string{"GLOBAL"}
	}

	if exists {
		_, err = tx.Exec(ctx, `
			UPDATE availability_routes
			SET work_id = $2, embed_url = NULLIF($3, ''), relation_type = COALESCE(NULLIF($4, ''), relation_type),
			    access_type = $5,
			    -- A new or removed embed URL invalidates any earlier verification (ADR 0006).
			    playback_mode = CASE WHEN $6 = 'EXTERNAL_HANDOFF' THEN 'EXTERNAL_HANDOFF'
			                         WHEN embed_url IS DISTINCT FROM NULLIF($3, '') THEN 'EMBED_UNVERIFIED'
			                         ELSE playback_mode END,
			    embed_checked_at = CASE WHEN embed_url IS DISTINCT FROM NULLIF($3, '') THEN NULL ELSE embed_checked_at END,
			    embed_check_result = CASE WHEN embed_url IS DISTINCT FROM NULLIF($3, '') THEN NULL ELSE embed_check_result END,
			    seek_capability = $7, regions = $8, is_alive = TRUE, consecutive_failures = 0,
			    last_verified_at = NOW(), discovered_via = $9, caption_tracks = $10,
			    linked_by = CASE WHEN $11 THEN 'VERIFIED_ID' ELSE linked_by END
			WHERE id = $1`,
			res.RouteID, res.WorkID, c.EmbedURL, relation, c.AccessType, playback,
			SeekCapability(c.EmbedURL, c.PageURL), regions, c.Via, captions, target != "")
		if err != nil {
			return Result{}, fmt.Errorf("ingest: update route: %w", err)
		}
		if existingWork != res.WorkID && existingType == "WEB_VIDEO" {
			if err := deleteOrphans(ctx, tx, []string{existingWork}); err != nil {
				return Result{}, err
			}
		}
	} else {
		err = tx.QueryRow(ctx, `
			INSERT INTO availability_routes (work_id, source_domain, page_url, embed_url, relation_type, access_type,
			                                 playback_mode, seek_capability, regions, discovered_via, caption_tracks, linked_by)
			VALUES ($1, $2, $3, NULLIF($4, ''), $5, $6, $7, $8, $9, $10, $11, CASE WHEN $12 THEN 'VERIFIED_ID' END) RETURNING id::text`,
			res.WorkID, domain, c.PageURL, c.EmbedURL, relation, c.AccessType, playback,
			SeekCapability(c.EmbedURL, c.PageURL), regions, c.Via, captions, target != "").Scan(&res.RouteID)
		if err != nil {
			return Result{}, fmt.Errorf("ingest: create route: %w", err)
		}
		res.Created = true
	}
	return res, tx.Commit(ctx)
}

// link finds a canonical work that c verifiably belongs to, and the relation.
func link(ctx context.Context, tx pgx.Tx, c Candidate) (workID, relation string, err error) {
	ids := c.ExternalIDs
	if ids["imdb"] == "" && ids["wikidata"] == "" && ids["tmdb_movie"] == "" && ids["tmdb_tv"] == "" {
		return "", "", nil
	}
	rows, err := tx.Query(ctx, `
		SELECT id::text, work_type, COALESCE(runtime_sec, 0) FROM canonical_works
		WHERE work_type <> 'WEB_VIDEO' AND (
		      ($1 <> '' AND external_ids->>'imdb' = $1)
		   OR ($2 <> '' AND external_ids->>'wikidata' = $2)
		   OR ($3 <> '' AND work_type = 'MOVIE'  AND external_ids->>'tmdb' = $3)
		   OR ($4 <> '' AND work_type = 'SERIES' AND external_ids->>'tmdb' = $4))
		LIMIT 2`, ids["imdb"], ids["wikidata"], ids["tmdb_movie"], ids["tmdb_tv"])
	if err != nil {
		return "", "", err
	}
	type match struct {
		id, typ string
		runtime int
	}
	var ms []match
	for rows.Next() {
		var m match
		if err := rows.Scan(&m.id, &m.typ, &m.runtime); err != nil {
			rows.Close()
			return "", "", err
		}
		ms = append(ms, m)
	}
	rows.Close()
	if len(ms) != 1 {
		return "", "", rows.Err() // none, or ambiguous: never guess
	}
	m := ms[0]
	switch {
	case c.Trailer:
		return m.id, "TRAILER_CLIP", nil
	case m.typ == "MOVIE" && RuntimeMatches(c.DurationSec, m.runtime):
		return m.id, "FULL_WORK", nil
	}
	return "", "", nil
}

// RuntimeMatches reports whether a video's duration is within 10% of a work's runtime.
func RuntimeMatches(durationSec, runtimeSec int) bool {
	if durationSec <= 0 || runtimeSec <= 0 {
		return false
	}
	diff := durationSec - runtimeSec
	if diff < 0 {
		diff = -diff
	}
	return diff*10 <= runtimeSec
}

func webMetadata(c Candidate, domain string) []byte {
	m := map[string]any{"source_domain": domain}
	if c.Description != "" {
		m["overview"] = c.Description
	}
	if c.ThumbnailURL != "" {
		m["thumbnail_url"] = c.ThumbnailURL
	}
	if c.UploadDate != "" {
		m["upload_date"] = c.UploadDate
	}
	if c.Language != "" {
		m["language"] = c.Language
	}
	if c.Creator = strings.ToLower(strings.TrimSpace(c.Creator)); c.Creator != "" && len(c.Creator) <= 253 {
		m["creator"] = c.Creator
		if n := strings.TrimSpace(c.CreatorName); n != "" && len([]rune(n)) <= 200 {
			m["creator_name"] = n
		}
	}
	if len(c.ExternalIDs) > 0 {
		m["claimed_ids"] = c.ExternalIDs // unverified; input to Phase 6 matching
	}
	if c.FamilyFriendly != nil {
		m["family_friendly"] = *c.FamilyFriendly
	}
	b, _ := json.Marshal(m)
	return b
}

func captionJSON(cs []extract.Caption) []map[string]string {
	out := make([]map[string]string, 0, len(cs))
	for _, c := range cs {
		out = append(out, map[string]string{"url": c.URL, "lang": c.Lang, "kind": c.Kind})
	}
	return out
}

func year(date string) *int {
	if len(date) < 4 {
		return nil
	}
	y, err := strconv.Atoi(date[:4])
	if err != nil || y < 1870 || y > 2200 {
		return nil
	}
	return &y
}

func nullIfZero(n int) *int {
	if n <= 0 {
		return nil
	}
	return &n
}

var seekable = []*regexp.Regexp{
	regexp.MustCompile(`^https://(www\.)?youtube(-nocookie)?\.com/`),
	regexp.MustCompile(`^https://(player\.)?vimeo\.com/`),
	regexp.MustCompile(`^https://archive\.org/`),
	regexp.MustCompile(`^https://[^/]+/videos/embed/`),
}

// SeekCapability is how the Viewing Shell can jump to a timestamp (BUILD-PLAN A5).
func SeekCapability(embedURL, pageURL string) string {
	for _, u := range []string{embedURL, pageURL} {
		for _, re := range seekable {
			if u != "" && re.MatchString(u) {
				return "URL_PARAM"
			}
		}
	}
	return "NONE"
}

// deleteOrphans removes WEB_VIDEO works that no longer have any route.
func deleteOrphans(ctx context.Context, tx pgx.Tx, ids []string) error {
	_, err := tx.Exec(ctx, `
		DELETE FROM canonical_works w
		WHERE w.id::text = ANY($1) AND w.work_type = 'WEB_VIDEO'
		  AND NOT EXISTS (SELECT 1 FROM availability_routes r WHERE r.work_id = w.id)`, ids)
	return err
}

// DeletePage removes the route for a page (noindex, robots disallow, gone) and
// its WEB_VIDEO work if nothing else uses it. It returns affected work ids.
func (s *Store) DeletePage(ctx context.Context, pageURL string) ([]string, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	var ids []string
	rows, err := tx.Query(ctx, `DELETE FROM availability_routes WHERE page_url = $1 RETURNING work_id::text`, pageURL)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if len(ids) > 0 {
		if err := deleteOrphans(ctx, tx, ids); err != nil {
			return nil, err
		}
	}
	return ids, tx.Commit(ctx)
}

// PurgeDomain removes every route (and orphaned WEB_VIDEO work) for a domain
// and its subdomains. Caption segments go with the routes (ON DELETE CASCADE).
func (s *Store) PurgeDomain(ctx context.Context, domain string) (routes int64, workIDs []string, err error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return 0, nil, err
	}
	defer tx.Rollback(ctx)
	rows, err := tx.Query(ctx, `
		DELETE FROM availability_routes
		WHERE source_domain = $1 OR right(source_domain, length($1) + 1) = '.' || $1
		RETURNING work_id::text`, domain)
	if err != nil {
		return 0, nil, err
	}
	seen := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, nil, err
		}
		routes++
		if !seen[id] {
			seen[id] = true
			workIDs = append(workIDs, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, nil, err
	}
	if len(workIDs) > 0 {
		if err := deleteOrphans(ctx, tx, workIDs); err != nil {
			return 0, nil, err
		}
	}
	return routes, workIDs, tx.Commit(ctx)
}
