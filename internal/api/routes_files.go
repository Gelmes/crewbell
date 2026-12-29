package api

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"unicode/utf8"
)

const (
	appFileTextMax = 1 << 20  // 1 MiB inline text preview
	appFileRawMax  = 20 << 20 // 20 MiB max raw download
	appFileListMax = 2000
)

var (
	fileDenyDirs = []string{
		".ssh", ".gnupg", ".aws", ".azure", ".kube", ".docker",
		".peerlink", ".crewbell", ".config/gh", ".password-store",
	}
	fileDenyPatterns = []*regexp.Regexp{
		regexp.MustCompile(`(?i)^\.env(\..*)?$`),
		regexp.MustCompile(`(?i)\.(pem|key|p12|pfx|kdbx|ppk|keystore|jks)$`),
		regexp.MustCompile(`(?i)^id_(rsa|dsa|ecdsa|ed25519)(\.pub)?$`),
		regexp.MustCompile(`(?i)^\.?credentials(\.json)?$`),
		regexp.MustCompile(`(?i)^\.netrc$`),
		regexp.MustCompile(`(?i)^_netrc$`),
		regexp.MustCompile(`(?i)^\.git-credentials$`),
		regexp.MustCompile(`(?i)^\.npmrc$`),
		regexp.MustCompile(`(?i)^\.pypirc$`),
		regexp.MustCompile(`(?i)^\.pgpass$`),
		regexp.MustCompile(`(?i)^secrets?\.(json|ya?ml|toml)$`),
		regexp.MustCompile(`(?i)^hub\.key$`),
		regexp.MustCompile(`(?i)^vapid\.json$`),
	}
	fileImageTypes = map[string]string{
		".png":  "image/png",
		".jpg":  "image/jpeg",
		".jpeg": "image/jpeg",
		".gif":  "image/gif",
		".webp": "image/webp",
		".bmp":  "image/bmp",
		".svg":  "image/svg+xml",
	}
	fileOtherTypes = map[string]string{
		".pdf":  "application/pdf",
		".json": "application/json",
		".html": "text/plain; charset=utf-8",
		".htm":  "text/plain; charset=utf-8",
	}
	gitBashDriveRe = regexp.MustCompile(`^/([a-zA-Z])/(.*)$`)
)

func (s *Server) routesFiles() {
	s.mux.HandleFunc("GET /v1/files", s.handleOwnerFileView)
	s.mux.HandleFunc("GET /v1/files/raw", s.handleOwnerFileRaw)
	s.mux.HandleFunc("GET /v1/client/files", s.handleClientFileView)
	s.mux.HandleFunc("GET /v1/client/files/raw", s.handleClientFileRaw)
}

func (s *Server) handleOwnerFileView(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	s.serveFileView(w, r)
}

func (s *Server) handleOwnerFileRaw(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	s.serveFileRaw(w, r)
}

func (s *Server) handleClientFileView(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := s.requireClient(w, r, "agents:read"); !ok {
		return
	}
	s.serveFileView(w, r)
}

func (s *Server) handleClientFileRaw(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := s.requireClient(w, r, "agents:read"); !ok {
		return
	}
	s.serveFileRaw(w, r)
}

type fileHTTPErr struct {
	code int
	msg  string
}

func (e fileHTTPErr) Error() string { return e.msg }

func normFilePath(p string) string {
	clean := filepath.Clean(p)
	if runtime.GOOS == "windows" {
		return strings.ToLower(clean)
	}
	return clean
}

func pathInsideRoot(realPath, root string) bool {
	np := normFilePath(realPath)
	nr := strings.TrimRight(normFilePath(root), string(os.PathSeparator))
	if np == nr {
		return true
	}
	return strings.HasPrefix(np, nr+string(os.PathSeparator))
}

func isSecretDenied(realPath string, denyAbs []string) bool {
	for _, d := range denyAbs {
		if d != "" && pathInsideRoot(realPath, d) {
			return true
		}
	}
	slash := "/" + strings.ToLower(filepath.ToSlash(filepath.Clean(realPath))) + "/"
	for _, dir := range fileDenyDirs {
		if strings.Contains(slash, "/"+dir+"/") {
			return true
		}
	}
	base := filepath.Base(realPath)
	for _, re := range fileDenyPatterns {
		if re.MatchString(base) {
			return true
		}
	}
	return false
}

