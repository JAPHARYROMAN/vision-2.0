package api

// Accounts and the personal workspace (BUILD-PLAN Phase 5; ADR 0008).
//
//	GET    /auth/login?return=/path          start OIDC sign-in
//	GET    /auth/callback                    finish sign-in
//	POST   /auth/logout                      end the session
//	GET    /api/v1/me                        {signedIn, profile}
//	PUT    /api/v1/me/rules                  save default rules
//	GET    /api/v1/me/export?format=json|markdown
//	DELETE /api/v1/me                        delete the account and everything in it
//	GET|POST        /api/v1/topics           saved topics
//	PUT|DELETE      /api/v1/topics/{id}
//	GET|POST        /api/v1/collections      queue and collections
//	GET|PATCH|DELETE /api/v1/collections/{id}
//	POST            /api/v1/collections/{id}/items
//	DELETE          /api/v1/collections/{id}/items/{item}
//	PUT             /api/v1/collections/{id}/order
//	GET|POST        /api/v1/notes            notes (?work= to filter)
//	PUT|DELETE      /api/v1/notes/{id}
//
// State-changing requests must be same-origin JSON; session cookies are
// HttpOnly and SameSite=Lax. Personal responses are never cached.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"vision/internal/auth"
	"vision/internal/rules"
	"vision/internal/workspace"
)

// Auth is the sign-in service.
type Auth interface {
	Login(w http.ResponseWriter, r *http.Request)
	Callback(w http.ResponseWriter, r *http.Request)
	Logout(w http.ResponseWriter, r *http.Request)
	User(r *http.Request) (string, error)
	ClearSession(w http.ResponseWriter)
	IsAdmin(ctx context.Context, userID string) bool
}

func (s *Server) routeWorkspace() {
	a := s.cfg.Auth
	s.mux.HandleFunc("GET /auth/login", a.Login)
	s.mux.HandleFunc("GET /auth/callback", a.Callback)
	s.mux.HandleFunc("POST /auth/logout", func(w http.ResponseWriter, r *http.Request) {
		if !auth.SameOrigin(r) {
			writeError(w, http.StatusForbidden, "cross-site request refused")
			return
		}
		a.Logout(w, r)
	})
	s.mux.HandleFunc("GET /api/v1/me", s.me)
	s.mux.HandleFunc("PUT /api/v1/me/rules", s.signedIn(s.putRules))
	s.mux.HandleFunc("GET /api/v1/me/export", s.sessionOnly(s.export))
	s.mux.HandleFunc("DELETE /api/v1/me", s.sessionOnly(s.deleteAccount))

	s.mux.HandleFunc("GET /api/v1/topics", s.signedIn(s.listTopics))
	s.mux.HandleFunc("POST /api/v1/topics", s.signedIn(s.saveTopic))
	s.mux.HandleFunc("PUT /api/v1/topics/{id}", s.signedIn(s.saveTopic))
	s.mux.HandleFunc("DELETE /api/v1/topics/{id}", s.signedIn(s.deleteTopic))

	s.mux.HandleFunc("GET /api/v1/collections", s.signedIn(s.listCollections))
	s.mux.HandleFunc("POST /api/v1/collections", s.signedIn(s.createCollection))
	s.mux.HandleFunc("GET /api/v1/collections/{id}", s.signedIn(s.getCollection))
	s.mux.HandleFunc("PATCH /api/v1/collections/{id}", s.signedIn(s.renameCollection))
	s.mux.HandleFunc("DELETE /api/v1/collections/{id}", s.signedIn(s.deleteCollection))
	s.mux.HandleFunc("POST /api/v1/collections/{id}/items", s.signedIn(s.addItem))
	s.mux.HandleFunc("DELETE /api/v1/collections/{id}/items/{item}", s.signedIn(s.removeItem))
	s.mux.HandleFunc("PUT /api/v1/collections/{id}/order", s.signedIn(s.reorder))

	s.mux.HandleFunc("GET /api/v1/notes", s.signedIn(s.listNotes))
	s.mux.HandleFunc("POST /api/v1/notes", s.signedIn(s.createNote))
	s.mux.HandleFunc("PUT /api/v1/notes/{id}", s.signedIn(s.updateNote))
	s.mux.HandleFunc("DELETE /api/v1/notes/{id}", s.signedIn(s.deleteNote))
}

type userHandler func(w http.ResponseWriter, r *http.Request, userID string)

// signedIn requires a session, and for state-changing methods a same-origin
// JSON request. Requests with a browser companion's bearer token are exempt
// from the same-origin check: they carry no cookie a forged request could
// borrow (ADR 0010).
func (s *Server) signedIn(h userHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodGet {
			if !auth.HasBearer(r) && !auth.SameOrigin(r) {
				writeError(w, http.StatusForbidden, "cross-site request refused")
				return
			}
			if ct, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";"); strings.TrimSpace(ct) != "application/json" {
				writeError(w, http.StatusUnsupportedMediaType, "send application/json")
				return
			}
		}
		uid, err := s.cfg.Auth.User(r)
		if err != nil {
			s.internal(w, r, err)
			return
		}
		if uid == "" {
			writeError(w, http.StatusUnauthorized, "sign in to use your workspace")
			return
		}
		h(w, r, uid)
	}
}

