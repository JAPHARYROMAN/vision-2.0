// Package moments stores caption cues and the overlapping windows used for
// moment-level search (spec Pillar 5; BUILD-PLAN A6).
//
// Cues (media_moments) give exact timestamps and lexical matches. Windows
// (moment_windows) group about 15 seconds of cues with 7.5 seconds of overlap,
// so a phrase that spans a window boundary is still found, and they carry the
// semantic embeddings: single caption lines are too short to embed well.
package moments

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"vision/internal/captions"
)

// Window is a span of caption text.
type Window struct {
	StartMs int
	EndMs   int
	Text    string
}

// Default window geometry.
const (
	WindowMs = 15000
	StrideMs = 7500
)

// Windows groups cues into overlapping windows. A cue belongs to every window
// its start time falls in.
func Windows(cues []captions.Cue, windowMs, strideMs int) []Window {
	if len(cues) == 0 || windowMs <= 0 || strideMs <= 0 {
		return nil
	}
	var out []Window
	last := cues[len(cues)-1].StartMs
	first := 0
	for start := (cues[0].StartMs / strideMs) * strideMs; start <= last; start += strideMs {
		end := start + windowMs
		for first < len(cues) && cues[first].StartMs < start {
			first++
		}
		var parts []string
		wEnd := start
		for i := first; i < len(cues) && cues[i].StartMs < end; i++ {
			parts = append(parts, cues[i].Text)
			wEnd = max(wEnd, min(cues[i].EndMs, end))
		}
		text := strings.Join(parts, " ")
		if !hasWordChar(text) {
			continue // nothing searchable: punctuation-only windows sit close to every query by meaning
		}
		out = append(out, Window{StartMs: start, EndMs: max(wEnd, start+1), Text: text})
	}
	return out
}

// Track is one parsed caption track for a route.
type Track struct {
	Kind      string // VTT_CAPTION, SRT_CAPTION or TTML_CAPTION
	Lang      string // BCP 47 tag, lower case; "und" when unknown
	Auto      bool   // machine transcription
	SourceURL string
	Cues      []captions.Cue
}

// KindFor maps a caption format to media_moments.source_kind.
func KindFor(f captions.Format) string {
	switch f {
	case captions.SRT:
		return "SRT_CAPTION"
	case captions.TTML:
		return "TTML_CAPTION"
	}
	return "VTT_CAPTION"
}

// Store reads and writes moments.
type Store struct{ db *pgxpool.Pool }

// NewStore wraps a pool.
func NewStore(db *pgxpool.Pool) *Store { return &Store{db: db} }