func (s *Server) allowedFileRoots(agentHint string) (base string, roots []string, denyAbs []string) {
	seen := map[string]bool{}
	addRoot := func(dir string) {
		d := strings.TrimSpace(dir)
		if d == "" {
			return
		}
		info, err := os.Stat(d)
		if err != nil || !info.IsDir() {
			return
		}
		realDir, err := filepath.EvalSymlinks(d)
		if err != nil {
			realDir = filepath.Clean(d)
		}
		key := normFilePath(realDir)
		if !seen[key] {
			seen[key] = true
			roots = append(roots, realDir)
		}
	}
	if s.store != nil {
		if agents, err := s.store.ListAgents(""); err == nil {
			for _, a := range agents {
				if a.RetiredAt != 0 || strings.TrimSpace(a.Cwd) == "" {
					continue
				}
				addRoot(a.Cwd)
				if agentHint != "" && (strings.EqualFold(a.ID, agentHint) || strings.EqualFold(a.CanonicalName, agentHint)) {
					base = a.Cwd
				}
			}
		}
	}
	if s.homeDir != "" {
		if realHome, err := filepath.EvalSymlinks(s.homeDir); err == nil {
			denyAbs = append(denyAbs, realHome)
		} else {
			denyAbs = append(denyAbs, filepath.Clean(s.homeDir))
		}
	}
	return base, roots, denyAbs
}

