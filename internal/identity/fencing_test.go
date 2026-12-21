package identity

import (
	"context"
	"errors"
	"testing"

	"github.com/crewbell/crewbell/internal/store"
)

func TestTwoLevelFencingAndProcessBinding(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	a, err := st.CreateAgent(ctx, store.Agent{CanonicalName: "api", Space: "acme", Cwd: "/projects/acme/api"})
	if err != nil {
		t.Fatalf("create agent: %v", err)
	}
	mgr := NewManager(st)

	var fencedGen int64
	mgr.OnFence(func(id string, g int64) {
		if id == a.ID {
			fencedGen = g
		}
	})

	// 1. Launch gen 1 and bind to pid 1000.
	g1, err := mgr.MintLaunch(ctx, a.ID, "launch")
	if err != nil || g1.Generation != 1 {
		t.Fatalf("mint g1: %+v err=%v", g1, err)
	}
	if _, err := mgr.Authenticate(ctx, g1.Token, 1000, 111); err != nil {
		t.Fatalf("auth g1 pid 1000: %v", err)
	}
	// Same process reconnecting after blip or hot-reload succeeds.
	if _, err := mgr.Authenticate(ctx, g1.Token, 1000, 111); err != nil {
		t.Fatalf("same-process reconnect failed: %v", err)
	}
	// Child process inheriting PEERLINK/CREWBELL_TOKEN is refused!
	if _, err := mgr.Authenticate(ctx, g1.Token, 2000, 222); !errors.Is(err, ErrTokenBoundToOtherProcess) {
		t.Fatalf("expected ErrTokenBoundToOtherProcess for child pid, got %v", err)
	}

	// 2. Resume / reboot mints gen 2 and fences gen 1 permanently.
	g2, err := mgr.MintLaunch(ctx, a.ID, "resume")
	if err != nil || g2.Generation != 2 || fencedGen != 2 {
		t.Fatalf("mint g2: %+v fencedGen=%d err=%v", g2, fencedGen, err)
	}
	if _, err := mgr.Authenticate(ctx, g1.Token, 1000, 111); !errors.Is(err, ErrGenerationSuperseded) {
		t.Fatalf("expected g1 to be superseded, got %v", err)
	}
	if _, err := mgr.Authenticate(ctx, g2.Token, 3000, 333); err != nil {
		t.Fatalf("auth g2 failed: %v", err)
	}
}

func TestRuntimeContinuationVsForkCopyAndRetire(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	orig, _ := st.CreateAgent(ctx, store.Agent{CanonicalName: "poster", Space: "acme", Cwd: "/projects/acme/poster"})
	mgr := NewManager(st)
	g1, _ := mgr.MintLaunch(ctx, orig.ID, "launch")
	_, _ = mgr.Authenticate(ctx, g1.Token, 500, 10)

	// Runtime background continuation (e.g. Claude --bg-pty-host) fences foreground pid 500 immediately.
	g2, err := mgr.HandleRuntimeContinuation(ctx, orig.ID, "continue", "", "", 600, 20)
	if err != nil || g2.AgentID != orig.ID || g2.Generation != 2 {
		t.Fatalf("continuation failed: %+v err=%v", g2, err)
	}
	if _, err := mgr.Authenticate(ctx, g1.Token, 500, 10); !errors.Is(err, ErrGenerationSuperseded) {
		t.Fatalf("expected old foreground process fenced, got %v", err)
	}

	// User /fork copy gets a separate agent_id and does NOT fence g2.
	cp, err := mgr.HandleRuntimeContinuation(ctx, orig.ID, "copy", "poster-fork", "", 700, 30)
	if err != nil || cp.AgentID == orig.ID {
		t.Fatalf("fork copy should get distinct agent_id: %+v err=%v", cp, err)
	}
	if _, err := mgr.Authenticate(ctx, g2.Token, 600, 20); err != nil {
		t.Fatalf("fork copy must not fence original g2: %v", err)
	}

	// Retire fences immediately.
	if err := mgr.Retire(ctx, orig.ID); err != nil {
		t.Fatalf("retire: %v", err)
	}
	if _, err := mgr.Authenticate(ctx, g2.Token, 600, 20); !errors.Is(err, ErrGenerationSuperseded) {
		t.Fatalf("expected retired agent fenced, got %v", err)
	}
}
