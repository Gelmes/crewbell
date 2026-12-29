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

	"github.com/crewbell/crewbell/internal/store"
)

const (
	appFileTextMax = 1 << 20  // 1 MiB inline text preview
	appFileRawMax  = 20 << 20 // 20 MiB max raw download
	appFileListMax = 2000
)

var (
	// fileDenyDirSegments are denied whenever they appear as any path segment (case-insensitive).
	fileDenyDirSegments = map[string]bool{
		".ssh":            true,
		".gnupg":          true,
		".aws":            true,
		".azure":          true,
		".kube":           true,
		".docker":         true,
		".peerlink":       true,
		".crewbell":       true,
		".password-store": true,
		".git":            true,
		".claude":         true,
		".codex":          true,
		".gemini":         true,
		".railway":        true,
		"certs":           true,
		"finances":        true,
		"bank statements": true,
		"appdata":         true,
	}
	// fileDenyMultiSegments are multi-segment paths denied case-insensitively.
	fileDenyMultiSegments = []string{
		".config/gh",
		"github cli",
	}
	// fileDenySubstrings are denied whenever they appear in any path segment (case-insensitive).
	fileDenySubstrings = []string{
		"token",
		"secret",
		"credential",
		"password",
		"apikey",
		"api_key",
		"api-key",
		"oauth",
		"statement",
		"estmt",
		"service-account",
		"service_account",
		"adminsdk",
		"privatekey",
		"recovery",
		"2fa",
		"cookie",
		"wallet",
	}
	// fileDenyWholeWordKey matches "key" or "keys" as a whole word (bounded by non-alphanumeric chars),
	// catching veo_key.txt, keys.txt, .anthropic_key, server.key.bak, hub.key, etc.
	fileDenyWholeWordKey = regexp.MustCompile(`(?i)(^|[^a-z0-9])keys?([^a-z0-9]|$)`)

	// fileDenyPatterns match sensitive filenames (including .bak/.old/.orig/.tmp/~ backups).
	fileDenyPatterns = []*regexp.Regexp{
		regexp.MustCompile(`(?i)^\.env(\..*)?$`),
		regexp.MustCompile(`(?i)\.env(\.(bak|old|orig|tmp|save|local|prod|dev))?$`),
		regexp.MustCompile(`(?i)^env\.txt(\..*)?$`),
		regexp.MustCompile(`(?i)^\.envrc(\..*)?$`),
		regexp.MustCompile(`(?i)\.(pem|key|p12|pfx|kdbx|ppk|keystore|jks|crt|cer|der)(\.(bak|old|orig|tmp)|~)?$`),
		regexp.MustCompile(`(?i)\.(db|sqlite|sqlite3)(-(wal|shm))?(\.(bak|old|orig|tmp)|~)?$`),
		regexp.MustCompile(`(?i)-(wal|shm)$`),
		regexp.MustCompile(`(?i)^id_(rsa|dsa|ecdsa|ed25519)(\..*)?$`),
		regexp.MustCompile(`(?i)^auth\.json(\..*)?$`),
		regexp.MustCompile(`(?i)_app\.json(\..*)?$`),
		regexp.MustCompile(`(?i)^hosts\.ya?ml(\..*)?$`),
		regexp.MustCompile(`(?i)^\.netrc$`),
		regexp.MustCompile(`(?i)^_netrc$`),
		regexp.MustCompile(`(?i)^\.git-credentials$`),
		regexp.MustCompile(`(?i)^\.npmrc$`),
		regexp.MustCompile(`(?i)^\.pypirc$`),
		regexp.MustCompile(`(?i)^\.pgpass$`),
		regexp.MustCompile(`(?i)^vapid\.json(\..*)?$`),
	}

	// fileAllowedExts is the explicit allow-list of readable file extensions.
	// Files without an extension, databases, archives, certificates, and binaries are refused.
	fileAllowedExts = map[string]bool{
		// Images
		".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true, ".bmp": true, ".svg": true, ".ico": true,
		// Docs & plain text
		".md": true, ".markdown": true, ".txt": true, ".pdf": true, ".log": true, ".csv": true, ".tsv": true, ".rtf": true,
		// Source & structured text
		".go": true, ".py": true, ".js": true, ".mjs": true, ".cjs": true, ".ts": true, ".tsx": true, ".jsx": true,
		".html": true, ".htm": true, ".css": true, ".scss": true, ".json": true, ".yaml": true, ".yml": true,
		".toml": true, ".xml": true, ".sql": true, ".sh": true, ".ps1": true, ".bat": true, ".cmd": true,
		".rs": true, ".c": true, ".h": true, ".cpp": true, ".hpp": true, ".java": true, ".kt": true,
		".rb": true, ".php": true, ".swift": true, ".lua": true, ".r": true, ".ini": true, ".cfg": true, ".conf": true,
	}

	fileImageTypes = map[string]string{
		".png":  "image/png",
		".jpg":  "image/jpeg",
		".jpeg": "image/jpeg",
		".gif":  "image/gif",
		".webp": "image/webp",
		".bmp":  "image/bmp",
		".svg":  "image/svg+xml",
		".ico":  "image/x-icon",
	}
	fileOtherTypes = map[string]string{
		".pdf":  "application/pdf",
		".json": "application/json",
		".html": "text/plain; charset=utf-8",
		".htm":  "text/plain; charset=utf-8",
	}
	gitBashDriveRe = regexp.MustCompile(`^/([a-zA-Z])/(.*)$`)
	winDeviceNameRe = regexp.MustCompile(`(?i)^(con|prn|aux|nul|com[1-9]|lpt[1-9])(\.|$)`)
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
	s.serveFileView(w, r, nil)
}

