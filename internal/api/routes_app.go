package api

import (
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/crewbell/crewbell/internal/webui"
)

var ownerWebUIHandler = webui.Handler()

func (s *Server) configuredAppDir() string {
	return s.auth.configuredAppDir()
}

// handleRoot serves the phone PWA from app_dir for proxied (ts.net) requests,
// and the embedded owner Web UI for local (non-proxied) requests.
func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	if hasProxyHeaders(r) {
		s.servePhoneApp(w, r)
		return
	}
	ownerWebUIHandler.ServeHTTP(w, r)
}

func (s *Server) servePhoneApp(w http.ResponseWriter, r *http.Request) {
	appDir := s.configuredAppDir()
	if appDir == "" {
		writeErr(w, http.StatusForbidden, "phone app directory not configured")
		return
	}
	absDir, err := filepath.Abs(appDir)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "invalid app_dir")
		return
	}

	cleanURL := path.Clean("/" + r.URL.Path)
	if cleanURL == "/" || cleanURL == "/pair" {
		cleanURL = "/index.html"
	}
	relPath := strings.TrimPrefix(cleanURL, "/")
	target := filepath.Join(absDir, filepath.FromSlash(relPath))
	relCheck, err := filepath.Rel(absDir, target)
	if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}

	info, err := os.Stat(target)
	if err != nil || info.IsDir() {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}

	base := strings.ToLower(path.Base(cleanURL))
	if strings.HasSuffix(base, ".webmanifest") {
		w.Header().Set("Content-Type", "application/manifest+json")
	}
	if base == "index.html" || base == "sw.js" {
		w.Header().Set("Cache-Control", "no-cache")
	} else {
		w.Header().Set("Cache-Control", "public, max-age=300")
	}
	http.ServeFile(w, r, target)
}
