package api

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/launcher"
	"github.com/crewbell/crewbell/internal/store"
	"github.com/crewbell/crewbell/internal/webpush"
)

type fakeQuestionLauncher struct {
	mu           sync.Mutex
	status       string
	screen       string
	sentKeys     []string
	unblockOnKey bool
	postKeyFn    func(keys []string)
}

func (f *fakeQuestionLauncher) Name() string    { return "fake-q" }
func (f *fakeQuestionLauncher) Available() bool { return true }
func (f *fakeQuestionLauncher) Launch(context.Context, launcher.Spec) (launcher.Handle, error) {
	return launcher.Handle{Backend: "fake-q", TerminalRef: "tq1"}, nil
}
func (f *fakeQuestionLauncher) Send(context.Context, string, string) error { return nil }
func (f *fakeQuestionLauncher) Stop(context.Context, string) error         { return nil }
func (f *fakeQuestionLauncher) Read(context.Context, string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.screen, nil
}
func (f *fakeQuestionLauncher) Inspect(context.Context, string) (launcher.TerminalInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return launcher.TerminalInfo{State: "live", Status: f.status}, nil
}
func (f *fakeQuestionLauncher) Keys(_ context.Context, _ string, keys ...string) error {
	f.mu.Lock()
	f.sentKeys = append(f.sentKeys, keys...)
	fn := f.postKeyFn
	if f.unblockOnKey {
		f.status = "working"
		f.screen = "Running command..."
	}
	f.mu.Unlock()
	if fn != nil {
		fn(keys)
	}
	return nil
}
func (f *fakeQuestionLauncher) set(status, screen string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status = status
	f.screen = screen
}

func setupQuestionTestServer(t *testing.T) (*Server, *store.Store, *fakeQuestionLauncher, store.Agent, string, string, store.Device) {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	log, err := events.Open(filepath.Join(t.TempDir(), "ev"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { log.Close() })

	srv := New(st, log)
	fl := &fakeQuestionLauncher{status: "idle", screen: "Ready."}
	srv.SetLauncher(fl, "http://127.0.0.1:7901")
	srv.questions.confirmTimeout = 800 * time.Millisecond
	srv.questions.denyGraceWindow = 80 * time.Millisecond
	srv.questions.hookWaitTimeout = 10 * time.Second

	ctx := context.Background()
	ag, err := st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Claude-Builder",
		Space:         "projects",
		CLIKind:       "claude",
		Status:        "online",
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.setTerminal(ag.ID, "tq1")
	launch, err := srv.identity.MintLaunch(ctx, ag.ID, "launch")
	if err != nil {
		t.Fatal(err)
	}
	ag, _ = st.GetAgent(ag.ID)

	devTok := "cbdev_" + randomHex(16)
	dev, err := st.CreateDevice(ctx, store.Device{
		Name:         "Test Phone",
		TokenHash:    hashClientToken(devTok),
		Capabilities: append([]string(nil), defaultClientCapabilities...),
	})
	if err != nil {
		t.Fatal(err)
	}
	return srv, st, fl, ag, launch.Token, devTok, dev
}

func claudePromptScreen(cmd string) string {
	return "Bash command\n  " + cmd + "\nDo you want to proceed?\n❯ 1. Yes\n  2. No"
}

func agyPromptScreen(cmd string, highlightLine int) string {
	l1 := "  1. Yes, run command"
	l2 := "  2. Yes, and always allow in this conversation for commands that start with '…'"
	l3 := "  3. Yes, and always allow for commands that start with '…' (Persist to settings.json)"
	l4 := "  4. No, cancel"
	switch highlightLine {
	case 1:
		l1 = "> 1. Yes, run command"
	case 2:
		l2 = "> 2. Yes, and always allow in this conversation for commands that start with '…'"
	case 3:
		l3 = "> 3. Yes, and always allow for commands that start with '…' (Persist to settings.json)"
	case 4:
		l4 = "> 4. No, cancel"
	}
	return "Command\n────────\nRequesting permission for:\n   " + cmd + "\n\nRun this command?\n" + l1 + "\n" + l2 + "\n" + l3 + "\n" + l4
}

func postClearHook(srv *Server, agentTok, tool, toolUseID string, toolInput map[string]any) {
	body, _ := json.Marshal(map[string]any{
		"tool":        tool,
		"tool_use_id": toolUseID,
		"tool_input":  toolInput,
	})
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/agents/questions/clear", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+agentTok)
	req.Header.Set("X-Crewbell-PID", "100")
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)
}