// userRules returns the signed-in user's saved rules, or none when signed
// out or accounts are disabled. Errors fall back to no saved rules, so search
// keeps working while the workspace is unavailable.
func (s *Server) userRules(r *http.Request) rules.Rules {
	if s.cfg.Auth == nil || s.cfg.Workspace == nil {
		return rules.Rules{}
	}
	uid, err := s.cfg.Auth.User(r)
	if err != nil || uid == "" {
		return rules.Rules{}
	}
	p, err := s.cfg.Workspace.Profile(r.Context(), uid)
	if err != nil {
		s.log.Warn("saved rules unavailable", "err", err)
		return rules.Rules{}
	}
	return p.Rules
}

// requestRules merges saved rules with ad-hoc ones from the query string.
func (s *Server) requestRules(w http.ResponseWriter, r *http.Request) (rules.Rules, bool) {
	adhoc, err := rules.FromQuery(r.URL.Query())
	if err != nil {
		writeError(w, http.StatusBadRequest, strings.TrimPrefix(err.Error(), "rules: "))
		return adhoc, false
	}
	return rules.Merge(s.userRules(r), adhoc), true
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return false
	}
	return true
}

// storeError maps workspace errors to responses.
func (s *Server) storeError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, workspace.ErrNotFound):
		writeError(w, http.StatusNotFound, "not found")
	case errors.Is(err, workspace.ErrInvalid):
		writeError(w, http.StatusBadRequest, strings.TrimPrefix(err.Error(), "workspace: "))
	case errors.Is(err, workspace.ErrLimit):
		writeError(w, http.StatusConflict, strings.TrimPrefix(err.Error(), "workspace: "))
	default:
		s.internal(w, r, err)
	}
}

// ---------- account ----------

func (s *Server) me(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.cfg.Auth == nil {
		writeJSON(w, http.StatusOK, map[string]any{"signedIn": false, "accounts": false})
		return
	}
	uid, err := s.cfg.Auth.User(r)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	if uid == "" {
		writeJSON(w, http.StatusOK, map[string]any{"signedIn": false, "accounts": true})
		return
	}
	p, err := s.cfg.Workspace.Profile(r.Context(), uid)
	if errors.Is(err, workspace.ErrNotFound) {
		s.cfg.Auth.ClearSession(w)
		writeJSON(w, http.StatusOK, map[string]any{"signedIn": false, "accounts": true})
		return
	}
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"signedIn": true, "accounts": true, "profile": p,
		"reviewer": s.cfg.Graph != nil && s.cfg.Auth.IsAdmin(r.Context(), uid)})
}

func (s *Server) putRules(w http.ResponseWriter, r *http.Request, uid string) {
	var body rules.Rules
	if !decode(w, r, &body) {
		return
	}
	saved, err := s.cfg.Workspace.SetRules(r.Context(), uid, body)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, saved)
}

func (s *Server) export(w http.ResponseWriter, r *http.Request, uid string) {
	e, err := s.cfg.Workspace.Export(r.Context(), uid)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	stamp := e.ExportedAt.Format("2006-01-02")
	switch r.URL.Query().Get("format") {
	case "", "json":
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="vision-workspace-%s.json"`, stamp))
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		enc.Encode(e)
	case "markdown", "md":
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="vision-workspace-%s.md"`, stamp))
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		fmt.Fprint(w, workspace.Markdown(e))
	default:
		writeError(w, http.StatusBadRequest, "format must be json or markdown")
	}
}

func (s *Server) deleteAccount(w http.ResponseWriter, r *http.Request, uid string) {
	var body struct {
		Confirm bool `json:"confirm"`
	}
	if !decode(w, r, &body) {
		return
	}
	if !body.Confirm {
		writeError(w, http.StatusBadRequest, `send {"confirm": true} to delete the account`)
		return
	}
	if err := s.cfg.Workspace.DeleteAccount(r.Context(), uid); err != nil {
		s.storeError(w, r, err)
		return
	}
	s.cfg.Auth.ClearSession(w)
	s.log.Info("account deleted") // no identifier is logged
	w.WriteHeader(http.StatusNoContent)
}

// ---------- topics ----------

func (s *Server) listTopics(w http.ResponseWriter, r *http.Request, uid string) {
	ts, err := s.cfg.Workspace.Topics(r.Context(), uid)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"topics": ts})
}

