package api

// Canonical graph review and topic timelines (BUILD-PLAN Phase 6; ADR 0009).
//
//	GET  /api/v1/works/{id}/related             "possibly the same work" (unconfirmed, scored)
//	GET  /api/v1/timeline?q=...&days=30         a topic's event timeline (rules apply)
//	GET  /api/v1/topics/{id}/timeline           a saved topic's timeline, marking what is new since the last visit
//	GET  /api/v1/review?offset=N                pending candidates, strongest first (admins)
//	POST /api/v1/review/{id}/confirm            merge, optionally {"relation": "..."} (admins)
//	POST /api/v1/review/{id}/reject             not the same work (admins)
//	GET  /api/v1/review/merges                  recent merges (admins)
//	POST /api/v1/review/merges/{absorbed}/undo  undo a merge (admins)

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"vision/internal/graph"
	"vision/internal/rules"
	"vision/internal/timeline"
)

func (s *Server) routeGraph() {
	if s.cfg.Graph != nil {
		s.mux.HandleFunc("GET /api/v1/works/{id}/related", s.related)
		if s.cfg.Auth != nil {
			s.mux.HandleFunc("GET /api/v1/review", s.admin(s.reviewQueue))
			s.mux.HandleFunc("POST /api/v1/review/{id}/confirm", s.admin(s.reviewConfirm))
			s.mux.HandleFunc("POST /api/v1/review/{id}/reject", s.admin(s.reviewReject))
			s.mux.HandleFunc("GET /api/v1/review/merges", s.admin(s.reviewMerges))
			s.mux.HandleFunc("POST /api/v1/review/merges/{id}/undo", s.admin(s.reviewUndo))
		}
	}
	if s.cfg.Timeline != nil {
		s.mux.HandleFunc("GET /api/v1/timeline", s.timeline)
		if s.cfg.Auth != nil && s.cfg.Workspace != nil {
			s.mux.HandleFunc("GET /api/v1/topics/{id}/timeline", s.signedIn(s.topicTimeline))
		}
	}
}

// admin wraps signedIn with the reviewer check.
func (s *Server) admin(h userHandler) http.HandlerFunc {
	return s.sessionOnly(func(w http.ResponseWriter, r *http.Request, uid string) {
		if !s.cfg.Auth.IsAdmin(r.Context(), uid) {
			writeError(w, http.StatusForbidden, "only reviewers can do this")
			return
		}
		h(w, r, uid)
	})
}

func (s *Server) related(w http.ResponseWriter, r *http.Request) {
	cs, err := s.cfg.Graph.PossiblySame(r.Context(), r.PathValue("id"))
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"possiblySame": orEmpty(cs)})
}

func (s *Server) reviewQueue(w http.ResponseWriter, r *http.Request, _ string) {
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	cs, total, err := s.cfg.Graph.Queue(r.Context(), 25, offset)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"total": total, "offset": offset, "candidates": orEmpty(cs)})
}

func (s *Server) graphError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, graph.ErrNotFound):
		writeError(w, http.StatusNotFound, "not found")
	case errors.Is(err, graph.ErrReviewed):
		writeError(w, http.StatusConflict, "already reviewed")
	case strings.HasPrefix(err.Error(), "graph: "):
		writeError(w, http.StatusBadRequest, strings.TrimPrefix(err.Error(), "graph: "))
	default:
		s.internal(w, r, err)
	}
}

func (s *Server) invalidate(ctx context.Context, ids ...string) {
	if s.cfg.Invalidate != nil {
		s.cfg.Invalidate(context.WithoutCancel(ctx), ids)
	}
}

func (s *Server) reviewConfirm(w http.ResponseWriter, r *http.Request, _ string) {
	var body struct {
		Relation string `json:"relation"`
	}
	if !decode(w, r, &body) {
		return
	}
	m, err := s.cfg.Graph.Confirm(r.Context(), r.PathValue("id"), body.Relation)
	if err != nil {
		s.graphError(w, r, err)
		return
	}
	s.invalidate(r.Context(), m.Survivor, m.Absorbed)
	s.log.Info("works merged", "survivor", m.Survivor, "absorbed", m.Absorbed, "relation", m.Relation)
	writeJSON(w, http.StatusOK, m)
}

func (s *Server) reviewReject(w http.ResponseWriter, r *http.Request, _ string) {
	var body struct{}
	if !decode(w, r, &body) {
		return
	}
	if err := s.cfg.Graph.Reject(r.Context(), r.PathValue("id")); err != nil {
		s.graphError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) reviewMerges(w http.ResponseWriter, r *http.Request, _ string) {
	ms, err := s.cfg.Graph.Aliases(r.Context(), 50)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"merges": ms})
}

func (s *Server) reviewUndo(w http.ResponseWriter, r *http.Request, _ string) {
	var body struct{}
	if !decode(w, r, &body) {
		return
	}
	m, err := s.cfg.Graph.Unmerge(r.Context(), r.PathValue("id"))
	if err != nil {
		s.graphError(w, r, err)
		return
	}
	s.invalidate(r.Context(), m.Survivor, m.Absorbed)
	s.log.Info("merge undone", "survivor", m.Survivor, "restored", m.Absorbed)
	writeJSON(w, http.StatusOK, m)
}

func (s *Server) timeline(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		writeError(w, http.StatusBadRequest, "missing q")
		return
	}
	rs, ok := s.requestRules(w, r)
	if !ok {
		return
	}
	days, _ := strconv.Atoi(r.URL.Query().Get("days"))
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	tl, err := s.cfg.Timeline.Build(ctx, q, timeline.Options{Days: days, Rules: rs})
	if err != nil {
		s.internal(w, r, err)
		return
	}
	if s.cfg.Auth != nil {
		w.Header().Set("Cache-Control", "private, no-store")
	}
	writeJSON(w, http.StatusOK, tl)
}

func (s *Server) topicTimeline(w http.ResponseWriter, r *http.Request, uid string) {
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	t, err := s.cfg.Workspace.Topic(ctx, uid, r.PathValue("id"))
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	p, err := s.cfg.Workspace.Profile(ctx, uid)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	days, _ := strconv.Atoi(r.URL.Query().Get("days"))
	tl, err := s.cfg.Timeline.Build(ctx, t.Query, timeline.Options{Days: days, Rules: rules.Merge(p.Rules, t.Rules), Since: t.LastViewedAt})
	if err != nil {
		s.internal(w, r, err)
		return
	}
	// The checkpoint moves only when the user has seen this timeline.
	if err := s.cfg.Workspace.TouchTopic(ctx, uid, t.ID); err != nil {
		s.log.Warn("topic checkpoint not saved", "err", err)
	}
	writeJSON(w, http.StatusOK, map[string]any{"topic": t, "timeline": tl})
}
