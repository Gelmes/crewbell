package api

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/crewbell/crewbell/internal/delivery"
	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/launcher"
	"github.com/crewbell/crewbell/internal/store"
)

type startWaitingTestLauncher struct {
	mu       sync.Mutex
	launches []launcher.Spec
	sent     []string
}

func (l *startWaitingTestLauncher) Name() string    { return "start-waiting" }
func (l *startWaitingTestLauncher) Available() bool { return true }
func (l *startWaitingTestLauncher) Launch(_ context.Context, spec launcher.Spec) (launcher.Handle, error) {
	l.mu.Lock()
	l.launches = append(l.launches, spec)
	l.mu.Unlock()
	return launcher.Handle{Backend: "start-waiting", TerminalRef: "tsw-1"}, nil
}
func (l *startWaitingTestLauncher) Send(_ context.Context, _ string, text string) error {
	l.mu.Lock()
	l.sent = append(l.sent, text)
	l.mu.Unlock()
	return nil
}
func (l *startWaitingTestLauncher) Stop(context.Context, string) error           { return nil }
func (l *startWaitingTestLauncher) Read(context.Context, string) (string, error) { return "", nil }
func (l *startWaitingTestLauncher) Keys(context.Context, string, ...string) error {
	return nil
}
func (l *startWaitingTestLauncher) Inspect(context.Context, string) (launcher.TerminalInfo, error) {
	return launcher.TerminalInfo{State: "live", Status: "idle"}, nil
}

func TestStartAndReleaseDeliverWaitingMessagesToHeldAgent(t *testing.T) {
	ctx := context.Background()

	t.Run("owner start delivers waiting message queued while held", func(t *testing.T) {
		st, err := store.Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		log, _ := events.Open(filepath.Join(t.TempDir(), "ev"))
		defer log.Close()

		srv := New(st, log)
		srv.SetPeerlinkProbeForTest(func() bool { return false })
		fl := &startWaitingTestLauncher{}
		srv.SetLauncher(fl, "http://127.0.0.1:7901")
		srv.recoveryPollDur = 15 * time.Millisecond

		ag, _ := st.CreateAgent(ctx, store.Agent{
			CanonicalName: "Held-Start", Space: "projects", CLIKind: "claude", Status: "held",
		})
		// Queue a message while held (wake=false, matching MCP send_message to held agent).
		_, err = srv.broker.Send(ctx, delivery.Message{
			FromAgentID: "user", FromName: "user", ToKind: "agent", ToRef: ag.ID,
			Text: "Please handle this after start", Wake: false,
		})
		if err != nil {
			t.Fatal(err)
		}

		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/agents/"+ag.ID+"/start", bytes.NewBufferString(`{}`))
		req.Header.Set("X-Crewbell-Key", srv.HubKey())
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 on start, got %d: %s", rr.Code, rr.Body.String())
		}

		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			fl.mu.Lock()
			n := len(fl.sent)
			fl.mu.Unlock()
			if n > 0 {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		fl.mu.Lock()
		defer fl.mu.Unlock()
		if len(fl.launches) != 1 || len(fl.sent) == 0 {
			t.Fatalf("expected 1 launch and waiting message typed into terminal after Start, got launches=%d sent=%v", len(fl.launches), fl.sent)
		}
	})

	t.Run("owner release wakes and delivers waiting message queued while held", func(t *testing.T) {
		st, err := store.Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		log, _ := events.Open(filepath.Join(t.TempDir(), "ev"))
		defer log.Close()

		srv := New(st, log)
		srv.SetPeerlinkProbeForTest(func() bool { return false })
		fl := &startWaitingTestLauncher{}
		srv.SetLauncher(fl, "http://127.0.0.1:7901")
		srv.recoveryPollDur = 15 * time.Millisecond

		ag, _ := st.CreateAgent(ctx, store.Agent{
			CanonicalName: "Held-Release", Space: "projects", CLIKind: "claude", Status: "held",
		})
		_, err = srv.broker.Send(ctx, delivery.Message{
			FromAgentID: "user", FromName: "user", ToKind: "agent", ToRef: ag.ID,
			Text: "Please handle this after release", Wake: false,
		})
		if err != nil {
			t.Fatal(err)
		}

		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7901/v1/agents/"+ag.ID+"/release", bytes.NewBufferString(`{}`))
		req.Header.Set("X-Crewbell-Key", srv.HubKey())
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200 on release, got %d: %s", rr.Code, rr.Body.String())
		}

		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			fl.mu.Lock()
			n := len(fl.sent)
			fl.mu.Unlock()
			if n > 0 {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		fl.mu.Lock()
		defer fl.mu.Unlock()
		if len(fl.launches) != 1 || len(fl.sent) == 0 {
			t.Fatalf("expected 1 launch and waiting message typed into terminal after Release, got launches=%d sent=%v", len(fl.launches), fl.sent)
		}
	})
}
