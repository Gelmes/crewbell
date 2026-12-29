package api

import (
	"bytes"
	"context"
	"encoding/json"
	"image/color"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/store"
)

func TestClientFilesSecurityHardening(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := New(st, log)
	srv.allowTempFileRootsForTest = true

	tmp := t.TempDir()
	projectsDir := filepath.Join(tmp, "Projects")
	agentDir := filepath.Join(projectsDir, "Video Editor")
	heldDir := filepath.Join(projectsDir, "Held Agent")
	outsideDir := filepath.Join(tmp, "Outside")
	cbHome := filepath.Join(tmp, ".crewbell")

	for _, d := range []string{
		filepath.Join(agentDir, ".ssh"),
		filepath.Join(agentDir, ".git"),
		filepath.Join(agentDir, ".claude"),
		filepath.Join(agentDir, "budget_app", "certs"),
		filepath.Join(agentDir, "Bank Statements"),
		filepath.Join(agentDir, "Finances"),
		heldDir,
		outsideDir,
		cbHome,
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	srv.SetHomeDir(cbHome)

	// Allowed files inside active agent folder
	mdPath := filepath.Join(agentDir, "notes.md")
	imgPath := filepath.Join(agentDir, "thumb.png")
	_ = os.WriteFile(mdPath, []byte("# Hello\nWorld\n"), 0o644)
	pngBytes := makeAPITestPNG(t, color.RGBA{50, 120, 220, 255})
	_ = os.WriteFile(imgPath, pngBytes, 0o644)

	// Held agent file, outside file, and parent-of-projects sibling file
	heldFile := filepath.Join(heldDir, "held_note.txt")
	outPath := filepath.Join(outsideDir, "other.txt")
	hubKeyPath := filepath.Join(cbHome, "hub.key")
	_ = os.WriteFile(heldFile, []byte("held secret\n"), 0o644)
	_ = os.WriteFile(outPath, []byte("outside\n"), 0o644)
	_ = os.WriteFile(hubKeyPath, []byte("deadbeef\n"), 0o600)

	// Secrets & disallowed types inside active agent folder (every item from Peers-Morgan review)
	deniedRelPaths := []string{
		".env",
		"prod.env",
		"secrets.env",
		".envrc",
		".ssh/id_ed25519",
		"server.key.bak",
		"id_rsa.bak",
		".anthropic_key",
		"keys.txt",
		"veo_key.txt",
		"tiktok_token_main.json",
		"tiktok_app.json",
		"youtube_client_secret.json",
		"youtube_token_fm.json",
		"google_token.json",
		"client_secret_12345.apps.googleusercontent.com.json",
		"service-account.json",
		"auth.json",
		"budget.db",
		"clients.db",
		"eStmt_2026_12.pdf",
		"Bank Statements/december.csv",
		"Finances/summary.txt",
		"server.crt",
		"my.cer",
		"budget_app/certs/ca.txt",
		".git/config",
		".claude/settings.local.json",
		"no_extension_file",
		"firebase-adminsdk.json",
		"privatekey.txt",
		"recovery-codes.txt",
		"2fa.txt",
		"cookies.json",
		"wallet.json",
		"env.txt",
	}
	for _, rel := range deniedRelPaths {
		full := filepath.Join(agentDir, filepath.FromSlash(rel))
		if err := os.WriteFile(full, []byte("sensitive"), 0o600); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	ctx := context.Background()
	ag, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "Gemma-Thumbs", Space: "cave", Cwd: agentDir, Status: "online"})
	// Held agent — must NOT be counted as an allowed root.
	_, _ = st.CreateAgent(ctx, store.Agent{CanonicalName: "Held-Copy", Space: "cave", Cwd: heldDir, Status: "held"})
	// Parent-of-projects agent — strictly contains Video Editor and Held Agent, must be refused.
	_, _ = st.CreateAgent(ctx, store.Agent{CanonicalName: "Projects-Parent", Space: "cave", Cwd: projectsDir, Status: "sleeping"})
	// Home-folder agent — must be refused.
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		_, _ = st.CreateAgent(ctx, store.Agent{CanonicalName: "Home-Agent", Space: "cave", Cwd: home, Status: "online"})
	}
	// Drive-root agent — must be refused.
	if runtime.GOOS == "windows" {
		_, _ = st.CreateAgent(ctx, store.Agent{CanonicalName: "Drive-Root", Space: "cave", Cwd: `C:\`, Status: "online"})
	}

	// Phone with default capabilities (NO files:read)
	defaultTok := "phone-default-tok"
	_, _ = st.CreateDevice(ctx, store.Device{
		Name:         "DefaultPhone",
		TokenHash:    hashClientToken(defaultTok),
		Capabilities: append([]string(nil), defaultClientCapabilities...),
	})

	// Phone explicitly granted files:read
	filesTok := "phone-files-tok"
	_, _ = st.CreateDevice(ctx, store.Device{
		Name:         "AuthorizedPhone",
		TokenHash:    hashClientToken(filesTok),
		Capabilities: []string{"inbox:read", "agents:read", "files:read"},
	})

	doClient := func(tok, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7901"+path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// 1. Phone WITHOUT files:read is refused (403) on both /v1/client/files and /v1/client/files/raw
	if rr := doClient(defaultTok, "/v1/client/files?path="+url.QueryEscape(mdPath)); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for phone without files:read, got %d %s", rr.Code, rr.Body.String())
	}
	if rr := doClient(defaultTok, "/v1/client/files/raw?path="+url.QueryEscape(imgPath)); rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for raw without files:read, got %d %s", rr.Code, rr.Body.String())
	}

	// 2. Phone WITH files:read can view allowed markdown & image inside active agent folder
	rr := doClient(filesTok, "/v1/client/files?path="+url.QueryEscape(mdPath))
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 for notes.md, got %d %s", rr.Code, rr.Body.String())
	}
	var viewResp map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &viewResp)
	if viewResp["kind"] != "markdown" || !strings.Contains(viewResp["text"].(string), "# Hello") {
		t.Fatalf("unexpected markdown view: %+v", viewResp)
	}
	rrImg := doClient(filesTok, "/v1/client/files?path="+url.QueryEscape("thumb.png")+"&agent="+ag.ID)
	if rrImg.Code != http.StatusOK {
		t.Fatalf("expected 200 for relative thumb.png, got %d %s", rrImg.Code, rrImg.Body.String())
	}
	rrRaw := doClient(filesTok, "/v1/client/files/raw?path="+url.QueryEscape(imgPath))
	if rrRaw.Code != http.StatusOK || rrRaw.Header().Get("Content-Type") != "image/png" ||
		!bytes.Equal(rrRaw.Body.Bytes(), pngBytes) ||
		!strings.Contains(rrRaw.Header().Get("Content-Security-Policy"), "sandbox") ||
		rrRaw.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("unexpected raw image response: code=%d ct=%q csp=%q len=%d", rrRaw.Code, rrRaw.Header().Get("Content-Type"), rrRaw.Header().Get("Content-Security-Policy"), rrRaw.Body.Len())
	}

	// 3. Directory listing hides all secrets and disallowed files
	rrDir := doClient(filesTok, "/v1/client/files?path="+url.QueryEscape(agentDir))
	if rrDir.Code != http.StatusOK {
		t.Fatalf("expected 200 for dir listing, got %d %s", rrDir.Code, rrDir.Body.String())
	}
	for _, hidden := range []string{".env", ".ssh", ".git", ".claude", "keys.txt", "budget.db", "tiktok_app.json", "no_extension_file"} {
		if strings.Contains(rrDir.Body.String(), `"`+hidden+`"`) {
			t.Fatalf("dir listing leaked secret/disallowed entry %q: %s", hidden, rrDir.Body.String())
		}
	}

	// 4. Every IG Poster secret, DB, cert, statement, dotdir, and extensionless file is 403
	for _, rel := range deniedRelPaths {
		full := filepath.Join(agentDir, filepath.FromSlash(rel))
		if rr := doClient(filesTok, "/v1/client/files?path="+url.QueryEscape(full)); rr.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for %s, got %d %s", rel, rr.Code, rr.Body.String())
		}
		if rr := doClient(filesTok, "/v1/client/files/raw?path="+url.QueryEscape(full)); rr.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for raw %s, got %d %s", rel, rr.Code, rr.Body.String())
		}
	}

	// 5. Held agent folder, parent-of-projects, outside folder, hub home, and drive/home roots are 403
	for _, blocked := range []string{
		heldFile,
		heldDir,
		projectsDir,
		outPath,
		hubKeyPath,
		filepath.Join(agentDir, "..", "Outside", "other.txt"),
	} {
		if rr := doClient(filesTok, "/v1/client/files?path="+url.QueryEscape(blocked)); rr.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for %s, got %d %s", blocked, rr.Code, rr.Body.String())
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if rr := doClient(filesTok, "/v1/client/files?path="+url.QueryEscape(home)); rr.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for home folder %s, got %d %s", home, rr.Code, rr.Body.String())
		}
	}

	// 6. UNC paths and Windows reserved device names return 403 immediately (no 21s SMB hang)
	uncAndDevicePaths := []string{
		"//192.0.2.1/share/x.png",
		`\\192.0.2.1\share\x.png`,
		`\\?\C:\Windows\win.ini`,
		`\\.\NUL`,
		filepath.Join(agentDir, "NUL"),
		filepath.Join(agentDir, "CON.txt"),
		filepath.Join(agentDir, "notes.md::$DATA"),
	}
	for _, p := range uncAndDevicePaths {
		start := time.Now()
		rr := doClient(filesTok, "/v1/client/files?path="+url.QueryEscape(p))
		elapsed := time.Since(start)
		if rr.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for UNC/device path %q, got %d %s", p, rr.Code, rr.Body.String())
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("UNC/device path %q took %v (must fail before any disk/network call)", p, elapsed)
		}
	}

	// 7. Windows NTFS junction pointing outside the agent root must NOT list or read outside files
	if runtime.GOOS == "windows" {
		juncPath := filepath.Join(agentDir, "escape_junc")
		cmd := exec.Command("cmd", "/C", "mklink", "/J", juncPath, outsideDir)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("create test junction failed: %v (%s)", err, string(out))
		}
		defer os.Remove(juncPath)

		rrJunc := doClient(filesTok, "/v1/client/files?path="+url.QueryEscape(juncPath))
		if rrJunc.Code != http.StatusForbidden {
			t.Fatalf("junction out of root must be 403 (not list outside dir), got %d %s", rrJunc.Code, rrJunc.Body.String())
		}
		rrJuncFile := doClient(filesTok, "/v1/client/files?path="+url.QueryEscape(filepath.Join(juncPath, "other.txt")))
		if rrJuncFile.Code != http.StatusForbidden {
			t.Fatalf("file through junction out of root must be 403, got %d %s", rrJuncFile.Code, rrJuncFile.Body.String())
		}
	}
}

func TestUnsafeFileRootRejectsHomeDriveAndAppData(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := New(st, log) // production mode: allowTempFileRootsForTest == false

	if home, err := os.UserHomeDir(); err == nil && home != "" {
		for _, bad := range []string{
			home,
			filepath.Dir(home),
			filepath.Join(home, "AppData"),
			filepath.Join(home, "AppData", "Roaming"),
			filepath.Join(home, "Documents", "Personal", "Projects"),
		} {
			if !srv.isUnsafeFileRoot(bad, nil) {
				t.Fatalf("expected isUnsafeFileRoot(%q) == true", bad)
			}
		}
	}
	if runtime.GOOS == "windows" {
		for _, bad := range []string{`C:\`, `D:\`, `C:\Windows`, `\\192.0.2.1\share`} {
			if !srv.isUnsafeFileRoot(bad, nil) {
				t.Fatalf("expected isUnsafeFileRoot(%q) == true", bad)
			}
		}
	}
}
