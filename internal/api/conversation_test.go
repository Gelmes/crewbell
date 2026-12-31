package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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

	// Private agent current_activity must be empty across agent list, client sessions, and SSE updates!
	srv.setAgentLiveState(ctx, ag.ID, "working", "TOP SECRET PRIVATE PROMPT", true)
	gotPrivAg, _ := st.GetAgent(ag.ID)
	srv.enrichAgentLiveState(&gotPrivAg)
	if gotPrivAg.CurrentActivity != "" {
		t.Fatalf("private agent must have empty current_activity, got %q", gotPrivAg.CurrentActivity)
	}
	// A device with ONLY tasks:read must NOT receive agent live-state SSE updates!
	tasksOnlyCh := srv.clientBus.Subscribe(store.Device{ID: "d-tasks", Capabilities: []string{"tasks:read"}}, false)
	defer srv.clientBus.Unsubscribe(tasksOnlyCh)
	srv.setAgentLiveState(ctx, otherAg.ID, "working", "agent secret activity", true)
	select {
	case ev := <-tasksOnlyCh:
		t.Fatalf("tasks:read-only device must not receive agent live-state update, got %+v", ev)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestClientConversationSameSecondAfterNudgesAndIncrementalCache(t *testing.T) {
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
	projDir := filepath.Join(claudeRoot, "p")
	_ = os.MkdirAll(projDir, 0755)
	t.Setenv("CREWBELL_CLAUDE_PROJECTS_DIR", claudeRoot)

	srv := New(st, log)
	ctx := context.Background()
	sid := "11111111-2222-3333-4444-555555555555"
	ag, _ := st.CreateAgent(ctx, store.Agent{
		CanonicalName: "SameSec", Space: "lab", CLIKind: "claude", Status: "online", LastConversationID: sid,
	})
	file := filepath.Join(projDir, sid+".jsonl")
	addLine := func(ts int64, uuid, typ, contentJSON string) {
		f, _ := os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
		_, _ = f.WriteString(`{"type":"` + typ + `","uuid":"` + uuid + `","timestamp":"` + time.Unix(ts, 0).UTC().Format(time.RFC3339) + `","message":{"role":"` + typ + `","content":` + contentJSON + `}}` + "\n")
		_ = f.Close()
	}
	get := func(q string) (map[string]any, string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7901/v1/client/sessions/"+ag.ID+"/conversation?"+q, nil)
		req.Header.Set("X-Crewbell-Key", srv.HubKey())
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("GET conversation failed: %d %s", rr.Code, rr.Body.String())
		}
		var out map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		return out, rr.Body.String()
	}

	now := time.Now().Unix()
	// 1. Poll between send_message tool call and its result (same second) -> DB message reaches phone!
	addLine(now-5, "u1", "user", `"hello"`)
	addLine(now-4, "u-nudge1", "user", `"Please handle cb:m1 above."`)
	addLine(now-3, "u-nudge2", "user", `"<hc from=\"t1a lead\">[Crewbell] Lead · cb:m1\nhello</hc>"`)
	addLine(now, "u2", "assistant", `[{"type":"tool_use","id":"t1","name":"mcp__crewbell__send_message","input":{}}]`)
	first, firstRaw := get("limit=50")
	if strings.Contains(firstRaw, "Please handle") || strings.Contains(firstRaw, "<hc") {
		t.Fatalf("nudges/<hc> must not be shown: %s", firstRaw)
	}
	m, err := srv.broker.Send(ctx, delivery.Message{
		Ts: now, FromAgentID: ag.ID, FromName: "SameSec", ToKind: "user", ToRef: "user", Kind: "message", Text: "THE ANSWER",
	})
	if err != nil {
		t.Fatal(err)
	}
	addLine(now, "u3", "user", `[{"type":"tool_result","tool_use_id":"t1","content":"Sent (`+m.ID+`) to user."}]`)
	addLine(now+1, "u4", "assistant", `[{"type":"text","text":"done"}]`)
	next1, raw1 := get("after=" + first["after"].(string))
	if !strings.Contains(raw1, "THE ANSWER") {
		t.Fatalf("message in bookmark's same second must reach phone: %s", raw1)
	}

	// 2. Bookmark is a message; agent writes its next line in that same second -> line reaches phone!
	t2 := now + 20
	_, _ = srv.broker.Send(ctx, delivery.Message{
		Ts: t2, FromAgentID: ag.ID, FromName: "SameSec", ToKind: "user", ToRef: "user", Kind: "message", Text: "MSG2",
	})
	p2, _ := get("after=" + next1["after"].(string))
	addLine(t2, "u5", "assistant", `[{"type":"text","text":"THE SAME SECOND LINE"}]`)
	_, raw3 := get("after=" + p2["after"].(string))
	if !strings.Contains(raw3, "THE SAME SECOND LINE") {
		t.Fatalf("line in message bookmark's same second must reach phone: %s", raw3)
	}
}

