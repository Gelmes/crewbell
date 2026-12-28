package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/crewbell/crewbell/internal/store"
)

func (s *Server) routesAvatars() {
	s.mux.HandleFunc("GET /v1/agents/{id}/avatar", s.handleGetAgentAvatar)
	s.mux.HandleFunc("PUT /v1/agents/{id}/avatar", s.handleSetAgentAvatar)
	s.mux.HandleFunc("DELETE /v1/agents/{id}/avatar", s.handleDeleteAgentAvatar)
	s.mux.HandleFunc("POST /v1/avatars/import", s.handleImportAvatars)
	s.mux.HandleFunc("GET /v1/client/agents/{id}/avatar", s.handleClientGetAgentAvatar)
}

func (s *Server) serveAgentAvatar(w http.ResponseWriter, r *http.Request, id string) {
	av, err := s.store.GetAgentAvatar(id)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "avatar not found")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	etag := fmt.Sprintf(`"%s"`, av.SHA256)
	if inm := strings.TrimSpace(r.Header.Get("If-None-Match")); inm == etag || inm == "W/"+etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", av.ContentType)
	w.Header().Set("ETag", etag)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if v := strings.TrimSpace(r.URL.Query().Get("v")); v != "" && strings.HasPrefix(av.SHA256, v) {
		w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "private, max-age=300")
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(av.Data)
}

func (s *Server) handleGetAgentAvatar(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	s.serveAgentAvatar(w, r, r.PathValue("id"))
}

func (s *Server) handleClientGetAgentAvatar(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := s.requireClient(w, r, "agents:read"); !ok {
		return
	}
	s.serveAgentAvatar(w, r, r.PathValue("id"))
}

func (s *Server) handleSetAgentAvatar(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	id := r.PathValue("id")
	var body struct {
		Data   string `json:"data"`
		Avatar string `json:"avatar"`
	}
	// Allow up to 4 MiB JSON body so a 2 MiB base64-encoded image fits cleanly.
	dec := json.NewDecoder(io.LimitReader(r.Body, 4<<20))
	if err := dec.Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	raw := strings.TrimSpace(body.Data)
	if raw == "" {
		raw = strings.TrimSpace(body.Avatar)
	}
	imgBytes, _, err := store.DecodeAvatarInput(raw)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	updated, err := s.store.SetAgentAvatar(r.Context(), id, imgBytes)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "agent not found")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.log.Info("agent.avatar.set", "agent", updated.ID, "name", updated.CanonicalName, "bytes", len(imgBytes))
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleDeleteAgentAvatar(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	id := r.PathValue("id")
	if err := s.store.DeleteAgentAvatar(r.Context(), id); errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "agent not found")
		return
	} else if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.log.Info("agent.avatar.delete", "agent", id)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "agent_id": id})
}

func (s *Server) handleImportAvatars(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	var body struct {
		Dir       string `json:"dir"`
		Overwrite bool   `json:"overwrite"`
		DryRun    bool   `json:"dry_run"`
	}
	if err := readJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	dir := strings.TrimSpace(body.Dir)
	if dir == "" {
		writeErr(w, http.StatusBadRequest, "dir is required")
		return
	}
	rep, err := s.store.ImportAvatarsFromDir(r.Context(), dir, body.Overwrite, body.DryRun)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	s.log.Info("avatars.import", "dir", dir, "imported", len(rep.Imported), "skipped", len(rep.Skipped), "dry_run", body.DryRun)
	writeJSON(w, http.StatusOK, rep)
}