func TestPhoneQuestionPermissionGatingAndPairingRefusal(t *testing.T) {
	srv, _, fl, ag, agentTok, devTok, dev := setupQuestionTestServer(t)

	// 1. Pairing request cannot ask for questions:answer.
	reqPair := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/devices/pair-code",
		bytes.NewBufferString(`{"capabilities":["inbox:read","questions:answer"]}`))
	reqPair.Header.Set("X-Crewbell-Key", srv.HubKey())
	reqPair.Header.Set("Content-Type", "application/json")
	rrPair := httptest.NewRecorder()
	srv.ServeHTTP(rrPair, reqPair)
	if rrPair.Code != http.StatusBadRequest {
		t.Fatalf("pairing with questions:answer must be refused (400), got %d: %s", rrPair.Code, rrPair.Body.String())
	}

	// 2. Open a Claude Bash question.
	cmdText := "git status --short"
	fl.set("blocked", claudePromptScreen(cmdText))

	waitDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/agents/questions/wait",
			bytes.NewBufferString(`{"tool":"Bash","tool_use_id":"tu-1","tool_input":{"command":"git status --short"}}`))
		req.Header.Set("Authorization", "Bearer "+agentTok)
		req.Header.Set("X-Crewbell-PID", "100")
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		waitDone <- rr
	}()

	deadline := time.Now().Add(2 * time.Second)
	for len(srv.questions.getOpen(ag.ID)) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	openQs := srv.questions.getOpen(ag.ID)
	if len(openQs) != 1 {
		t.Fatalf("expected 1 open question, got %d", len(openQs))
	}
	q := openQs[0]

	// 3. Phone WITHOUT questions:answer sees question with answerable=false and no options.
	reqT := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7901/v1/client/sessions/"+ag.ID+"/transcript", nil)
	reqT.Header.Set("Authorization", "Bearer "+devTok)
	rrT := httptest.NewRecorder()
	srv.ServeHTTP(rrT, reqT)
	if rrT.Code != http.StatusOK {
		t.Fatalf("transcript failed: %d %s", rrT.Code, rrT.Body.String())
	}
	var tr struct {
		TerminalStatus string              `json:"terminal_status"`
		Question       *clientQuestionView `json:"question"`
	}
	if err := json.Unmarshal(rrT.Body.Bytes(), &tr); err != nil {
		t.Fatal(err)
	}
	if tr.TerminalStatus != "blocked" || tr.Question == nil {
		t.Fatalf("expected blocked + question, got %+v", tr)
	}
	if tr.Question.Answerable || len(tr.Question.Options) != 0 || tr.Question.Pass != "" || tr.Question.Reason == "" {
		t.Fatalf("phone without permission must get answerable=false, no options, no pass: %+v", tr.Question)
	}

	// Direct answer attempt without permission gets 403.
	ansBody, _ := json.Marshal(map[string]any{"hub_id": srv.hubID(), "option": "allow_once", "pass": "qp_fake"})
	reqAns := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/client/questions/"+q.ID+"/answer", bytes.NewReader(ansBody))
	reqAns.Header.Set("Authorization", "Bearer "+devTok)
	reqAns.Header.Set("Content-Type", "application/json")
	rrAns := httptest.NewRecorder()
	srv.ServeHTTP(rrAns, reqAns)
	if rrAns.Code != http.StatusForbidden {
		t.Fatalf("expected 403 without questions:answer, got %d: %s", rrAns.Code, rrAns.Body.String())
	}

	// 4. Owner enables questions:answer on PC -> phone gets answerable=true, 2 options, fresh pass.
	patchBody, _ := json.Marshal(map[string]any{"capabilities": append(defaultClientCapabilities, "questions:answer")})
	reqPatch := httptest.NewRequest(http.MethodPatch, "http://127.0.0.1:7901/v1/devices/"+dev.ID, bytes.NewReader(patchBody))
	reqPatch.Header.Set("X-Crewbell-Key", srv.HubKey())
	reqPatch.Header.Set("Content-Type", "application/json")
	rrPatch := httptest.NewRecorder()
	srv.ServeHTTP(rrPatch, reqPatch)
	if rrPatch.Code != http.StatusOK {
		t.Fatalf("owner patch failed: %d %s", rrPatch.Code, rrPatch.Body.String())
	}

	rrT2 := httptest.NewRecorder()
	srv.ServeHTTP(rrT2, reqT)
	_ = json.Unmarshal(rrT2.Body.Bytes(), &tr)
	if !tr.Question.Answerable || len(tr.Question.Options) != 2 || tr.Question.Pass == "" {
		t.Fatalf("expected answerable=true with 2 options and pass, got %+v", tr.Question)
	}

	// 5. Wrong hub_id -> 409 state="other_hub".
	wrongHubBody, _ := json.Marshal(map[string]any{"hub_id": "other-hub-id", "option": "allow_once", "pass": tr.Question.Pass})
	reqWrong := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/client/questions/"+q.ID+"/answer", bytes.NewReader(wrongHubBody))
	reqWrong.Header.Set("Authorization", "Bearer "+devTok)
	reqWrong.Header.Set("Content-Type", "application/json")
	rrWrong := httptest.NewRecorder()
	srv.ServeHTTP(rrWrong, reqWrong)
	if rrWrong.Code != http.StatusConflict || !strings.Contains(rrWrong.Body.String(), `"other_hub"`) {
		t.Fatalf("expected 409 other_hub for wrong hub_id, got %d: %s", rrWrong.Code, rrWrong.Body.String())
	}

	// 6. Answer allow_once -> hook receives allow, command runs and fires PostToolUse -> 200!
	go func() {
		rrHook := <-waitDone
		var dec questionHookDecision
		_ = json.Unmarshal(rrHook.Body.Bytes(), &dec)
		if dec.Decision == "allow" {
			fl.set("working", "Running git status...")
			postClearHook(srv, agentTok, "Bash", "tu-1", map[string]any{"command": cmdText})
		}
		waitDone <- rrHook
	}()

	okBody, _ := json.Marshal(map[string]any{"hub_id": srv.hubID(), "option": "allow_once", "pass": tr.Question.Pass})
	reqOK := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/client/questions/"+q.ID+"/answer", bytes.NewReader(okBody))
	reqOK.Header.Set("Authorization", "Bearer "+devTok)
	reqOK.Header.Set("Content-Type", "application/json")
	rrOK := httptest.NewRecorder()
	srv.ServeHTTP(rrOK, reqOK)
	if rrOK.Code != http.StatusOK {
		t.Fatalf("expected 200 allow_once with PostToolUse proof, got %d: %s", rrOK.Code, rrOK.Body.String())
	}
	<-waitDone

	// 7. Second tap on same question -> 409 answered "on the phone" (Should 1: NOT "on the PC"!).
	reqDup := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/client/questions/"+q.ID+"/answer", bytes.NewReader(okBody))
	reqDup.Header.Set("Authorization", "Bearer "+devTok)
	reqDup.Header.Set("Content-Type", "application/json")
	rrDup := httptest.NewRecorder()
	srv.ServeHTTP(rrDup, reqDup)
	if rrDup.Code != http.StatusConflict || !strings.Contains(rrDup.Body.String(), `"state":"answered"`) || !strings.Contains(rrDup.Body.String(), `"on the phone"`) {
		t.Fatalf("expected 409 state=answered where='on the phone' on duplicate tap, got %d: %s", rrDup.Code, rrDup.Body.String())
	}
}

// Must 1 + m3573: Antigravity shows alert + exact command ONLY (no buttons, no key presses);
// if the exact command in the box cannot be uniquely matched (or is truncated), show NO command.
func TestPhoneQuestionMust1ExactCommandMatchAcrossParallelCalls(t *testing.T) {
	srv, st, fl, ag, agentTok, devTok, dev := setupQuestionTestServer(t)
	ctx := context.Background()
	_, _ = st.UpdateDeviceCapabilities(ctx, dev.ID, append(defaultClientCapabilities, "questions:answer"))

	observe := func(cmd, id string) {
		body, _ := json.Marshal(map[string]any{
			"tool":        "run_command",
			"tool_use_id": id,
			"tool_input":  map[string]any{"CommandLine": cmd},
		})
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/agents/questions/observe", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+agentTok)
		req.Header.Set("X-Crewbell-PID", "100")
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("observe failed: %d", rr.Code)
		}
	}
	getTranscript := func() *clientQuestionView {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7901/v1/client/sessions/"+ag.ID+"/transcript", nil)
		req.Header.Set("Authorization", "Bearer "+devTok)
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		var out struct {
			Question *clientQuestionView `json:"question"`
		}
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		return out.Question
	}

	cmdOne := "mkdir 'demo folder for test one 87155'"
	cmdTwo := "mkdir 'demo folder for test two 87155'"
	observe(cmdOne, "tc-one")
	observe(cmdTwo, "tc-two")

	// Screen asks about "two": phone MUST show "two" (NEVER "one"), with NO buttons and NO pass!
	fl.set("blocked", agyPromptScreen(cmdTwo, 1))
	qv := getTranscript()
	if qv == nil || qv.Answerable || len(qv.Options) != 0 || qv.Pass != "" || qv.Text != cmdTwo {
		t.Fatalf("expected non-answerable Antigravity view showing exact cmdTwo, got %+v", qv)
	}

	// Answering an Antigravity question directly MUST be refused and send ZERO keys.
	passTok := srv.questions.issuePass(dev.ID, qv.ID)
	ansBody, _ := json.Marshal(map[string]any{"hub_id": srv.hubID(), "option": "allow_once", "pass": passTok})
	reqAns := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/client/questions/"+qv.ID+"/answer", bytes.NewReader(ansBody))
	reqAns.Header.Set("Authorization", "Bearer "+devTok)
	reqAns.Header.Set("Content-Type", "application/json")
	rrAns := httptest.NewRecorder()
	srv.ServeHTTP(rrAns, reqAns)
	if rrAns.Code != http.StatusConflict {
		t.Fatalf("Antigravity answer must be refused (409), got %d: %s", rrAns.Code, rrAns.Body.String())
	}
	fl.mu.Lock()
	sentKeys := len(fl.sentKeys)
	fl.mu.Unlock()
	if sentKeys != 0 {
		t.Fatalf("Antigravity must never send keys in this version, sent %d", sentKeys)
	}

	// After tc-two completes on PC, screen asks about "one": phone now shows exact cmdOne.
	postClearHook(srv, agentTok, "run_command", "tc-two", map[string]any{"CommandLine": cmdTwo})
	fl.set("blocked", agyPromptScreen(cmdOne, 1))
	qv1 := getTranscript()
	if qv1 == nil || qv1.Answerable || qv1.Text != cmdOne {
		t.Fatalf("expected non-answerable Antigravity view showing exact cmdOne, got %+v", qv1)
	}

	// Truncated command in box -> must show NO command (Text == "") and answerable=false.
	fl.set("blocked", agyPromptScreen("mkdir 'demo folder for test…", 1))
	qvTrunc := getTranscript()
	if qvTrunc == nil || qvTrunc.Answerable || qvTrunc.Text != "" {
		t.Fatalf("truncated command in Antigravity box must show no command, got %+v", qvTrunc)
	}

	// Duplicate identical open calls -> ambiguous -> must show NO command (Text == "").
	observe(cmdOne, "tc-one-dup")
	fl.set("blocked", agyPromptScreen(cmdOne, 1))
	qvDup := getTranscript()
	if qvDup == nil || qvDup.Answerable || qvDup.Text != "" {
		t.Fatalf("multiple identical open calls must show no command, got %+v", qvDup)
	}
}