func (s *Server) resolveAllowedFile(rawPath, agentHint string) (string, []string, []string, error) {
	q := strings.Trim(strings.TrimSpace(rawPath), `"'`+"`")
	if q == "" {
		return "", nil, nil, fileHTTPErr{http.StatusBadRequest, "path is required"}
	}
	if q == "~" || strings.HasPrefix(q, "~/") || strings.HasPrefix(q, `~\`) {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			q = filepath.Join(home, q[1:])
		}
	}
	if runtime.GOOS == "windows" {
		if m := gitBashDriveRe.FindStringSubmatch(q); len(m) == 3 {
			q = m[1] + `:\` + filepath.FromSlash(m[2])
		}
	}
	base, roots, denyAbs := s.allowedFileRoots(agentHint)
	if len(roots) == 0 {
		return "", nil, nil, fileHTTPErr{http.StatusForbidden, "no agent folders are configured"}
	}

	var candidates []string
	if filepath.IsAbs(q) {
		candidates = []string{q}
	} else {
		if base != "" {
			candidates = append(candidates, filepath.Join(base, q))
		}
		for _, r := range roots {
			candidates = append(candidates, filepath.Join(r, q))
		}
	}

	var realPath string
	for _, cand := range candidates {
		if _, err := os.Stat(cand); err == nil {
			rp, err := filepath.EvalSymlinks(cand)
			if err != nil {
				continue
			}
			realPath = filepath.Clean(rp)
			break
		}
	}
	if realPath == "" {
		return "", nil, nil, fileHTTPErr{http.StatusNotFound, "file not found"}
	}

	insideAny := false
	for _, r := range roots {
		if pathInsideRoot(realPath, r) {
			insideAny = true
			break
		}
	}
	if !insideAny {
		return "", nil, nil, fileHTTPErr{http.StatusForbidden, "outside agents' folders"}
	}
	if isSecretDenied(realPath, denyAbs) {
		return "", nil, nil, fileHTTPErr{http.StatusForbidden, "this file is on the deny-list (secrets)"}
	}
	return realPath, roots, denyAbs, nil
}

func detectFileKind(path string, head []byte) string {
	ext := strings.ToLower(filepath.Ext(path))
	if _, ok := fileImageTypes[ext]; ok {
		return "image"
	}
	if ext == ".pdf" {
		return "pdf"
	}
	checkLen := len(head)
	if checkLen > 8000 {
		checkLen = 8000
	}
	if bytes.IndexByte(head[:checkLen], 0) >= 0 {
		return "binary"
	}
	if ext == ".md" || ext == ".markdown" {
		return "markdown"
	}
	return "text"
}

func (s *Server) serveFileView(w http.ResponseWriter, r *http.Request) {
	rawPath := r.URL.Query().Get("path")
	agentHint := strings.TrimSpace(r.URL.Query().Get("agent"))
	if agentHint == "" {
		agentHint = strings.TrimSpace(r.URL.Query().Get("session"))
	}
	realPath, roots, denyAbs, err := s.resolveAllowedFile(rawPath, agentHint)
	if err != nil {
		var fe fileHTTPErr
		if errors.As(err, &fe) {
			writeErr(w, fe.code, fe.msg)
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	parent := filepath.Dir(realPath)
	var up any = nil
	if parent != realPath {
		for _, rt := range roots {
			if pathInsideRoot(parent, rt) {
				up = parent
				break
			}
		}
	}

	info, err := os.Stat(realPath)
	if err != nil {
		writeErr(w, http.StatusNotFound, "file not found")
		return
	}
	if info.IsDir() {
		ents, err := os.ReadDir(realPath)
		if err != nil {
			writeErr(w, http.StatusForbidden, "cannot list folder")
			return
		}
		type dirEntry struct {
			Name  string `json:"name"`
			Dir   bool   `json:"dir"`
			Size  *int64 `json:"size"`
			Mtime *int64 `json:"mtime"`
		}
		var visible []dirEntry
		for _, ent := range ents {
			full := filepath.Join(realPath, ent.Name())
			if isSecretDenied(full, denyAbs) {
				continue
			}
			var szPtr, mtPtr *int64
			isDir := ent.IsDir()
			if st, serr := ent.Info(); serr == nil {
				mt := st.ModTime().UnixMilli()
				mtPtr = &mt
				if !isDir {
					sz := st.Size()
					szPtr = &sz
				}
			}
			visible = append(visible, dirEntry{Name: ent.Name(), Dir: isDir, Size: szPtr, Mtime: mtPtr})
		}
		sort.Slice(visible, func(i, j int) bool {
			if visible[i].Dir != visible[j].Dir {
				return visible[i].Dir
			}
			return strings.ToLower(visible[i].Name) < strings.ToLower(visible[j].Name)
		})
		more := 0
		if len(visible) > appFileListMax {
			more = len(visible) - appFileListMax
			visible = visible[:appFileListMax]
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"path":    realPath,
			"kind":    "dir",
			"up":      up,
			"entries": nonNil(visible),
			"more":    more,
		})
		return
	}

	f, err := os.Open(realPath)
	if err != nil {
		writeErr(w, http.StatusForbidden, "cannot open file")
		return
	}
	defer f.Close()
	head, err := io.ReadAll(io.LimitReader(f, appFileTextMax))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	kind := detectFileKind(realPath, head)
	out := map[string]any{
		"path":  realPath,
		"kind":  kind,
		"up":    up,
		"size":  info.Size(),
		"mtime": info.ModTime().UnixMilli(),
	}
	if kind == "text" || kind == "markdown" {
		txt := string(head)
		if !utf8.ValidString(txt) {
			txt = strings.ToValidUTF8(txt, "\uFFFD")
		}
		out["text"] = strings.ReplaceAll(txt, "\r\n", "\n")
		out["truncated"] = info.Size() > appFileTextMax
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) serveFileRaw(w http.ResponseWriter, r *http.Request) {
	rawPath := r.URL.Query().Get("path")
	agentHint := strings.TrimSpace(r.URL.Query().Get("agent"))
	if agentHint == "" {
		agentHint = strings.TrimSpace(r.URL.Query().Get("session"))
	}
	realPath, _, _, err := s.resolveAllowedFile(rawPath, agentHint)
	if err != nil {
		var fe fileHTTPErr
		if errors.As(err, &fe) {
			writeErr(w, fe.code, fe.msg)
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	info, err := os.Stat(realPath)
	if err != nil || info.IsDir() {
		writeErr(w, http.StatusBadRequest, "not a file")
		return
	}
	if info.Size() > appFileRawMax {
		writeErr(w, http.StatusRequestEntityTooLarge, "file too large (max 20 MB)")
		return
	}
	data, err := os.ReadFile(realPath)
	if err != nil {
		writeErr(w, http.StatusForbidden, "cannot read file")
		return
	}
	ext := strings.ToLower(filepath.Ext(realPath))
	ct := fileImageTypes[ext]
	if ct == "" {
		ct = fileOtherTypes[ext]
	}
	if ct == "" {
		ct = "application/octet-stream"
	}
	disp := "attachment"
	if _, isImg := fileImageTypes[ext]; isImg || ext == ".pdf" {
		disp = "inline"
	}
	safeName := strings.NewReplacer(`"`, "_", `\`, "_", "\r", "_", "\n", "_").Replace(filepath.Base(realPath))
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Disposition", fmt.Sprintf(`%s; filename="%s"`, disp, safeName))
	w.Header().Set("Content-Security-Policy", "default-src 'none'; img-src 'self' data:; style-src 'unsafe-inline'; sandbox")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, no-cache")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}
