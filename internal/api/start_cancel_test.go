package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewbell/crewbell/internal/api"
	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/launcher"
	"github.com/crewbell/crewbell/internal/store"
)

type cancelSafeLauncher struct {
	started     chan struct{}
	release     chan struct{}
	launchErr   error
	launchRef   string
	findRef     string
	findInfo    launcher.TerminalInfo
	launchCount int
}

var _ launcher.TerminalFinder = (*cancelSafeLauncher)(nil)

func (l *cancelSafeLauncher) Name() string    { return "fake-herdr" }
func (l *cancelSafeLauncher) Available() bool { return true }
func (l *cancelSafeLauncher) Launch(ctx context.Context, _ launcher.Spec) (launcher.Handle, error) {
	l.launchCount++
	if l.started != nil {
		close(l.started)
	}
	if l.release != nil {
		select {
		case <-l.release:
		case <-ctx.Done():
			return launcher.Handle{}, ctx.Err()
		}
	}
	if l.launchErr != nil {
		return launcher.Handle{}, l.launchErr
	}
	return launcher.Handle{Backend: "fake-herdr", TerminalRef: l.launchRef}, nil
}
func (l *cancelSafeLauncher) FindByName(_ context.Context, _ string) (launcher.TerminalInfo, string, error) {
	return l.findInfo, l.findRef, nil
}