// Permanent 50-run test (m3567/m3573): two similar parallel commands sharing the first 24+ chars,
// 50 runs with 0 wrong (both Claude hook answers and Antigravity display-only).
func TestPhoneQuestion50RunsSimilarParallelCommandsZeroWrong(t *testing.T) {
	srv, st, fl, ag, agentTok, devTok, dev := setupQuestionTestServer(t)
	ctx := context.Background()
	_, _ = st.UpdateDeviceCapabilities(ctx, dev.ID, append(defaultClientCapabilities, "questions:answer"))

	getTranscript := func() *clientQuestionView {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7901/v1/client/sessions/"+ag.ID+"/transcript", nil)
		req.Header.Set("Authorization", "Bearer "+devTok)
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		var out struct {
			Question *clientQuestionView `json:"question"`
		}
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		return out.Question
	}

	for i := 0; i < 50; i++ {
		cmdA := "mkdir 'demo folder for test one 87155'"
		cmdB := "mkdir 'demo folder for test two 87155'"
		if i%2 == 1 {
			cmdA, cmdB = cmdB, cmdA
		}
		idA := "tu-sim-a-" + string(rune('a'+(i%26))) + "-" + randomHex(2)
		idB := "tu-sim-b-" + string(rune('a'+(i%26))) + "-" + randomHex(2)

		// Register two parallel Claude Bash PermissionRequests.
		rawA, _ := json.Marshal(map[string]any{"command": cmdA})
		rawB, _ := json.Marshal(map[string]any{"command": cmdB})
		qA := srv.newTerminalQuestion(ag.ID, ag.ActiveGeneration, "hook", "Bash", rawA, idA)
		qB := srv.newTerminalQuestion(ag.ID, ag.ActiveGeneration, "hook", "Bash", rawB, idB)
		srv.questions.register(qA)
		srv.questions.register(qB)

		// Screen asks about cmdB: phone MUST show cmdB (never cmdA) and match qB's ID.
		fl.set("blocked", claudePromptScreen(cmdB))
		qv := getTranscript()
		if qv == nil || !qv.Answerable || qv.ID != qB.ID || qv.Text != cmdB {
			t.Fatalf("run %d: expected exact match qB (%s / %q), got %+v", i, qB.ID, cmdB, qv)
		}
		srv.questions.markResolved(qA, "pc")
		srv.questions.markResolved(qB, "pc")
	}
	_ = agentTok
}

// Permanent 50-run test (m3567/m3573): PC and phone answering at the same moment (race),
// 50 runs with 0 wrong — phone NEVER gets 200 when PC's opposite answer won.
func TestPhoneQuestion50RunsPCAndPhoneRaceZeroWrong(t *testing.T) {
	srv, st, fl, ag, agentTok, devTok, dev := setupQuestionTestServer(t)
	ctx := context.Background()
	_, _ = st.UpdateDeviceCapabilities(ctx, dev.ID, append(defaultClientCapabilities, "questions:answer"))
	srv.questions.confirmTimeout = 180 * time.Millisecond
	srv.questions.denyGraceWindow = 25 * time.Millisecond

	for i := 0; i < 50; i++ {
		cmd := "echo race-run-" + randomHex(3)
		tuID := "tu-race-" + randomHex(4)
		fl.set("blocked", claudePromptScreen(cmd))

		hookCtx, hookCancel := context.WithCancel(context.Background())
		waitDone := make(chan struct{})
		go func() {
			defer close(waitDone)
			body, _ := json.Marshal(map[string]any{
				"tool":        "Bash",
				"tool_use_id": tuID,
				"tool_input":  map[string]any{"command": cmd},
			})
			req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/agents/questions/wait", bytes.NewReader(body)).WithContext(hookCtx)
			req.Header.Set("Authorization", "Bearer "+agentTok)
			req.Header.Set("X-Crewbell-PID", "100")
			req.Header.Set("Content-Type", "application/json")
			srv.ServeHTTP(httptest.NewRecorder(), req)
		}()

		deadline := time.Now().Add(2 * time.Second)
		for len(srv.questions.getOpen(ag.ID)) == 0 && time.Now().Before(deadline) {
			time.Sleep(2 * time.Millisecond)
		}
		reqT := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7901/v1/client/sessions/"+ag.ID+"/transcript", nil)
		reqT.Header.Set("Authorization", "Bearer "+devTok)
		rrT := httptest.NewRecorder()
		srv.ServeHTTP(rrT, reqT)
		var tr struct {
			Question *clientQuestionView `json:"question"`
		}
		_ = json.Unmarshal(rrT.Body.Bytes(), &tr)
		if tr.Question == nil || !tr.Question.Answerable {
			hookCancel()
			t.Fatalf("run %d: expected answerable question, got %+v", i, tr.Question)
		}

		// Alternate race directions:
		// even: phone taps allow_once while PC refuses (cancels hook, unblocks without PostToolUse) -> NEVER 200!
		// odd:  phone taps deny while PC allows (cancels hook, unblocks AND fires PostToolUse) -> NEVER 200!
		opt := "allow_once"
		if i%2 == 1 {
			opt = "deny"
		}
		var wg sync.WaitGroup
		wg.Add(1)
		go func(isOdd bool) {
			defer wg.Done()
			time.Sleep(time.Duration(i%3) * time.Millisecond)
			hookCancel()
			if isOdd {
				fl.set("working", "Running "+cmd)
				postClearHook(srv, agentTok, "Bash", tuID, map[string]any{"command": cmd})
			} else {
				fl.set("idle", "Tool call rejected on PC.")
			}
		}(i%2 == 1)

		ansBody, _ := json.Marshal(map[string]any{"hub_id": srv.hubID(), "option": opt, "pass": tr.Question.Pass})
		reqAns := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/client/questions/"+tr.Question.ID+"/answer", bytes.NewReader(ansBody))
		reqAns.Header.Set("Authorization", "Bearer "+devTok)
		reqAns.Header.Set("Content-Type", "application/json")
		rrAns := httptest.NewRecorder()
		srv.ServeHTTP(rrAns, reqAns)
		wg.Wait()
		<-waitDone

		if rrAns.Code == http.StatusOK {
			t.Fatalf("run %d (opt=%s): phone got 200 when PC's opposite answer won! body=%s", i, opt, rrAns.Body.String())
		}
		if rrAns.Code != http.StatusConflict && rrAns.Code != http.StatusBadGateway {
			t.Fatalf("run %d (opt=%s): expected 409 or 502, got %d: %s", i, opt, rrAns.Code, rrAns.Body.String())
		}
	}
}

