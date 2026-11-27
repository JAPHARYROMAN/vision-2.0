package graph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"vision/internal/catalog"
)

// Errors.
var (
	ErrNotFound = errors.New("graph: not found")
	ErrReviewed = errors.New("graph: already reviewed")
)

// MaxGroup is the largest title group whose pairs are scored. Bigger groups
// are generic titles ("Oops", "Erinnerung") whose pairs are almost never the
// same work, and would cost n² comparisons.
const MaxGroup = 30

// Store generates, lists and decides candidates. It uses the owner role.
type Store struct {
	db  *pgxpool.Pool
	now func() time.Time
}

// New returns a store.
func New(db *pgxpool.Pool) *Store { return &Store{db: db, now: time.Now} }

// GenerateStats reports a generation run.
type GenerateStats struct {
	Pairs, Kept, Removed int
}

// Generate scores every pair of works that share a title key and keeps those
// at or above StoreAbove as pending candidates. Reviewed pairs keep their
// decision; pending pairs that no longer qualify are removed.
func (s *Store) Generate(ctx context.Context) (GenerateStats, error) {
	var st GenerateStats
	start := s.now()
	rows, err := s.db.Query(ctx, `
		WITH k AS (
			SELECT id, vision_title_key(title) AS key FROM canonical_works
		), g AS (
			SELECT key, count(*) AS n FROM k WHERE length(key) >= 4 GROUP BY key HAVING count(*) BETWEEN 2 AND $1
		)
		SELECT a.id::text, b.id::text, g.n FROM g
		JOIN k a ON a.key = g.key JOIN k b ON b.key = g.key AND a.id < b.id`, MaxGroup)
	if err != nil {
		return st, fmt.Errorf("graph: pairs: %w", err)
	}
	type pair struct {
		a, b string
		n    int
	}
	var pairs []pair
	ids := map[string]bool{}
	for rows.Next() {
		var p pair
		if err := rows.Scan(&p.a, &p.b, &p.n); err != nil {
			rows.Close()
			return st, err
		}
		pairs = append(pairs, p)
		ids[p.a], ids[p.b] = true, true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return st, err
	}
	st.Pairs = len(pairs)

	works, captionRoute, err := s.loadWorks(ctx, ids)
	if err != nil {
		return st, err
	}
	shingles := map[string]map[uint64]struct{}{}
	loadShingles := func(id string) error {
		if _, ok := shingles[id]; ok || captionRoute[id] == "" {
			return nil
		}
		var text string
		err := s.db.QueryRow(ctx, `SELECT COALESCE(string_agg(text, ' ' ORDER BY start_ms), '') FROM (
			SELECT text, start_ms FROM media_moments WHERE route_id = $1 ORDER BY start_ms LIMIT 400) x`, captionRoute[id]).Scan(&text)
		if err != nil {
			return err
		}
		shingles[id] = Shingles(text)
		return nil
	}

	batch := &pgx.Batch{}
	flush := func() error {
		if batch.Len() == 0 {
			return nil
		}
		err := s.db.SendBatch(ctx, batch).Close()
		batch = &pgx.Batch{}
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23503" {
			return nil // a work vanished between the check and the insert; the next run catches up
		}
		return err
	}
	for _, p := range pairs {
		a, b := works[p.a], works[p.b]
		if a == nil || b == nil {
			continue
		}
		if captionRoute[p.a] != "" && captionRoute[p.b] != "" {
			if err := loadShingles(p.a); err != nil {
				return st, err
			}
			if err := loadShingles(p.b); err != nil {
				return st, err
			}
			a.Shingles, b.Shingles = shingles[p.a], shingles[p.b]
		}
		score, rel, ev := Score(*a, *b, p.n)
		a.Shingles, b.Shingles = nil, nil
		if score < StoreAbove {
			continue
		}
		st.Kept++
		raw, _ := json.Marshal(ev)
		batch.Queue(`
			INSERT INTO work_candidates (work_a, work_b, score, proposed_relation, evidence, updated_at)
			SELECT $1, $2, $3, $4, $5, $6
			-- The crawler may delete a work while a run is in progress.
			WHERE EXISTS (SELECT 1 FROM canonical_works WHERE id = $1) AND EXISTS (SELECT 1 FROM canonical_works WHERE id = $2)
			ON CONFLICT (work_a, work_b) DO UPDATE
			   SET score = EXCLUDED.score, proposed_relation = EXCLUDED.proposed_relation,
			       evidence = EXCLUDED.evidence, updated_at = EXCLUDED.updated_at
			 WHERE work_candidates.status = 'PENDING'`, p.a, p.b, score, rel, raw, start)
		if batch.Len() >= 500 {
			if err := flush(); err != nil {
				return st, err
			}
		}
	}
	if err := flush(); err != nil {
		return st, err
	}
	tag, err := s.db.Exec(ctx, `DELETE FROM work_candidates WHERE status = 'PENDING' AND updated_at < $1`, start)
	if err != nil {
		return st, err
	}
	st.Removed = int(tag.RowsAffected())
	return st, nil
}

