// Package api serves VISION's HTTP API and the bundled web app.
//
//	GET /api/v1/search?q=...&limit=20      title search (with rules; see below)
//	GET /api/v1/works/{id}                 one work
//	GET /api/v1/resolve/{id}?region=XX     availability manifest (JSON), or
//	                                       tier-by-tier Server-Sent Events when
//	                                       the request accepts text/event-stream
//	GET /api/v1/moments?q=...&region=XX    moment search (with rules)
//	GET /healthz                           liveness
//
// Searches and resolution accept ad-hoc rules (block_domain, block_creator,
// lang, type, year_from, year_to; see internal/rules). For a signed-in user
// their saved rules apply too: vetoes are unioned, never lifted. When strict
// results are sparse, "fallback" holds bands that each relax one named
// requirement. Accounts and the workspace are in workspace.go.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"vision/internal/catalog"
	"vision/internal/graph"
	"vision/internal/moments"
	"vision/internal/optout"
	"vision/internal/resolver"
	"vision/internal/rules"
	"vision/internal/timeline"
	"vision/internal/tmdb"
	"vision/internal/workspace"
)

// Works is the catalog read side the API needs.
type Works interface {
	SearchRules(ctx context.Context, q string, limit int, r rules.Rules) ([]catalog.Work, error)
	Get(ctx context.Context, id string) (catalog.Work, error)
}

// Resolver streams availability manifests.
type Resolver interface {
	Stream(ctx context.Context, workID, region string, emit func(resolver.Event) error) error
}

// OptOut is the Domain Rejection Registry.
type OptOut interface {
	Request(ctx context.Context, domain, reason string) (optout.Pending, error)
	Verify(ctx context.Context, domain string) (optout.Outcome, error)
}

// Moments is moment search (Phase 4).
type Moments interface {
	Search(ctx context.Context, q string, emb moments.QueryEmbedder, o moments.SearchOptions) ([]moments.Hit, bool, error)
}

// Config configures the server.
type Config struct {
	DefaultRegion string // used when a request has no region; default "US"
	Static        fs.FS  // web app files; nil disables the UI
	OptOut        OptOut // nil disables the opt-out endpoints
	Moments       Moments
	// Embedder embeds queries for semantic moment search; nil means lexical only.
	Embedder moments.QueryEmbedder
	// Reranker reorders moment-search candidates with a cross-encoder; nil
	// keeps the fused order.
	Reranker moments.Reranker
	// Auth and Workspace enable accounts; both nil keeps VISION login-free
	// with no workspace.
	Auth      Auth
	Workspace *workspace.Store
	// Graph enables "possibly the same work" and the review queue; Timeline
	// enables topic timelines (ADR 0009).
	Graph    *graph.Store
	Timeline *timeline.Builder
	// Invalidate drops cached manifests for works whose routes changed.
	Invalidate func(ctx context.Context, workIDs []string)
	// Lookup finds the video behind a page and Companions connects browser
	// extensions (ADR 0010); nil disables each.
	Lookup     PageLookup
	Companions Companions
}

// Server is the HTTP handler.
type Server struct {
	works   Works
	res     Resolver
	cfg     Config
	log     *slog.Logger
	mux     *http.ServeMux
	limiter *rateLimiter
}

// New builds the handler.
func New(works Works, res Resolver, cfg Config, log *slog.Logger) *Server {
	if cfg.DefaultRegion == "" {
		cfg.DefaultRegion = "US"
	}
	if log == nil {
		log = slog.Default()
	}
	s := &Server{works: works, res: res, cfg: cfg, log: log, mux: http.NewServeMux()}
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprintln(w, "ok")
	})
	s.mux.HandleFunc("GET /api/v1/search", s.search)
	s.mux.HandleFunc("GET /api/v1/works/{id}", s.work)
	s.mux.HandleFunc("GET /api/v1/resolve/{id}", s.resolve)
	if cfg.Moments != nil {
		s.mux.HandleFunc("GET /api/v1/moments", s.moments)
	}
	if cfg.Auth != nil && cfg.Workspace != nil {
		s.routeWorkspace()
	} else {
		s.mux.HandleFunc("GET /api/v1/me", s.me)
	}
	s.routeGraph()
	s.routeCompanion()
	if cfg.OptOut != nil {
		s.limiter = newRateLimiter(10, time.Minute)
		s.mux.HandleFunc("POST /api/v1/optout", s.optOutRequest)
		s.mux.HandleFunc("POST /api/v1/optout/verify", s.optOutVerify)
	}
	s.mux.HandleFunc("GET /api/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "not found")
	})
	if cfg.Static != nil {
		s.mux.Handle("GET /", http.FileServerFS(cfg.Static))
	}
	return s
}