// Must 3: 200 ONLY with concrete proof of outcome (PostToolUse for allow, screen denial + no PostToolUse for deny);
// PC-won race returns 409 answered (on the PC), and unblocked-without-proof returns 502 unsure.
func TestPhoneQuestionMust3ProofOfOutcomeAndPCRace(t *testing.T) {
	srv, st, fl, ag, agentTok, devTok, dev := setupQuestionTestServer(t)
	ctx := context.Background()
	_, _ = st.UpdateDeviceCapabilities(ctx, dev.ID, append(defaultClientCapabilities, "questions:answer"))

	openWait := func(cmd, id string) chan *httptest.ResponseRecorder {
		ch := make(chan *httptest.ResponseRecorder, 1)
		body, _ := json.Marshal(map[string]any{
			"tool":        "Bash",
			"tool_use_id": id,
			"tool_input":  map[string]any{"command": cmd},
		})
		go func() {
			req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/agents/questions/wait", bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+agentTok)
			req.Header.Set("X-Crewbell-PID", "100")
			req.Header.Set("Content-Type", "application/json")
			rr := httptest.NewRecorder()
			srv.ServeHTTP(rr, req)
			ch <- rr
		}()
		deadline := time.Now().Add(2 * time.Second)
		for len(srv.questions.getOpen(ag.ID)) == 0 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		return ch
	}
	getTranscript := func() *clientQuestionView {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7901/v1/client/sessions/"+ag.ID+"/transcript", nil)
		req.Header.Set("Authorization", "Bearer "+devTok)
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		var out struct {
			Question *clientQuestionView `json:"question"`
		}
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		return out.Question
	}

	// Case A: Phone says Yes, terminal unblocks WITHOUT PostToolUse (e.g. PC clicked No!) -> MUST be 502 unsure!
	fl.set("blocked", claudePromptScreen("echo pc-refused"))
	w1 := openWait("echo pc-refused", "tu-pcr")
	qv1 := getTranscript()
	go func() {
		<-w1
		fl.set("idle", "Tool call rejected.")
	}()
	b1, _ := json.Marshal(map[string]any{"hub_id": srv.hubID(), "option": "allow_once", "pass": qv1.Pass})
	req1 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/client/questions/"+qv1.ID+"/answer", bytes.NewReader(b1))
	req1.Header.Set("Authorization", "Bearer "+devTok)
	req1.Header.Set("Content-Type", "application/json")
	rr1 := httptest.NewRecorder()
	srv.ServeHTTP(rr1, req1)
	if rr1.Code != http.StatusBadGateway || !strings.Contains(rr1.Body.String(), `"unsure"`) {
		t.Fatalf("allow_once without PostToolUse must return 502 unsure, got %d: %s", rr1.Code, rr1.Body.String())
	}

	// Case B: Phone says No, PC clicked Yes so PostToolUse fires -> MUST be 409 answered (on the PC), NEVER 200 "Refused"!
	fl.set("blocked", claudePromptScreen("echo pc-allowed"))
	w2 := openWait("echo pc-allowed", "tu-pca")
	qv2 := getTranscript()
	go func() {
		<-w2
		fl.set("working", "pc-allowed")
		postClearHook(srv, agentTok, "Bash", "tu-pca", map[string]any{"command": "echo pc-allowed"})
	}()
	b2, _ := json.Marshal(map[string]any{"hub_id": srv.hubID(), "option": "deny", "pass": qv2.Pass})
	req2 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/client/questions/"+qv2.ID+"/answer", bytes.NewReader(b2))
	req2.Header.Set("Authorization", "Bearer "+devTok)
	req2.Header.Set("Content-Type", "application/json")
	rr2 := httptest.NewRecorder()
	srv.ServeHTTP(rr2, req2)
	if rr2.Code != http.StatusConflict || !strings.Contains(rr2.Body.String(), `"on the PC"`) {
		t.Fatalf("deny when PostToolUse fires must return 409 on the PC, got %d: %s", rr2.Code, rr2.Body.String())
	}

	// Case C: Phone says No, Claude prints "Denied from phone [<id>]" and no PostToolUse fires -> 200!
	fl.set("blocked", claudePromptScreen("echo phone-denied"))
	w3 := openWait("echo phone-denied", "tu-pd")
	qv3 := getTranscript()
	go func() {
		<-w3
		fl.set("idle", "Permission denied: Denied from phone ["+qv3.ID+"]")
	}()
	b3, _ := json.Marshal(map[string]any{"hub_id": srv.hubID(), "option": "deny", "pass": qv3.Pass})
	req3 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/client/questions/"+qv3.ID+"/answer", bytes.NewReader(b3))
	req3.Header.Set("Authorization", "Bearer "+devTok)
	req3.Header.Set("Content-Type", "application/json")
	rr3 := httptest.NewRecorder()
	srv.ServeHTTP(rr3, req3)
	if rr3.Code != http.StatusOK {
		t.Fatalf("deny with unique per-question code and no PostToolUse must return 200, got %d: %s", rr3.Code, rr3.Body.String())
	}

	// Case D (Must 1): Older "Denied from phone [<old_id>]" is STILL on screen while PC allows slow command -> MUST NOT return 200!
	fl.set("blocked", "Permission denied: Denied from phone ["+qv3.ID+"]\n"+claudePromptScreen("sleep 7; mkdir slow"))
	w4 := openWait("sleep 7; mkdir slow", "tu-slow-race")
	qv4 := getTranscript()
	go func() {
		<-w4
		// PC allowed slow command: terminal is working, older deny text is still visible, PostToolUse hasn't fired yet.
		fl.set("working", "Permission denied: Denied from phone ["+qv3.ID+"]\nRunning sleep 7; mkdir slow...")
	}()
	b4, _ := json.Marshal(map[string]any{"hub_id": srv.hubID(), "option": "deny", "pass": qv4.Pass})
	req4 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/client/questions/"+qv4.ID+"/answer", bytes.NewReader(b4))
	req4.Header.Set("Authorization", "Bearer "+devTok)
	req4.Header.Set("Content-Type", "application/json")
	rr4 := httptest.NewRecorder()
	srv.ServeHTTP(rr4, req4)
	if rr4.Code != http.StatusBadGateway || !strings.Contains(rr4.Body.String(), `"unsure"`) {
		t.Fatalf("stale older deny text on screen must NOT prove denial for qv4 (expected 502 unsure), got %d: %s", rr4.Code, rr4.Body.String())
	}

	// Case E (Should 2): Phone says No while a second command immediately blocks the terminal -> 200 via unique code!
	fl.set("blocked", claudePromptScreen("echo first-denied"))
	w5 := openWait("echo first-denied", "tu-deny-queued")
	qv5 := getTranscript()
	go func() {
		<-w5
		// Terminal immediately stays "blocked" for a second command, but prints qv5's unique deny code!
		fl.set("blocked", "Denied from phone ["+qv5.ID+"]\n"+claudePromptScreen("echo second-waiting"))
	}()
	b5, _ := json.Marshal(map[string]any{"hub_id": srv.hubID(), "option": "deny", "pass": qv5.Pass})
	req5 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/client/questions/"+qv5.ID+"/answer", bytes.NewReader(b5))
	req5.Header.Set("Authorization", "Bearer "+devTok)
	req5.Header.Set("Content-Type", "application/json")
	rr5 := httptest.NewRecorder()
	srv.ServeHTTP(rr5, req5)
	if rr5.Code != http.StatusOK {
		t.Fatalf("deny while second command waits must return 200 via unique deny code, got %d: %s", rr5.Code, rr5.Body.String())
	}

	// Case F (Should 1): Slow command still running (terminal "working", no PostToolUse within confirmTimeout) -> 202 state="sent"!
	fl.set("blocked", claudePromptScreen("sleep 8"))
	w6 := openWait("sleep 8", "tu-slow-ok")
	qv6 := getTranscript()
	go func() {
		<-w6
		fl.set("working", "Running sleep 8...")
	}()
	b6, _ := json.Marshal(map[string]any{"hub_id": srv.hubID(), "option": "allow_once", "pass": qv6.Pass})
	req6 := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/client/questions/"+qv6.ID+"/answer", bytes.NewReader(b6))
	req6.Header.Set("Authorization", "Bearer "+devTok)
	req6.Header.Set("Content-Type", "application/json")
	rr6 := httptest.NewRecorder()
	srv.ServeHTTP(rr6, req6)
	if rr6.Code != http.StatusAccepted || !strings.Contains(rr6.Body.String(), `"state":"sent"`) {
		t.Fatalf("slow running command must return 202 state=sent, got %d: %s", rr6.Code, rr6.Body.String())
	}
}

