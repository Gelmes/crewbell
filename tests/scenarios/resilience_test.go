package scenarios

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"

	"github.com/crewbell/crewbell/internal/api"
	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/launcher"
	"github.com/crewbell/crewbell/internal/store"
)

type spyLauncher struct {
	mu       sync.Mutex
	launched []launcher.Spec
	sent     []string
	stopped  []string
}

func (s *spyLauncher) Name() string    { return "spy" }
func (s *spyLauncher) Available() bool { return true }
func (s *spyLauncher) Launch(_ context.Context, sp launcher.Spec) (launcher.Handle, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.launched = append(s.launched, sp)
	return launcher.Handle{Backend: "spy", TerminalRef: "spy-" + sp.AgentID}, nil
}
func (s *spyLauncher) Send(_ context.Context, terminalRef, text string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = append(s.sent, terminalRef+": "+text)
	return nil
}
func (s *spyLauncher) Read(_ context.Context, _ string) (string, error) { return "", nil }
func (s *spyLauncher) Keys(_ context.Context, _ string, _ ...string) error { return nil }
func (s *spyLauncher) Stop(_ context.Context, terminalRef string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopped = append(s.stopped, terminalRef)
	return nil
}
func (s *spyLauncher) Inspect(_ context.Context, _ string) (launcher.TerminalInfo, error) {
	return launcher.TerminalInfo{State: "live", Status: "idle", PID: 4242}, nil
}