func (s *Server) saveTopic(w http.ResponseWriter, r *http.Request, uid string) {
	var t workspace.Topic
	if !decode(w, r, &t) {
		return
	}
	t.ID = r.PathValue("id")
	status := http.StatusOK
	if t.ID == "" {
		status = http.StatusCreated
	}
	t, err := s.cfg.Workspace.SaveTopic(r.Context(), uid, t)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	writeJSON(w, status, t)
}

func (s *Server) deleteTopic(w http.ResponseWriter, r *http.Request, uid string) {
	if err := s.cfg.Workspace.DeleteTopic(r.Context(), uid, r.PathValue("id")); err != nil {
		s.storeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---------- collections ----------

func (s *Server) listCollections(w http.ResponseWriter, r *http.Request, uid string) {
	cs, err := s.cfg.Workspace.Collections(r.Context(), uid)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"collections": cs})
}

// collectionID resolves the path id; "queue" names the user's queue.
func (s *Server) collectionID(r *http.Request, uid string) (string, error) {
	id := r.PathValue("id")
	if id == "queue" {
		return s.cfg.Workspace.QueueID(r.Context(), uid)
	}
	return id, nil
}

func (s *Server) createCollection(w http.ResponseWriter, r *http.Request, uid string) {
	var body struct {
		Name string `json:"name"`
	}
	if !decode(w, r, &body) {
		return
	}
	c, err := s.cfg.Workspace.CreateCollection(r.Context(), uid, body.Name)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, c)
}

func (s *Server) getCollection(w http.ResponseWriter, r *http.Request, uid string) {
	id, err := s.collectionID(r, uid)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	c, err := s.cfg.Workspace.Collection(r.Context(), uid, id)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (s *Server) renameCollection(w http.ResponseWriter, r *http.Request, uid string) {
	var body struct {
		Name string `json:"name"`
	}
	if !decode(w, r, &body) {
		return
	}
	if err := s.cfg.Workspace.RenameCollection(r.Context(), uid, r.PathValue("id"), body.Name); err != nil {
		s.storeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) deleteCollection(w http.ResponseWriter, r *http.Request, uid string) {
	if err := s.cfg.Workspace.DeleteCollection(r.Context(), uid, r.PathValue("id")); err != nil {
		s.storeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) addItem(w http.ResponseWriter, r *http.Request, uid string) {
	var t workspace.Target
	if !decode(w, r, &t) {
		return
	}
	id, err := s.collectionID(r, uid)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	it, err := s.cfg.Workspace.AddItem(r.Context(), uid, id, t)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, it)
}

func (s *Server) removeItem(w http.ResponseWriter, r *http.Request, uid string) {
	id, err := s.collectionID(r, uid)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	if err := s.cfg.Workspace.RemoveItem(r.Context(), uid, id, r.PathValue("item")); err != nil {
		s.storeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) reorder(w http.ResponseWriter, r *http.Request, uid string) {
	var body struct {
		IDs []string `json:"ids"`
	}
	if !decode(w, r, &body) {
		return
	}
	id, err := s.collectionID(r, uid)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	if err := s.cfg.Workspace.Reorder(r.Context(), uid, id, body.IDs); err != nil {
		s.storeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---------- notes ----------

func (s *Server) listNotes(w http.ResponseWriter, r *http.Request, uid string) {
	ns, err := s.cfg.Workspace.Notes(r.Context(), uid, r.URL.Query().Get("work"))
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"notes": ns})
}

func (s *Server) createNote(w http.ResponseWriter, r *http.Request, uid string) {
	var in workspace.NoteInput
	if !decode(w, r, &in) {
		return
	}
	n, err := s.cfg.Workspace.CreateNote(r.Context(), uid, in)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, n)
}

func (s *Server) updateNote(w http.ResponseWriter, r *http.Request, uid string) {
	var body struct {
		Body    string `json:"body"`
		StartMs *int   `json:"startMs"`
	}
	if !decode(w, r, &body) {
		return
	}
	n, err := s.cfg.Workspace.UpdateNote(r.Context(), uid, r.PathValue("id"), body.Body, body.StartMs)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, n)
}

func (s *Server) deleteNote(w http.ResponseWriter, r *http.Request, uid string) {
	if err := s.cfg.Workspace.DeleteNote(r.Context(), uid, r.PathValue("id")); err != nil {
		s.storeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// memoEmbedder embeds one query once per request, since fallback bands rerun
// the same search with different rules.
type memoEmbedder struct {
	inner interface {
		Query(ctx context.Context, q string) ([]float32, error)
	}
	q   string
	vec []float32
	err error
	at  time.Time
}

func (m *memoEmbedder) Query(ctx context.Context, q string) ([]float32, error) {
	if !m.at.IsZero() && m.q == q {
		return m.vec, m.err
	}
	m.q, m.at = q, time.Now()
	m.vec, m.err = m.inner.Query(ctx, q)
	return m.vec, m.err
}