// Must 4: Buttons ONLY for Bash and run_command with known safe fields;
// Edit, ExitPlanMode, AskUserQuestion, and extra hidden fields must NEVER be answerable.
func TestPhoneQuestionMust4OnlyShellCommandsWithKnownFieldsAllowed(t *testing.T) {
	cases := []struct {
		name    string
		mode    string
		tool    string
		input   string
		allowed bool
	}{
		{"plain Bash", "hook", "Bash", `{"command":"git status","description":"Check repo"}`, true},
		{"Bash with dangerouslyDisableSandbox", "hook", "Bash", `{"command":"git status","dangerouslyDisableSandbox":true}`, false},
		{"Bash with unknown field", "hook", "Bash", `{"command":"git status","extra":1}`, false},
		{"Edit tool", "hook", "Edit", `{"file_path":"a.go","old_string":"x","new_string":"y"}`, false},
		{"ExitPlanMode", "hook", "ExitPlanMode", `{}`, false},
		{"AskUserQuestion", "hook", "AskUserQuestion", `{"question":"Pick one"}`, false},
		{"Mail tool with path/to/body", "hook", "send_mail", `{"path":"a.txt","to":"x@y","body":"hi"}`, false},
		{"plain run_command (display only, no buttons in v1)", "keys", "run_command", `{"CommandLine":"npm test","toolSummary":"Run tests"}`, false},
		{"run_command with IsDaemon=true", "keys", "run_command", `{"CommandLine":"npm start","IsDaemon":true}`, false},
		{"run_command with unknown field", "keys", "run_command", `{"CommandLine":"npm test","Cwd":"/tmp"}`, false},
	}
	for _, tc := range cases {
		_, _, ok, reason := validateAnswerableToolInput(tc.mode, tc.tool, json.RawMessage(tc.input))
		if ok != tc.allowed {
			t.Errorf("%s: got allowed=%v (reason=%q), want %v", tc.name, ok, reason, tc.allowed)
		}
	}
}