func (s *Store) loadWorks(ctx context.Context, ids map[string]bool) (map[string]*Work, map[string]string, error) {
	list := make([]string, 0, len(ids))
	for id := range ids {
		list = append(list, id)
	}
	sort.Strings(list)
	works := map[string]*Work{}
	captionRoute := map[string]string{}
	for i := 0; i < len(list); i += 2000 {
		chunk := list[i:min(i+2000, len(list))]
		rows, err := s.db.Query(ctx, `
			SELECT w.id::text, w.work_type, w.title, COALESCE(w.runtime_sec, 0), COALESCE(w.release_year, 0),
			       lower(COALESCE(w.metadata->>'language', w.metadata->>'original_language', '')),
			       COALESCE(w.metadata->>'overview', ''), COALESCE(w.metadata->>'creator', ''),
			       COALESCE((SELECT array_agg(DISTINCT r.source_domain) FROM availability_routes r WHERE r.work_id = w.id AND r.is_alive), '{}'),
			       COALESCE((SELECT r.id::text FROM availability_routes r WHERE r.work_id = w.id AND r.is_alive AND r.caption_cues > 0
			                 ORDER BY r.caption_cues DESC LIMIT 1), '')
			FROM canonical_works w WHERE w.id = ANY($1::uuid[])`, chunk)
		if err != nil {
			return nil, nil, fmt.Errorf("graph: load works: %w", err)
		}
		for rows.Next() {
			w := &Work{}
			var cap string
			if err := rows.Scan(&w.ID, &w.Type, &w.Title, &w.RuntimeSec, &w.Year, &w.Language, &w.Description, &w.Creator, &w.Domains, &cap); err != nil {
				rows.Close()
				return nil, nil, err
			}
			works[w.ID] = w
			captionRoute[w.ID] = cap
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, nil, err
		}
	}
	return works, captionRoute, nil
}

// ---------- review ----------

// Summary describes one side of a candidate for reviewers and users.
type Summary struct {
	ID         string   `json:"id"`
	Type       string   `json:"type"`
	Title      string   `json:"title"`
	RuntimeSec int      `json:"runtimeSec,omitempty"`
	Year       int      `json:"year,omitempty"`
	Language   string   `json:"language,omitempty"`
	Domains    []string `json:"domains"`
	PageURL    string   `json:"pageUrl,omitempty"`
	Thumbnail  string   `json:"thumbnailUrl,omitempty"`
}

// Candidate is a scored pair.
type Candidate struct {
	ID       string     `json:"id"`
	Score    float64    `json:"score"`
	Relation string     `json:"proposedRelation"`
	Evidence []Evidence `json:"evidence"`
	Status   string     `json:"status"`
	A        Summary    `json:"a"`
	B        Summary    `json:"b"`
}

