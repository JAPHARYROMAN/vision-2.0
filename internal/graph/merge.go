package graph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"vision/internal/catalog"
)

// Merge reports a confirmed merge: Absorbed's routes now belong to Survivor.
type Merge struct {
	Survivor string `json:"survivor"`
	Absorbed string `json:"absorbed"`
	Relation string `json:"relation"`
	Routes   int    `json:"routes"`
}

type movedRoute struct {
	ID         string   `json:"id"`
	Relation   string   `json:"relation"`
	LinkedBy   *string  `json:"linkedBy"`
	AudioLangs []string `json:"audioLangs"`
}

type undoRecord struct {
	Work      json.RawMessage `json:"work"`
	Routes    []movedRoute    `json:"routes"`
	Items     []string        `json:"items"`
	Notes     []string        `json:"notes"`
	Aliases   []string        `json:"aliases"` // older aliases re-pointed from the absorbed work
	Candidate string          `json:"candidate"`
}

var validRelation = map[string]bool{RelMirror: true, RelEdition: true, RelTrailer: true, RelCommentary: true}

// Confirm merges a pending candidate. relation overrides the proposed one
// when not empty. A catalogue film or series always survives; for trailers
// and commentary the full work survives; otherwise the work with more live
// routes (then the older one) survives. The absorbed work leaves an alias
// with everything needed to undo the merge.
func (s *Store) Confirm(ctx context.Context, candidateID, relation string) (Merge, error) {
	var m Merge
	if !catalog.ValidID(candidateID) {
		return m, ErrNotFound
	}
	if relation != "" && !validRelation[relation] {
		return m, fmt.Errorf("graph: unknown relation %q", relation)
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return m, err
	}
	defer tx.Rollback(ctx)

	var a, b, status, proposed string
	err = tx.QueryRow(ctx, `SELECT work_a::text, work_b::text, status, proposed_relation FROM work_candidates WHERE id = $1 FOR UPDATE`,
		candidateID).Scan(&a, &b, &status, &proposed)
	if errors.Is(err, pgx.ErrNoRows) {
		return m, ErrNotFound
	}
	if err != nil {
		return m, err
	}
	if status != "PENDING" {
		return m, ErrReviewed
	}
	if relation == "" {
		relation = proposed
	}
	m.Relation = relation

	type side struct {
		id, typ, title, lang string
		routes               int
		created              string
	}
	load := func(id string) (side, error) {
		x := side{id: id}
		err := tx.QueryRow(ctx, `SELECT work_type, title, lower(COALESCE(metadata->>'language', metadata->>'original_language', '')),
			(SELECT count(*) FROM availability_routes WHERE work_id = w.id AND is_alive), created_at::text
			FROM canonical_works w WHERE id = $1 FOR UPDATE`, id).Scan(&x.typ, &x.title, &x.lang, &x.routes, &x.created)
		return x, err
	}
	sa, err := load(a)
	if err != nil {
		return m, err
	}
	sb, err := load(b)
	if err != nil {
		return m, err
	}
	surv, abs := sa, sb
	switch {
	case sa.typ != "WEB_VIDEO" && sb.typ == "WEB_VIDEO":
	case sb.typ != "WEB_VIDEO" && sa.typ == "WEB_VIDEO":
		surv, abs = sb, sa
	case relation == RelTrailer:
		if trailerRe.MatchString(sa.title) && !trailerRe.MatchString(sb.title) {
			surv, abs = sb, sa
		}
	case relation == RelCommentary:
		if commentaryRe.MatchString(sa.title) && !commentaryRe.MatchString(sb.title) {
			surv, abs = sb, sa
		}
	case sb.routes > sa.routes || (sb.routes == sa.routes && sb.created < sa.created):
		surv, abs = sb, sa
	}
	if abs.typ != "WEB_VIDEO" {
		return m, errors.New("graph: two catalogue entries cannot be merged here; fix their identifiers instead")
	}
	m.Survivor, m.Absorbed = surv.id, abs.id

	undo := undoRecord{Candidate: candidateID}
	if err := tx.QueryRow(ctx, `SELECT row_to_json(w) FROM canonical_works w WHERE id = $1`, abs.id).Scan(&undo.Work); err != nil {
		return m, err
	}
	rows, err := tx.Query(ctx, `SELECT id::text, relation_type, linked_by, audio_langs FROM availability_routes WHERE work_id = $1`, abs.id)
	if err != nil {
		return m, err
	}
	for rows.Next() {
		var r movedRoute
		if err := rows.Scan(&r.ID, &r.Relation, &r.LinkedBy, &r.AudioLangs); err != nil {
			rows.Close()
			return m, err
		}
		undo.Routes = append(undo.Routes, r)
	}
	rows.Close()
	m.Routes = len(undo.Routes)

	// An edition or dub records its spoken language on the route, so the
	// route switcher can say "French audio".
	var langs []string
	if relation == RelEdition && abs.lang != "" {
		langs = []string{abs.lang}
	}
	if _, err := tx.Exec(ctx, `UPDATE availability_routes SET work_id = $2, relation_type = $3, linked_by = 'REVIEW',
		audio_langs = CASE WHEN cardinality(audio_langs) = 0 AND $4::text[] IS NOT NULL THEN $4::text[] ELSE audio_langs END
		WHERE work_id = $1`, abs.id, surv.id, relation, langs); err != nil {
		return m, err
	}
	collect := func(sql string, dst *[]string) error {
		rows, err := tx.Query(ctx, sql, abs.id, surv.id)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			*dst = append(*dst, id)
		}
		return rows.Err()
	}
	// Workspace rows follow the work (as the owner role, which row-level
	// security does not filter; this is a catalogue change, not a user read).
	if err := collect(`UPDATE collection_items SET work_id = $2 WHERE work_id = $1 RETURNING id::text`, &undo.Items); err != nil {
		return m, err
	}
	if err := collect(`UPDATE notes SET work_id = $2 WHERE work_id = $1 RETURNING id::text`, &undo.Notes); err != nil {
		return m, err
	}
	if err := collect(`UPDATE work_aliases SET new_id = $2 WHERE new_id = $1 RETURNING old_id::text`, &undo.Aliases); err != nil {
		return m, err
	}
	raw, _ := json.Marshal(undo)
	if _, err := tx.Exec(ctx, `INSERT INTO work_aliases (old_id, new_id, undo) VALUES ($1, $2, $3)`, abs.id, surv.id, raw); err != nil {
		return m, err
	}
	// Deleting the absorbed work also removes its candidate rows, this one
	// included; the decision is kept in the alias's undo record.
	if _, err := tx.Exec(ctx, `DELETE FROM canonical_works WHERE id = $1`, abs.id); err != nil {
		return m, err
	}
	return m, tx.Commit(ctx)
}

