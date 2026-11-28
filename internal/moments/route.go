package moments

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// ErrUnknownRoute means a route ID names no indexed video.
var ErrUnknownRoute = errors.New("moments: unknown route")

// SearchRoute finds moments inside one video: the browser companion's
// "search this video" (ADR 0010). A video has at most a few thousand
// windows, so both lists read that video's rows exactly instead of using the
// global indexes. Region and rules do not apply: the user is already on the
// page. o.PerRoute is ignored; o.Limit caps the hits.
func (s *Store) SearchRoute(ctx context.Context, routeID, q string, emb QueryEmbedder, o SearchOptions) ([]Hit, bool, error) {
	q = strings.TrimSpace(q)
	if q == "" {
		return nil, false, nil
	}
	if len([]rune(q)) > 300 {
		q = string([]rune(q)[:300])
	}
	if o.Limit <= 0 || o.Limit > 50 {
		o.Limit = 20
	}
	if o.MaxDistance <= 0 {
		o.MaxDistance = DefaultMaxDistance
	}
	o.PerRoute = o.Limit
	var exists bool
	if err := s.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM availability_routes WHERE id = $1)`, routeID).Scan(&exists); err != nil {
		return nil, false, fmt.Errorf("moments: route: %w", err)
	}
	if !exists {
		return nil, false, ErrUnknownRoute
	}
	pool := fusedPool
	if o.Reranker != nil {
		pool = rerankPool
	}
	cands := map[string]*candidate{}
	scan := func(rows pgx.Rows, set func(c *candidate, rank int)) error {
		defer rows.Close()
		rank := 0
		for rows.Next() {
			c := &candidate{}
			if err := rows.Scan(&c.id, &c.routeID, &c.lang, &c.startMs, &c.endMs, &c.text); err != nil {
				return err
			}
			rank++
			if existing, ok := cands[c.id]; ok {
				c = existing
			} else {
				cands[c.id] = c
			}
			set(c, rank)
		}
		return rows.Err()
	}

	rows, err := s.db.Query(ctx, `
		SELECT w.id::text, w.route_id::text, w.lang, w.start_ms, w.end_ms, w.text
		FROM moment_windows w
		WHERE w.route_id = $2 AND w.text_tsv @@ websearch_to_tsquery('simple', $1)
		ORDER BY ts_rank_cd(w.text_tsv, websearch_to_tsquery('simple', $1)) DESC, w.start_ms
		LIMIT $3`, q, routeID, pool)
	if err != nil {
		return nil, false, fmt.Errorf("moments: route lexical search: %w", err)
	}
	if err := scan(rows, func(c *candidate, r int) { c.lexRank = r }); err != nil {
		return nil, false, err
	}

	semantic := false
	if emb != nil {
		if vec, err := emb.Query(ctx, q); err == nil {
			semantic = true
			// "+ 0" keeps the planner off the HNSW index: an approximate
			// global scan filtered to one video would miss most of its rows.
			rows, err := s.db.Query(ctx, `
				SELECT w.id::text, w.route_id::text, w.lang, w.start_ms, w.end_ms, w.text
				FROM moment_windows w
				WHERE w.route_id = $2 AND w.embedding IS NOT NULL AND (w.embedding <=> $1::halfvec) <= $3
				ORDER BY (w.embedding <=> $1::halfvec) + 0
				LIMIT $4`, VectorLiteral(vec), routeID, o.MaxDistance, pool)
			if err != nil {
				return nil, false, fmt.Errorf("moments: route semantic search: %w", err)
			}
			if err := scan(rows, func(c *candidate, r int) { c.semRank = r }); err != nil {
				return nil, false, err
			}
		}
	}
	return s.fuse(ctx, q, cands, o, semantic)
}