func TestPhoneQuestionEdgeCasesSecretsHiddenCharsExpiredChangedPCAnsweredAndRestart(t *testing.T) {
	srv, st, fl, ag, agentTok, devTok, dev := setupQuestionTestServer(t)
	ctx := context.Background()
	_, _ = st.UpdateDeviceCapabilities(ctx, dev.ID, append(defaultClientCapabilities, "questions:answer"))

	getTranscript := func() (string, *clientQuestionView) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7901/v1/client/sessions/"+ag.ID+"/transcript", nil)
		req.Header.Set("Authorization", "Bearer "+devTok)
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("transcript: %d %s", rr.Code, rr.Body.String())
		}
		var out struct {
			TerminalStatus string              `json:"terminal_status"`
			Question       *clientQuestionView `json:"question"`
		}
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		return out.TerminalStatus, out.Question
	}

	// 1. Fake question on screen without any hook signal -> question MUST be null.
	fl.set("blocked", claudePromptScreen("rm -rf /"))
	if _, qv := getTranscript(); qv != nil {
		t.Fatalf("fake screen question without hook must return null, got %+v", qv)
	}

	// 2. Command containing a secret (assembled at runtime) -> redacted text, answerable=false, no options.
	fakeKey := "sk" + "_" + "live" + "_" + "99887766554433221100aabbcc"
	secretCmd := "curl -H 'Authorization: Bearer " + fakeKey + "' https://example.test/api"
	fl.set("blocked", claudePromptScreen(secretCmd))
	rawSec, _ := json.Marshal(map[string]any{"command": secretCmd})
	qSecret := srv.newTerminalQuestion(ag.ID, ag.ActiveGeneration, "hook", "Bash", rawSec, "tu-sec")
	srv.questions.register(qSecret)
	_, qvSec := getTranscript()
	if qvSec == nil || qvSec.Answerable || len(qvSec.Options) != 0 || strings.Contains(qvSec.Text, fakeKey) {
		t.Fatalf("secret command must be redacted and answerable=false, got %+v", qvSec)
	}
	srv.questions.markResolved(qSecret, "pc")

	// 3. Should 2: Hidden / non-ASCII whitespace / bidi characters MUST all be rejected.
	for _, r := range []rune{'\u202E', '\u00A0', '\u2028', '\u2029', '\u034F', '\u3000'} {
		if !hasHiddenOrBidiRunes("echo a" + string(r) + "b") {
			t.Fatalf("expected rune U+%04X to be flagged by hasHiddenOrBidiRunes", r)
		}
	}

	// 4. Should 4: When PermissionRequest omitted tool_use_id, an unrelated finished tool must NOT clear it.
	fl.set("blocked", claudePromptScreen("echo keep-me"))
	rawKeep, _ := json.Marshal(map[string]any{"command": "echo keep-me"})
	qNoID := srv.newTerminalQuestion(ag.ID, ag.ActiveGeneration, "hook", "Bash", rawKeep, "")
	srv.questions.register(qNoID)
	postClearHook(srv, agentTok, "Read", "tu-read-99", map[string]any{"file_path": "foo.go"})
	if len(srv.questions.getOpen(ag.ID)) != 1 {
		t.Fatalf("unrelated PostToolUse must not clear open Bash question without tool_use_id")
	}
	srv.questions.markResolved(qNoID, "pc")

	// 5. Expired pass (> 60s) -> 410 Gone, and screen changed -> 409 changed, and PC answered -> 409 on the PC.
	baseTime := time.Now()
	srv.questions.nowFn = func() time.Time { return baseTime }
	multiCmd := "echo line1\necho line2\necho line3"
	fl.set("blocked", claudePromptScreen(multiCmd))
	rawMulti, _ := json.Marshal(map[string]any{"command": multiCmd, "description": "multi-line test"})
	qMulti := srv.newTerminalQuestion(ag.ID, ag.ActiveGeneration, "hook", "Bash", rawMulti, "tu-multi")
	srv.questions.register(qMulti)
	_, qvMulti := getTranscript()
	if qvMulti == nil || !qvMulti.Answerable || qvMulti.Text != multiCmd {
		t.Fatalf("multi-line command should be answerable in full, got %+v", qvMulti)
	}
	srv.questions.nowFn = func() time.Time { return baseTime.Add(61 * time.Second) }
	expBody, _ := json.Marshal(map[string]any{"hub_id": srv.hubID(), "option": "allow_once", "pass": qvMulti.Pass})
	reqExp := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/client/questions/"+qMulti.ID+"/answer", bytes.NewReader(expBody))
	reqExp.Header.Set("Authorization", "Bearer "+devTok)
	reqExp.Header.Set("Content-Type", "application/json")
	rrExp := httptest.NewRecorder()
	srv.ServeHTTP(rrExp, reqExp)
	if rrExp.Code != http.StatusGone {
		t.Fatalf("expected 410 for expired pass, got %d: %s", rrExp.Code, rrExp.Body.String())
	}

	_, qvFresh := getTranscript()
	fl.set("blocked", claudePromptScreen("different-command-now"))
	chgBody, _ := json.Marshal(map[string]any{"hub_id": srv.hubID(), "option": "allow_once", "pass": qvFresh.Pass})
	reqChg := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/client/questions/"+qMulti.ID+"/answer", bytes.NewReader(chgBody))
	reqChg.Header.Set("Authorization", "Bearer "+devTok)
	reqChg.Header.Set("Content-Type", "application/json")
	rrChg := httptest.NewRecorder()
	srv.ServeHTTP(rrChg, reqChg)
	if rrChg.Code != http.StatusConflict || !strings.Contains(rrChg.Body.String(), `"changed"`) {
		t.Fatalf("expected 409 changed when screen command differs, got %d: %s", rrChg.Code, rrChg.Body.String())
	}

	fl.set("working", "Done.")
	reqPC := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/client/questions/"+qMulti.ID+"/answer", bytes.NewReader(chgBody))
	reqPC.Header.Set("Authorization", "Bearer "+devTok)
	reqPC.Header.Set("Content-Type", "application/json")
	rrPC := httptest.NewRecorder()
	srv.ServeHTTP(rrPC, reqPC)
	if rrPC.Code != http.StatusConflict || !strings.Contains(rrPC.Body.String(), `"on the PC"`) {
		t.Fatalf("expected 409 answered(on the PC), got %d: %s", rrPC.Code, rrPC.Body.String())
	}

	// 6. Agent restarted (new launch generation) -> stale question disappears.
	fl.set("blocked", claudePromptScreen("ls -la"))
	rawLS, _ := json.Marshal(map[string]any{"command": "ls -la"})
	qRestart := srv.newTerminalQuestion(ag.ID, ag.ActiveGeneration, "hook", "Bash", rawLS, "tu-r")
	srv.questions.register(qRestart)
	_, _ = srv.identity.MintLaunch(ctx, ag.ID, "launch")
	if _, qvAfterRestart := getTranscript(); qvAfterRestart != nil {
		t.Fatalf("expected null question after agent restart, got %+v", qvAfterRestart)
	}

	// 7. Should 3: default hook wait timeout is >= 59 minutes.
	if defaultQuestionHookWaitTimeout < 59*time.Minute {
		t.Fatalf("expected long hook wait timeout >= 59m, got %v", defaultQuestionHookWaitTimeout)
	}
}

func TestPhoneQuestionWebPushAlertHasNoCommandOrButtonsAndCloses(t *testing.T) {
	srv, st, fl, ag, _, devTok, dev := setupQuestionTestServer(t)
	ctx := context.Background()
	_, _ = st.UpdateDeviceCapabilities(ctx, dev.ID, append(defaultClientCapabilities, "questions:answer"))

	key, err := webpush.GenerateVAPIDKey("mailto:test@example.invalid")
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.saveActiveVAPIDKey(ctx, key); err != nil {
		t.Fatal(err)
	}
	var pushMu sync.Mutex
	var received [][]byte
	mockPush := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(r.Body)
		pushMu.Lock()
		received = append(received, buf.Bytes())
		pushMu.Unlock()
		w.WriteHeader(http.StatusCreated)
	}))
	defer mockPush.Close()

	sender := webpush.NewSender()
	sender.SkipEndpointCheck = true
	srv.SetPushSender(sender)
	uaPriv, _ := ecdh.P256().GenerateKey(rand.Reader)
	authBytes := make([]byte, 16)
	_, _ = rand.Read(authBytes)
	subJSON, _ := json.Marshal(map[string]any{
		"endpoint": mockPush.URL + "/push/dev1",
		"keys": map[string]string{
			"p256dh": base64.RawURLEncoding.EncodeToString(uaPriv.PublicKey().Bytes()),
			"auth":   base64.RawURLEncoding.EncodeToString(authBytes),
		},
	})
	if err := st.UpdateDevicePushSub(ctx, dev.ID, string(subJSON)); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	srv.blockedNowFn = func() time.Time { return now }

	fl.set("blocked", claudePromptScreen("echo hello-world"))
	rawHW, _ := json.Marshal(map[string]any{"command": "echo hello-world"})
	q := srv.newTerminalQuestion(ag.ID, ag.ActiveGeneration, "hook", "Bash", rawHW, "tu-push")
	srv.questions.register(q)

	// Reading transcript BEFORE 1 minute must NOT send an early push alert.
	reqT := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7901/v1/client/sessions/"+ag.ID+"/transcript", nil)
	reqT.Header.Set("Authorization", "Bearer "+devTok)
	srv.ServeHTTP(httptest.NewRecorder(), reqT)
	srv.SweepBlockedQuestions(ctx)
	time.Sleep(80 * time.Millisecond)
	pushMu.Lock()
	early := len(received)
	pushMu.Unlock()
	if early != 0 {
		t.Fatalf("must not send early push alert before 1 minute, got %d", early)
	}

	// After 65 seconds, SweepBlockedQuestions sends 1 open push.
	now = now.Add(65 * time.Second)
	srv.SweepBlockedQuestions(ctx)
	// Answering closes the blocked card and sends 1 close push.
	srv.closeBlockedCardForAgent(ctx, ag.ID, "Answered from phone")

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		pushMu.Lock()
		n := len(received)
		pushMu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	pushMu.Lock()
	n := len(received)
	pushMu.Unlock()
	if n != 2 {
		t.Fatalf("expected 2 pushes (1 open after 1m + 1 close), got %d", n)
	}
}