// Unmerge reverses a merge: the absorbed work comes back with its id, routes,
// relations, items and notes, and the pair is recorded as rejected so it is
// not proposed again.
func (s *Store) Unmerge(ctx context.Context, absorbedID string) (Merge, error) {
	var m Merge
	if !catalog.ValidID(absorbedID) {
		return m, ErrNotFound
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return m, err
	}
	defer tx.Rollback(ctx)
	var raw []byte
	err = tx.QueryRow(ctx, `SELECT new_id::text, undo FROM work_aliases WHERE old_id = $1 FOR UPDATE`, absorbedID).Scan(&m.Survivor, &raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return m, ErrNotFound
	}
	if err != nil {
		return m, err
	}
	m.Absorbed = absorbedID
	var undo undoRecord
	if err := json.Unmarshal(raw, &undo); err != nil {
		return m, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO canonical_works SELECT * FROM json_populate_record(NULL::canonical_works, $1)`, []byte(undo.Work)); err != nil {
		return m, fmt.Errorf("graph: restore work: %w", err)
	}
	for _, r := range undo.Routes {
		// Only routes still on the survivor move back; a route removed since
		// (opt-out, say) stays removed.
		tag, err := tx.Exec(ctx, `UPDATE availability_routes SET work_id = $2, relation_type = $3, linked_by = $4, audio_langs = $5
			WHERE id = $1 AND work_id = $6`, r.ID, absorbedID, r.Relation, r.LinkedBy, r.AudioLangs, m.Survivor)
		if err != nil {
			return m, err
		}
		m.Routes += int(tag.RowsAffected())
	}
	if _, err := tx.Exec(ctx, `UPDATE collection_items SET work_id = $1 WHERE id = ANY($2::uuid[]) AND work_id = $3`, absorbedID, undo.Items, m.Survivor); err != nil {
		return m, err
	}
	if _, err := tx.Exec(ctx, `UPDATE notes SET work_id = $1 WHERE id = ANY($2::uuid[]) AND work_id = $3`, absorbedID, undo.Notes, m.Survivor); err != nil {
		return m, err
	}
	if _, err := tx.Exec(ctx, `UPDATE work_aliases SET new_id = $1 WHERE old_id = ANY($2::uuid[]) AND new_id = $3`, absorbedID, undo.Aliases, m.Survivor); err != nil {
		return m, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM work_aliases WHERE old_id = $1`, absorbedID); err != nil {
		return m, err
	}
	lo, hi := absorbedID, m.Survivor
	if hi < lo {
		lo, hi = hi, lo
	}
	ev, _ := json.Marshal([]Evidence{{Signal: "review", Detail: "merged, then undone by a reviewer"}})
	if _, err := tx.Exec(ctx, `INSERT INTO work_candidates (work_a, work_b, score, proposed_relation, evidence, status, reviewed_at)
		VALUES ($1, $2, 0, 'MIRROR_HOST', $3, 'REJECTED', $4)
		ON CONFLICT (work_a, work_b) DO UPDATE SET status = 'REJECTED', reviewed_at = EXCLUDED.reviewed_at`, lo, hi, ev, s.now()); err != nil {
		return m, err
	}
	return m, tx.Commit(ctx)
}

// Aliases lists recent merges, newest first, for the review page.
func (s *Store) Aliases(ctx context.Context, limit int) ([]map[string]any, error) {
	if limit <= 0 || limit > 100 {
		limit = 25
	}
	rows, err := s.db.Query(ctx, `SELECT a.old_id::text, a.new_id::text, a.undo->'work'->>'title', w.title, a.merged_at
		FROM work_aliases a JOIN canonical_works w ON w.id = a.new_id ORDER BY a.merged_at DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var oldID, newID, oldTitle, newTitle string
		var at any
		if err := rows.Scan(&oldID, &newID, &oldTitle, &newTitle, &at); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{"absorbed": oldID, "survivor": newID, "absorbedTitle": oldTitle, "survivorTitle": newTitle, "mergedAt": at})
	}
	return out, rows.Err()
}
