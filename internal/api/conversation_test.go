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
	"time"

	"github.com/crewbell/crewbell/internal/delivery"
	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/launcher"
	"github.com/crewbell/crewbell/internal/store"
)

type convTestScreenLauncher struct {
	screen string
}

func (l *convTestScreenLauncher) Name() string    { return "conv-screen" }
func (l *convTestScreenLauncher) Available() bool { return true }
func (l *convTestScreenLauncher) Launch(context.Context, launcher.Spec) (launcher.Handle, error) {
	return launcher.Handle{Backend: "conv-screen", TerminalRef: "tc1"}, nil
}
func (l *convTestScreenLauncher) Send(context.Context, string, string) error   { return nil }
func (l *convTestScreenLauncher) Stop(context.Context, string) error           { return nil }
func (l *convTestScreenLauncher) Read(context.Context, string) (string, error) { return l.screen, nil }
func (l *convTestScreenLauncher) Keys(context.Context, string, ...string) error {
	return nil
}
func (l *convTestScreenLauncher) Inspect(context.Context, string) (launcher.TerminalInfo, error) {
	return launcher.TerminalInfo{State: "live", Status: "idle"}, nil
}

func TestClientConversationDedupeSecretsOversizedIncompleteMultiSessionAndPagination(t *testing.T) {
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

	claudeRoot := filepath.Join(t.TempDir(), "claude-projects")
	projDir := filepath.Join(claudeRoot, "proj-alpha")
	if err := os.MkdirAll(projDir, 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CREWBELL_CLAUDE_PROJECTS_DIR", claudeRoot)

	srv := New(st, log)
	srv.SetLauncher(&convTestScreenLauncher{screen: "PRIVATE TERMINAL OUTPUT"}, "http://127.0.0.1:7901")
	ctx := context.Background()

	ag, err := st.CreateAgent(ctx, store.Agent{
		CanonicalName:      "Chat-Worker",
		Space:              "projects",
		CLIKind:            "claude",
		Status:             "online",
		LastConversationID: "sess-cur-2",
	})
	if err != nil {
		t.Fatal(err)
	}
	otherAg, err := st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Lead-Peer",
		Space:         "projects",
		CLIKind:       "claude",
		Status:        "online",
	})
	if err != nil {
		t.Fatal(err)
	}
	agyAg, err := st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Agy-Worker",
		Space:         "projects",
		CLIKind:       "agy",
		Status:        "online",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Record an earlier missing session handoff (sess-gone-0) and an earlier present session (sess-old-1).
	_, _ = st.CreateHandoff(ctx, store.AgentHandoff{
		AgentID: ag.ID, CreatedAt: 1700000010, SessionID: "sess-gone-0", Summary: "old gone",
	})
	_, _ = st.CreateHandoff(ctx, store.AgentHandoff{
		AgentID: ag.ID, CreatedAt: 1700000100, SessionID: "sess-old-1", Summary: "old present",
	})

	// Create DB messages: 1 incoming, 1 grouped incoming, 1 outgoing sent by ag.
	mIn1, err := srv.broker.Send(ctx, delivery.Message{
		FromAgentID: otherAg.ID, FromName: "Lead-Peer", ToKind: "agent", ToRef: ag.ID,
		Text: "First DB message", Ts: 1700000205,
	})
	if err != nil {
		t.Fatal(err)
	}
	mIn2, err := srv.broker.Send(ctx, delivery.Message{
		FromAgentID: otherAg.ID, FromName: "Lead-Peer", ToKind: "agent", ToRef: ag.ID,
		Text: "Second grouped DB message", Ts: 1700000206,
	})
	if err != nil {
		t.Fatal(err)
	}
	mOut1, err := srv.broker.Send(ctx, delivery.Message{
		FromAgentID: ag.ID, FromName: ag.CanonicalName, ToKind: "agent", ToRef: otherAg.ID,
		Text: "Done with the fix", Ts: 1700000220,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Write earlier session file sess-old-1.jsonl.
	oldPath := filepath.Join(projDir, "sess-old-1.jsonl")
	oldLines := []string{
		`{"type":"user","uuid":"u-old-1","timestamp":"2023-11-14T22:15:00Z","message":{"role":"user","content":"Hello from session 1"}}`,
		`{"type":"assistant","uuid":"a-old-1","timestamp":"2023-11-14T22:15:05Z","message":{"role":"assistant","content":[{"type":"text","text":"Hi from session 1"}]}}`,
	}
	if err := os.WriteFile(oldPath, []byte(strings.Join(oldLines, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}

	// Assemble a fake secret at runtime for GitHub push protection hygiene.
	fakeSecret := "sk" + "_" + "live" + "_" + "99887766554433221100aabbcc"

	// Build current session file sess-cur-2.jsonl including:
	// - grouped received Crewbell messages (known mIn1 & mIn2 -> dropped) + owner text before them (kept!) + unknown cb:m99999 (kept!)
	// - assistant thinking (dropped) + Bash tool_use with command (command NEVER sent!) + tool_result with secret output (output NEVER sent!)
	// - assistant Edit tool_use (shown as "Edited app.js")
	// - assistant send_message tool_use whose tool_result is "Sent (mOut1)" -> dropped!
	// - assistant reply with secret in quotes -> secret redacted!
	// - a 2 MB single line (simulating 40 MB oversized tool_result/message) -> handled cleanly without error!
	// - an incomplete trailing JSON line (file currently being written) -> ignored cleanly!
	curPath := filepath.Join(projDir, "sess-cur-2.jsonl")
	f, err := os.Create(curPath)
	if err != nil {
		t.Fatal(err)
	}
	writeLine := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = f.Write(b)
		_, _ = f.WriteString("\n")
	}
	writeLine(map[string]any{
		"type": "user", "uuid": "u-cur-1", "timestamp": time.Unix(1700000207, 0).UTC().Format(time.RFC3339),
		"message": map[string]any{
			"role": "user",
			"content": "Owner note before messages\n\n" +
				"[Crewbell] Lead-Peer · cb:" + mIn1.ID + "\nFirst DB message\n\n" +
				"[Crewbell] Lead-Peer · cb:" + mIn2.ID + "\nSecond grouped DB message\n\n" +
				"[Crewbell] Ghost · cb:m99999\nUnknown message must stay",
		},
	})
	writeLine(map[string]any{
		"type": "assistant", "uuid": "a-cur-1", "timestamp": time.Unix(1700000210, 0).UTC().Format(time.RFC3339),
		"message": map[string]any{
			"role": "assistant",
			"content": []map[string]any{
				{"type": "thinking", "text": "SECRET_THINKING_NEVER_SENT"},
				{"type": "tool_use", "id": "tu-bash", "name": "Bash", "input": map[string]any{"command": "SECRET_COMMAND_NEVER_SENT"}},
				{"type": "tool_use", "id": "tu-edit", "name": "Edit", "input": map[string]any{"file_path": "/repo/app.js"}},
				{"type": "tool_use", "id": "tu-send", "name": "mcp__crewbell__send_message", "input": map[string]any{"to": "Lead-Peer", "text": "Done"}},
				{"type": "text", "text": `Finished! Using key "` + fakeSecret + `" now.`},
			},
		},
	})
	writeLine(map[string]any{
		"type": "user", "uuid": "u-cur-tr", "timestamp": time.Unix(1700000211, 0).UTC().Format(time.RFC3339),
		"message": map[string]any{
			"role": "user",
			"content": []map[string]any{
				{"type": "tool_result", "tool_use_id": "tu-bash", "content": "SECRET_TOOL_OUTPUT_NEVER_SENT"},
				{"type": "tool_result", "tool_use_id": "tu-send", "content": "Sent (" + mOut1.ID + ") to Lead-Peer."},
			},
		},
	})
	// Oversized 2 MB tool_result line (skipped cleanly) + oversized 1.5 MB user text line (placeholder).
	_, _ = f.WriteString(`{"type":"user","uuid":"u-huge-tr","message":{"role":"user","content":[{"type":"tool_result","content":"`)
	_, _ = f.Write(bytes.Repeat([]byte("A"), 1500*1024))
	_, _ = f.WriteString(`"}]}}` + "\n")
	// Incomplete trailing line (mid-write).
	_, _ = f.WriteString(`{"type":"assistant","uuid":"u-partial","message":{"role":"assistant","content":[{"type":"text","text":"half written`)
	_ = f.Close()

	// Report transcript path via authenticated telemetry: first try an invalid path outside claudeRoot (must be rejected!),
	// then report the valid path.
	launch, _ := srv.identity.MintLaunch(ctx, ag.ID, "launch")
	postTelem := func(path string) {
		b, _ := json.Marshal(map[string]any{"session_id": "sess-cur-2", "transcript_path": path})
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/agents/telemetry", bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+launch.Token)
		req.Header.Set("X-Crewbell-PID", "100")
		req.Header.Set("Content-Type", "application/json")
		srv.ServeHTTP(httptest.NewRecorder(), req)
	}
	outsidePath := filepath.Join(t.TempDir(), "sess-cur-2.jsonl")
	postTelem(outsidePath)
	gotAg, _ := st.GetAgent(ag.ID)
	if gotAg.LastTranscriptPath != "" {
		t.Fatalf("path outside Claude projects dir must be rejected, got %q", gotAg.LastTranscriptPath)
	}
	postTelem(curPath)
	gotAg, _ = st.GetAgent(ag.ID)
	if gotAg.LastTranscriptPath == "" {
		t.Fatalf("valid Claude transcript path must be saved")
	}

	// Device WITHOUT conversation:read -> 403 permission_off!
	tokNoPerm := "cbdev_" + randomHex(16)
	_, _ = st.CreateDevice(ctx, store.Device{
		Name: "Phone-NoConv", TokenHash: hashClientToken(tokNoPerm),
		Capabilities: append([]string(nil), defaultClientCapabilities...),
	})
	reqNoPerm := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7901/v1/client/sessions/"+ag.ID+"/conversation", nil)
	reqNoPerm.Header.Set("Authorization", "Bearer "+tokNoPerm)
	rrNoPerm := httptest.NewRecorder()
	srv.ServeHTTP(rrNoPerm, reqNoPerm)
	if rrNoPerm.Code != http.StatusForbidden || !strings.Contains(rrNoPerm.Body.String(), `"permission_off"`) {
		t.Fatalf("expected 403 permission_off, got %d: %s", rrNoPerm.Code, rrNoPerm.Body.String())
	}

	// Device WITH conversation:read!
	tokPerm := "cbdev_" + randomHex(16)
	_, _ = st.CreateDevice(ctx, store.Device{
		Name: "Phone-FullChat", TokenHash: hashClientToken(tokPerm),
		Capabilities: append(append([]string(nil), defaultClientCapabilities...), "conversation:read"),
	})
	getConv := func(agentID, qs string) (int, map[string]any, string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7901/v1/client/sessions/"+agentID+"/conversation"+qs, nil)
		req.Header.Set("Authorization", "Bearer "+tokPerm)
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		var out map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		return rr.Code, out, rr.Body.String()
	}

	// Non-Claude agent -> 409 unsupported.
	codeAgy, _, bodyAgy := getConv(agyAg.ID, "")
	if codeAgy != http.StatusConflict || !strings.Contains(bodyAgy, `"unsupported"`) {
		t.Fatalf("expected 409 unsupported for agy, got %d: %s", codeAgy, bodyAgy)
	}

	// Full conversation fetch for Claude agent.
	code, resp, rawBody := getConv(ag.ID, "?limit=50")
	if code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", code, rawBody)
	}
	// Secrets, thinking, command text, and tool output MUST NEVER appear!
	for _, forbidden := range []string{fakeSecret, "SECRET_THINKING_NEVER_SENT", "SECRET_COMMAND_NEVER_SENT", "SECRET_TOOL_OUTPUT_NEVER_SENT"} {
		if strings.Contains(rawBody, forbidden) {
			t.Fatalf("forbidden content %q leaked in response: %s", forbidden, rawBody)
		}
	}
	if !strings.Contains(rawBody, "[REDACTED]") {
		t.Fatalf("expected secret to be redacted with [REDACTED]: %s", rawBody)
	}
	if !strings.Contains(rawBody, "Owner note before messages") {
		t.Fatalf("expected owner text around Crewbell messages to stay: %s", rawBody)
	}
	if !strings.Contains(rawBody, "Unknown message must stay") {
		t.Fatalf("expected unknown cb:m99999 message to stay: %s", rawBody)
	}
	if !strings.Contains(rawBody, "Edited app.js") || !strings.Contains(rawBody, "Ran a command") {
		t.Fatalf("expected tool summary lines in response: %s", rawBody)
	}
	if !strings.Contains(rawBody, "This part is no longer on the PC") || !strings.Contains(rawBody, "New session") {
		t.Fatalf("expected multi-session markers in response: %s", rawBody)
	}
	// Verify each DB message appears EXACTLY ONCE and send_message tool line was dropped!
	if strings.Count(rawBody, "First DB message") != 1 || strings.Count(rawBody, "Second grouped DB message") != 1 {
		t.Fatalf("received/grouped messages must appear exactly once: %s", rawBody)
	}
	if strings.Contains(rawBody, "Used send_message") {
		t.Fatalf("send_message tool call for known DB message must be dropped: %s", rawBody)
	}
	if resp["beginning"] != true {
		t.Fatalf("expected beginning=true for small conversation, got %+v", resp["beginning"])
	}

	// Cursor belonging to ag MUST be refused for otherAg!
	afterCur, _ := resp["after"].(string)
	if afterCur == "" {
		t.Fatalf("expected non-empty after cursor")
	}
	codeCross, _, _ := getConv(otherAg.ID, "?after="+afterCur)
	if codeCross != http.StatusBadRequest {
		t.Fatalf("cursor from another agent must return 400, got %d", codeCross)
	}

	// New DB message sent while agent is sleeping appears via ?after=<cursor>!
	mSleep, _ := srv.broker.Send(ctx, delivery.Message{
		FromAgentID: "user", FromName: "user", ToKind: "agent", ToRef: ag.ID,
		Text: "Message while sleeping", Ts: 1700000300,
	})
	codeAfter, respAfter, rawAfter := getConv(ag.ID, "?after="+afterCur)
	if codeAfter != http.StatusOK || !strings.Contains(rawAfter, mSleep.ID) || !strings.Contains(rawAfter, "Message while sleeping") {
		t.Fatalf("expected sleeping message via ?after, got %d: %s", codeAfter, rawAfter)
	}
	afterCur2, _ := respAfter["after"].(string)

	// Pagination with ?limit=2 and ?before=<cursor> reaches beginning=true!
	codeP1, respP1, _ := getConv(ag.ID, "?limit=2")
	if codeP1 != http.StatusOK || respP1["beginning"] != false {
		t.Fatalf("expected beginning=false for limit=2, got %d %+v", codeP1, respP1)
	}
	beforeCur, _ := respP1["before"].(string)
	codeP2, respP2, _ := getConv(ag.ID, "?limit=2&before="+beforeCur)
	if codeP2 != http.StatusOK || len(respP2["items"].([]any)) != 2 {
		t.Fatalf("expected 2 older items on before page, got %d %+v", codeP2, respP2)
	}

	// Starting a new session causes ?after=<oldCursor> to return {reset: true}!
	_, _ = st.UpdateAgentFields(ctx, ag.ID, func(a *store.Agent) { a.LastConversationID = "sess-new-3" })
	codeReset, respReset, _ := getConv(ag.ID, "?after="+afterCur2)
	if codeReset != http.StatusOK || respReset["reset"] != true {
		t.Fatalf("expected {reset:true} after session change, got %d %+v", codeReset, respReset)
	}

	// Private agent -> 403 private on /conversation and /terminal, and empty screen on /transcript!
	srv.setTerminal(ag.ID, "tc1")
	_, _ = st.UpdateAgentFields(ctx, ag.ID, func(a *store.Agent) { a.PrivateConversation = true })
	codePriv, _, bodyPriv := getConv(ag.ID, "")
	if codePriv != http.StatusForbidden || !strings.Contains(bodyPriv, `"private"`) {
		t.Fatalf("expected 403 private on /conversation, got %d: %s", codePriv, bodyPriv)
	}
	reqTerm := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7901/v1/client/agents/"+ag.ID+"/terminal", nil)
	reqTerm.Header.Set("Authorization", "Bearer "+tokPerm)
	rrTerm := httptest.NewRecorder()
	srv.ServeHTTP(rrTerm, reqTerm)
	if rrTerm.Code != http.StatusForbidden || !strings.Contains(rrTerm.Body.String(), `"private"`) {
		t.Fatalf("expected 403 private on /terminal, got %d: %s", rrTerm.Code, rrTerm.Body.String())
	}
	reqTr := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7901/v1/client/sessions/"+ag.ID+"/transcript", nil)
	reqTr.Header.Set("Authorization", "Bearer "+tokPerm)
	rrTr := httptest.NewRecorder()
	srv.ServeHTTP(rrTr, reqTr)
	if rrTr.Code != http.StatusOK || strings.Contains(rrTr.Body.String(), "PRIVATE TERMINAL OUTPUT") {
		t.Fatalf("private agent screen must be withheld on /transcript, got %d: %s", rrTr.Code, rrTr.Body.String())
	}
}
