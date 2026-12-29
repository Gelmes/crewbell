package api_test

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

	"github.com/crewbell/crewbell/internal/api"
	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/launcher"
	"github.com/crewbell/crewbell/internal/store"
)

func TestSchedulePeerlinkGuardAndInboxAskThread(t *testing.T) {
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
	ownerKey := srv.HubKey()

	// Seed a fake ~/.peerlink/schedules.json where c19 is active and c3 is done,
	// plus running.json with Insta-Graham live in peerlink.
	plDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(plDir, "schedules.json"), []byte(`[
		{"id":"c19","status":"active"},
		{"id":"c3","status":"done"}
	]`), 0o644)
	_ = os.WriteFile(filepath.Join(plDir, "running.json"), []byte(`{"agents":[{"name":"Insta-Graham","sid":"sid-ig"}]}`), 0o644)
	t.Setenv("CREWBELL_PEERLINK_DIR", plDir)

	do := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:7901"+path, bytes.NewBufferString(body))
		req.Host = "127.0.0.1:7901"
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("X-Crewbell-Key", ownerKey)
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		return rr
	}

	ag, _ := st.CreateAgent(context.Background(), store.Agent{CanonicalName: "Insta-Graham", Space: "cave", Status: "held"})
	_, _ = st.CreateSchedule(context.Background(), store.Schedule{
		ID: "c19", Name: "Reel publish", Space: "cave", TargetAgentID: ag.ID,
		Kind: "cron", CronExpr: "0 9 * * *", Enabled: false, ApprovalStatus: "pending_approval",
	})
	_, _ = st.CreateSchedule(context.Background(), store.Schedule{
		ID: "c3", Name: "Old one-off", Space: "cave", TargetAgentID: ag.ID,
		Kind: "at", AtUnix: 1700000000, Enabled: false, ApprovalStatus: "done", LastStatus: "done",
	})
	it, _ := st.CreateInboxItem(context.Background(), store.InboxItem{
		Kind: "schedule_approval", AgentID: ag.ID, Space: "cave", RefID: "c19",
		Title: "Insta-Graham wants to schedule c19", Options: []string{"Approve", "Deny"},
	})

	// 1. Approving c19 while still active in peerlink must return 409 Conflict and leave c19 disabled + item open.
	if rr := do("POST", "/v1/inbox/"+it.ID+"/resolve", `{"resolution":"Approve"}`); rr.Code != http.StatusConflict {
		t.Fatalf("expected 409 blocking active peerlink schedule on resolve, got %d %s", rr.Code, rr.Body.String())
	}
	if sc, _ := st.GetSchedule("c19"); sc.Enabled {
		t.Fatalf("c19 must remain disabled when blocked by peerlink guard")
	}
	if rr := do("PATCH", "/v1/schedules/c19", `{"enabled":true}`); rr.Code != http.StatusConflict {
		t.Fatalf("expected 409 on PATCH enabled:true for active peerlink schedule, got %d", rr.Code)
	}
	// Done schedule c3 can never be enabled.
	if rr := do("PATCH", "/v1/schedules/c3", `{"enabled":true}`); rr.Code != http.StatusConflict {
		t.Fatalf("expected 409 on PATCH enabled:true for done schedule c3, got %d", rr.Code)
	}

	// 2. Owner asks about the Inbox item via POST /v1/inbox/{id}/ask ->
	// held/peerlink agent is NOT woken (0 launches, wake=false) and returns held_in_peerlink + notice.
	rrAsk := do("POST", "/v1/inbox/"+it.ID+"/ask", `{"text":"What does c19 post?"}`)
	if rrAsk.Code != http.StatusCreated {
		t.Fatalf("inbox ask failed: %d %s", rrAsk.Code, rrAsk.Body.String())
	}
	var askResp struct {
		HeldInPeerlink bool   `json:"held_in_peerlink"`
		Notice         string `json:"notice"`
		Message        struct {
			Wake bool `json:"wake"`
		} `json:"message"`
	}
	_ = json.Unmarshal(rrAsk.Body.Bytes(), &askResp)
	if !askResp.HeldInPeerlink || askResp.Message.Wake || !strings.Contains(askResp.Notice, "still on peerlink") {
		t.Fatalf("expected held_in_peerlink=true, wake=false, and peerlink notice; got %+v", askResp)
	}
	if len(rec.Launched) != 0 {
		t.Fatalf("asking a held/peerlink agent must never launch a Crewbell copy; got %d launches", len(rec.Launched))
	}
	rrInb := do("GET", "/v1/inbox?status=open", "")
	if rrInb.Code != http.StatusOK {
		t.Fatalf("list inbox failed: %d", rrInb.Code)
	}
	var inbResp struct {
		Items []struct {
			ID             string `json:"id"`
			AgentName      string `json:"agent_name"`
			AgentHeld      bool   `json:"agent_held"`
			PeerlinkActive bool   `json:"peerlink_active"`
			Thread         []struct {
				FromName string `json:"from_name"`
				Text     string `json:"text"`
			} `json:"thread"`
		} `json:"items"`
	}
	_ = json.Unmarshal(rrInb.Body.Bytes(), &inbResp)
	if len(inbResp.Items) != 1 || inbResp.Items[0].AgentName != "Insta-Graham" || !inbResp.Items[0].AgentHeld || !inbResp.Items[0].PeerlinkActive ||
		len(inbResp.Items[0].Thread) != 1 ||
		inbResp.Items[0].Thread[0].Text != "What does c19 post?" {
		t.Fatalf("unexpected enriched inbox item (expected clean unwrapped owner text): %+v", inbResp.Items)
	}

	// 3. Online Crewbell agent that ALSO appears in peerlink's running.json (dual-homed Option D):
	// must NOT be treated as held, must deliver with wake=true, and must show NO held banner.
	onlineAg, _ := st.CreateAgent(context.Background(), store.Agent{
		CanonicalName:      "Landon-Page",
		Space:              "cave",
		Status:             "online",
		LastConversationID: "sid-landon",
	})
	runPath := filepath.Join(plDir, "running.json")
	_ = os.WriteFile(runPath, []byte(`{"agents":[{"agent":"`+onlineAg.ID+`","name":"Landon-Page","sid":"sid-landon"}]}`), 0o644)
	t.Setenv("CREWBELL_PEERLINK_RUNNING_JSON", runPath)

	itOnline, _ := st.CreateInboxItem(context.Background(), store.InboxItem{
		Kind:    "question",
		AgentID: onlineAg.ID,
		Space:   "cave",
		Title:   "Affirm wording check?",
	})
	rrAsk2 := do("POST", "/v1/inbox/"+itOnline.ID+"/ask", `{"text":"Keep the shorter version"}`)
	if rrAsk2.Code != http.StatusCreated {
		t.Fatalf("inbox ask on online dual-homed agent failed: %d %s", rrAsk2.Code, rrAsk2.Body.String())
	}
	var askResp2 struct {
		HeldInPeerlink bool   `json:"held_in_peerlink"`
		Notice         string `json:"notice"`
		Message        struct {
			Wake bool `json:"wake"`
		} `json:"message"`
	}
	_ = json.Unmarshal(rrAsk2.Body.Bytes(), &askResp2)
	if askResp2.HeldInPeerlink || !askResp2.Message.Wake || askResp2.Notice != "" {
		t.Fatalf("online Crewbell agent in peerlink running.json must NOT be treated as held; got %+v", askResp2)
	}
	rrInb2 := do("GET", "/v1/inbox?status=open", "")
	var inbResp2 struct {
		Items []struct {
			ID        string `json:"id"`
			AgentHeld bool   `json:"agent_held"`
			Thread    []struct {
				Text string `json:"text"`
			} `json:"thread"`
		} `json:"items"`
	}
	_ = json.Unmarshal(rrInb2.Body.Bytes(), &inbResp2)
	foundOnline := false
	for _, item := range inbResp2.Items {
		if item.ID == itOnline.ID {
			foundOnline = true
			if item.AgentHeld {
				t.Fatalf("expected agent_held=false for online Crewbell agent")
			}
			if len(item.Thread) != 1 || item.Thread[0].Text != "Keep the shorter version" {
				t.Fatalf("expected clean unwrapped thread text, got %+v", item.Thread)
			}
		}
	}
	if !foundOnline {
		t.Fatalf("online inbox item %s not found", itOnline.ID)
	}
}
