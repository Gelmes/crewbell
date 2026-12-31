package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/launcher"
	"github.com/crewbell/crewbell/internal/store"
)

type peerlinkGuardTestLauncher struct {
	launches []launcher.Spec
}

func (l *peerlinkGuardTestLauncher) Name() string    { return "test-rec" }
func (l *peerlinkGuardTestLauncher) Available() bool { return true }
func (l *peerlinkGuardTestLauncher) Launch(_ context.Context, spec launcher.Spec) (launcher.Handle, error) {
	l.launches = append(l.launches, spec)
	return launcher.Handle{Backend: "test-rec", TerminalRef: "t-pl-1"}, nil
}
func (l *peerlinkGuardTestLauncher) Send(context.Context, string, string) error { return nil }
func (l *peerlinkGuardTestLauncher) Stop(context.Context, string) error         { return nil }

func TestStartRefusesAgentRunningInPeerlink(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, err := events.Open(filepath.Join(t.TempDir(), "ev"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()

	srv := New(st, log)
	rec := &peerlinkGuardTestLauncher{}
	srv.SetLauncher(rec, "http://127.0.0.1:7901")

	ctx := context.Background()
	if err := st.SetConfig(ctx, "peerlink_mirror_enabled", "true"); err != nil {
		t.Fatal(err)
	}
	srv.SetPeerlinkProbeForTest(func() bool { return true })
	ag, err := st.CreateAgent(ctx, store.Agent{
		CanonicalName:      "Practice-Worker",
		Space:              "projects",
		CLIKind:            "claude",
		Status:             "held",
		LastConversationID: "conv-practice-1",
	})
	if err != nil {
		t.Fatal(err)
	}

	runningPath := filepath.Join(t.TempDir(), "running.json")
	if err := os.WriteFile(runningPath, []byte(`[{"name":"Practice-Worker","session":"conv-practice-1"}]`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CREWBELL_PEERLINK_RUNNING_JSON", runningPath)

	// 1. POST /v1/agents/{id}/start -> 409, still held, nothing launched.
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/agents/"+ag.ID+"/start", bytes.NewBufferString(`{}`))
	req.Header.Set("X-Crewbell-Key", srv.HubKey())
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)
	if rr.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict when agent is running in peerlink, got %d: %s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "still running in peerlink") {
		t.Fatalf("expected clear peerlink error message, got: %s", rr.Body.String())
	}
	got, _ := st.GetAgent(ag.ID)
	if got.Status != "held" {
		t.Fatalf("agent must remain held after refused start, got %q", got.Status)
	}
	if len(rec.launches) != 0 {
		t.Fatalf("expected 0 launches while running in peerlink, got %d", len(rec.launches))
	}

	// 2. Wake/schedule path (ownerOverride=false) and Start fresh (forceFresh=true, ownerOverride=true) both refuse with the same clear reason.
	if _, err := srv.StartAgent(ctx, ag.ID, false, false); err == nil || !strings.Contains(err.Error(), "still running in peerlink") {
		t.Fatalf("expected wake/schedule StartAgent to refuse with peerlink error, got %v", err)
	}
	if _, err := srv.StartAgent(ctx, ag.ID, true, true); err == nil || !strings.Contains(err.Error(), "still running in peerlink") {
		t.Fatalf("expected forceFresh StartAgent to refuse with peerlink error, got %v", err)
	}

	// 3. POST /v1/agents/{id}/relaunch also refuses with 409.
	reqRel := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/agents/"+ag.ID+"/relaunch", nil)
	reqRel.Header.Set("X-Crewbell-Key", srv.HubKey())
	reqRel.Header.Set("Content-Type", "application/json")
	rrRel := httptest.NewRecorder()
	srv.ServeHTTP(rrRel, reqRel)
	if rrRel.Code != http.StatusConflict || !strings.Contains(rrRel.Body.String(), "still running in peerlink") {
		t.Fatalf("expected relaunch to return 409 peerlink error, got %d: %s", rrRel.Code, rrRel.Body.String())
	}
	if len(rec.launches) != 0 {
		t.Fatalf("expected 0 launches after refused start/relaunch, got %d", len(rec.launches))
	}

	// 4. Once removed from running.json, POST /v1/agents/{id}/start succeeds and launches once.
	if err := os.WriteFile(runningPath, []byte(`[]`), 0600); err != nil {
		t.Fatal(err)
	}
	req2 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/agents/"+ag.ID+"/start", bytes.NewBufferString(`{}`))
	req2.Header.Set("X-Crewbell-Key", srv.HubKey())
	req2.Header.Set("Content-Type", "application/json")
	rr2 := httptest.NewRecorder()
	srv.ServeHTTP(rr2, req2)
	if rr2.Code != http.StatusOK {
		t.Fatalf("expected 200 OK after agent left peerlink running.json, got %d: %s", rr2.Code, rr2.Body.String())
	}
	if len(rec.launches) != 1 {
		t.Fatalf("expected 1 launch after agent left running.json, got %d", len(rec.launches))
	}

	// 5. A brand-new non-held Crewbell agent whose bare id ("a2") happens to appear in running.json
	// for an unrelated peerlink agent must NOT be refused!
	brandNew, _ := st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Brand-New-Agent", Space: "projects", CLIKind: "claude", Status: "offline",
	})
	if err := os.WriteFile(runningPath, []byte(`[{"id":"`+brandNew.ID+`","name":"Unrelated-Peerlink-Agent"}]`), 0600); err != nil {
		t.Fatal(err)
	}
	req3 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/agents/"+brandNew.ID+"/start", bytes.NewBufferString(`{}`))
	req3.Header.Set("X-Crewbell-Key", srv.HubKey())
	req3.Header.Set("Content-Type", "application/json")
	rr3 := httptest.NewRecorder()
	srv.ServeHTTP(rr3, req3)
	if rr3.Code != http.StatusOK {
		t.Fatalf("brand-new non-held agent must not collide on bare id in running.json, got %d: %s", rr3.Code, rr3.Body.String())
	}
}

func TestSendMessageMissingToKindAndToRefReturnsClear400(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, err := events.Open(filepath.Join(t.TempDir(), "ev"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()

	srv := New(st, log)
	body, _ := json.Marshal(map[string]any{"to": "a1", "text": "hello"})
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/messages", bytes.NewReader(body))
	req.Header.Set("X-Crewbell-Key", srv.HubKey())
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 Bad Request, got %d: %s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "to_kind and to_ref are required") {
		t.Fatalf("expected clear to_kind/to_ref error, got: %s", rr.Body.String())
	}
}
