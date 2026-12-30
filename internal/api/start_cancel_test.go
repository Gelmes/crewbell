package api_test

import (
	"context"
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
		if fl.launchCount != 1 {
			t.Fatalf("must NOT retry fresh launch on name_taken; launchCount=%d", fl.launchCount)
		}
		got, _ := st.GetAgent(ag.ID)
		if got.TerminalRef != "t77" {
			t.Fatalf("expected adopted terminal_ref t77 persisted, got %q", got.TerminalRef)
		}
		if got.LastConversationID != "conv-precious-123" {
			t.Fatalf("conversation ID must NEVER be cleared on name_taken; got %q", got.LastConversationID)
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
}
