package scenarios

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/crewbell/crewbell/internal/api"
	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/launcher"
	"github.com/crewbell/crewbell/internal/store"
)

func doJSON(t *testing.T, req *http.Request, out any) {
	t.Helper()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", req.Method, req.URL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		t.Fatalf("%s %s: HTTP %d", req.Method, req.URL, resp.StatusCode)
	}
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			t.Fatalf("decode %s %s: %v", req.Method, req.URL, err)
		}
	}
}

func TestScenarioModelSettingsAndWorkflowChartAPI(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := api.NewWithKey(st, log, "k")
	srv.SetHomeDir(t.TempDir())
	rec := &launcher.RecordBackend{}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	srv.SetLauncher(rec, ts.URL)

	// 1. Settings exposes config-driven runtime model/effort lists (claude + agy).
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/settings", nil)
	req.Header.Set("X-Crewbell-Key", "k")
	var settings struct {
		RuntimeModels map[string]struct {
			Models  []string `json:"models"`
			Efforts []string `json:"efforts"`
		} `json:"runtime_models"`
	}
	doJSON(t, req, &settings)
	if len(settings.RuntimeModels["claude"].Models) == 0 || len(settings.RuntimeModels["agy"].Models) == 0 {
		t.Fatalf("expected runtime model lists for claude and agy, got %+v", settings.RuntimeModels)
	}

	// 2. Create agent, start it, then patch model/effort -> returns restart_needed=true!
	var ag store.Agent
	postJSON(t, ts.URL+"/v1/agents", `{"canonical_name":"writer","space":"content","cwd":"/content","cli_kind":"agy","role":"script-writer"}`, "k", "", 0, &ag)
	postJSON(t, ts.URL+"/v1/agents/"+ag.ID+"/start", `{"force_fresh":true}`, "k", "", 0, &map[string]any{})

	patchReq, _ := http.NewRequest(http.MethodPatch, ts.URL+"/v1/agents/"+ag.ID, bytes.NewBufferString(`{"model":"gemini-4-neon","effort":"high"}`))
	patchReq.Header.Set("Content-Type", "application/json")
	patchReq.Header.Set("X-Crewbell-Key", "k")
	var patchResp struct {
		Model         string `json:"model"`
		Effort        string `json:"effort"`
		RestartNeeded bool   `json:"restart_needed"`
		Note          string `json:"note"`
	}
	doJSON(t, patchReq, &patchResp)
	if patchResp.Model != "gemini-4-neon" || patchResp.Effort != "high" || !patchResp.RestartNeeded {
		t.Fatalf("expected restart_needed on live agent model change, got %+v", patchResp)
	}

	// 3. Cost endpoint includes model, effort, and by_model breakdown.
	costReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/cost", nil)
	costReq.Header.Set("X-Crewbell-Key", "k")
	var costResp struct {
		ByModel []struct {
			Model  string `json:"model"`
			Effort string `json:"effort"`
			Agents int    `json:"agents"`
		} `json:"by_model"`
	}
	doJSON(t, costReq, &costResp)
	if len(costResp.ByModel) == 0 || costResp.ByModel[0].Model != "gemini-4-neon" || costResp.ByModel[0].Effort != "high" {
		t.Fatalf("expected model/effort in cost breakdown, got %+v", costResp.ByModel)
	}

	// 4. Create workflow with role-based step + per-step model override, run it, and check Org Chart ("Who") link.
	var wfResp struct {
		ID     string     `json:"id"`
		Layers [][]string `json:"layers"`
	}
	postJSON(t, ts.URL+"/v1/workflows", `{
		"id":"demo-flow","name":"Demo Flow","space":"content",
		"nodes":[
			{"id":"draft","name":"Draft","type":"agent","role":"script-writer","model":"gemini-helium","effort":"low","prompt":"Write draft"},
			{"id":"gate","name":"Review","type":"approval","needs":["draft"],"options":["Ship","Hold"],"prompt":"Check draft"}
		]
	}`, "k", "", 0, &wfResp)
	if wfResp.ID != "demo-flow" || len(wfResp.Layers) != 2 {
		t.Fatalf("unexpected workflow save response: %+v", wfResp)
	}

	var runResp struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	postJSON(t, ts.URL+"/v1/workflows/demo-flow/run", `{"input":{"topic":"launch"}}`, "k", "", 0, &runResp)
	if runResp.Status != "running" {
		t.Fatalf("expected running workflow, got %+v", runResp)
	}

	// 5. Org Chart returns the space with writer linked to demo-flow/draft.
	orgReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/org", nil)
	orgReq.Header.Set("X-Crewbell-Key", "k")
	var orgResp struct {
		Spaces []struct {
			Space   string `json:"space"`
			Members []struct {
				CanonicalName string `json:"canonical_name"`
				WorkflowSteps []struct {
					WorkflowID string `json:"workflow_id"`
					NodeID     string `json:"node_id"`
				} `json:"workflow_steps"`
			} `json:"members"`
		} `json:"spaces"`
	}
	doJSON(t, orgReq, &orgResp)
	if len(orgResp.Spaces) == 0 || len(orgResp.Spaces[0].Members) == 0 || len(orgResp.Spaces[0].Members[0].WorkflowSteps) != 1 {
		t.Fatalf("expected org chart to link agent to workflow step, got %+v", orgResp)
	}
}
