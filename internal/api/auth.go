package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/crewbell/crewbell/internal/store"
)

const (
	sessionCookieName = "crewbell_session"
	sessionTTL        = 30 * 24 * time.Hour
)

// AuthGuard enforces localhost Host allowlist, Origin checks, JSON-only POSTs,
// hub key authentication, and owner browser session cookies (persisted in SQLite when attached).
type AuthGuard struct {
	hubKey   string
	store    *store.Store
	mu       sync.Mutex
	links    map[string]time.Time // one-time login token -> expires
	sessions map[string]time.Time // session cookie token -> expires
}

func NewAuthGuard(hubKey string) *AuthGuard {
	if hubKey == "" {
		hubKey = randomHex(24)
	}
	return &AuthGuard{
		hubKey:   hubKey,
		links:    make(map[string]time.Time),
		sessions: make(map[string]time.Time),
	}
}

// SetStore attaches a SQLite store so owner browser sessions survive hub restarts.
func (a *AuthGuard) SetStore(st *store.Store) {
	a.mu.Lock()
	a.store = st
	a.mu.Unlock()
}

func hashSessionToken(tok string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(tok)))
	return hex.EncodeToString(sum[:])
}

// LoadOrCreateHubKey loads <home>/hub.key or creates a new 0600 key if absent.
func LoadOrCreateHubKey(homeDir string) (string, error) {
	if homeDir == "" {
		return randomHex(24), nil
	}
	if err := os.MkdirAll(homeDir, 0o700); err != nil {
		return "", err
	}
	p := filepath.Join(homeDir, "hub.key")
	if b, err := os.ReadFile(p); err == nil {
		if k := strings.TrimSpace(string(b)); k != "" {
			return k, nil
		}
	}
	k := randomHex(24)
	if err := os.WriteFile(p, []byte(k+"\n"), 0o600); err != nil {
		return "", err
	}
	return k, nil
}

func (a *AuthGuard) HubKey() string { return a.hubKey }

// CheckTransport enforces Host allowlist, Origin match, and Content-Type: application/json on POST/PUT /v1/*.
// For /v1/client/*, supports CORS headers and OPTIONS preflight for localhost and configured origins.
func (a *AuthGuard) CheckTransport(w http.ResponseWriter, r *http.Request) bool {
	isClientAPI := strings.HasPrefix(r.URL.Path, "/v1/client/")
	isProxyablePath := isClientAPI || r.URL.Path == "/v1/health" || r.URL.Path == "/v1/pair"
	isProxyableApp := a.configuredAppDir() != "" && isProxiedAppPath(r)
	if hasProxyHeaders(r) {
		if !(isProxyablePath || isProxyableApp) {
			writeErr(w, http.StatusForbidden, "proxied requests are limited to client API and phone app")
			return false
		}
		if !a.isAllowedProxyHost(r.Host) {
			writeErr(w, http.StatusForbidden, "host not allowed")
			return false
		}
	} else if !isLocalHost(r.Host) && !(isProxyablePath && a.isAllowedProxyHost(r.Host)) {
		writeErr(w, http.StatusForbidden, "host not allowed")
		return false
	}
	if orig := strings.TrimSpace(r.Header.Get("Origin")); orig != "" {
		u, err := url.Parse(orig)
		allowed := err == nil && (isLocalHost(u.Host) || ((isProxyablePath || (isProxyableApp && (r.Method == http.MethodGet || r.Method == http.MethodHead))) && a.isAllowedClientOrigin(orig, r.Host)))
		if !allowed {
			writeErr(w, http.StatusForbidden, "cross-origin request refused")
			return false
		}
		if isProxyablePath {
			w.Header().Set("Access-Control-Allow-Origin", orig)
			w.Header().Set("Vary", "Origin")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-Crewbell-Key, Last-Event-ID")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Max-Age", "600")
		}
	}
	if isProxyablePath && r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return false
	}
	if (r.Method == http.MethodPost || r.Method == http.MethodPut) && strings.HasPrefix(r.URL.Path, "/v1/") {
		ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
		if !strings.HasPrefix(ct, "application/json") {
			writeErr(w, http.StatusUnsupportedMediaType, "Content-Type: application/json required")
			return false
		}
	}
	return true
}