func (s *Server) handleOwnerFileRaw(w http.ResponseWriter, r *http.Request) {
	if !s.requireOwner(w, r) {
		return
	}
	s.serveFileRaw(w, r, nil)
}

func (s *Server) handleClientFileView(w http.ResponseWriter, r *http.Request) {
	dev, _, ok := s.requireClient(w, r, "files:read")
	if !ok {
		return
	}
	s.serveFileView(w, r, &dev)
}

func (s *Server) handleClientFileRaw(w http.ResponseWriter, r *http.Request) {
	dev, _, ok := s.requireClient(w, r, "files:read")
	if !ok {
		return
	}
	s.serveFileRaw(w, r, &dev)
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
	if nr == "" {
		return false
	}
	if np == nr {
		return true
	}
	return strings.HasPrefix(np, nr+string(os.PathSeparator))
}

func pathStrictlyInsideRoot(child, parent string) bool {
	np := normFilePath(child)
	nr := strings.TrimRight(normFilePath(parent), string(os.PathSeparator))
	if nr == "" || np == nr {
		return false
	}
	return strings.HasPrefix(np, nr+string(os.PathSeparator))
}

func pathInsideAnyRoot(p string, roots []string) bool {
	for _, r := range roots {
		if pathInsideRoot(p, r) {
			return true
		}
	}
	return false
}

// isUNCOrDeviceRawPath rejects UNC paths, Win32 device namespaces (\\?\, \\.\),
// URLs, NUL bytes, NTFS alternate data streams, and Windows reserved device names
// purely by text BEFORE any disk or network syscall.
func isUNCOrDeviceRawPath(q string) bool {
	if q == "" || strings.ContainsRune(q, 0) {
		return true
	}
	// Reject any path starting with two slashes of either kind (UNC, \\?\, \\.\, //host/share).
	if len(q) >= 2 && (q[0] == '\\' || q[0] == '/') && (q[1] == '\\' || q[1] == '/') {
		return true
	}
	// Reject URL schemes (http://, https://, file://, smb://, etc.).
	if strings.Contains(q, "://") {
		return true
	}
	// Reject colons anywhere other than a Windows drive prefix (e.g. "C:\...") to block NTFS ADS ("::$DATA").
	for i := 0; i < len(q); i++ {
		if q[i] == ':' {
			if !(runtime.GOOS == "windows" && i == 1 && ((q[0] >= 'a' && q[0] <= 'z') || (q[0] >= 'A' && q[0] <= 'Z'))) {
				return true
			}
		}
	}
	// Reject Windows reserved device names (NUL, CON, PRN, AUX, COM1-9, LPT1-9) in any segment.
	parts := strings.FieldsFunc(q, func(r rune) bool { return r == '/' || r == '\\' })
	for _, seg := range parts {
		trimmed := strings.TrimRight(strings.TrimSpace(seg), ". ")
		if winDeviceNameRe.MatchString(trimmed) {
			return true
		}
	}
	return false
}

