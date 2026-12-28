package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/store"
)

func makeAPITestPNG(t *testing.T, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func TestAvatarAPIOwnerClientAndImport(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := New(st, log)
	key := srv.HubKey()

	pngBytes := makeAPITestPNG(t, color.RGBA{200, 75, 36, 255})
	dataURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(pngBytes)

	// 1. Create agent with inline avatar API field
	createPayload, _ := json.Marshal(map[string]any{
		"canonical_name": "Ken Johnson",
		"space":          "projects",
		"avatar":         dataURL,
	})
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/agents", bytes.NewReader(createPayload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Crewbell-Key", key)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create agent with avatar failed: %d %s", rec.Code, rec.Body.String())
	}
	var ken store.Agent
	_ = json.Unmarshal(rec.Body.Bytes(), &ken)
	if !strings.HasPrefix(ken.AvatarURL, "/v1/agents/"+ken.ID+"/avatar?v=") {
		t.Fatalf("expected owner avatar_url, got %q", ken.AvatarURL)
	}

	// 2. Fetch avatar image via owner endpoint + ETag 304
	getReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7901"+ken.AvatarURL, nil)
	getReq.Header.Set("X-Crewbell-Key", key)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, getReq)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/png" || !bytes.Equal(rec.Body.Bytes(), pngBytes) {
		t.Fatalf("GET avatar failed: code=%d ct=%q len=%d", rec.Code, rec.Header().Get("Content-Type"), rec.Body.Len())
	}
	etag := rec.Header().Get("ETag")
	get304 := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7901"+ken.AvatarURL, nil)
	get304.Header.Set("X-Crewbell-Key", key)
	get304.Header.Set("If-None-Match", etag)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, get304)
	if rec.Code != http.StatusNotModified {
		t.Fatalf("expected 304 Not Modified, got %d", rec.Code)
	}

	// 3. Inbox item includes agent_avatar_url
	_, err = st.CreateInboxItem(context.Background(), store.InboxItem{
		Kind:    "question",
		AgentID: ken.ID,
		Space:   "projects",
		Title:   "Ship avatars?",
	})
	if err != nil {
		t.Fatalf("create inbox item: %v", err)
	}
	inboxReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7901/v1/inbox?status=open", nil)
	inboxReq.Header.Set("X-Crewbell-Key", key)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, inboxReq)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), ken.AvatarURL) {
		t.Fatalf("expected inbox item to include agent_avatar_url %q, got %d %s", ken.AvatarURL, rec.Code, rec.Body.String())
	}

	// 4. Client API exposes /v1/client/agents/{id}/avatar and serves PNG with client token
	tok := "test-phone-token"
	_, err = st.CreateDevice(context.Background(), store.Device{
		Name:         "Pixel",
		TokenHash:    hashClientToken(tok),
		Capabilities: []string{"agents:read", "inbox:read"},
	})
	if err != nil {
		t.Fatalf("create device: %v", err)
	}
	cAgentsReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7901/v1/client/agents", nil)
	cAgentsReq.Header.Set("Authorization", "Bearer "+tok)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, cAgentsReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("client agents failed: %d %s", rec.Code, rec.Body.String())
	}
	var cAgentsResp struct {
		Agents []store.Agent `json:"agents"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &cAgentsResp)
	if len(cAgentsResp.Agents) != 1 || !strings.HasPrefix(cAgentsResp.Agents[0].AvatarURL, "/v1/client/agents/"+ken.ID+"/avatar?v=") {
		t.Fatalf("expected client avatar_url, got %+v", cAgentsResp.Agents)
	}
	cAvReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7901"+cAgentsResp.Agents[0].AvatarURL, nil)
	cAvReq.Header.Set("Authorization", "Bearer "+tok)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, cAvReq)
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), pngBytes) {
		t.Fatalf("client GET avatar failed: code=%d len=%d", rec.Code, rec.Body.Len())
	}

	// 5. PATCH /v1/agents/{id} with empty avatar clears it, then POST /v1/avatars/import restores it
	clearReq := httptest.NewRequest(http.MethodPatch, "http://127.0.0.1:7901/v1/agents/"+ken.ID, bytes.NewBufferString(`{"avatar":""}`))
	clearReq.Header.Set("Content-Type", "application/json")
	clearReq.Header.Set("X-Crewbell-Key", key)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, clearReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH clear avatar failed: %d %s", rec.Code, rec.Body.String())
	}
	check404 := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7901/v1/agents/"+ken.ID+"/avatar", nil)
	check404.Header.Set("X-Crewbell-Key", key)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, check404)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after clearing avatar, got %d", rec.Code)
	}

	dir := t.TempDir()
	png2 := makeAPITestPNG(t, color.RGBA{20, 140, 220, 255})
	if err := os.WriteFile(filepath.Join(dir, "ken-johnson.png"), png2, 0o644); err != nil {
		t.Fatal(err)
	}
	impPayload, _ := json.Marshal(map[string]any{"dir": dir})
	impReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/avatars/import", bytes.NewReader(impPayload))
	impReq.Header.Set("Content-Type", "application/json")
	impReq.Header.Set("X-Crewbell-Key", key)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, impReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("import avatars API failed: %d %s", rec.Code, rec.Body.String())
	}
	var rep store.AvatarImportReport
	_ = json.Unmarshal(rec.Body.Bytes(), &rep)
	if len(rep.Imported) != 1 || rep.Imported[0].AgentID != ken.ID {
		t.Fatalf("unexpected import report: %+v", rep)
	}

	// 6. PUT & DELETE /v1/agents/{id}/avatar
	putPayload, _ := json.Marshal(map[string]any{"data": dataURL})
	putReq := httptest.NewRequest(http.MethodPut, "http://127.0.0.1:7901/v1/agents/"+ken.ID+"/avatar", bytes.NewReader(putPayload))
	putReq.Header.Set("Content-Type", "application/json")
	putReq.Header.Set("X-Crewbell-Key", key)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, putReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT avatar failed: %d %s", rec.Code, rec.Body.String())
	}

	delReq := httptest.NewRequest(http.MethodDelete, "http://127.0.0.1:7901/v1/agents/"+ken.ID+"/avatar", nil)
	delReq.Header.Set("X-Crewbell-Key", key)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, delReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE avatar failed: %d %s", rec.Code, rec.Body.String())
	}
}