func TestStartAgentSurvivesCallerCancelAndAdoptsNameTakenWithoutLosingConversation(t *testing.T) {
	t.Run("caller cancel mid-launch still records terminal and preserves conversation", func(t *testing.T) {
		st, err := store.Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		log, _ := events.Open("")
		srv := api.New(st, log)
		fl := &cancelSafeLauncher{
			started:   make(chan struct{}),
			release:   make(chan struct{}),
			launchRef: "t88",
		}
		srv.SetLauncher(fl, "http://127.0.0.1:7901")

		ag, _ := st.CreateAgent(context.Background(), store.Agent{
			CanonicalName:      "Roger",
			Space:              "projects",
			CLIKind:            "claude",
			Status:             "sleeping",
			LastConversationID: "conv-keep-me",
		})

		reqCtx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := srv.StartAgent(reqCtx, ag.ID, false, true)
			done <- err
		}()

		<-fl.started
		cancel() // Caller cancels right after launch begins!
		time.Sleep(20 * time.Millisecond)
		close(fl.release) // Backend finishes creating terminal t88.

		if err := <-done; err != nil {
			t.Fatalf("StartAgent should finish cleanly despite caller cancel, got err: %v", err)
		}
		got, _ := st.GetAgent(ag.ID)
		if got.TerminalRef != "t88" {
			t.Fatalf("expected hub to record terminal t88 after caller cancel, got %q", got.TerminalRef)
		}
		if got.LastConversationID != "conv-keep-me" {
			t.Fatalf("conversation ID must NEVER be cleared on cancel; got %q", got.LastConversationID)
		}
	})

	t.Run("name_taken adopts verified live terminal of this agent and keeps conversation", func(t *testing.T) {
		st, err := store.Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		log, _ := events.Open("")
		srv := api.New(st, log)
		ag, _ := st.CreateAgent(context.Background(), store.Agent{
			CanonicalName:      "Roger",
			Space:              "projects",
			Cwd:                `C:\Projects\Roger`,
			CLIKind:            "claude",
			Status:             "sleeping",
			LastConversationID: "conv-precious-123",
		})
		fl := &cancelSafeLauncher{
			launchErr: launcher.ErrTerminalNameTaken,
			findRef:   "t77",
			findInfo: launcher.TerminalInfo{
				State:  "live",
				Status: "idle",
				Cwd:    `c:\projects\roger`,
				Labels: map[string]string{"crewbell.agent": ag.ID},
				Argv:   []string{"crewbell.exe", "exec", "CREWBELL_AGENT=" + ag.ID, "--", "claude.exe", "--resume", "conv-precious-123"},
			},
		}
		srv.SetLauncher(fl, "http://127.0.0.1:7901")

		res, err := srv.StartAgent(context.Background(), ag.ID, false, true)
		if err != nil {
			t.Fatalf("name_taken should adopt verified terminal, got err: %v", err)
		}
		if res["status"] != "already_online" || res["terminal"] != "t77" {
			t.Fatalf("expected adopted already_online terminal t77, got %+v", res)
		}
		if fl.launchCount != 0 {
			t.Fatalf("pre-mint adoption should not even invoke Launch; launchCount=%d", fl.launchCount)
		}
		got, _ := st.GetAgent(ag.ID)
		if got.TerminalRef != "t77" {
			t.Fatalf("expected adopted terminal_ref t77 persisted, got %q", got.TerminalRef)
		}
		if got.LastConversationID != "conv-precious-123" {
			t.Fatalf("conversation ID must NEVER be cleared on name_taken; got %q", got.LastConversationID)
		}
	})

	t.Run("adopted running agent keeps its live token and can still send a message", func(t *testing.T) {
		st, err := store.Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		log, _ := events.Open("")
		srv := api.New(st, log)
		key := srv.HubKey()

		ag, _ := st.CreateAgent(context.Background(), store.Agent{
			CanonicalName:      "Roger",
			Space:              "projects",
			Cwd:                `C:\Projects\Roger`,
			CLIKind:            "claude",
			Status:             "online",
			LastConversationID: "conv-live-1",
		})
		peer, _ := st.CreateAgent(context.Background(), store.Agent{
			CanonicalName: "Ken",
			Space:         "projects",
			Status:        "online",
		})

		do := func(method, path, body, token string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(method, "http://127.0.0.1:7901"+path, bytes.NewBufferString(body))
			req.Host = "127.0.0.1:7901"
			if body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			if token == "owner" {
				req.Header.Set("X-Crewbell-Key", key)
			} else if token != "" {
				req.Header.Set("Authorization", "Bearer "+token)
				req.Header.Set("X-Crewbell-PID", "4242")
			}
			rr := httptest.NewRecorder()
			srv.ServeHTTP(rr, req)
			return rr
		}

		// 1. Mint launch token for running Roger.
		rrL := do("POST", "/v1/agents/"+ag.ID+"/launches", `{"intent":"launch"}`, "owner")
		var lResp struct {
			Token string `json:"token"`
		}
		_ = json.Unmarshal(rrL.Body.Bytes(), &lResp)
		if lResp.Token == "" {
			t.Fatalf("failed to mint initial token: %d %s", rrL.Code, rrL.Body.String())
		}

		// 2. Simulate orphan live terminal (hub has no terminal_ref, but hc has Roger's live terminal t77).
		fl := &cancelSafeLauncher{
			launchErr: launcher.ErrTerminalNameTaken,
			findRef:   "t77",
			findInfo: launcher.TerminalInfo{
				State:  "live",
				Status: "idle",
				Cwd:    `C:\Projects\Roger`,
				Labels: map[string]string{"crewbell.agent": ag.ID},
				Argv:   []string{"crewbell.exe", "exec", "CREWBELL_AGENT=" + ag.ID, "--", "claude.exe", "--resume", "conv-live-1"},
			},
		}
		srv.SetLauncher(fl, "http://127.0.0.1:7901")

		// 3. StartAgent adopts t77 WITHOUT minting a new token.
		res, err := srv.StartAgent(context.Background(), ag.ID, false, true)
		if err != nil || res["status"] != "already_online" || res["terminal"] != "t77" {
			t.Fatalf("expected adoption of t77, got res=%+v err=%v", res, err)
		}

		// 4. Running Roger's original token MUST STILL WORK to send a message (no 409 generation superseded!).
		mcpBody := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"send_message","arguments":{"to":"` + peer.ID + `","text":"Still connected after adoption!"}}}`
		rrMsg := do("POST", "/v1/mcp", mcpBody, lResp.Token)
		if rrMsg.Code != 200 {
			t.Fatalf("adopted agent's token failed after adoption: code=%d body=%s", rrMsg.Code, rrMsg.Body.String())
		}
	})

	t.Run("name_taken refuses adoption on wrong owner, wrong folder, wrong program, or non-live state and keeps conversation", func(t *testing.T) {
		badCases := []struct {
			name string
			info launcher.TerminalInfo
		}{
			{
				name: "not_live",
				info: launcher.TerminalInfo{
					State: "exited", Cwd: `C:\Projects\Roger`,
					Labels: map[string]string{"crewbell.agent": "a1"},
					Argv:   []string{"crewbell.exe", "exec", "--", "claude.exe"},
				},
			},
			{
				name: "wrong_agent_label",
				info: launcher.TerminalInfo{
					State: "live", Cwd: `C:\Projects\Roger`,
					Labels: map[string]string{"crewbell.agent": "a99"},
					Argv:   []string{"crewbell.exe", "exec", "CREWBELL_AGENT=a99", "--", "claude.exe"},
				},
			},
			{
				name: "no_ownership_proof",
				info: launcher.TerminalInfo{
					State: "live", Cwd: `C:\Projects\Roger`,
					Argv: []string{"claude.exe"},
				},
			},
			{
				name: "wrong_folder",
				info: launcher.TerminalInfo{
					State: "live", Cwd: `C:\Projects\Other`,
					Labels: map[string]string{"crewbell.agent": "a1"},
					Argv:   []string{"crewbell.exe", "exec", "CREWBELL_AGENT=a1", "--", "claude.exe"},
				},
			},
			{
				name: "wrong_program",
				info: launcher.TerminalInfo{
					State: "live", Cwd: `C:\Projects\Roger`,
					Labels: map[string]string{"crewbell.agent": "a1"},
					Argv:   []string{"powershell.exe"},
				},
			},
			{
				name: "hand_run_claude_with_matching_conv_but_no_crewbell_ownership",
				info: launcher.TerminalInfo{
					State: "live", Cwd: `C:\Projects\Roger`,
					Argv: []string{"claude.exe", "--resume", "conv-keep-safe"},
				},
			},
			{
				name: "mismatched_CREWBELL_AGENT_env_even_with_matching_conv",
				info: launcher.TerminalInfo{
					State: "live", Cwd: `C:\Projects\Roger`,
					Argv: []string{"crewbell.exe", "exec", "CREWBELL_AGENT=a99", "--", "claude.exe", "--resume", "conv-keep-safe"},
				},
			},
			{
				name: "shell_with_argument_ending_in_claude",
				info: launcher.TerminalInfo{
					State: "live", Cwd: `C:\Projects\Roger`,
					Labels: map[string]string{"crewbell.agent": "a1"},
					Argv:   []string{"powershell.exe", "-NoExit", "-Command", `cd C:\tools\claude`},
				},
			},
		}
		for _, tc := range badCases {
			t.Run(tc.name, func(t *testing.T) {
				st, err := store.Open(":memory:")
				if err != nil {
					t.Fatal(err)
				}
				defer st.Close()
				log, _ := events.Open("")
				srv := api.New(st, log)
				ag, _ := st.CreateAgent(context.Background(), store.Agent{
					ID:                 "a1",
					CanonicalName:      "Roger",
					Space:              "projects",
					Cwd:                `C:\Projects\Roger`,
					CLIKind:            "claude",
					Status:             "sleeping",
					LastConversationID: "conv-keep-safe",
				})
				fl := &cancelSafeLauncher{
					launchErr: launcher.ErrTerminalNameTaken,
					findRef:   "t66",
					findInfo:  tc.info,
				}
				srv.SetLauncher(fl, "http://127.0.0.1:7901")

				if _, err := srv.StartAgent(context.Background(), ag.ID, false, true); err == nil {
					t.Fatalf("%s: expected adoption refusal error, got nil", tc.name)
				}
				got, _ := st.GetAgent(ag.ID)
				if got.TerminalRef != "" {
					t.Fatalf("%s: must NOT record unverified terminal %q", tc.name, got.TerminalRef)
				}
				if got.LastConversationID != "conv-keep-safe" {
					t.Fatalf("%s: must preserve LastConversationID, got %q", tc.name, got.LastConversationID)
				}
			})
		}
	})

	t.Run("hc errors (missing folder / spawn_failed / server down) NEVER clear saved conversation id", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			err  error
		}{
			{"missing_folder_spawn_failed", errors.New(`hc run failed: exit status 1 ({"error":{"kind":"spawn_failed","message":"The system cannot find the path specified"}})`)},
			{"server_not_running", errors.New("hc run failed: server not running")},
		} {
			t.Run(tc.name, func(t *testing.T) {
				st, err := store.Open(":memory:")
				if err != nil {
					t.Fatal(err)
				}
				defer st.Close()
				log, _ := events.Open("")
				srv := api.New(st, log)
				missingDir := filepath.Join(t.TempDir(), "renamed-or-gone-folder")
				ag, _ := st.CreateAgent(context.Background(), store.Agent{
					CanonicalName:      "Roger",
					Space:              "projects",
					Cwd:                missingDir,
					CLIKind:            "claude",
					Status:             "sleeping",
					LastConversationID: "conv-must-survive-999",
				})
				fl := &cancelSafeLauncher{launchErr: tc.err}
				srv.SetLauncher(fl, "http://127.0.0.1:7901")

				if _, err := srv.StartAgent(context.Background(), ag.ID, false, true); err == nil {
					t.Fatalf("%s: expected StartAgent error, got nil", tc.name)
				}
				if fl.launchCount != 1 {
					t.Fatalf("%s: must NOT retry fresh launch on hc error; launchCount=%d", tc.name, fl.launchCount)
				}
				got, _ := st.GetAgent(ag.ID)
				if got.LastConversationID != "conv-must-survive-999" {
					t.Fatalf("%s: LastConversationID was wiped on hc error! got %q", tc.name, got.LastConversationID)
				}
				if got.Status == "online" {
					t.Fatalf("%s: failed start must not leave agent status='online' with no terminal; got %q", tc.name, got.Status)
				}
			})
		}
	})

	t.Run("failed launch after mint deletes unused launch row, restores running token, and allows next start", func(t *testing.T) {
		st, err := store.Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		log, _ := events.Open("")
		srv := api.New(st, log)
		key := srv.HubKey()

		ag, _ := st.CreateAgent(context.Background(), store.Agent{
			CanonicalName:      "Roger",
			Space:              "projects",
			Cwd:                `C:\Projects\Roger`,
			CLIKind:            "claude",
			Status:             "online",
			LastConversationID: "conv-live-2",
		})
		peer, _ := st.CreateAgent(context.Background(), store.Agent{
			CanonicalName: "Ken",
			Space:         "projects",
			Status:        "online",
		})

		do := func(method, path, body, token string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(method, "http://127.0.0.1:7901"+path, bytes.NewBufferString(body))
			req.Host = "127.0.0.1:7901"
			if body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			if token == "owner" {
				req.Header.Set("X-Crewbell-Key", key)
			} else if token != "" {
				req.Header.Set("Authorization", "Bearer "+token)
				req.Header.Set("X-Crewbell-PID", "4242")
			}
			rr := httptest.NewRecorder()
			srv.ServeHTTP(rr, req)
			return rr
		}

		// 1. Mint initial live token (gen 1) for Roger.
		rrL := do("POST", "/v1/agents/"+ag.ID+"/launches", `{"intent":"launch"}`, "owner")
		var lResp struct {
			Token string `json:"token"`
		}
		_ = json.Unmarshal(rrL.Body.Bytes(), &lResp)
		if lResp.Token == "" {
			t.Fatalf("failed to mint initial token: %d %s", rrL.Code, rrL.Body.String())
		}

		// 2. Simulate pre-mint FindByName returning nothing, and hc run failing with an error.
		fl := &cancelSafeLauncher{
			launchErr: errors.New("hc run failed: transient error"),
			launchRef: "t99",
		}
		srv.SetLauncher(fl, "http://127.0.0.1:7901")

		if _, err := srv.StartAgent(context.Background(), ag.ID, false, true); err == nil {
			t.Fatalf("expected failed launch error")
		}

		// 3. Running Roger's gen 1 token MUST still work after the failed launch!
		mcpBody := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"send_message","arguments":{"to":"` + peer.ID + `","text":"Token survived failed hc run"}}}`
		rrMsg := do("POST", "/v1/mcp", mcpBody, lResp.Token)
		if rrMsg.Code != 200 {
			t.Fatalf("running agent token should be restored after failed launch: code=%d body=%s", rrMsg.Code, rrMsg.Body.String())
		}

		// 4. Subsequent StartAgent MUST succeed (no UNIQUE constraint failed on launches.agent_id, launches.generation)!
		fl.launchErr = nil
		res, err := srv.StartAgent(context.Background(), ag.ID, false, true)
		if err != nil {
			t.Fatalf("subsequent StartAgent after RestorePreviousLaunch failed: %v", err)
		}
		if res["status"] != "started" || res["generation"] != int64(2) {
			t.Fatalf("expected clean start at gen 2, got %+v", res)
		}
	})
}

