package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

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
	data, err := os.ReadFile(target)
	if err != nil {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}

	base := strings.ToLower(path.Base(cleanURL))
	if strings.HasSuffix(base, ".webmanifest") {
		w.Header().Set("Content-Type", "application/manifest+json")
	} else if ct := mime.TypeByExtension(filepath.Ext(base)); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	if base == "index.html" || base == "sw.js" {
		w.Header().Set("Cache-Control", "no-cache")
	} else {
		w.Header().Set("Cache-Control", "public, max-age=300")
	}
	sum := sha256.Sum256(data)
	w.Header().Set("ETag", `"`+hex.EncodeToString(sum[:16])+`"`)
	// Pass zero modtime so http.ServeContent uses our content ETag and omits Last-Modified,
	// ensuring phone PWA updates work even when app_dir contains files with older timestamps.
	http.ServeContent(w, r, base, time.Time{}, bytes.NewReader(data))
}