// ServeHTTP adds security headers and request logging around the routes.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	// Thumbnails of open-web videos come from many hosts, so images may load
	// from any HTTPS origin; the app sets referrerpolicy="no-referrer" on them.
	h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' https:; "+
		"script-src 'self'; style-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'; "+
		// The Viewing Shell frames verified HTTPS players only; each frame is also sandboxed.
		"frame-src https:; media-src 'none'; object-src 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
	h.Set("X-Frame-Options", "DENY")

	start := time.Now()
	rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
	s.mux.ServeHTTP(rec, r)
	s.log.Info("http", "method", r.Method, "path", r.URL.Path, "status", rec.status, "dur", time.Since(start).Round(time.Millisecond))
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// Flush lets SSE flush through the recorder.
func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// workDTO is a work as the API returns it.
type workDTO struct {
	catalog.Work
	PosterURL string `json:"posterUrl,omitempty"`
}

func toDTO(w catalog.Work) workDTO {
	d := workDTO{Work: w}
	switch {
	case w.PosterPath != "":
		d.PosterURL = tmdb.ImageBaseURL + "w342" + w.PosterPath
	case strings.HasPrefix(w.ThumbnailURL, "https://"):
		d.PosterURL = w.ThumbnailURL
	}
	return d
}

// ---------- moment search ----------

func (s *Server) moments(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		writeError(w, http.StatusBadRequest, "missing q")
		return
	}
	region, ok := s.region(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "region must be an ISO 3166-1 alpha-2 code, such as US or TZ")
		return
	}
	rs, ok := s.requestRules(w, r)
	if !ok {
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	var emb moments.QueryEmbedder
	if s.cfg.Embedder != nil {
		emb = &memoEmbedder{inner: s.cfg.Embedder}
	}
	if route := r.URL.Query().Get("route"); route != "" {
		s.routeMoments(ctx, w, r, route, q, limit, emb)
		return
	}
	semantic := false
	hits, bands, err := rules.WithFallback(rs, func(x rules.Rules) ([]moments.Hit, error) {
		h, sem, err := s.cfg.Moments.Search(ctx, q, emb, moments.SearchOptions{Region: region, Limit: limit, Rules: x, Reranker: s.cfg.Reranker})
		semantic = semantic || sem
		return h, err
	}, func(h moments.Hit) string { return h.RouteID + "@" + strconv.Itoa(h.StartMs) })
	if err != nil {
		s.internal(w, r, err)
		return
	}
	if hits == nil {
		hits = []moments.Hit{}
	}
	if s.cfg.Auth != nil {
		w.Header().Set("Cache-Control", "private, no-store") // may reflect saved rules
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": hits, "semantic": semantic, "fallback": orEmpty(bands), "rules": rs})
}

// routeMoments searches inside one video (the browser companion's "search
// this video"). Rules do not filter it: the user is already watching.
func (s *Server) routeMoments(ctx context.Context, w http.ResponseWriter, r *http.Request, route, q string, limit int, emb moments.QueryEmbedder) {
	rs, ok := s.cfg.Moments.(RouteMoments)
	if !ok || !catalog.ValidID(route) {
		writeError(w, http.StatusNotFound, "unknown video")
		return
	}
	hits, semantic, err := rs.SearchRoute(ctx, route, q, emb, moments.SearchOptions{Limit: limit, Reranker: s.cfg.Reranker})
	if errors.Is(err, moments.ErrUnknownRoute) {
		writeError(w, http.StatusNotFound, "unknown video")
		return
	}
	if err != nil {
		s.internal(w, r, err)
		return
	}
	if hits == nil {
		hits = []moments.Hit{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": hits, "semantic": semantic, "route": route})
}

// RouteMoments is moment search inside one video.
type RouteMoments interface {
	SearchRoute(ctx context.Context, routeID, q string, emb moments.QueryEmbedder, o moments.SearchOptions) ([]moments.Hit, bool, error)
}

// ---------- opt-out registry ----------

type optOutBody struct {
	Domain string `json:"domain"`
	Reason string `json:"reason"`
}

// readOptOut enforces JSON (which a cross-site form cannot send without a CORS
// preflight), a small body, and the per-client rate limit.
func (s *Server) readOptOut(w http.ResponseWriter, r *http.Request) (optOutBody, bool) {
	var b optOutBody
	if !s.limiter.allow(clientIP(r)) {
		writeError(w, http.StatusTooManyRequests, "too many requests; try again in a minute")
		return b, false
	}
	if ct, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";"); strings.TrimSpace(ct) != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, "send application/json")
		return b, false
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&b); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return b, false
	}
	return b, true
}