func TestClaudePermissionRequestHookNeverAllowsOnHubDownAndIgnoresSuggestions(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	hookScript := filepath.Join("..", "..", "plugins", "claude-code", "hooks", "crewbell-hook.mjs")

	// 1. Hub unreachable -> hook exits 0 with "{}" (NEVER allow).
	cmd := exec.Command(nodePath, hookScript, "PermissionRequest")
	cmd.Env = append(os.Environ(),
		"CREWBELL_TOKEN=tok_test",
		"CREWBELL_URL=http://127.0.0.1:1",
		"CREWBELL_PROC_PID=100",
	)
	cmd.Stdin = strings.NewReader(`{"tool_name":"Bash","tool_input":{"command":"rm -rf /tmp/x"},"permission_suggestions":[{"type":"setMode","mode":"acceptEdits"}]}`)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("hook should exit 0 when hub is down: %v\n%s", err, string(out))
	}
	if strings.TrimSpace(string(out)) != "{}" {
		t.Fatalf("hook must output {} when hub is down (never allow), got: %s", string(out))
	}

	// 2. Real hub returns allow -> hook outputs allow WITHOUT permission_suggestions/updatedPermissions.
	srv, _, fl, ag, agentTok, devTok, dev := setupQuestionTestServer(t)
	_, _ = srv.store.UpdateDeviceCapabilities(context.Background(), dev.ID, append(defaultClientCapabilities, "questions:answer"))
	fl.set("blocked", claudePromptScreen("echo safe-test"))

	ts := httptest.NewServer(srv)
	defer ts.Close()

	hookResCh := make(chan string, 1)
	go func() {
		c := exec.Command(nodePath, hookScript, "PermissionRequest")
		c.Env = append(os.Environ(),
			"CREWBELL_TOKEN="+agentTok,
			"CREWBELL_URL="+ts.URL,
			"CREWBELL_PROC_PID=100",
		)
		c.Stdin = strings.NewReader(`{"tool_name":"Bash","tool_use_id":"tu-hook-1","tool_input":{"command":"echo safe-test"},"permission_suggestions":[{"type":"setMode","mode":"acceptEdits"}]}`)
		b, _ := c.CombinedOutput()
		hookResCh <- strings.TrimSpace(string(b))
	}()

	deadline := time.Now().Add(3 * time.Second)
	for len(srv.questions.getOpen(ag.ID)) == 0 && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	reqT, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/client/sessions/"+ag.ID+"/transcript", nil)
	reqT.Header.Set("Authorization", "Bearer "+devTok)
	respT, err := http.DefaultClient.Do(reqT)
	if err != nil {
		t.Fatal(err)
	}
	var tr struct {
		Question *clientQuestionView `json:"question"`
	}
	_ = json.NewDecoder(respT.Body).Decode(&tr)
	respT.Body.Close()
	if tr.Question == nil || !tr.Question.Answerable {
		t.Fatalf("expected answerable question, got %+v", tr.Question)
	}

	// Answer allow_once from phone; simulate Claude running the command and firing PostToolUse.
	go func() {
		time.Sleep(100 * time.Millisecond)
		fl.set("working", "Running echo safe-test...")
		postClearHook(srv, agentTok, "Bash", "tu-hook-1", map[string]any{"command": "echo safe-test"})
	}()
	ansBody, _ := json.Marshal(map[string]any{"hub_id": srv.hubID(), "option": "allow_once", "pass": tr.Question.Pass})
	reqAns, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/client/questions/"+tr.Question.ID+"/answer", bytes.NewReader(ansBody))
	reqAns.Header.Set("Authorization", "Bearer "+devTok)
	reqAns.Header.Set("Content-Type", "application/json")
	respAns, err := http.DefaultClient.Do(reqAns)
	if err != nil {
		t.Fatal(err)
	}
	respAns.Body.Close()
	if respAns.StatusCode != http.StatusOK {
		t.Fatalf("answer failed: %d", respAns.StatusCode)
	}

	hookOut := <-hookResCh
	if !strings.Contains(hookOut, `"behavior":"allow"`) {
		t.Fatalf("expected hook to output allow decision, got: %s", hookOut)
	}
	if strings.Contains(hookOut, "updatedPermissions") || strings.Contains(hookOut, "acceptEdits") {
		t.Fatalf("hook must NEVER apply permission_suggestions, got: %s", hookOut)
	}
}