type missingConvController struct {
	launches []launcher.Spec
	screen   string
	exited   bool
}

var _ launcher.Controller = (*missingConvController)(nil)

func (m *missingConvController) Name() string    { return "fake-ctrl" }
func (m *missingConvController) Available() bool { return true }
func (m *missingConvController) Launch(_ context.Context, sp launcher.Spec) (launcher.Handle, error) {
	m.launches = append(m.launches, sp)
	return launcher.Handle{Backend: "fake-ctrl", TerminalRef: "t-resume"}, nil
}
func (m *missingConvController) Send(_ context.Context, _, _ string) error      { return nil }
func (m *missingConvController) Read(_ context.Context, _ string) (string, error) { return m.screen, nil }
func (m *missingConvController) Keys(_ context.Context, _ string, _ ...string) error { return nil }
func (m *missingConvController) Stop(_ context.Context, _ string) error         { return nil }
func (m *missingConvController) Inspect(_ context.Context, _ string) (launcher.TerminalInfo, error) {
	if m.exited {
		return launcher.TerminalInfo{State: "exited"}, nil
	}
	return launcher.TerminalInfo{State: "live", Status: "idle"}, nil
}

func TestMissingConversationCreatesInboxCardAndNeverAutoStartsFresh(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := api.New(st, log)
	srv.SetWakeTiming(0, 15*time.Millisecond)

	ctrl := &missingConvController{
		exited: true,
		screen: "Error: No conversation found with session ID: conv-gone-777",
	}
	srv.SetLauncher(ctrl, "http://127.0.0.1:7901")

	ag, _ := st.CreateAgent(context.Background(), store.Agent{
		CanonicalName:      "Roger",
		Space:              "projects",
		CLIKind:            "claude",
		Status:             "sleeping",
		LastConversationID: "conv-gone-777",
	})
	// Seed a pre-existing "Start stuck" card to verify missing-conversation detection clears it (no duplicate cards).
	_, _ = st.CreateInboxItem(context.Background(), store.InboxItem{
		Kind: "fyi", AgentID: ag.ID, Space: "projects", RefID: "stuck:" + ag.ID, Title: "Start stuck: Roger",
	})

	if _, err := srv.StartAgent(context.Background(), ag.ID, false, true); err != nil {
		t.Fatalf("StartAgent failed: %v", err)
	}

	// Wait briefly for watchResumeLaunch to observe the exited terminal & screen.
	var card store.InboxItem
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		items, _ := st.ListInbox("open")
		for _, it := range items {
			if it.Kind == "resume_missing" && it.AgentID == ag.ID {
				card = it
				break
			}
		}
		if card.ID != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if card.ID == "" {
		t.Fatalf("expected resume_missing Inbox card to be created")
	}
	if !strings.Contains(card.Body, "conv-gone-777") {
		t.Fatalf("Inbox card must include old conversation ID conv-gone-777, got: %s", card.Body)
	}
	if openAfter, _ := st.ListInbox("open"); len(openAfter) != 1 {
		t.Fatalf("expected only 1 open card (stale Start stuck card must be cleared), got %d: %+v", len(openAfter), openAfter)
	}
	if len(ctrl.launches) != 1 {
		t.Fatalf("must NEVER auto-start fresh; launches=%d", len(ctrl.launches))
	}
	got, _ := st.GetAgent(ag.ID)
	if got.LastConversationID != "conv-gone-777" || got.Status != "offline" {
		t.Fatalf("expected LastConversationID preserved and status=offline, got conv=%q status=%q", got.LastConversationID, got.Status)
	}

	// Clicking "Start fresh" on the Inbox card starts Roger fresh (forceFresh=true, ResumeID="").
	ctrl.exited = false
	req := httptest.NewRequest("POST", "http://127.0.0.1:7901/v1/inbox/"+card.ID+"/resolve", bytes.NewBufferString(`{"resolution":"Start fresh"}`))
	req.Host = "127.0.0.1:7901"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Crewbell-Key", srv.HubKey())
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)
	if rr.Code != 200 {
		t.Fatalf("resolve Start fresh failed: %d %s", rr.Code, rr.Body.String())
	}
	if len(ctrl.launches) != 2 || ctrl.launches[1].ResumeID != "" {
		t.Fatalf("expected fresh launch with empty ResumeID after clicking Start fresh, got %+v", ctrl.launches)
	}
}