func (s *Server) optOutRequest(w http.ResponseWriter, r *http.Request) {
	b, ok := s.readOptOut(w, r)
	if !ok {
		return
	}
	p, err := s.cfg.OptOut.Request(r.Context(), b.Domain, b.Reason)
	if errors.Is(err, optout.ErrInvalidDomain) {
		writeError(w, http.StatusBadRequest, "enter a registrable domain such as example.com")
		return
	}
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (s *Server) optOutVerify(w http.ResponseWriter, r *http.Request) {
	b, ok := s.readOptOut(w, r)
	if !ok {
		return
	}
	out, err := s.cfg.OptOut.Verify(r.Context(), b.Domain)
	switch {
	case errors.Is(err, optout.ErrInvalidDomain):
		writeError(w, http.StatusBadRequest, "enter a registrable domain such as example.com")
	case errors.Is(err, optout.ErrNoRequest):
		writeError(w, http.StatusNotFound, "no opt-out request for this domain; request one first")
	case err != nil:
		s.internal(w, r, err)
	default:
		writeJSON(w, http.StatusOK, out)
	}
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// rateLimiter is a fixed-window counter per client address.
type rateLimiter struct {
	mu     sync.Mutex
	limit  int
	window time.Duration
	now    func() time.Time
	hits   map[string]*windowCount
}

type windowCount struct {
	start time.Time
	n     int
}

func newRateLimiter(limit int, window time.Duration) *rateLimiter {
	return &rateLimiter{limit: limit, window: window, now: time.Now, hits: map[string]*windowCount{}}
}

func (l *rateLimiter) allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if len(l.hits) > 10000 { // bound memory: drop expired windows
		for k, c := range l.hits {
			if now.Sub(c.start) >= l.window {
				delete(l.hits, k)
			}
		}
	}
	c, ok := l.hits[key]
	if !ok || now.Sub(c.start) >= l.window {
		l.hits[key] = &windowCount{start: now, n: 1}
		return true
	}
	c.n++
	return c.n <= l.limit
}

func (s *Server) search(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		writeError(w, http.StatusBadRequest, "missing q")
		return
	}
	rs, ok := s.requestRules(w, r)
	if !ok {
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	works, bands, err := rules.WithFallback(rs, func(x rules.Rules) ([]workDTO, error) {
		ws, err := s.works.SearchRules(r.Context(), q, limit, x)
		out := make([]workDTO, 0, len(ws))
		for _, wk := range ws {
			out = append(out, toDTO(wk))
		}
		return out, err
	}, func(d workDTO) string { return d.ID })
	if err != nil {
		s.internal(w, r, err)
		return
	}
	if s.cfg.Auth != nil {
		w.Header().Set("Cache-Control", "private, no-store")
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": works, "fallback": orEmpty(bands), "rules": rs})
}

func (s *Server) work(w http.ResponseWriter, r *http.Request) {
	wk, err := s.works.Get(r.Context(), r.PathValue("id"))
	if errors.Is(err, catalog.ErrNotFound) {
		writeError(w, http.StatusNotFound, "work not found")
		return
	}
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toDTO(wk))
}

func (s *Server) region(r *http.Request) (string, bool) {
	region := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("region")))
	if region == "" {
		region = s.cfg.DefaultRegion
	}
	return region, catalog.ValidRegion(region)
}