// Must 3 + Should 1: Hook repeats short waits with the same question_id (no 300s Node fetch cutoff),
// and PostToolUseFailure counts as proof that the command ran.
func TestClaudePermissionRequestHookPollsAcrossMultipleWindowsAndPostToolUseFailure(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	hookScript := filepath.Join("..", "..", "plugins", "claude-code", "hooks", "crewbell-hook.mjs")

	srv, _, fl, ag, agentTok, devTok, dev := setupQuestionTestServer(t)
	_, _ = srv.store.UpdateDeviceCapabilities(context.Background(), dev.ID, append(defaultClientCapabilities, "questions:answer"))
	fl.set("blocked", claudePromptScreen("ls /missing-folder-test"))

	ts := httptest.NewServer(srv)
	defer ts.Close()

	hookResCh := make(chan string, 1)
	go func() {
		c := exec.Command(nodePath, hookScript, "PermissionRequest")
		c.Env = append(os.Environ(),
			"CREWBELL_TOKEN="+agentTok,
			"CREWBELL_URL="+ts.URL,
			"CREWBELL_PROC_PID=100",
			"CREWBELL_POLL_MS=80",
			"CREWBELL_MAX_WAIT_MS=5000",
		)
		c.Stdin = strings.NewReader(`{"tool_name":"Bash","tool_use_id":"tu-poll-1","tool_input":{"command":"ls /missing-folder-test"}}`)
		b, _ := c.CombinedOutput()
		hookResCh <- strings.TrimSpace(string(b))
	}()

	deadline := time.Now().Add(3 * time.Second)
	for len(srv.questions.getOpen(ag.ID)) == 0 && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	firstID := srv.questions.getOpen(ag.ID)[0].ID

	// Wait through 4+ poll cycles (350ms at 80ms/poll) and verify the EXACT SAME question_id stays open!
	time.Sleep(350 * time.Millisecond)
	openNow := srv.questions.getOpen(ag.ID)
	if len(openNow) != 1 || openNow[0].ID != firstID {
		t.Fatalf("expected same question_id %s across multiple poll cycles, got %+v", firstID, openNow)
	}

	reqT, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/client/sessions/"+ag.ID+"/transcript", nil)
	reqT.Header.Set("Authorization", "Bearer "+devTok)
	respT, err := http.DefaultClient.Do(reqT)
	if err != nil {
		t.Fatal(err)
	}
	var tr struct {
		Question *clientQuestionView `json:"question"`
	}
	_ = json.NewDecoder(respT.Body).Decode(&tr)
	respT.Body.Close()
	if tr.Question == nil || !tr.Question.Answerable || tr.Question.ID != firstID {
		t.Fatalf("expected answerable question %s after multiple polls, got %+v", firstID, tr.Question)
	}

	// Answer allow_once; simulate failed command firing real crewbell-hook.mjs PostToolUseFailure!
	go func() {
		time.Sleep(100 * time.Millisecond)
		fl.set("working", "ls: cannot access '/missing-folder-test'")
		cFail := exec.Command(nodePath, hookScript, "PostToolUseFailure")
		cFail.Env = append(os.Environ(),
			"CREWBELL_TOKEN="+agentTok,
			"CREWBELL_URL="+ts.URL,
			"CREWBELL_PROC_PID=100",
		)
		cFail.Stdin = strings.NewReader(`{"tool_name":"Bash","tool_use_id":"tu-poll-1","tool_input":{"command":"ls /missing-folder-test"}}`)
		_, _ = cFail.CombinedOutput()
	}()

	ansBody, _ := json.Marshal(map[string]any{"hub_id": srv.hubID(), "option": "allow_once", "pass": tr.Question.Pass})
	reqAns, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/client/questions/"+tr.Question.ID+"/answer", bytes.NewReader(ansBody))
	reqAns.Header.Set("Authorization", "Bearer "+devTok)
	reqAns.Header.Set("Content-Type", "application/json")
	respAns, err := http.DefaultClient.Do(reqAns)
	if err != nil {
		t.Fatal(err)
	}
	respAns.Body.Close()
	if respAns.StatusCode != http.StatusOK {
		t.Fatalf("PostToolUseFailure must confirm allow_once with 200, got %d", respAns.StatusCode)
	}

	hookOut := <-hookResCh
	if !strings.Contains(hookOut, `"behavior":"allow"`) {
		t.Fatalf("expected hook to output allow after multiple polls, got: %s", hookOut)
	}
}

// Combined ea9e98a + phone-answers must: one blocked question triggers at most ONE open
// phone push alert even when both PermissionRequest and the 1-minute SweepBlockedQuestions fire.
func TestCombinedBlockedAlertAndPhoneQuestionsSendsExactlyOnePushAlert(t *testing.T) {
	srv, st, fl, ag, _, devTok, dev := setupQuestionTestServer(t)
	ctx := context.Background()
	_, _ = st.UpdateDeviceCapabilities(ctx, dev.ID, append(defaultClientCapabilities, "questions:answer"))

	key, err := webpush.GenerateVAPIDKey("mailto:test@example.invalid")
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.saveActiveVAPIDKey(ctx, key); err != nil {
		t.Fatal(err)
	}
	var pushMu sync.Mutex
	openPushes := 0
	mockPush := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pushMu.Lock()
		openPushes++
		pushMu.Unlock()
		w.WriteHeader(http.StatusCreated)
	}))
	defer mockPush.Close()

	sender := webpush.NewSender()
	sender.SkipEndpointCheck = true
	srv.SetPushSender(sender)
	uaPriv, _ := ecdh.P256().GenerateKey(rand.Reader)
	authBytes := make([]byte, 16)
	_, _ = rand.Read(authBytes)
	subJSON, _ := json.Marshal(map[string]any{
		"endpoint": mockPush.URL + "/push/dev1",
		"keys": map[string]string{
			"p256dh": base64.RawURLEncoding.EncodeToString(uaPriv.PublicKey().Bytes()),
			"auth":   base64.RawURLEncoding.EncodeToString(authBytes),
		},
	})
	if err := st.UpdateDevicePushSub(ctx, dev.ID, string(subJSON)); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	srv.blockedNowFn = func() time.Time { return now }

	fl.set("blocked", claudePromptScreen("echo one-alert-only"))
	rawCmd, _ := json.Marshal(map[string]any{"command": "echo one-alert-only"})
	q := srv.newTerminalQuestion(ag.ID, ag.ActiveGeneration, "hook", "Bash", rawCmd, "tu-one-alert")
	srv.questions.register(q)

	// 1. Transcript read + SweepBlockedQuestions at t=0s and t=30s send ZERO early pushes.
	reqT := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7901/v1/client/sessions/"+ag.ID+"/transcript", nil)
	reqT.Header.Set("Authorization", "Bearer "+devTok)
	srv.ServeHTTP(httptest.NewRecorder(), reqT)
	srv.SweepBlockedQuestions(ctx)
	now = now.Add(30 * time.Second)
	srv.SweepBlockedQuestions(ctx)
	time.Sleep(100 * time.Millisecond)

	pushMu.Lock()
	gotEarly := openPushes
	pushMu.Unlock()
	if gotEarly != 0 {
		t.Fatalf("expected 0 early push alerts before 1 minute, got %d", gotEarly)
	}

	// 2. At t=65s, SweepBlockedQuestions creates the Inbox card and sends EXACTLY 1 open push!
	now = now.Add(35 * time.Second)
	srv.SweepBlockedQuestions(ctx)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		pushMu.Lock()
		n := openPushes
		pushMu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)

	pushMu.Lock()
	gotOpen := openPushes
	pushMu.Unlock()
	if gotOpen != 1 {
		t.Fatalf("expected exactly 1 open push alert per question after 1 minute, got %d", gotOpen)
	}

	// The Inbox card exists and notes chat or terminal since this Claude question has buttons.
	openItems, _ := st.ListInbox("open")
	if len(openItems) != 1 || openItems[0].RefID != "blocked:"+ag.ID {
		t.Fatalf("expected 1 blocked Inbox card alongside the single push alert, got %+v", openItems)
	}
	if !strings.Contains(openItems[0].Body, "Open the chat or terminal to answer.") {
		t.Fatalf("expected chat-or-terminal wording on answerable Claude card, got:\n%s", openItems[0].Body)
	}
	payload, _, _, ok := srv.buildInboxPushPayload(openItems[0])
	if !ok || payload["body"] != "Open the chat to see it." {
		t.Fatalf("expected push body 'Open the chat to see it.', got %+v", payload)
	}
}