type timeoutAfterOpenLauncher struct {
	openedRef  string
	openedInfo launcher.TerminalInfo
	opened     bool
}

var _ launcher.TerminalFinder = (*timeoutAfterOpenLauncher)(nil)

func (l *timeoutAfterOpenLauncher) Name() string    { return "fake-herdr" }
func (l *timeoutAfterOpenLauncher) Available() bool { return true }
func (l *timeoutAfterOpenLauncher) Launch(_ context.Context, sp launcher.Spec) (launcher.Handle, error) {
	// Simulate hc opening the terminal with the newly minted token, then timing out before returning.
	l.opened = true
	l.openedInfo = launcher.TerminalInfo{
		State:  "live",
		Status: "idle",
		Cwd:    sp.Dir,
		Labels: map[string]string{"crewbell.agent": sp.AgentID},
		Argv:   []string{"crewbell.exe", "exec", "CREWBELL_AGENT=" + sp.AgentID, "CREWBELL_TOKEN=" + sp.Token, "--", "claude.exe"},
	}
	return launcher.Handle{}, context.DeadlineExceeded
}
func (l *timeoutAfterOpenLauncher) FindByName(_ context.Context, _ string) (launcher.TerminalInfo, string, error) {
	if !l.opened {
		return launcher.TerminalInfo{}, "", launcher.ErrTerminalNotFound
	}
	return l.openedInfo, l.openedRef, nil
}