func (s *Server) resolve(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !catalog.ValidID(id) {
		writeError(w, http.StatusNotFound, "work not found")
		return
	}
	region, ok := s.region(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "region must be an ISO 3166-1 alpha-2 code, such as US or TZ")
		return
	}
	rs, ok := s.requestRules(w, r)
	if !ok {
		return
	}
	if strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
		s.resolveStream(w, r, id, region, rs)
		return
	}

	var manifest resolver.Manifest
	err := s.res.Stream(r.Context(), id, region, func(e resolver.Event) error {
		if e.Type == "done" {
			manifest = filterEvent(e, rs).Data.(resolver.Manifest)
		}
		return nil
	})
	if errors.Is(err, catalog.ErrNotFound) {
		writeError(w, http.StatusNotFound, "work not found")
		return
	}
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, manifest)
}

// resolveStream sends one SSE event per resolver step. Event names: work,
// layer, done, and error (if resolution fails after the stream started).
func (s *Server) resolveStream(w http.ResponseWriter, r *http.Request, id, region string, rs rules.Rules) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	started := false
	err := s.res.Stream(r.Context(), id, region, func(e resolver.Event) error {
		if !started {
			h := w.Header()
			h.Set("Content-Type", "text/event-stream")
			h.Set("Cache-Control", "no-cache")
			h.Set("X-Accel-Buffering", "no") // disable proxy buffering (nginx)
			w.WriteHeader(http.StatusOK)
			started = true
		}
		data := filterEvent(e, rs).Data
		if wk, ok := data.(catalog.Work); ok {
			data = toDTO(wk)
		}
		if err := writeEvent(w, e.Type, data); err != nil {
			return err
		}
		flusher.Flush()
		return r.Context().Err()
	})
	switch {
	case err == nil:
	case !started && errors.Is(err, catalog.ErrNotFound):
		writeError(w, http.StatusNotFound, "work not found")
	case !started:
		s.internal(w, r, err)
	case errors.Is(err, context.Canceled):
		// client went away; nothing to send
	default:
		s.log.Error("resolve stream failed", "work", id, "err", err)
		writeEvent(w, "error", map[string]string{"error": "resolution failed"})
		flusher.Flush()
	}
}

func writeEvent(w http.ResponseWriter, name string, data any) error {
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, raw)
	return err
}

func (s *Server) internal(w http.ResponseWriter, r *http.Request, err error) {
	s.log.Error("request failed", "path", r.URL.Path, "err", err)
	writeError(w, http.StatusInternalServerError, "internal error")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// filterEvent drops routes on blocked domains from resolver events. Manifests
// are shared through the cache, so filtering builds new slices.
func filterEvent(e resolver.Event, rs rules.Rules) resolver.Event {
	if len(rs.BlockDomains) == 0 {
		return e
	}
	keep := func(in []resolver.Route) []resolver.Route {
		out := make([]resolver.Route, 0, len(in))
		for _, rt := range in {
			if !rs.DomainBlocked(rt.Domain) {
				out = append(out, rt)
			}
		}
		return out
	}
	switch d := e.Data.(type) {
	case resolver.Manifest:
		d.Routes = keep(d.Routes)
		e.Data = d
	case resolver.LayerEvent:
		d.Routes = keep(d.Routes)
		d.LayerStatus.Routes = len(d.Routes)
		e.Data = d
	}
	return e
}

func orEmpty[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}