func (a *AuthGuard) isAllowedClientOrigin(orig, reqHost string) bool {
	want := strings.TrimRight(strings.TrimSpace(orig), "/")
	if want == "" {
		return false
	}
	sources := []string{os.Getenv("CREWBELL_CLIENT_ORIGINS")}
	tailnetAnchors := []string{reqHost, os.Getenv("CREWBELL_PUBLIC_URL")}
	a.mu.Lock()
	st := a.store
	a.mu.Unlock()
	if st != nil {
		sources = append(sources, st.GetConfig("client_origins", ""))
		if pub := strings.TrimSpace(st.GetConfig("pair_base_url", "")); pub != "" {
			sources = append(sources, pub)
			tailnetAnchors = append(tailnetAnchors, pub)
		}
		if waOrig := strings.TrimSpace(st.GetConfig("webauthn_origin", "")); waOrig != "" {
			sources = append(sources, waOrig)
		}
	}
	if pub := strings.TrimSpace(os.Getenv("CREWBELL_PUBLIC_URL")); pub != "" {
		sources = append(sources, pub)
	}
	for _, raw := range sources {
		for _, part := range strings.Split(raw, ",") {
			p := strings.TrimRight(strings.TrimSpace(part), "/")
			if p == "" {
				continue
			}
			if u, err := url.Parse(p); err == nil && u.Scheme != "" && u.Host != "" {
				p = u.Scheme + "://" + u.Host
			}
			if strings.EqualFold(p, want) {
				return true
			}
		}
	}
	allowTailnet := true
	if st != nil {
		switch strings.ToLower(strings.TrimSpace(st.GetConfig("client_origins_tailnet", ""))) {
		case "false", "0", "off", "no":
			allowTailnet = false
		}
	}
	if allowTailnet {
		for _, anchor := range tailnetAnchors {
			if sameTailnetOrigin(want, anchor) {
				return true
			}
		}
	}
	return false
}

func tailnetSuffix(hostOrURL string) string {
	s := strings.TrimSpace(hostOrURL)
	if s == "" {
		return ""
	}
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil {
			return ""
		}
		s = u.Hostname()
	} else if h, _, err := net.SplitHostPort(s); err == nil {
		s = h
	}
	s = strings.Trim(strings.ToLower(s), "[].")
	labels := strings.Split(s, ".")
	if len(labels) < 4 || labels[len(labels)-2] != "ts" || labels[len(labels)-1] != "net" {
		return ""
	}
	return "." + strings.Join(labels[len(labels)-3:], ".")
}

func sameTailnetOrigin(orig, hostOrURL string) bool {
	suffix := tailnetSuffix(hostOrURL)
	if suffix == "" {
		return false
	}
	u, err := url.Parse(strings.TrimSpace(orig))
	if err != nil || !strings.EqualFold(u.Scheme, "https") {
		return false
	}
	host := strings.Trim(strings.ToLower(u.Hostname()), "[].")
	if !strings.HasSuffix(host, suffix) {
		return false
	}
	node := strings.TrimSuffix(host, suffix)
	return node != "" && !strings.Contains(node, ".")
}

func (a *AuthGuard) IsHubKey(r *http.Request) bool {
	got := strings.TrimSpace(r.Header.Get("X-Crewbell-Key"))
	if got == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(a.hubKey)) == 1
}

func (a *AuthGuard) HasValidCookie(r *http.Request) bool {
	c, err := r.Cookie(sessionCookieName)
	if err != nil || c.Value == "" {
		return false
	}
	now := time.Now()
	a.mu.Lock()
	exp, ok := a.sessions[c.Value]
	st := a.store
	if ok {
		if now.After(exp) {
			delete(a.sessions, c.Value)
			a.mu.Unlock()
			if st != nil {
				_ = st.DeleteOwnerSession(context.Background(), hashSessionToken(c.Value))
			}
			return false
		}
		a.mu.Unlock()
		return true
	}
	a.mu.Unlock()

	if st == nil {
		return false
	}
	expUnix, err := st.GetOwnerSessionExpiry(hashSessionToken(c.Value))
	if err != nil {
		return false
	}
	if now.Unix() > expUnix {
		_ = st.DeleteOwnerSession(context.Background(), hashSessionToken(c.Value))
		return false
	}
	a.mu.Lock()
	a.sessions[c.Value] = time.Unix(expUnix, 0)
	a.mu.Unlock()
	return true
}