// SaveTrack replaces a route's cues and windows for the track's kind and
// language in one transaction. Re-fetching a track never leaves a mix of old
// and new cues, and windows lose their embeddings only when re-cut.
func (s *Store) SaveTrack(ctx context.Context, routeID string, t Track) (cues, windows int, err error) {
	lang := strings.ToLower(strings.TrimSpace(t.Lang))
	if lang == "" {
		lang = "und"
	}
	// Merge cues that share a start time (the unique key) into one.
	var merged []captions.Cue
	for _, c := range t.Cues {
		if n := len(merged); n > 0 && merged[n-1].StartMs == c.StartMs {
			merged[n-1].Text += " " + c.Text
			merged[n-1].EndMs = max(merged[n-1].EndMs, c.EndMs)
			continue
		}
		merged = append(merged, c)
	}
	wins := Windows(merged, WindowMs, StrideMs)

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, `DELETE FROM media_moments WHERE route_id = $1 AND source_kind = $2 AND lang = $3`,
		routeID, t.Kind, lang); err != nil {
		return 0, 0, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM moment_windows WHERE route_id = $1 AND lang = $2`, routeID, lang); err != nil {
		return 0, 0, err
	}
	rows := make([][]any, len(merged))
	for i, c := range merged {
		rows[i] = []any{routeID, t.Kind, lang, c.StartMs, c.EndMs, c.Text, i, t.SourceURL, t.Auto}
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"media_moments"},
		[]string{"route_id", "source_kind", "lang", "start_ms", "end_ms", "text", "segment_index", "source_url", "auto_generated"},
		pgx.CopyFromRows(rows)); err != nil {
		return 0, 0, fmt.Errorf("moments: save cues: %w", err)
	}
	wrows := make([][]any, len(wins))
	for i, w := range wins {
		wrows[i] = []any{routeID, lang, w.StartMs, w.EndMs, w.Text, t.Auto}
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"moment_windows"},
		[]string{"route_id", "lang", "start_ms", "end_ms", "text", "auto_generated"},
		pgx.CopyFromRows(wrows)); err != nil {
		return 0, 0, fmt.Errorf("moments: save windows: %w", err)
	}
	return len(merged), len(wins), tx.Commit(ctx)
}

// CaptionRoute is a route waiting for caption discovery.
type CaptionRoute struct {
	ID            string
	PageURL       string
	EmbedURL      string
	Domain        string
	Via           string
	CaptionTracks []PageTrack // tracks seen while crawling the page
}

// PageTrack is a caption file found in page markup.
type PageTrack struct {
	URL  string `json:"url"`
	Lang string `json:"lang"`
	Kind string `json:"kind"`
}

// CaptionsDue returns routes whose captions have never been fetched, or not
// for recheck. Only routes with a known caption source are selected:
// PeerTube and Internet Archive APIs, or tracks seen in page markup. At most
// 3 per domain, so one host's politeness does not stall a batch.
func (s *Store) CaptionsDue(ctx context.Context, recheck time.Duration, limit int) ([]CaptionRoute, error) {
	rows, err := s.db.Query(ctx, `
		SELECT id::text, page_url, COALESCE(embed_url, ''), source_domain, discovered_via, caption_tracks FROM (
			SELECT r.*, row_number() OVER (PARTITION BY source_domain ORDER BY captions_checked_at NULLS FIRST) AS rn
			FROM availability_routes r
			WHERE is_alive
			  AND (discovered_via IN ('PEERTUBE_API', 'IA_API') OR caption_tracks <> '[]'::jsonb)
			  AND (captions_checked_at IS NULL OR captions_checked_at < NOW() - make_interval(secs => $1))
		) due WHERE rn <= 3
		ORDER BY captions_checked_at NULLS FIRST
		LIMIT $2`, recheck.Seconds(), limit)
	if err != nil {
		return nil, fmt.Errorf("moments: captions due: %w", err)
	}
	defer rows.Close()
	var out []CaptionRoute
	for rows.Next() {
		var r CaptionRoute
		var tracks []byte
		if err := rows.Scan(&r.ID, &r.PageURL, &r.EmbedURL, &r.Domain, &r.Via, &tracks); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(tracks, &r.CaptionTracks)
		out = append(out, r)
	}
	return out, rows.Err()
}

// Caption statuses, matching availability_routes.captions_status.
const (
	StatusOK      = "OK"
	StatusNone    = "NONE"
	StatusError   = "ERROR"
	StatusBlocked = "BLOCKED"
)

// RecordCaptions marks a route's caption fetch. Errors are retried after
// retryIn; other outcomes wait for the full recheck interval.
func (s *Store) RecordCaptions(ctx context.Context, routeID, status string, cues int, recheck, retryIn time.Duration) error {
	var err error
	if status == StatusError {
		_, err = s.db.Exec(ctx, `
			UPDATE availability_routes
			SET captions_status = $2, caption_cues = $3,
			    captions_checked_at = NOW() - make_interval(secs => $4) + make_interval(secs => $5)
			WHERE id = $1`, routeID, status, cues, recheck.Seconds(), retryIn.Seconds())
	} else {
		_, err = s.db.Exec(ctx, `
			UPDATE availability_routes SET captions_status = $2, caption_cues = $3, captions_checked_at = NOW()
			WHERE id = $1`, routeID, status, cues)
	}
	if err != nil {
		return fmt.Errorf("moments: record captions: %w", err)
	}
	return nil
}

// PendingWindow is a window waiting for an embedding.
type PendingWindow struct {
	ID   string
	Text string
}

// PendingAtLeast counts windows waiting for an embedding, up to limit. It
// reads at most limit entries of the partial unembedded index, so it stays
// cheap however large the backlog is.
func (s *Store) PendingAtLeast(ctx context.Context, limit int) (int, error) {
	var n int
	err := s.db.QueryRow(ctx, `SELECT count(*) FROM (SELECT 1 FROM moment_windows WHERE embedding IS NULL LIMIT $1) p`, limit).Scan(&n)
	return n, err
}

// Unembedded returns windows without an embedding, oldest first.
func (s *Store) Unembedded(ctx context.Context, limit int) ([]PendingWindow, error) {
	rows, err := s.db.Query(ctx, `
		SELECT id::text, text FROM moment_windows WHERE embedding IS NULL ORDER BY created_at LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PendingWindow
	for rows.Next() {
		var w PendingWindow
		if err := rows.Scan(&w.ID, &w.Text); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// EmbedPending claims up to limit windows without a vector, embeds them with
// embed, and stores the vectors, all in one transaction. Rows are claimed
// with FOR UPDATE SKIP LOCKED, so several workers can run at once without
// embedding the same window twice; writing the vectors (HNSW index inserts)
// is the slow part, and it parallelises across connections.
func (s *Store) EmbedPending(ctx context.Context, limit int, embed func(context.Context, []string) ([][]float32, error)) (int, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	rows, err := tx.Query(ctx, `
		SELECT id::text, text FROM moment_windows WHERE embedding IS NULL
		ORDER BY created_at LIMIT $1 FOR UPDATE SKIP LOCKED`, limit)
	if err != nil {
		return 0, err
	}
	var ids, texts []string
	for rows.Next() {
		var id, text string
		if err := rows.Scan(&id, &text); err != nil {
			rows.Close()
			return 0, err
		}
		ids, texts = append(ids, id), append(texts, text)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(ids) == 0 {
		return 0, err
	}
	vecs, err := embed(ctx, texts)
	if err != nil {
		return 0, err
	}
	if len(vecs) != len(ids) {
		return 0, fmt.Errorf("moments: %d vectors for %d windows", len(vecs), len(ids))
	}
	wctx := context.WithoutCancel(ctx) // finish a batch already embedded
	batch := &pgx.Batch{}
	for i, id := range ids {
		batch.Queue(`UPDATE moment_windows SET embedding = $2::halfvec WHERE id = $1`, id, VectorLiteral(vecs[i]))
	}
	if err := tx.SendBatch(wctx, batch).Close(); err != nil {
		return 0, err
	}
	return len(ids), tx.Commit(wctx)
}

// SetEmbeddings stores vectors for windows (same order as ids).
func (s *Store) SetEmbeddings(ctx context.Context, ids []string, vecs [][]float32) error {
	if len(ids) != len(vecs) {
		return fmt.Errorf("moments: %d ids for %d vectors", len(ids), len(vecs))
	}
	batch := &pgx.Batch{}
	for i, id := range ids {
		batch.Queue(`UPDATE moment_windows SET embedding = $2::halfvec WHERE id = $1`, id, VectorLiteral(vecs[i]))
	}
	return s.db.SendBatch(ctx, batch).Close()
}

// VectorLiteral renders a vector in pgvector's text format: [0.1,0.2,...].
func VectorLiteral(v []float32) string {
	var b strings.Builder
	b.Grow(len(v) * 10)
	b.WriteByte('[')
	for i, f := range v {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatFloat(float64(f), 'g', 7, 32))
	}
	b.WriteByte(']')
	return b.String()
}

// Stats counts moments and windows.
func (s *Store) Stats(ctx context.Context) (map[string]int64, error) {
	out := map[string]int64{}
	var cues, windows, embedded, routes int64
	err := s.db.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM media_moments),
		       (SELECT count(*) FROM moment_windows),
		       (SELECT count(*) FROM moment_windows WHERE embedding IS NOT NULL),
		       (SELECT count(*) FROM availability_routes WHERE captions_status = 'OK')`).Scan(&cues, &windows, &embedded, &routes)
	if err != nil {
		return nil, err
	}
	out["cues"], out["windows"], out["windows_embedded"], out["routes_with_captions"] = cues, windows, embedded, routes
	rows, err := s.db.Query(ctx, `SELECT 'captions_' || lower(captions_status), count(*) FROM availability_routes
		WHERE captions_status IS NOT NULL GROUP BY captions_status`)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		var n int64
		if err := rows.Scan(&k, &n); err != nil {
			return out, err
		}
		out[k] = n
	}
	return out, rows.Err()
}

// TrackKey identifies one caption track's windows.
type TrackKey struct {
	RouteID string
	Lang    string
}

// TrackKeys lists every (route, language) pair that has cues.
func (s *Store) TrackKeys(ctx context.Context) ([]TrackKey, error) {
	rows, err := s.db.Query(ctx, `SELECT DISTINCT route_id::text, lang FROM media_moments ORDER BY 1, 2`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TrackKey
	for rows.Next() {
		var k TrackKey
		if err := rows.Scan(&k.RouteID, &k.Lang); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// Rewindow rebuilds one track's windows from its stored cues with the
// current window geometry, without fetching captions again. The new windows
// have no embeddings, so the embedder picks them up.
func (s *Store) Rewindow(ctx context.Context, k TrackKey) (int, error) {
	rows, err := s.db.Query(ctx, `
		SELECT start_ms, COALESCE(end_ms, start_ms), text, auto_generated FROM media_moments
		WHERE route_id = $1 AND lang = $2 ORDER BY start_ms`, k.RouteID, k.Lang)
	if err != nil {
		return 0, err
	}
	var cues []captions.Cue
	auto := false
	for rows.Next() {
		var c captions.Cue
		var a bool
		if err := rows.Scan(&c.StartMs, &c.EndMs, &c.Text, &a); err != nil {
			rows.Close()
			return 0, err
		}
		auto = auto || a
		cues = append(cues, c)
	}
	rows.Close()
	wins := Windows(cues, WindowMs, StrideMs)

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `DELETE FROM moment_windows WHERE route_id = $1 AND lang = $2`, k.RouteID, k.Lang); err != nil {
		return 0, err
	}
	wrows := make([][]any, len(wins))
	for i, w := range wins {
		wrows[i] = []any{k.RouteID, k.Lang, w.StartMs, w.EndMs, w.Text, auto}
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"moment_windows"},
		[]string{"route_id", "lang", "start_ms", "end_ms", "text", "auto_generated"}, pgx.CopyFromRows(wrows)); err != nil {
		return 0, err
	}
	return len(wins), tx.Commit(ctx)
}

// hasWordChar reports whether s contains any letter or digit, in any script.
func hasWordChar(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}