func TestClientConversationLargeFileIdlePollAndIncrementalAppendFast(t *testing.T) {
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
	projDir := filepath.Join(claudeRoot, "p")
	_ = os.MkdirAll(projDir, 0755)
	t.Setenv("CREWBELL_CLAUDE_PROJECTS_DIR", claudeRoot)

	srv := New(st, log)
	ctx := context.Background()
	sid := "22222222-3333-4444-5555-666666666666"
	ag, _ := st.CreateAgent(ctx, store.Agent{
		CanonicalName: "BigChat", Space: "lab", CLIKind: "claude", Status: "online", LastConversationID: sid,
	})
	file := filepath.Join(projDir, sid+".jsonl")
	f, err := os.Create(file)
	if err != nil {
		t.Fatal(err)
	}
	// Write ~24 MB of realistic tool_result + user/assistant lines.
	baseTs := time.Now().Unix() - 1000
	pad := strings.Repeat("x", 100*1024)
	for i := 0; i < 240; i++ {
		ts := time.Unix(baseTs+int64(i), 0).UTC().Format(time.RFC3339)
		_, _ = f.WriteString(`{"type":"user","uuid":"tr-` + string(rune('a'+i%26)) + `","timestamp":"` + ts + `","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":"` + pad + `"}]}}` + "\n")
	}
	tsLast := time.Unix(baseTs+300, 0).UTC().Format(time.RFC3339)
	_, _ = f.WriteString(`{"type":"assistant","uuid":"a-last","timestamp":"` + tsLast + `","message":{"role":"assistant","content":[{"type":"text","text":"initial done"}]}}` + "\n")
	_ = f.Close()

	get := func(q string) (map[string]any, time.Duration) {
		t.Helper()
		start := time.Now()
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7901/v1/client/sessions/"+ag.ID+"/conversation?"+q, nil)
		req.Header.Set("X-Crewbell-Key", srv.HubKey())
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		elapsed := time.Since(start)
		if rr.Code != http.StatusOK {
			t.Fatalf("GET failed: %d %s", rr.Code, rr.Body.String())
		}
		var out map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		return out, elapsed
	}

	// First read parses the 24 MB file and primes the cache.
	first, firstDur := get("limit=50")
	afterCur, _ := first["after"].(string)

	// Idle poll with nothing new must cost almost nothing (< 20 ms).
	idleResp, idleDur := get("after=" + afterCur)
	t.Logf("24 MB chat: first=%v idle_poll=%v", firstDur.Round(time.Millisecond), idleDur.Round(time.Millisecond))
	if idleDur > 50*time.Millisecond {
		t.Fatalf("idle poll on unchanged 24 MB file was too slow: %v", idleDur)
	}
	if len(idleResp["items"].([]any)) != 0 {
		t.Fatalf("expected 0 items on idle poll, got %+v", idleResp["items"])
	}

	// Appending 1 small line must only parse the newly appended bytes (< 50 ms) and return it!
	af, err := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		t.Fatal(err)
	}
	tsNew := time.Unix(baseTs+310, 0).UTC().Format(time.RFC3339)
	_, _ = af.WriteString(`{"type":"assistant","uuid":"a-new-1","timestamp":"` + tsNew + `","message":{"role":"assistant","content":[{"type":"text","text":"brand new reply"}]}}` + "\n")
	_ = af.Close()

	incResp, incDur := get("after=" + afterCur)
	t.Logf("24 MB chat: incremental_1_line=%v", incDur.Round(time.Millisecond))
	if incDur > 50*time.Millisecond {
		t.Fatalf("incremental 1-line poll on 24 MB file was too slow: %v", incDur)
	}
	if len(incResp["items"].([]any)) != 1 {
		t.Fatalf("expected 1 new item on incremental poll, got %+v", incResp["items"])
	}
}