func (a *AuthGuard) IsOwner(r *http.Request) bool {
	return a.IsHubKey(r) || a.HasValidCookie(r)
}

func (a *AuthGuard) MintOneTimeLink() string {
	tok := randomHex(20)
	a.mu.Lock()
	a.links[tok] = time.Now().Add(2 * time.Minute)
	a.mu.Unlock()
	return tok
}

func (a *AuthGuard) RedeemOneTimeLink(tok string) (string, bool) {
	a.mu.Lock()
	exp, ok := a.links[tok]
	delete(a.links, tok)
	if !ok || time.Now().After(exp) {
		a.mu.Unlock()
		return "", false
	}
	sess := randomHex(24)
	sessExp := time.Now().Add(sessionTTL)
	a.sessions[sess] = sessExp
	st := a.store
	a.mu.Unlock()

	if st != nil {
		_ = st.CreateOwnerSession(context.Background(), hashSessionToken(sess), sessExp.Unix())
	}
	return sess, true
}

func isProxiedAppPath(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	p := r.URL.Path
	return !strings.HasPrefix(p, "/v1/") && !strings.HasPrefix(p, "/api/") && !strings.HasPrefix(p, "/auth/")
}

func (a *AuthGuard) configuredAppDir() string {
	if env := strings.TrimSpace(os.Getenv("CREWBELL_APP_DIR")); env != "" {
		return env
	}
	a.mu.Lock()
	st := a.store
	a.mu.Unlock()
	if st == nil {
		return ""
	}
	return strings.TrimSpace(st.GetConfig("app_dir", ""))
}

func hasProxyHeaders(r *http.Request) bool {
	for _, h := range []string{"X-Forwarded-For", "X-Forwarded-Host", "Tailscale-User-Login", "Tailscale-User-Name"} {
		if strings.TrimSpace(r.Header.Get(h)) != "" {
			return true
		}
	}
	return false
}

func isLocalHost(hostport string) bool {
	if hostport == "" {
		return false
	}
	h := hostport
	if parsed, _, err := net.SplitHostPort(hostport); err == nil {
		h = parsed
	}
	h = strings.Trim(strings.ToLower(h), "[]")
	return h == "127.0.0.1" || h == "localhost" || h == "::1"
}

func (a *AuthGuard) isAllowedProxyHost(hostport string) bool {
	h := strings.TrimSpace(hostport)
	if h == "" {
		return false
	}
	hostname := h
	if parsed, _, err := net.SplitHostPort(h); err == nil {
		hostname = parsed
	}
	hostname = strings.Trim(strings.ToLower(hostname), "[]")
	// Tailscale Serve forwards the MagicDNS Host header (*.ts.net) over loopback to 127.0.0.1.
	if strings.HasSuffix(hostname, ".ts.net") && len(hostname) > len(".ts.net") {
		return true
	}
	if raw := strings.TrimSpace(os.Getenv("CREWBELL_ALLOWED_HOSTS")); raw != "" {
		for _, part := range strings.Split(raw, ",") {
			p := strings.ToLower(strings.TrimSpace(part))
			if p != "" && (p == strings.ToLower(h) || p == hostname) {
				return true
			}
		}
	}
	for _, candidate := range []string{os.Getenv("CREWBELL_PUBLIC_URL"), a.configuredPairBaseURL()} {
		if u, err := url.Parse(strings.TrimSpace(candidate)); err == nil && u.Host != "" {
			if strings.EqualFold(u.Host, h) || strings.EqualFold(u.Hostname(), hostname) {
				return true
			}
		}
	}
	return false
}

func (a *AuthGuard) configuredPairBaseURL() string {
	a.mu.Lock()
	st := a.store
	a.mu.Unlock()
	if st == nil {
		return ""
	}
	return strings.TrimSpace(st.GetConfig("pair_base_url", ""))
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
