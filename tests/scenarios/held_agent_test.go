package scenarios

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewbell/crewbell/internal/api"
	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/launcher"
	"github.com/crewbell/crewbell/internal/store"
)

func TestHeldAgentNeverAutoStartsUntilReleased(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := api.New(st, log)
	srv.SetPeerlinkProbeForTest(func() bool { return true })
	rec := &launcher.RecordBackend{}
	srv.SetLauncher(rec, "http://127.0.0.1:7901")
	key := srv.HubKey()

	ctx := context.Background()
	// 1. Create a live migrated sender (linc) and an imported HELD agent (ken, still on peerlink).
	sender, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "linc", Space: "cave", Cwd: "/proj", CLIKind: "agy", Status: "online"})
	ken, _ := st.CreateAgent(ctx, store.Agent{
		CanonicalName: "ken", Space: "cave", Cwd: "/proj", CLIKind: "claude",
		Status: "held", RunStyle: "workday", LastConversationID: "sid-ken-live-on-peerlink",
	})

	do := func(method, path, body, auth string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:7901"+path, bytes.NewBufferString(body))
		req.Host = "127.0.0.1:7901"
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if auth == "owner" {
			req.Header.Set("X-Crewbell-Key", key)
		} else if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
			req.Header.Set("X-Crewbell-PID", "4242")
		}
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		return rr
	}

	// Mint launch token for sender so it can call MCP send_message.
	rrL := do("POST", "/v1/agents/"+sender.ID+"/launches", `{"intent":"launch"}`, "owner")
	var launchResp struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(rrL.Body.Bytes(), &launchResp)

	// 2. Sending an MCP message to held 'ken' queues the message, tells sender 'still on peerlink', and launches NOTHING.
	mcpBody := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"send_message","arguments":{"to":"ken","text":"Ready for Batch 3?"}}}`
	rrMsg := do("POST", "/v1/mcp", mcpBody, launchResp.Token)
	if rrMsg.Code != 200 || !strings.Contains(rrMsg.Body.String(), "still on peerlink") {
		t.Fatalf("expected 'still on peerlink' notice when messaging held agent, got %d %s", rrMsg.Code, rrMsg.Body.String())
	}
	if len(rec.Launched) != 0 {
		t.Fatalf("held agent MUST NOT be launched on message; launched=%d", len(rec.Launched))
	}

	// 3. Auto-start (schedule / pipeline / wake) with ownerOverride=false MUST refuse held agent.
	if _, err := srv.StartAgent(ctx, ken.ID, false, false); err == nil || !strings.Contains(err.Error(), "held") {
		t.Fatalf("expected StartAgent(ownerOverride=false) to refuse held agent, got err=%v", err)
	}
	if len(rec.Launched) != 0 {
		t.Fatalf("held agent MUST NOT be launched by auto-start; launched=%d", len(rec.Launched))
	}

	// 3b. Release refuses (409) while peerlink running.json still lists ken, unless force=true.
	runningFile := filepath.Join(t.TempDir(), "running.json")
	_ = os.WriteFile(runningFile, []byte(`{"sessions":[{"sid":"sid-ken-live-on-peerlink","name":"ken"}]}`), 0o600)
	t.Setenv("CREWBELL_PEERLINK_RUNNING_JSON", runningFile)
	if rr := do("POST", "/v1/agents/release-batch", `{"ids":["`+ken.ID+`"]}`, "owner"); rr.Code != 409 {
		t.Fatalf("expected 409 when ken is still in peerlink running.json, got %d %s", rr.Code, rr.Body.String())
	}
	// Clear running.json (peerlink stopped ken) -> release succeeds cleanly.
	_ = os.WriteFile(runningFile, []byte(`{}`), 0o600)

	// 4. Owner releases batch -> ken transitions from held to offline, then owner Start launches cleanly.
	rrRel := do("POST", "/v1/agents/release-batch", `{"ids":["`+ken.ID+`"]}`, "owner")
	if rrRel.Code != 200 {
		t.Fatalf("release-batch failed: %d %s", rrRel.Code, rrRel.Body.String())
	}
	gotKen, _ := st.GetAgent(ken.ID)
	if gotKen.Status != "offline" {
		t.Fatalf("expected ken offline after release, got %q", gotKen.Status)
	}
	rrStart := do("POST", "/v1/agents/"+ken.ID+"/start", `{}`, "owner")
	if rrStart.Code != 200 || len(rec.Launched) != 1 {
		t.Fatalf("expected owner start to launch released agent once, code=%d launched=%d body=%s", rrStart.Code, len(rec.Launched), rrStart.Body.String())
	}
}
