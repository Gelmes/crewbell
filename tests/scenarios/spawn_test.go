package scenarios

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/crewbell/crewbell/internal/api"
	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/identity"
	"github.com/crewbell/crewbell/internal/launcher"
	"github.com/crewbell/crewbell/internal/store"
)

func TestScenarioSpawnApprovalFlowAndPluggableLauncher(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := api.New(st, log)
	recBackend := &launcher.RecordBackend{}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	srv.SetLauncher(recBackend, ts.URL)
	hubKey := srv.HubKey()

	// 1. Create lead agent + launch token.
	var lead store.Agent
	postJSON(t, ts.URL+"/v1/agents", `{"canonical_name":"lead","space":"trial","cwd":"/trial"}`, hubKey, "", 0, &lead)
	var leadG1 identity.Launch
	postJSON(t, ts.URL+"/v1/agents/"+lead.ID+"/launches", `{"intent":"launch"}`, hubKey, "", 0, &leadG1)

	// 2. Lead requests a spawn for an agy agent -> queued in Inbox, NOT launched yet!
	var spResp struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	postJSON(t, ts.URL+"/v1/spawns", `{"dir":"/trial","purpose":"Test worker","space":"trial","name":"gem-test","cli_kind":"agy","worker":true}`, "", leadG1.Token, 1111, &spResp)
	if spResp.Status != "pending_approval" || len(recBackend.Launched) != 0 {
		t.Fatalf("spawn must wait for owner approval: resp=%+v launched=%d", spResp, len(recBackend.Launched))
	}

	// 3. Owner approves in Crewbell Inbox -> agent created, gen=1 minted, pluggable launcher invoked!
	var resolveResp struct {
		Spawn struct {
			SpawnStatus string `json:"spawn_status"`
			AgentID     string `json:"agent_id"`
			Generation  int64  `json:"generation"`
		} `json:"spawn"`
	}
	postJSON(t, ts.URL+"/v1/inbox/"+spResp.ID+"/resolve", `{"resolution":"Approve & Launch"}`, hubKey, "", 0, &resolveResp)
	if resolveResp.Spawn.SpawnStatus != "launched" || resolveResp.Spawn.Generation != 1 || len(recBackend.Launched) != 1 {
		t.Fatalf("expected launched spawn: %+v backend=%+v", resolveResp, recBackend.Launched)
	}
	if recBackend.Launched[0].CLIKind != "agy" || recBackend.Launched[0].Token == "" {
		t.Fatalf("unexpected launch spec: %+v", recBackend.Launched[0])
	}

	// 4. Verify lead can retire the worker it hired (hired_by == lead.ID).
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/agents/"+resolveResp.Spawn.AgentID+"/retire", bytes.NewBufferString(`{}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+leadG1.Token)
	req.Header.Set("X-Crewbell-PID", "1111")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("lead retiring hired worker failed: err=%v resp=%v", err, resp)
	}
	_ = json.NewDecoder(resp.Body).Decode(&map[string]any{})
	_ = resp.Body.Close()
}