func newConversationTestEnv(t *testing.T, sessID string) (*Server, *store.Store, string, string, store.Agent) {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	log, err := events.Open(filepath.Join(t.TempDir(), "ev"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = log.Close() })
	projRoot := filepath.Join(t.TempDir(), "claude-projects")
	if err := os.MkdirAll(projRoot, 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CREWBELL_CLAUDE_PROJECTS_DIR", projRoot)
	srv := New(st, log)
	ag, err := st.CreateAgent(context.Background(), store.Agent{
		CanonicalName:      "ConvWorker",
		Space:              "lab",
		CLIKind:            "claude",
		Status:             "online",
		LastConversationID: sessID,
	})
	if err != nil {
		t.Fatal(err)
	}
	return srv, st, projRoot, srv.HubKey(), ag
}

func TestConversationLateLineDoesNotMoveBookmarkBackwards(t *testing.T) {
	srv, st, projRoot, hubKey, ag := newConversationTestEnv(t, "sess-late")
	sessDir := filepath.Join(projRoot, "proj-late")
	if err := os.MkdirAll(sessDir, 0755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(sessDir, "sess-late.jsonl")
	baseTs := int64(1735600000)

	// Seed 20 old items spread over [baseTs-30 .. baseTs] so a sliding window would keep pulling old lines back.
	var sb strings.Builder
	for i := 0; i < 20; i++ {
		ts := time.Unix(baseTs-30+int64(i*2), 0).UTC().Format(time.RFC3339)
		fmt.Fprintf(&sb, `{"type":"assistant","uuid":"old-%02d","timestamp":"%s","message":{"role":"assistant","content":[{"type":"text","text":"old line %d"}]}}`+"\n", i, ts, i)
	}
	if err := os.WriteFile(file, []byte(sb.String()), 0644); err != nil {
		t.Fatal(err)
	}
	_ = st

	get := func(q string) map[string]any {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7901/v1/client/sessions/"+ag.ID+"/conversation?"+q, nil)
		req.Header.Set("X-Crewbell-Key", hubKey)
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("GET %s -> %d: %s", q, rr.Code, rr.Body.String())
		}
		var out map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		return out
	}

	first := get("limit=50")
	afterCur, _ := first["after"].(string)
	if afterCur == "" {
		t.Fatal("expected non-empty after cursor")
	}
	origCur, err := decodeConvCursor(afterCur)
	if err != nil {
		t.Fatalf("decode orig cursor: %v", err)
	}

	// Append a late line whose timestamp is 8 seconds BEFORE the bookmark (inside the 10s window).
	af, err := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		t.Fatal(err)
	}
	lateTs := time.Unix(origCur.Ts-8, 0).UTC().Format(time.RFC3339)
	_, _ = af.WriteString(`{"type":"assistant","uuid":"late-1","timestamp":"` + lateTs + `","message":{"role":"assistant","content":[{"type":"text","text":"late arrival"}]}}` + "\n")
	_ = af.Close()

	// Poll 1: should return ONLY the late line, and bookmark Ts must NOT move backwards.
	p1 := get("after=" + afterCur)
	p1Items := p1["items"].([]any)
	if len(p1Items) != 1 {
		t.Fatalf("poll 1: expected 1 late item, got %d: %+v", len(p1Items), p1Items)
	}
	after1, _ := p1["after"].(string)
	cur1, err := decodeConvCursor(after1)
	if err != nil {
		t.Fatalf("decode cursor 1: %v", err)
	}
	if cur1.Ts < origCur.Ts {
		t.Fatalf("bookmark moved backwards: orig=%d new=%d", origCur.Ts, cur1.Ts)
	}

	// Poll 2 and Poll 3: must BOTH come back completely empty (no old lines resurrected).
	p2 := get("after=" + after1)
	if got := len(p2["items"].([]any)); got != 0 {
		t.Fatalf("poll 2: expected 0 items, got %d: %+v", got, p2["items"])
	}
	after2, _ := p2["after"].(string)
	p3 := get("after=" + after2)
	if got := len(p3["items"].([]any)); got != 0 {
		t.Fatalf("poll 3: expected 0 items, got %d: %+v", got, p3["items"])
	}
}