func isAllowedFileExt(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	if ext == "" {
		return false
	}
	return fileAllowedExts[ext]
}

func (s *Server) isSecretDeniedPath(realPath string, denyAbs []string) bool {
	if isUNCOrDeviceRawPath(realPath) {
		return true
	}
	for _, d := range denyAbs {
		if d != "" && pathInsideRoot(realPath, d) {
			return true
		}
	}
	checkPath := filepath.Clean(realPath)
	// In unit tests that use t.TempDir() (which lives under AppData\Local\Temp on Windows),
	// strip the os.TempDir() prefix before checking path segments so the test temp root itself
	// isn't falsely flagged as "appdata", while any AppData folder inside the agent root still is.
	if s != nil && s.allowTempFileRootsForTest && pathInsideRoot(checkPath, os.TempDir()) {
		if rel, err := filepath.Rel(os.TempDir(), checkPath); err == nil && !strings.HasPrefix(rel, "..") {
			checkPath = rel
		}
	}
	slash := strings.ToLower(filepath.ToSlash(checkPath))
	wrapped := "/" + strings.Trim(slash, "/") + "/"
	for _, multi := range fileDenyMultiSegments {
		if strings.Contains(wrapped, "/"+multi+"/") {
			return true
		}
	}
	parts := strings.Split(strings.Trim(slash, "/"), "/")
	for i, seg := range parts {
		if seg == "" {
			continue
		}
		// Skip Windows drive letter segment like "c:".
		if i == 0 && len(seg) == 2 && seg[1] == ':' {
			continue
		}
		if fileDenyDirSegments[seg] {
			return true
		}
		for _, sub := range fileDenySubstrings {
			if strings.Contains(seg, sub) {
				return true
			}
		}
		if fileDenyWholeWordKey.MatchString(seg) {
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

// isUnsafeFileRoot refuses drive/share roots, home or any parent of home, AppData,
// system directories, Crewbell/peerlink data dirs, and parent-of-projects containers.
func (s *Server) isUnsafeFileRoot(realDir string, allAgentRealCwds []string) bool {
	if isUNCOrDeviceRawPath(realDir) {
		return true
	}
	clean := filepath.Clean(realDir)
	// Refuse drive or filesystem roots (e.g. C:\, D:\, /).
	if filepath.Dir(clean) == clean {
		return true
	}
	if runtime.GOOS == "windows" {
		vol := filepath.VolumeName(clean)
		if vol == "" || len(strings.TrimRight(clean, `\/`)) <= len(vol) {
			return true
		}
	}

	// Refuse Crewbell's own home dir.
	if s.homeDir != "" && pathInsideRoot(clean, s.homeDir) {
		return true
	}

	// Refuse user home folder, any parent/ancestor of home, AppData, and broad personal container folders.
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		homeClean := filepath.Clean(home)
		if rp, err := filepath.EvalSymlinks(homeClean); err == nil {
			homeClean = filepath.Clean(rp)
		}
		// Home itself or any ancestor of home (e.g. C:\Users, C:\).
		if pathInsideRoot(homeClean, clean) {
			return true
		}
		// Broad container directories under home.
		broadContainers := []string{
			filepath.Join(homeClean, "Documents"),
			filepath.Join(homeClean, "Documents", "Personal"),
			filepath.Join(homeClean, "Documents", "Personal", "Projects"),
			filepath.Join(homeClean, "Projects"),
			filepath.Join(homeClean, "Desktop"),
			filepath.Join(homeClean, "Downloads"),
		}
		for _, bc := range broadContainers {
			if normFilePath(clean) == normFilePath(bc) {
				return true
			}
		}
		// Anything inside AppData (unless explicitly enabled for unit tests using t.TempDir()).
		appDataDir := filepath.Join(homeClean, "AppData")
		inTestTemp := s.allowTempFileRootsForTest && pathInsideRoot(clean, os.TempDir())
		if !inTestTemp && pathInsideRoot(clean, appDataDir) {
			return true
		}
	}
	if !s.allowTempFileRootsForTest || !pathInsideRoot(clean, os.TempDir()) {
		for _, envDir := range []string{os.Getenv("APPDATA"), os.Getenv("LOCALAPPDATA")} {
			if envDir != "" && pathInsideRoot(clean, envDir) {
				return true
			}
		}
		// Also refuse any path containing an AppData segment.
		for _, seg := range strings.Split(strings.ToLower(filepath.ToSlash(clean)), "/") {
			if seg == "appdata" {
				return true
			}
		}
	}

	// Refuse Windows system directories.
	if runtime.GOOS == "windows" {
		for _, sysDir := range []string{`C:\Windows`, `C:\Program Files`, `C:\Program Files (x86)`, `C:\ProgramData`} {
			if pathInsideRoot(clean, sysDir) {
				return true
			}
		}
	}

	// Refuse parent-of-projects folders: if this folder strictly contains another agent's folder,
	// it is a container (like Documents\Personal\Projects) rather than a single project folder.
	for _, other := range allAgentRealCwds {
		if other != "" && pathStrictlyInsideRoot(other, clean) {
			return true
		}
	}
	return false
}

func parseConfigDirList(raw string) []string {
	var out []string
	for _, part := range strings.FieldsFunc(raw, func(r rune) bool { return r == '\n' || r == '\r' || r == ';' }) {
		p := strings.TrimSpace(part)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func (s *Server) allowedFileRoots(agentHint string) (base string, roots []string, denyAbs []string) {
	seen := map[string]bool{}
	var allAgents []store.Agent
	var allRealCwds []string
	if s.store != nil {
		if list, err := s.store.ListAgents(""); err == nil {
			allAgents = list
			for _, a := range list {
				if a.RetiredAt != 0 || strings.TrimSpace(a.Cwd) == "" {
					continue
				}
				if isUNCOrDeviceRawPath(a.Cwd) {
					continue
				}
				if rp, err := filepath.EvalSymlinks(a.Cwd); err == nil {
					allRealCwds = append(allRealCwds, filepath.Clean(rp))
				} else {
					allRealCwds = append(allRealCwds, filepath.Clean(a.Cwd))
				}
			}
		}
	}

	addRoot := func(dir string, ownerOptIn bool) string {
		d := strings.TrimSpace(dir)
		if d == "" || isUNCOrDeviceRawPath(d) {
			return ""
		}
		info, err := os.Stat(d)
		if err != nil || !info.IsDir() {
			return ""
		}
		realDir, err := filepath.EvalSymlinks(d)
		if err != nil {
			realDir = filepath.Clean(d)
		}
		realDir = filepath.Clean(realDir)
		// Even owner opt-in cannot override drive/home/AppData bans; only parent-of-projects can be opted in.
		checkCwds := allRealCwds
		if ownerOptIn {
			checkCwds = nil
		}
		if s.isUnsafeFileRoot(realDir, checkCwds) {
			return ""
		}
		key := normFilePath(realDir)
		if !seen[key] {
			seen[key] = true
			roots = append(roots, realDir)
		}
		return realDir
	}

	for _, a := range allAgents {
		if a.RetiredAt != 0 || strings.TrimSpace(a.Cwd) == "" {
			continue
		}
		// Never include held agents' folders by default.
		if strings.EqualFold(strings.TrimSpace(a.Status), "held") {
			continue
		}
		realDir := addRoot(a.Cwd, false)
		if realDir != "" && agentHint != "" && (strings.EqualFold(a.ID, agentHint) || strings.EqualFold(a.CanonicalName, agentHint)) {
			base = realDir
		}
	}

	// Owner opt-in extra allowed folders (optional).
	if s.store != nil {
		for _, extra := range parseConfigDirList(s.store.GetConfig("file_allowed_roots", "")) {
			addRoot(extra, true)
		}
		for _, denied := range parseConfigDirList(s.store.GetConfig("file_denied_dirs", "")) {
			if isUNCOrDeviceRawPath(denied) {
				continue
			}
			if rp, err := filepath.EvalSymlinks(denied); err == nil {
				denyAbs = append(denyAbs, filepath.Clean(rp))
			} else {
				denyAbs = append(denyAbs, filepath.Clean(denied))
			}
		}
	}

	if s.homeDir != "" {
		if realHome, err := filepath.EvalSymlinks(s.homeDir); err == nil {
			denyAbs = append(denyAbs, filepath.Clean(realHome))
		} else {
			denyAbs = append(denyAbs, filepath.Clean(s.homeDir))
		}
	}
	return base, roots, denyAbs
}

// openAllowedFile validates rawPath lexically before any disk/network access,
// opens the target once, resolves its kernel final path from the open handle
// (closing junction escapes and TOCTOU swaps), and validates roots, deny-list, and allow-list.
func (s *Server) openAllowedFile(rawPath, agentHint string) (*os.File, os.FileInfo, string, []string, []string, error) {
	q := strings.Trim(strings.TrimSpace(rawPath), `"'`+"`")
	if q == "" {
		return nil, nil, "", nil, nil, fileHTTPErr{http.StatusBadRequest, "path is required"}
	}
	// Reject UNC, device namespaces, URLs, ADS, and reserved device names BEFORE any disk/network call.
	if isUNCOrDeviceRawPath(q) {
		return nil, nil, "", nil, nil, fileHTTPErr{http.StatusForbidden, "access denied"}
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
	if isUNCOrDeviceRawPath(q) {
		return nil, nil, "", nil, nil, fileHTTPErr{http.StatusForbidden, "access denied"}
	}

	base, roots, denyAbs := s.allowedFileRoots(agentHint)
	if len(roots) == 0 {
		return nil, nil, "", nil, nil, fileHTTPErr{http.StatusForbidden, "access denied"}
	}

	var candidates []string
	if filepath.IsAbs(q) {
		clean := filepath.Clean(q)
		// Lexical root check BEFORE touching the disk (prevents existence oracle and network/SMB probes).
		if !pathInsideAnyRoot(clean, roots) {
			return nil, nil, "", nil, nil, fileHTTPErr{http.StatusForbidden, "access denied"}
		}
		candidates = []string{clean}
	} else {
		if base != "" {
			c := filepath.Clean(filepath.Join(base, q))
			if pathInsideAnyRoot(c, roots) {
				candidates = append(candidates, c)
			}
		}
		for _, r := range roots {
			c := filepath.Clean(filepath.Join(r, q))
			if pathInsideAnyRoot(c, roots) {
				candidates = append(candidates, c)
			}
		}
		if len(candidates) == 0 {
			return nil, nil, "", nil, nil, fileHTTPErr{http.StatusForbidden, "access denied"}
		}
	}

	// Open handle first, then verify kernel-resolved final path on THAT handle.
	var (
		opened    *os.File
		finalPath string
	)
	for _, cand := range candidates {
		if isUNCOrDeviceRawPath(cand) || s.isSecretDeniedPath(cand, denyAbs) {
			return nil, nil, "", nil, nil, fileHTTPErr{http.StatusForbidden, "access denied"}
		}
		f, err := os.Open(cand)
		if err != nil {
			continue
		}
		fp, fpErr := finalPathFromFile(f)
		if fpErr != nil {
			_ = f.Close()
			return nil, nil, "", nil, nil, fileHTTPErr{http.StatusForbidden, "access denied"}
		}
		opened = f
		finalPath = filepath.Clean(fp)
		break
	}
	if opened == nil {
		// Return unified 403 so callers cannot probe whether files exist.
		return nil, nil, "", nil, nil, fileHTTPErr{http.StatusForbidden, "access denied"}
	}

	// Re-check final resolved path against UNC, roots, deny-list, and allow-list.
	if isUNCOrDeviceRawPath(finalPath) || !pathInsideAnyRoot(finalPath, roots) || s.isSecretDeniedPath(finalPath, denyAbs) {
		_ = opened.Close()
		return nil, nil, "", nil, nil, fileHTTPErr{http.StatusForbidden, "access denied"}
	}
	info, err := opened.Stat()
	if err != nil {
		_ = opened.Close()
		return nil, nil, "", nil, nil, fileHTTPErr{http.StatusForbidden, "access denied"}
	}
	if !info.IsDir() && !isAllowedFileExt(finalPath) {
		_ = opened.Close()
		return nil, nil, "", nil, nil, fileHTTPErr{http.StatusForbidden, "access denied"}
	}
	return opened, info, finalPath, roots, denyAbs, nil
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

func (s *Server) logClientFileRead(dev *store.Device, endpoint, rawPath string, status int) {
	if dev == nil || s.log == nil {
		return
	}
	s.log.Info("client.file_read", "device", dev.ID, "name", dev.Name, "endpoint", endpoint, "path", rawPath, "status", status)
}

func (s *Server) serveFileView(w http.ResponseWriter, r *http.Request, clientDev *store.Device) {
	rawPath := r.URL.Query().Get("path")
	agentHint := strings.TrimSpace(r.URL.Query().Get("agent"))
	if agentHint == "" {
		agentHint = strings.TrimSpace(r.URL.Query().Get("session"))
	}
	f, info, realPath, roots, denyAbs, err := s.openAllowedFile(rawPath, agentHint)
	if err != nil {
		var fe fileHTTPErr
		if errors.As(err, &fe) {
			s.logClientFileRead(clientDev, "view", rawPath, fe.code)
			writeErr(w, fe.code, fe.msg)
			return
		}
		s.logClientFileRead(clientDev, "view", rawPath, http.StatusInternalServerError)
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer f.Close()

	parent := filepath.Dir(realPath)
	var up any = nil
	if parent != realPath && pathInsideAnyRoot(parent, roots) {
		up = parent
	}

	if info.IsDir() {
		ents, err := f.ReadDir(-1)
		if err != nil {
			s.logClientFileRead(clientDev, "view", rawPath, http.StatusForbidden)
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
			if s.isSecretDeniedPath(full, denyAbs) {
				continue
			}
			isDir := ent.IsDir()
			if !isDir && !isAllowedFileExt(full) {
				continue
			}
			var szPtr, mtPtr *int64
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
		s.logClientFileRead(clientDev, "view", rawPath, http.StatusOK)
		writeJSON(w, http.StatusOK, map[string]any{
			"path":    realPath,
			"kind":    "dir",
			"up":      up,
			"entries": nonNil(visible),
			"more":    more,
		})
		return
	}

	head, err := io.ReadAll(io.LimitReader(f, appFileTextMax))
	if err != nil {
		s.logClientFileRead(clientDev, "view", rawPath, http.StatusInternalServerError)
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
	s.logClientFileRead(clientDev, "view", rawPath, http.StatusOK)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) serveFileRaw(w http.ResponseWriter, r *http.Request, clientDev *store.Device) {
	rawPath := r.URL.Query().Get("path")
	agentHint := strings.TrimSpace(r.URL.Query().Get("agent"))
	if agentHint == "" {
		agentHint = strings.TrimSpace(r.URL.Query().Get("session"))
	}
	f, info, realPath, _, _, err := s.openAllowedFile(rawPath, agentHint)
	if err != nil {
		var fe fileHTTPErr
		if errors.As(err, &fe) {
			s.logClientFileRead(clientDev, "raw", rawPath, fe.code)
			writeErr(w, fe.code, fe.msg)
			return
		}
		s.logClientFileRead(clientDev, "raw", rawPath, http.StatusInternalServerError)
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer f.Close()

	if info.IsDir() {
		s.logClientFileRead(clientDev, "raw", rawPath, http.StatusBadRequest)
		writeErr(w, http.StatusBadRequest, "not a file")
		return
	}
	if info.Size() > appFileRawMax {
		s.logClientFileRead(clientDev, "raw", rawPath, http.StatusRequestEntityTooLarge)
		writeErr(w, http.StatusRequestEntityTooLarge, "file too large (max 20 MB)")
		return
	}
	data, err := io.ReadAll(io.LimitReader(f, appFileRawMax+1))
	if err != nil {
		s.logClientFileRead(clientDev, "raw", rawPath, http.StatusForbidden)
		writeErr(w, http.StatusForbidden, "cannot read file")
		return
	}
	if int64(len(data)) > appFileRawMax {
		s.logClientFileRead(clientDev, "raw", rawPath, http.StatusRequestEntityTooLarge)
		writeErr(w, http.StatusRequestEntityTooLarge, "file too large (max 20 MB)")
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
	s.logClientFileRead(clientDev, "raw", rawPath, http.StatusOK)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}