func TestLaunchTimeoutAfterTerminalOpenedKeepsNewTokenValid(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := api.New(st, log)

	ag, _ := st.CreateAgent(context.Background(), store.Agent{
		CanonicalName: "Roger", Space: "projects", Cwd: `C:\Projects\Roger`, CLIKind: "claude", Status: "sleeping",
	})
	peer, _ := st.CreateAgent(context.Background(), store.Agent{
		CanonicalName: "Ken", Space: "projects", Status: "online",
	})
	fl := &timeoutAfterOpenLauncher{openedRef: "t-timeout-live"}
	srv.SetLauncher(fl, "http://127.0.0.1:7901")

	res, err := srv.StartAgent(context.Background(), ag.ID, false, true)
	if err != nil {
		t.Fatalf("expected adoption of just-opened terminal after timeout, got err: %v", err)
	}
	if res["status"] != "started" {
		t.Fatalf("expected status=started, got %+v", res)
	}

	// Extract the newly minted token that the just-opened terminal is using and prove it STILL works!
	var newTok string
	for _, arg := range fl.openedInfo.Argv {
		if strings.HasPrefix(arg, "CREWBELL_TOKEN=") {
			newTok = strings.TrimPrefix(arg, "CREWBELL_TOKEN=")
		}
	}
	if newTok == "" {
		t.Fatalf("missing CREWBELL_TOKEN in openedInfo")
	}
	mcpBody := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"send_message","arguments":{"to":"` + peer.ID + `","text":"New token works after timeout adoption"}}}`
	req := httptest.NewRequest("POST", "http://127.0.0.1:7901/v1/mcp", bytes.NewBufferString(mcpBody))
	req.Host = "127.0.0.1:7901"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+newTok)
	req.Header.Set("X-Crewbell-PID", "5151")
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)
	if rr.Code != 200 {
		t.Fatalf("just-opened terminal's token must NOT be deleted on timeout: code=%d body=%s", rr.Code, rr.Body.String())
	}
}

func TestAgyMissingConversationDBBlocksStartAndPostsCard(t *testing.T) {
	convDir := t.TempDir()
	t.Setenv("CREWBELL_AGY_CONVERSATIONS_DIR", convDir)

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := api.New(st, log)
	rec := &launcher.RecordBackend{}
	srv.SetLauncher(rec, "http://127.0.0.1:7901")

	ag, _ := st.CreateAgent(context.Background(), store.Agent{
		CanonicalName:      "Linc-Test",
		Space:              "projects",
		CLIKind:            "agy",
		Status:             "sleeping",
		LastConversationID: "agy-missing-uuid-1234",
	})

	// 1. Resume when missing-uuid-1234.db does NOT exist: refuses start, keeps ID, posts resume_missing card.
	if _, err := srv.StartAgent(context.Background(), ag.ID, false, true); err == nil {
		t.Fatalf("expected error when agy conversation .db is missing")
	}
	if len(rec.Launched) != 0 {
		t.Fatalf("must NOT launch agy when conversation .db is missing; launched=%d", len(rec.Launched))
	}
	got, _ := st.GetAgent(ag.ID)
	if got.LastConversationID != "agy-missing-uuid-1234" {
		t.Fatalf("saved agy conversation ID must be preserved, got %q", got.LastConversationID)
	}
	items, _ := st.ListInbox("open")
	found := false
	for _, it := range items {
		if it.Kind == "resume_missing" && it.AgentID == ag.ID && strings.Contains(it.Body, "agy-missing-uuid-1234") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected resume_missing Inbox card naming agy-missing-uuid-1234, got %+v", items)
	}

	// 2. Explicit forceFresh=true STILL starts fresh without requiring the missing .db.
	if _, err := srv.StartAgent(context.Background(), ag.ID, true, true); err != nil {
		t.Fatalf("forceFresh should bypass missing .db check: %v", err)
	}
	if len(rec.Launched) != 1 || rec.Launched[0].ResumeID != "" {
		t.Fatalf("expected 1 fresh launch, got %+v", rec.Launched)
	}
}

type agyDeliverController struct {
	mu       sync.Mutex
	launches []launcher.Spec
	sent     []string
}

var _ launcher.Controller = (*agyDeliverController)(nil)

func (c *agyDeliverController) Name() string    { return "fake-agy-ctrl" }
func (c *agyDeliverController) Available() bool { return true }
func (c *agyDeliverController) Launch(_ context.Context, sp launcher.Spec) (launcher.Handle, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.launches = append(c.launches, sp)
	return launcher.Handle{Backend: "fake-agy-ctrl", TerminalRef: "t-agy-fresh"}, nil
}
func (c *agyDeliverController) Send(_ context.Context, _, text string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sent = append(c.sent, text)
	return nil
}
func (c *agyDeliverController) Read(_ context.Context, _ string) (string, error) { return "", nil }
func (c *agyDeliverController) Keys(_ context.Context, _ string, _ ...string) error { return nil }
func (c *agyDeliverController) Stop(_ context.Context, _ string) error         { return nil }
func (c *agyDeliverController) Inspect(_ context.Context, _ string) (launcher.TerminalInfo, error) {
	return launcher.TerminalInfo{State: "live", Status: "idle"}, nil
}

func TestAgyWaitingMessageDeliveredAfterStartFresh(t *testing.T) {
	convDir := t.TempDir()
	t.Setenv("CREWBELL_AGY_CONVERSATIONS_DIR", convDir)

	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := api.New(st, log)
	srv.SetWakeTiming(2*time.Second, 15*time.Millisecond)
	ctrl := &agyDeliverController{}
	srv.SetLauncher(ctrl, "http://127.0.0.1:7901")

	ag, _ := st.CreateAgent(context.Background(), store.Agent{
		CanonicalName:      "Linc-Fresh",
		Space:              "projects",
		CLIKind:            "agy",
		Status:             "sleeping",
		LastConversationID: "agy-missing-for-msg",
	})
	sender, _ := st.CreateAgent(context.Background(), store.Agent{
		CanonicalName: "Ken", Space: "projects", Status: "online",
	})

	// 1. Send a message to sleeping agy -> pre-check blocks start and posts resume_missing card.
	msgReq := httptest.NewRequest("POST", "http://127.0.0.1:7901/v1/messages", bytes.NewBufferString(`{"from_agent_id":"`+sender.ID+`","from_name":"Ken","to_kind":"agent","to_ref":"`+ag.ID+`","text":"Please handle after fresh start"}`))
	msgReq.Host = "127.0.0.1:7901"
	msgReq.Header.Set("Content-Type", "application/json")
	msgReq.Header.Set("X-Crewbell-Key", srv.HubKey())
	rrMsg := httptest.NewRecorder()
	srv.ServeHTTP(rrMsg, msgReq)
	if rrMsg.Code != 201 {
		t.Fatalf("send message failed: %d %s", rrMsg.Code, rrMsg.Body.String())
	}

	var card store.InboxItem
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		items, _ := st.ListInbox("open")
		for _, it := range items {
			if it.Kind == "resume_missing" && it.AgentID == ag.ID {
				card = it
				break
			}
		}
		if card.ID != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if card.ID == "" {
		t.Fatalf("expected resume_missing card after message to agy with missing .db")
	}

	// 2. Click "Start fresh" -> agy launches fresh AND receives the waiting message!
	resReq := httptest.NewRequest("POST", "http://127.0.0.1:7901/v1/inbox/"+card.ID+"/resolve", bytes.NewBufferString(`{"resolution":"Start fresh"}`))
	resReq.Host = "127.0.0.1:7901"
	resReq.Header.Set("Content-Type", "application/json")
	resReq.Header.Set("X-Crewbell-Key", srv.HubKey())
	rrRes := httptest.NewRecorder()
	srv.ServeHTTP(rrRes, resReq)
	if rrRes.Code != 200 {
		t.Fatalf("resolve Start fresh failed: %d %s", rrRes.Code, rrRes.Body.String())
	}

	gotMsg := false
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		ctrl.mu.Lock()
		for _, s := range ctrl.sent {
			if strings.Contains(s, "Please handle after fresh start") {
				gotMsg = true
			}
		}
		ctrl.mu.Unlock()
		if gotMsg {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !gotMsg {
		t.Fatalf("waiting message was NOT delivered to agy after Start fresh! sent=%+v", ctrl.sent)
	}
}

type realHangLauncher struct {
	openBeforeHang bool
	openedRef      string
	openedInfo     launcher.TerminalInfo
	opened         bool
}

var _ launcher.TerminalFinder = (*realHangLauncher)(nil)

func (l *realHangLauncher) Name() string    { return "fake-hang" }
func (l *realHangLauncher) Available() bool { return true }
func (l *realHangLauncher) Launch(ctx context.Context, sp launcher.Spec) (launcher.Handle, error) {
	if l.openBeforeHang {
		l.opened = true
		l.openedInfo = launcher.TerminalInfo{
			State:  "live",
			Status: "idle",
			Cwd:    sp.Dir,
			Labels: map[string]string{"crewbell.agent": sp.AgentID},
			Argv:   []string{"crewbell.exe", "exec", "CREWBELL_AGENT=" + sp.AgentID, "CREWBELL_TOKEN=" + sp.Token, "--", "claude.exe"},
		}
	}
	// Real hang until launchCtx actually expires.
	<-ctx.Done()
	return launcher.Handle{}, ctx.Err()
}
func (l *realHangLauncher) FindByName(ctx context.Context, _ string) (launcher.TerminalInfo, string, error) {
	// Must receive a fresh non-expired context!
	if ctx.Err() != nil {
		return launcher.TerminalInfo{}, "", ctx.Err()
	}
	if !l.opened {
		return launcher.TerminalInfo{}, "", launcher.ErrTerminalNotFound
	}
	return l.openedInfo, l.openedRef, nil
}

func TestRealLaunchHangUsesFreshCleanupContext(t *testing.T) {
	t.Run("nothing opened before real timeout rolls back and resets status to offline", func(t *testing.T) {
		st, err := store.Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		log, _ := events.Open("")
		srv := api.New(st, log)
		srv.SetLaunchTimeoutForTest(40 * time.Millisecond)

		ag, _ := st.CreateAgent(context.Background(), store.Agent{
			CanonicalName: "Roger", Space: "projects", Cwd: `C:\Projects\Roger`, CLIKind: "claude", Status: "sleeping",
		})
		fl := &realHangLauncher{openBeforeHang: false}
		srv.SetLauncher(fl, "http://127.0.0.1:7901")

		if _, err := srv.StartAgent(context.Background(), ag.ID, false, true); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded, got %v", err)
		}
		got, _ := st.GetAgent(ag.ID)
		if got.Status != "offline" || got.ActiveGeneration != 0 {
			t.Fatalf("expected status=offline and active_generation=0 after real timeout rollback, got status=%q gen=%d", got.Status, got.ActiveGeneration)
		}
	})

	t.Run("terminal opened before real timeout is adopted via fresh cleanup context", func(t *testing.T) {
		st, err := store.Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		log, _ := events.Open("")
		srv := api.New(st, log)
		srv.SetLaunchTimeoutForTest(40 * time.Millisecond)

		ag, _ := st.CreateAgent(context.Background(), store.Agent{
			CanonicalName: "Roger", Space: "projects", Cwd: `C:\Projects\Roger`, CLIKind: "claude", Status: "sleeping",
		})
		fl := &realHangLauncher{openBeforeHang: true, openedRef: "t-hang-live"}
		srv.SetLauncher(fl, "http://127.0.0.1:7901")

		res, err := srv.StartAgent(context.Background(), ag.ID, false, true)
		if err != nil {
			t.Fatalf("expected adoption after real hang timeout, got err: %v", err)
		}
		if res["status"] != "started" {
			t.Fatalf("expected status=started, got %+v", res)
		}
		got, _ := st.GetAgent(ag.ID)
		if got.TerminalRef != "t-hang-live" || got.ActiveGeneration != 1 {
			t.Fatalf("expected t-hang-live at gen 1, got ref=%q gen=%d", got.TerminalRef, got.ActiveGeneration)
		}
	})
}
