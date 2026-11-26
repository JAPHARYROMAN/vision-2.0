// Package api serves VISION's HTTP API and the bundled web app.
//
//	GET /api/v1/search?q=...&limit=20      title search
//	GET /api/v1/works/{id}                 one work
//	GET /api/v1/resolve/{id}?region=XX     availability manifest (JSON), or
//	                                       tier-by-tier Server-Sent Events when
//	                                       the request accepts text/event-stream
//	GET /healthz                           liveness
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"vision/internal/catalog"
	"vision/internal/resolver"
	"vision/internal/tmdb"
)

// Works is the catalog read side the API needs.
type Works interface {
	Search(ctx context.Context, q string, limit int) ([]catalog.Work, error)
	Get(ctx context.Context, id string) (catalog.Work, error)
}

// Resolver streams availability manifests.
type Resolver interface {
	Stream(ctx context.Context, workID, region string, emit func(resolver.Event) error) error
}

// Config configures the server.
type Config struct {
	DefaultRegion string // used when a request has no region; default "US"
	Static        fs.FS  // web app files; nil disables the UI
}

// Server is the HTTP handler.
type Server struct {
	works Works
	res   Resolver
	cfg   Config
	log   *slog.Logger
	mux   *http.ServeMux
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
	h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' https://image.tmdb.org; "+
		"script-src 'self'; style-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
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
	if w.PosterPath != "" {
		d.PosterURL = tmdb.ImageBaseURL + "w342" + w.PosterPath
	}
	return d
}

func (s *Server) search(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		writeError(w, http.StatusBadRequest, "missing q")
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	works, err := s.works.Search(r.Context(), q, limit)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	out := make([]workDTO, 0, len(works))
	for _, wk := range works {
		out = append(out, toDTO(wk))
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": out})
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
	if strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
		s.resolveStream(w, r, id, region)
		return
	}

	var manifest resolver.Manifest
	err := s.res.Stream(r.Context(), id, region, func(e resolver.Event) error {
		if e.Type == "done" {
			manifest = e.Data.(resolver.Manifest)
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
func (s *Server) resolveStream(w http.ResponseWriter, r *http.Request, id, region string) {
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
		data := e.Data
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
