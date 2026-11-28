package api

// The browser companion (BUILD-PLAN Phase 7; ADR 0010).
//
//	GET    /api/v1/pages/lookup?url=...       the indexed video behind a page, and whether
//	                                          the user's rules block it (no sign-in needed)
//	GET    /api/v1/moments?route=<id>&q=...   moment search inside one video
//	POST   /api/v1/me/companions              connect an extension (browser session only)
//	GET    /api/v1/me/companions              list connected extensions
//	DELETE /api/v1/me/companions/{id}         disconnect one; "current" is the calling token
//
// The extension authenticates with "Authorization: Bearer". Such requests
// ignore cookies, so they need no same-origin check, but they cannot delete
// the account, export it, connect further extensions or review the graph.

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"vision/internal/auth"
	"vision/internal/catalog"
	"vision/internal/lookup"
	"vision/internal/rules"
)

// Companions manages connected browser extensions.
type Companions interface {
	CreateCompanion(ctx context.Context, userID, label string) (auth.Companion, string, error)
	Companions(ctx context.Context, r *http.Request, userID string) ([]auth.Companion, error)
	RevokeCompanion(ctx context.Context, r *http.Request, userID, id string) error
}

// PageLookup finds the indexed video behind a page.
type PageLookup interface {
	Route(ctx context.Context, pageURL string) (lookup.Route, error)
}

func (s *Server) routeCompanion() {
	if s.cfg.Lookup != nil {
		s.mux.HandleFunc("GET /api/v1/pages/lookup", s.pageLookup)
	}
	if s.cfg.Companions == nil || s.cfg.Auth == nil || s.cfg.Workspace == nil {
		return
	}
	s.mux.HandleFunc("POST /api/v1/me/companions", s.sessionOnly(s.createCompanion))
	s.mux.HandleFunc("GET /api/v1/me/companions", s.signedIn(s.listCompanions))
	s.mux.HandleFunc("DELETE /api/v1/me/companions/{id}", s.signedIn(s.revokeCompanion))
}

// sessionOnly is signedIn for actions a browser companion token may not take.
func (s *Server) sessionOnly(h userHandler) http.HandlerFunc {
	return s.signedIn(func(w http.ResponseWriter, r *http.Request, uid string) {
		if auth.HasBearer(r) {
			writeError(w, http.StatusForbidden, "this needs the VISION website; the browser companion cannot do it")
			return
		}
		h(w, r, uid)
	})
}

type pageLookupDTO struct {
	Known   bool          `json:"known"`
	Route   *lookup.Route `json:"route,omitempty"`
	Domain  string        `json:"domain"`
	Blocked bool          `json:"blocked"`
	Reason  string        `json:"reason,omitempty"`
}

func (s *Server) pageLookup(w http.ResponseWriter, r *http.Request) {
	raw := strings.TrimSpace(r.URL.Query().Get("url"))
	u, err := url.Parse(raw)
	if raw == "" || len(raw) > 2048 || err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" {
		writeError(w, http.StatusBadRequest, "url must be an http(s) page address")
		return
	}
	// The answer depends on saved rules and the page is personal context.
	w.Header().Set("Cache-Control", "private, no-store")
	rs := s.userRules(r)
	out := pageLookupDTO{Domain: strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")}
	route, err := s.cfg.Lookup.Route(r.Context(), raw)
	switch {
	case err == nil:
		out.Known, out.Route, out.Domain = true, &route, route.Domain
	case !errors.Is(err, lookup.ErrNotIndexed):
		s.internal(w, r, err)
		return
	}
	switch {
	case rs.DomainBlocked(out.Domain):
		out.Blocked, out.Reason = true, "You blocked "+out.Domain+" in your rules."
	case out.Route != nil && creatorBlocked(rs, out.Route.Creator):
		out.Blocked, out.Reason = true, "You blocked this creator in your rules."
	}
	writeJSON(w, http.StatusOK, out)
}

func creatorBlocked(rs rules.Rules, creator string) bool {
	creator = strings.ToLower(strings.TrimSpace(creator))
	if creator == "" {
		return false
	}
	for _, b := range rs.BlockCreators {
		if b == creator {
			return true
		}
	}
	return false
}

func (s *Server) createCompanion(w http.ResponseWriter, r *http.Request, uid string) {
	var body struct {
		Label string `json:"label"`
	}
	if !decode(w, r, &body) {
		return
	}
	c, token, err := s.cfg.Companions.CreateCompanion(r.Context(), uid, body.Label)
	if errors.Is(err, auth.ErrCompanionLimit) {
		writeError(w, http.StatusConflict, strings.TrimPrefix(err.Error(), "auth: "))
		return
	}
	if err != nil {
		s.internal(w, r, err)
		return
	}
	// The token is shown once: only its hash is kept.
	writeJSON(w, http.StatusCreated, map[string]any{"companion": c, "token": token})
}

func (s *Server) listCompanions(w http.ResponseWriter, r *http.Request, uid string) {
	cs, err := s.cfg.Companions.Companions(r.Context(), r, uid)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"companions": cs})
}

func (s *Server) revokeCompanion(w http.ResponseWriter, r *http.Request, uid string) {
	id := r.PathValue("id")
	if auth.HasBearer(r) && id != "current" {
		writeError(w, http.StatusForbidden, "the browser companion can only disconnect itself")
		return
	}
	if id != "current" && !catalog.ValidID(id) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	err := s.cfg.Companions.RevokeCompanion(r.Context(), r, uid, id)
	if errors.Is(err, auth.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if err != nil {
		s.internal(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