func TestScenarioAgentSurvivesHubRestartAndKeepsTerminalRef(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "crewbell.db")
	spy := &spyLauncher{}

	// Hub #1: spawn and approve agent a1 with a resumed conversation.
	st1, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open db1: %v", err)
	}
	log1, _ := events.Open("")
	srv1 := api.NewWithKey(st1, log1, "test-hub-key")
	ts1 := httptest.NewServer(srv1)
	srv1.SetLauncher(spy, ts1.URL)

	var spResp struct {
		ID string `json:"id"`
	}
	postJSON(t, ts1.URL+"/v1/spawns", `{"dir":"/proj","purpose":"Pilot","space":"cave","name":"linc-neon","cli_kind":"agy","resume_id":"agy-conv-123"}`, "test-hub-key", "", 0, &spResp)
	var resolveResp struct {
		Spawn struct {
			SpawnStatus string `json:"spawn_status"`
			AgentID     string `json:"agent_id"`
		} `json:"spawn"`
	}
	postJSON(t, ts1.URL+"/v1/inbox/"+spResp.ID+"/resolve", `{"resolution":"Approve & Launch"}`, "test-hub-key", "", 0, &resolveResp)
	if resolveResp.Spawn.SpawnStatus != "launched" {
		t.Fatalf("expected launched, got %+v", resolveResp)
	}
	agentID := resolveResp.Spawn.AgentID
	origToken := spy.launched[0].Token

	// Shut down hub #1 cleanly. Agent must NOT be stopped!
	ts1.Close()
	_ = st1.Close()
	if len(spy.stopped) != 0 {
		t.Fatalf("hub shutdown must not stop child agents, stopped=%v", spy.stopped)
	}

	// Hub #2: restart against the same SQLite DB.
	st2, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open db2: %v", err)
	}
	defer st2.Close()
	log2, _ := events.Open("")
	srv2 := api.NewWithKey(st2, log2, "test-hub-key")
	ts2 := httptest.NewServer(srv2)
	defer ts2.Close()
	srv2.SetLauncher(spy, ts2.URL)

	// Surviving agent's persisted terminal_ref and last_conversation_id must still be intact.
	ag, err := st2.GetAgent(agentID)
	if err != nil {
		t.Fatalf("GetAgent after restart: %v", err)
	}
	if ag.TerminalRef != "spy-"+agentID {
		t.Fatalf("expected persisted terminal_ref spy-%s, got %q", agentID, ag.TerminalRef)
	}
	if ag.LastConversationID != "conv-123" {
		t.Fatalf("expected persisted conversation conv-123, got %q", ag.LastConversationID)
	}

	// Surviving agent's original gen=1 launch token still works on hub #2.
	req, _ := http.NewRequest(http.MethodPost, ts2.URL+"/v1/deliveries/pull", bytes.NewBufferString(`{}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+origToken)
	req.Header.Set("X-Crewbell-PID", "4242")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("surviving agent pull failed after hub restart: err=%v resp=%v", err, resp)
	}
	_ = resp.Body.Close()

	// Duplicate conversation spawn on restarted hub #2 must be refused with 409 Conflict.
	reqDup, _ := http.NewRequest(http.MethodPost, ts2.URL+"/v1/spawns", bytes.NewBufferString(`{"dir":"/proj","purpose":"Dup","space":"cave","name":"linc-dup","cli_kind":"agy","resume_id":"conv-123"}`))
	reqDup.Header.Set("Content-Type", "application/json")
	reqDup.Header.Set("X-Crewbell-Key", "test-hub-key")
	respDup, err := http.DefaultClient.Do(reqDup)
	if err != nil {
		t.Fatalf("dup spawn request error: %v", err)
	}
	defer respDup.Body.Close()
	if respDup.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 Conflict for duplicate live conversation, got %d", respDup.StatusCode)
	}
}

func TestScenarioRefusesDuplicateConversationUntilSlept(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := api.NewWithKey(st, log, "k")
	spy := &spyLauncher{}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	srv.SetLauncher(spy, ts.URL)

	// Queue two spawns targeting the SAME conversation before either is approved.
	var sp1, sp2 struct {
		ID string `json:"id"`
	}
	postJSON(t, ts.URL+"/v1/spawns", `{"dir":"/p","purpose":"One","space":"cave","name":"one","cli_kind":"agy","resume_id":"same-conv"}`, "k", "", 0, &sp1)
	postJSON(t, ts.URL+"/v1/spawns", `{"dir":"/p","purpose":"Two","space":"cave","name":"two","cli_kind":"agy","resume_id":"agy-same-conv"}`, "k", "", 0, &sp2)

	// Approve first -> succeeds.
	var res1 struct {
		Spawn struct {
			AgentID string `json:"agent_id"`
		} `json:"spawn"`
	}
	postJSON(t, ts.URL+"/v1/inbox/"+sp1.ID+"/resolve", `{"resolution":"Approve & Launch"}`, "k", "", 0, &res1)

	// Approve second while first is live -> MUST be refused with 409 Conflict, and launcher must NOT be called a second time.
	req2, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/inbox/"+sp2.ID+"/resolve", bytes.NewBufferString(`{"resolution":"Approve & Launch"}`))
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("X-Crewbell-Key", "k")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("resolve sp2: %v", err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 Conflict approving duplicate conversation, got %d", resp2.StatusCode)
	}
	if len(spy.launched) != 1 {
		t.Fatalf("expected only 1 launch, got %d", len(spy.launched))
	}

	// Sleep agent 1 -> now conversation is free and can be resumed in a new spawn.
	postJSON(t, ts.URL+"/v1/agents/"+res1.Spawn.AgentID+"/sleep", `{"reason":"manual"}`, "k", "", 0, &map[string]any{})
	var sp3 struct {
		ID string `json:"id"`
	}
	postJSON(t, ts.URL+"/v1/spawns", `{"dir":"/p","purpose":"Three","space":"cave","name":"three","cli_kind":"agy","resume_id":"same-conv"}`, "k", "", 0, &sp3)
	var res3 map[string]any
	postJSON(t, ts.URL+"/v1/inbox/"+sp3.ID+"/resolve", `{"resolution":"Approve & Launch"}`, "k", "", 0, &res3)
	raw, _ := json.Marshal(res3)
	if len(spy.launched) != 2 {
		t.Fatalf("expected launch after sleep, got %d (%s)", len(spy.launched), raw)
	}
}
