// Package timeline turns a topic into an event timeline (spec Pillar 7;
// BUILD-PLAN Phase 6; ADR 0009).
//
// Recent videos matching a topic (by title, or by what is said in them) are
// clustered into events by meaning and date. Within each event, items are
// labelled primary source, commentary or correction by transparent rules,
// and items first indexed since the user's last visit are marked new, so a
// returning viewer can catch up on what changed.
package timeline

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"vision/internal/rules"
)

// Roles.
const (
	RolePrimary    = "PRIMARY"
	RoleCommentary = "COMMENTARY"
	RoleCorrection = "CORRECTION"
)

// Item is one video in a timeline.
type Item struct {
	WorkID      string    `json:"workId"`
	RouteID     string    `json:"routeId"`
	Title       string    `json:"title"`
	Domain      string    `json:"domain"`
	PageURL     string    `json:"pageUrl"`
	EmbedURL    string    `json:"embedUrl,omitempty"`
	Seek        string    `json:"seekCapability,omitempty"`
	Thumbnail   string    `json:"thumbnailUrl,omitempty"`
	DurationSec int       `json:"durationSec,omitempty"`
	Published   time.Time `json:"published"`
	FirstSeen   time.Time `json:"firstSeen"`
	Role        string    `json:"role"`
	RoleReason  string    `json:"roleReason"`
	New         bool      `json:"new"`
	text        string
	vec         []float32
}

// Event is a cluster of items about one development.
type Event struct {
	Label       string    `json:"label"`
	Start       time.Time `json:"start"`
	End         time.Time `json:"end"`
	Primary     []Item    `json:"primary"`
	Commentary  []Item    `json:"commentary"`
	Corrections []Item    `json:"corrections"`
	New         int       `json:"new"`
	centroid    []float32
	items       []*Item
}

// Timeline is the answer for one topic.
type Timeline struct {
	Query     string     `json:"query"`
	Days      int        `json:"days"`
	Since     *time.Time `json:"since,omitempty"`
	Items     int        `json:"items"`
	New       int        `json:"new"`
	Events    []Event    `json:"events"`
	ByMeaning bool       `json:"byMeaning"` // false when clustered by title words only
}

// Embedder embeds passages; *embed.Client implements it.
type Embedder interface {
	Passages(ctx context.Context, texts []string) ([][]float32, error)
}

// Options tune a build.
type Options struct {
	Days  int         // look-back window; default 30, at most 365
	Since *time.Time  // items first indexed after this are new
	Rules rules.Rules // vetoes and requirements, applied before clustering
	Limit int         // most items considered; default 300
	Join  float64     // cosine similarity needed to join an event; default JoinSimilarity
}

// Clustering thresholds, set on live data (ADR 0009).
const (
	JoinSimilarity = 0.90 // cosine similarity to an event's centroid
	// SameSiteMargin raises the bar for joining an event that already has
	// items from the same site: one channel's many videos share a title
	// style the model reads as similarity, but a channel is not an event.
	SameSiteMargin  = 0.04
	JoinWordOverlap = 0.5 // title-word Jaccard when no embedder is available
	MaxEventSpan    = 10 * 24 * time.Hour
)

var (
	commentaryRe = regexp.MustCompile(`(?i)\b(review|reaction|reacts?|explained|explainer|analysis|breakdown|commentary|opinion|my thoughts|debate|podcast|discuss(es|ion)?|rant|response|responds|critique|recap|what (it|this) means|interview|kritik|rezension|kommentar|meinung|einordnung|réaction|analyse|décryptage|avis|débat|edito|éditorial|chronique|tribune|entretien|invité)\b`)
	// A title that opens with a quotation reports what someone said about
	// the subject ("« Trump agit... » (F. Farah)"): commentary, not the event.
	quotedRe     = regexp.MustCompile(`^\s*["“«„]`)
	correctionRe = regexp.MustCompile(`(?i)\b(correction|corrected|clarification|clarifying|erratum|retraction|fact[- ]?check|debunk(ed|ing)?|update[d]?:|richtigstellung|rectificatif)\b`)
)

// Builder builds timelines.
type Builder struct {
	db  *pgxpool.Pool
	emb Embedder

	mu    sync.Mutex
	cache map[string][]float32 // work id -> vector; bounded
}

// New returns a builder; emb may be nil (clustering by title words).
func New(db *pgxpool.Pool, emb Embedder) *Builder {
	return &Builder{db: db, emb: emb, cache: map[string][]float32{}}
}