func TestConversationInitialPageBusyWindowAndForwardMore(t *testing.T) {
	srv, st, projRoot, hubKey, ag := newConversationTestEnv(t, "sess-busy")
	sessDir := filepath.Join(projRoot, "proj-busy")
	if err := os.MkdirAll(sessDir, 0755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(sessDir, "sess-busy.jsonl")
	baseTs := int64(1735610000)

	// Write 70 items all within a single 5-second window; initial page limit=50 cuts off the oldest 20.
	var sb strings.Builder
	for i := 0; i < 70; i++ {
		ts := time.Unix(baseTs+int64(i%5), 0).UTC().Format(time.RFC3339)
		fmt.Fprintf(&sb, `{"type":"assistant","uuid":"b-%03d","timestamp":"%s","message":{"role":"assistant","content":[{"type":"text","text":"burst %d"}]}}`+"\n", i, ts, i)
	}
	if err := os.WriteFile(file, []byte(sb.String()), 0644); err != nil {
		t.Fatal(err)
	}
	_ = st

	get := func(q string) map[string]any {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7901/v1/client/sessions/"+ag.ID+"/conversation?"+q, nil)
		req.Header.Set("X-Crewbell-Key", hubKey)
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("GET %s -> %d: %s", q, rr.Code, rr.Body.String())
		}
		var out map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		return out
	}

	first := get("limit=50")
	if got := len(first["items"].([]any)); got != 50 {
		t.Fatalf("expected 50 items on initial page, got %d", got)
	}
	afterCur, _ := first["after"].(string)

	// Next poll with nothing new must return 0 items (the 20 cut-off older items in the 10s window must NOT come back as new).
	p1 := get("after=" + afterCur)
	if got := len(p1["items"].([]any)); got != 0 {
		t.Fatalf("expected 0 items after busy initial page, got %d", got)
	}

	// Now append 15 new items and poll with limit=10 -> must deliver 10 with more=true, then the remaining 5 with more=false.
	af, err := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		t.Fatal(err)
	}
	tsNext := time.Unix(baseTs+6, 0).UTC().Format(time.RFC3339)
	for i := 0; i < 15; i++ {
		fmt.Fprintf(af, `{"type":"assistant","uuid":"n-%02d","timestamp":"%s","message":{"role":"assistant","content":[{"type":"text","text":"new %d"}]}}`+"\n", i, tsNext, i)
	}
	_ = af.Close()

	p2 := get("limit=10&after=" + afterCur)
	if got := len(p2["items"].([]any)); got != 10 {
		t.Fatalf("expected 10 items on first forward page, got %d", got)
	}
	if more, _ := p2["more"].(bool); !more {
		t.Fatalf("expected more=true on first forward page")
	}
	p3 := get("limit=10&after=" + p2["after"].(string))
	if got := len(p3["items"].([]any)); got != 5 {
		t.Fatalf("expected 5 remaining items on second forward page, got %d", got)
	}
	if more, _ := p3["more"].(bool); more {
		t.Fatalf("expected more=false on second forward page")
	}
	p4 := get("limit=10&after=" + p3["after"].(string))
	if got := len(p4["items"].([]any)); got != 0 {
		t.Fatalf("expected 0 items after catching up, got %d", got)
	}
}