const summaryCols = `w.id::text, w.work_type, w.title, COALESCE(w.runtime_sec, 0), COALESCE(w.release_year, 0),
	COALESCE(w.metadata->>'language', w.metadata->>'original_language', ''),
	COALESCE((SELECT array_agg(DISTINCT r.source_domain) FROM availability_routes r WHERE r.work_id = w.id AND r.is_alive), '{}'),
	COALESCE((SELECT r.page_url FROM availability_routes r WHERE r.work_id = w.id AND r.is_alive ORDER BY r.relation_type = 'FULL_WORK' DESC LIMIT 1), ''),
	COALESCE(w.metadata->>'thumbnail_url', '')`

func scanSummary(row interface{ Scan(...any) error }, s *Summary) error {
	return row.Scan(&s.ID, &s.Type, &s.Title, &s.RuntimeSec, &s.Year, &s.Language, &s.Domains, &s.PageURL, &s.Thumbnail)
}

func (s *Store) summary(ctx context.Context, q pgx.Tx, id string) (Summary, error) {
	var out Summary
	var row pgx.Row
	if q != nil {
		row = q.QueryRow(ctx, `SELECT `+summaryCols+` FROM canonical_works w WHERE w.id = $1`, id)
	} else {
		row = s.db.QueryRow(ctx, `SELECT `+summaryCols+` FROM canonical_works w WHERE w.id = $1`, id)
	}
	err := scanSummary(row, &out)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, ErrNotFound
	}
	return out, err
}

func (s *Store) candidates(ctx context.Context, where string, args ...any) ([]Candidate, error) {
	rows, err := s.db.Query(ctx, `SELECT id::text, work_a::text, work_b::text, score, proposed_relation, evidence, status
		FROM work_candidates WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	var out []Candidate
	for rows.Next() {
		var c Candidate
		var raw []byte
		if err := rows.Scan(&c.ID, &c.A.ID, &c.B.ID, &c.Score, &c.Relation, &raw, &c.Status); err != nil {
			rows.Close()
			return nil, err
		}
		json.Unmarshal(raw, &c.Evidence)
		out = append(out, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if out[i].A, err = s.summary(ctx, nil, out[i].A.ID); err != nil {
			return nil, err
		}
		if out[i].B, err = s.summary(ctx, nil, out[i].B.ID); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Queue lists pending candidates, strongest first.
func (s *Store) Queue(ctx context.Context, limit, offset int) ([]Candidate, int, error) {
	if limit <= 0 || limit > 100 {
		limit = 25
	}
	var total int
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM work_candidates WHERE status = 'PENDING'`).Scan(&total); err != nil {
		return nil, 0, err
	}
	out, err := s.candidates(ctx, `status = 'PENDING' ORDER BY score DESC, id LIMIT $1 OFFSET $2`, limit, max(offset, 0))
	return out, total, err
}

// PossiblySame lists strong pending candidates for a work, for the title
// page's "possibly the same work" note. Each returned candidate has the
// given work as A.
func (s *Store) PossiblySame(ctx context.Context, workID string) ([]Candidate, error) {
	if !catalog.ValidID(workID) {
		return nil, nil
	}
	cs, err := s.candidates(ctx, `status = 'PENDING' AND score >= $2 AND (work_a = $1 OR work_b = $1) ORDER BY score DESC LIMIT 5`, workID, ShowAbove)
	for i := range cs {
		if cs[i].B.ID == workID {
			cs[i].A, cs[i].B = cs[i].B, cs[i].A
		}
	}
	return cs, err
}

// Reject records that a pair is not the same work; it is not proposed again.
func (s *Store) Reject(ctx context.Context, id string) error {
	if !catalog.ValidID(id) {
		return ErrNotFound
	}
	tag, err := s.db.Exec(ctx, `UPDATE work_candidates SET status = 'REJECTED', reviewed_at = $2 WHERE id = $1 AND status = 'PENDING'`, id, s.now())
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}