// Build gathers, clusters and labels the topic's recent videos.
func (b *Builder) Build(ctx context.Context, q string, o Options) (Timeline, error) {
	q = strings.TrimSpace(q)
	if len([]rune(q)) > 300 {
		q = string([]rune(q)[:300])
	}
	if o.Days <= 0 {
		o.Days = 30
	}
	o.Days = min(o.Days, 365)
	if o.Limit <= 0 || o.Limit > 500 {
		o.Limit = 300
	}
	tl := Timeline{Query: q, Days: o.Days, Since: o.Since, Events: []Event{}}
	if q == "" {
		return tl, nil
	}
	items, err := b.gather(ctx, q, o)
	if err != nil {
		return tl, err
	}
	tl.Items = len(items)
	for _, it := range items {
		classify(it)
		if o.Since != nil && it.FirstSeen.After(*o.Since) {
			it.New = true
			tl.New++
		}
	}
	tl.ByMeaning = b.embed(ctx, items) == nil && b.emb != nil
	if o.Join <= 0 {
		o.Join = JoinSimilarity
	}
	tl.Events = cluster(items, tl.ByMeaning, o.Join)
	return tl, nil
}

func (b *Builder) gather(ctx context.Context, q string, o Options) ([]*Item, error) {
	// Title matches: every word of the query in the title (trigram index),
	// or the words said inside the video (window full-text index).
	words := strings.Fields(strings.ToLower(q))
	if len(words) > 8 {
		words = words[:8]
	}
	a := rules.NewArgs(time.Duration(o.Days)*24*time.Hour, o.Limit, q)
	var likes []string
	for _, w := range words {
		likes = append(likes, "lower(w.title) LIKE "+a.Add("%"+strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`).Replace(w)+"%"))
	}
	titleMatch := "(" + strings.Join(likes, " AND ") + ")"
	sql := `
		WITH hits AS (
			SELECT w.id FROM canonical_works w WHERE ` + titleMatch + `
			UNION
			SELECT r.work_id FROM moment_windows mw JOIN availability_routes r ON r.id = mw.route_id
			WHERE mw.text_tsv @@ websearch_to_tsquery('simple', $3)
		)
		SELECT DISTINCT ON (w.id) w.id::text, r.id::text, w.title, r.source_domain, r.page_url,
		       CASE WHEN r.playback_mode = 'INLINE_SANDBOX' THEN COALESCE(r.embed_url, '') ELSE '' END, r.seek_capability,
		       COALESCE(w.metadata->>'thumbnail_url', ''), COALESCE(w.runtime_sec, 0),
		       (w.metadata->>'upload_date')::timestamptz, r.first_seen_at,
		       left(COALESCE(w.metadata->>'overview', ''), 400), r.relation_type
		FROM hits h JOIN canonical_works w ON w.id = h.id
		JOIN availability_routes r ON r.work_id = w.id AND r.is_alive
		WHERE w.metadata->>'upload_date' ~ '^\d{4}-\d{2}-\d{2}'
		  AND (w.metadata->>'upload_date')::timestamptz >= NOW() - $1::interval
		  AND ` + rules.WorkFilter(o.Rules, a, "w", "") + ` AND ` + rules.RouteFilter(o.Rules, a, "r") + `
		ORDER BY w.id, (r.relation_type = 'FULL_WORK') DESC, (r.playback_mode = 'INLINE_SANDBOX') DESC`
	rows, err := b.db.Query(ctx, `SELECT * FROM (`+sql+`) x ORDER BY 10 DESC LIMIT $2`, a.Values...)
	if err != nil {
		return nil, fmt.Errorf("timeline: gather: %w", err)
	}
	defer rows.Close()
	var out []*Item
	for rows.Next() {
		it := &Item{}
		var overview, relation string
		if err := rows.Scan(&it.WorkID, &it.RouteID, &it.Title, &it.Domain, &it.PageURL, &it.EmbedURL, &it.Seek,
			&it.Thumbnail, &it.DurationSec, &it.Published, &it.FirstSeen, &overview, &relation); err != nil {
			return nil, err
		}
		it.text = it.Title + ". " + overview
		if relation == "COMMENTARY_REVIEW" {
			it.Role, it.RoleReason = RoleCommentary, "linked to its subject as commentary"
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// classify labels an item from its title and description. The reason is
// shown to users: this is a heuristic, not a judgement of quality.
func classify(it *Item) {
	if it.Role != "" {
		return
	}
	if m := correctionRe.FindString(it.text); m != "" {
		it.Role, it.RoleReason = RoleCorrection, fmt.Sprintf("says %q", strings.ToLower(m))
		return
	}
	if m := commentaryRe.FindString(it.Title); m != "" {
		it.Role, it.RoleReason = RoleCommentary, fmt.Sprintf("title says %q", strings.ToLower(m))
		return
	}
	if quotedRe.MatchString(it.Title) {
		it.Role, it.RoleReason = RoleCommentary, "title quotes a speaker"
		return
	}
	it.Role, it.RoleReason = RolePrimary, "no sign of commentary or correction"
}

func (b *Builder) embed(ctx context.Context, items []*Item) error {
	if b.emb == nil || len(items) == 0 {
		return fmt.Errorf("no embedder")
	}
	var todo []*Item
	b.mu.Lock()
	for _, it := range items {
		if v, ok := b.cache[it.WorkID]; ok {
			it.vec = v
		} else {
			todo = append(todo, it)
		}
	}
	b.mu.Unlock()
	if len(todo) > 0 {
		texts := make([]string, len(todo))
		for i, it := range todo {
			texts[i] = it.text
		}
		vecs, err := b.emb.Passages(ctx, texts)
		if err != nil {
			return err
		}
		b.mu.Lock()
		if len(b.cache) > 50000 {
			b.cache = map[string][]float32{}
		}
		for i, it := range todo {
			it.vec = vecs[i]
			b.cache[it.WorkID] = vecs[i]
		}
		b.mu.Unlock()
	}
	return nil
}

// cluster groups items in time order: each joins the most similar event
// whose span stays within MaxEventSpan, or starts a new one. Events are
// returned newest activity first.
func cluster(items []*Item, byMeaning bool, join float64) []Event {
	sort.SliceStable(items, func(i, j int) bool { return items[i].Published.Before(items[j].Published) })
	var events []*Event
	for _, it := range items {
		var best *Event
		bestSim := 0.0
		for _, e := range events {
			if it.Published.Sub(e.Start) > MaxEventSpan {
				continue
			}
			var sim, need float64
			if byMeaning {
				sim, need = cosine(it.vec, e.centroid), join
			} else {
				sim, need = wordJaccard(it.Title, e.items[0].Title), JoinWordOverlap
			}
			if byMeaning && e.hasDomain(it.Domain) {
				need += SameSiteMargin
			}
			if sim >= need && sim > bestSim {
				best, bestSim = e, sim
			}
		}
		if best == nil {
			best = &Event{Start: it.Published}
			events = append(events, best)
		}
		best.items = append(best.items, it)
		best.End = it.Published
		if byMeaning {
			best.centroid = mean(best.items)
		}
	}
	out := make([]Event, 0, len(events))
	for _, e := range events {
		for _, it := range e.items {
			switch it.Role {
			case RoleCommentary:
				e.Commentary = append(e.Commentary, *it)
			case RoleCorrection:
				e.Corrections = append(e.Corrections, *it)
			default:
				e.Primary = append(e.Primary, *it)
			}
			if it.New {
				e.New++
			}
		}
		// The event is named after its earliest primary source, else its
		// earliest item.
		e.Label = e.items[0].Title
		if len(e.Primary) > 0 {
			e.Label = e.Primary[0].Title
		}
		e.Primary, e.Commentary, e.Corrections = orEmpty(e.Primary), orEmpty(e.Commentary), orEmpty(e.Corrections)
		out = append(out, *e)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].End.After(out[j].End) })
	return out
}

func orEmpty(s []Item) []Item {
	if s == nil {
		return []Item{}
	}
	return s
}

func mean(items []*Item) []float32 {
	if len(items) == 0 || len(items[0].vec) == 0 {
		return nil
	}
	out := make([]float32, len(items[0].vec))
	for _, it := range items {
		for i, x := range it.vec {
			out[i] += x
		}
	}
	return out
}

func cosine(a, b []float32) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var dot, na, nb float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / math.Sqrt(na*nb)
}

func wordJaccard(a, b string) float64 {
	set := func(s string) map[string]bool {
		out := map[string]bool{}
		for _, w := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
			return !('a' <= r && r <= 'z' || '0' <= r && r <= '9' || r > 127)
		}) {
			if len(w) > 2 {
				out[w] = true
			}
		}
		return out
	}
	x, y := set(a), set(b)
	if len(x) == 0 || len(y) == 0 {
		return 0
	}
	n := 0
	for w := range x {
		if y[w] {
			n++
		}
	}
	return float64(n) / float64(len(x)+len(y)-n)
}

func (e *Event) hasDomain(d string) bool {
	for _, it := range e.items {
		if it.Domain == d {
			return true
		}
	}
	return false
}
