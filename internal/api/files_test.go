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
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/store"
)

func TestClientFilesReadOnlyRootAndSecretsDenyList(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := New(st, log)

	tmp := t.TempDir()
	agentDir := filepath.Join(tmp, "Video Editor")
	outsideDir := filepath.Join(tmp, "Outside")
	cbHome := filepath.Join(tmp, ".crewbell")
	_ = os.MkdirAll(filepath.Join(agentDir, ".ssh"), 0o755)
	_ = os.MkdirAll(outsideDir, 0o755)
	_ = os.MkdirAll(cbHome, 0o755)
	srv.SetHomeDir(cbHome)

	mdPath := filepath.Join(agentDir, "notes.md")
	imgPath := filepath.Join(agentDir, "thumb.png")
	envPath := filepath.Join(agentDir, ".env")
	sshPath := filepath.Join(agentDir, ".ssh", "id_ed25519")
	outPath := filepath.Join(outsideDir, "other.txt")
	hubKeyPath := filepath.Join(cbHome, "hub.key")

	_ = os.WriteFile(mdPath, []byte("# Hello\nWorld\n"), 0o644)
	pngBytes := makeAPITestPNG(t, color.RGBA{50, 120, 220, 255})
	_ = os.WriteFile(imgPath, pngBytes, 0o644)
	_ = os.WriteFile(envPath, []byte("SECRET=123\n"), 0o600)
	_ = os.WriteFile(sshPath, []byte("PRIVATE KEY\n"), 0o600)
	_ = os.WriteFile(outPath, []byte("outside\n"), 0o644)
	_ = os.WriteFile(hubKeyPath, []byte("deadbeef\n"), 0o600)

	ctx := context.Background()
	ag, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "Gemma-Thumbs", Space: "cave", Cwd: agentDir, Status: "online"})
	tok := "phone-files-tok"
	_, _ = st.CreateDevice(ctx, store.Device{
		Name:         "Pixel",
		TokenHash:    hashClientToken(tok),
		Capabilities: []string{"agents:read", "inbox:read"},
	})

	doClient := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7901"+path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// 1. Markdown view inside agent folder succeeds
	rr := doClient("/v1/client/files?path=" + url.QueryEscape(mdPath))
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200 for notes.md, got %d %s", rr.Code, rr.Body.String())
	}
	var viewResp map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &viewResp)
	if viewResp["kind"] != "markdown" || !strings.Contains(viewResp["text"].(string), "# Hello") {
		t.Fatalf("unexpected markdown view: %+v", viewResp)
	}

	// 2. Image view + raw download with sandbox CSP and nosniff
	rrImg := doClient("/v1/client/files?path=" + url.QueryEscape("thumb.png") + "&agent=" + ag.ID)
	if rrImg.Code != http.StatusOK {
		t.Fatalf("expected 200 for relative thumb.png, got %d %s", rrImg.Code, rrImg.Body.String())
	}
	var imgView map[string]any
	_ = json.Unmarshal(rrImg.Body.Bytes(), &imgView)
	if imgView["kind"] != "image" {
		t.Fatalf("expected kind=image, got %+v", imgView)
	}
	rrRaw := doClient("/v1/client/files/raw?path=" + url.QueryEscape(imgPath))
	if rrRaw.Code != http.StatusOK || rrRaw.Header().Get("Content-Type") != "image/png" ||
		!bytes.Equal(rrRaw.Body.Bytes(), pngBytes) ||
		!strings.Contains(rrRaw.Header().Get("Content-Security-Policy"), "sandbox") ||
		rrRaw.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("unexpected raw image response: code=%d ct=%q csp=%q len=%d", rrRaw.Code, rrRaw.Header().Get("Content-Type"), rrRaw.Header().Get("Content-Security-Policy"), rrRaw.Body.Len())
	}

	// 3. Directory listing hides .env and .ssh
	rrDir := doClient("/v1/client/files?path=" + url.QueryEscape(agentDir))
	if rrDir.Code != http.StatusOK {
		t.Fatalf("expected 200 for dir listing, got %d %s", rrDir.Code, rrDir.Body.String())
	}
	if strings.Contains(rrDir.Body.String(), ".env") || strings.Contains(rrDir.Body.String(), ".ssh") {
		t.Fatalf("dir listing leaked secret entries: %s", rrDir.Body.String())
	}

	// 4. Secrets deny-list and outside-root paths are all 403 Forbidden
	for _, blocked := range []string{envPath, sshPath, outPath, hubKeyPath, filepath.Join(agentDir, "..", "Outside", "other.txt")} {
		rrBlk := doClient("/v1/client/files?path=" + url.QueryEscape(blocked))
		if rrBlk.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for %s, got %d %s", blocked, rrBlk.Code, rrBlk.Body.String())
		}
		rrBlkRaw := doClient("/v1/client/files/raw?path=" + url.QueryEscape(blocked))
		if rrBlkRaw.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for raw %s, got %d %s", blocked, rrBlkRaw.Code, rrBlkRaw.Body.String())
		}
	}
}
