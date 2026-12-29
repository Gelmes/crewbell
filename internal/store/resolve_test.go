package store

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestResolveAgentRef(t *testing.T) {
	ctx := context.Background()

	t.Run("live beats held even when held is in earlier-sorted or preferred space", func(t *testing.T) {
		st, err := Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()

		held, err := st.CreateAgent(ctx, Agent{CanonicalName: "Linc-Neon", Space: "cave", Status: "held"})
		if err != nil {
			t.Fatal(err)
		}
		live, err := st.CreateAgent(ctx, Agent{CanonicalName: "linc-neon", Space: "projects", Status: "online"})
		if err != nil {
			t.Fatal(err)
		}

		// Caller in "cave" (same space as held copy) still resolves to live agent in "projects".
		got, err := st.ResolveAgentRef("linc-neon", "cave")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.ID != live.ID {
			t.Fatalf("got %s (%s/%s), want live %s", got.ID, got.Space, got.Status, live.ID)
		}

		// Caller with empty preferSpace also resolves to live agent.
		got, err = st.ResolveAgentRef("LINC-NEON", "")
		if err != nil || got.ID != live.ID {
			t.Fatalf("got (%s, %v), want live %s", got.ID, err, live.ID)
		}

		// Explicit ID targeting still reaches the held copy.
		got, err = st.ResolveAgentRef(held.ID, "projects")
		if err != nil || got.ID != held.ID {
			t.Fatalf("explicit ID got (%s, %v), want held %s", got.ID, err, held.ID)
		}
	})

	t.Run("caller space beats status among live agents; otherwise ambiguous (never picks online silently)", func(t *testing.T) {
		st, err := Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()

		_, _ = st.CreateAgent(ctx, Agent{CanonicalName: "Bee", Space: "a-held", Status: "held"})
		slpCave, _ := st.CreateAgent(ctx, Agent{CanonicalName: "Bee", Space: "cave", Status: "sleeping"})
		onWork, _ := st.CreateAgent(ctx, Agent{CanonicalName: "Bee", Space: "work", Status: "online"})

		// Caller in "cave" gets sleeping Bee in "cave", NOT online Bee in "work".
		got, err := st.ResolveAgentRef("Bee", "cave")
		if err != nil || got.ID != slpCave.ID {
			t.Fatalf("caller in cave should get cave's sleeping Bee %s, got (%s, %v)", slpCave.ID, got.ID, err)
		}

		// Caller in "work" gets online Bee in "work".
		got, err = st.ResolveAgentRef("Bee", "work")
		if err != nil || got.ID != onWork.ID {
			t.Fatalf("caller in work should get work's Bee %s, got (%s, %v)", onWork.ID, got.ID, err)
		}

		// Caller in a third space ("projects") or empty space gets ErrAmbiguousAgent listing both live IDs.
		for _, sp := range []string{"projects", ""} {
			_, err = st.ResolveAgentRef("Bee", sp)
			if !errors.Is(err, ErrAmbiguousAgent) {
				t.Fatalf("preferSpace=%q: expected ErrAmbiguousAgent, got %v", sp, err)
			}
			if !strings.Contains(err.Error(), slpCave.ID) || !strings.Contains(err.Error(), onWork.ID) {
				t.Fatalf("preferSpace=%q: error should list both live IDs (%s, %s), got: %v", sp, slpCave.ID, onWork.ID, err)
			}
		}

		// Retire sleeping Bee -> single live agent beats held even when caller is in held's space.
		_, _ = st.UpdateAgentFields(ctx, slpCave.ID, func(a *Agent) { a.RetiredAt = 1 })
		got, err = st.ResolveAgentRef("Bee", "a-held")
		if err != nil || got.ID != onWork.ID {
			t.Fatalf("single live Bee should beat held even in held's space: got (%s, %v), want %s", got.ID, err, onWork.ID)
		}
	})

	t.Run("preferSpace disambiguates live agents in same tier", func(t *testing.T) {
		st, err := Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()

		a1, _ := st.CreateAgent(ctx, Agent{CanonicalName: "Reviewer", Space: "alpha", Status: "online"})
		a2, _ := st.CreateAgent(ctx, Agent{CanonicalName: "Reviewer", Space: "beta", Status: "online"})

		got, err := st.ResolveAgentRef("reviewer", "beta")
		if err != nil || got.ID != a2.ID {
			t.Fatalf("preferSpace=beta: got (%s, %v), want %s", got.ID, err, a2.ID)
		}
		got, err = st.ResolveAgentRef("reviewer", "alpha")
		if err != nil || got.ID != a1.ID {
			t.Fatalf("preferSpace=alpha: got (%s, %v), want %s", got.ID, err, a1.ID)
		}

		// Caller in a third space cannot disambiguate -> returns ErrAmbiguousAgent listing both IDs.
		_, err = st.ResolveAgentRef("reviewer", "gamma")
		if !errors.Is(err, ErrAmbiguousAgent) {
			t.Fatalf("expected ErrAmbiguousAgent, got %v", err)
		}
		if !strings.Contains(err.Error(), a1.ID) || !strings.Contains(err.Error(), a2.ID) {
			t.Fatalf("error should list both IDs (%s, %s), got: %v", a1.ID, a2.ID, err)
		}
	})

	t.Run("ambiguous live agents in same tier and space return error with IDs", func(t *testing.T) {
		st, err := Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()

		// Drop the unique index in this test DB to simulate legacy/imported duplicate live names in one space.
		if _, err := st.db.Exec(`DROP INDEX IF EXISTS idx_agents_space_name_live`); err != nil {
			t.Fatal(err)
		}
		a1, err := st.CreateAgent(ctx, Agent{CanonicalName: "Dup", Space: "projects", Status: "online"})
		if err != nil {
			t.Fatal(err)
		}
		a2, err := st.CreateAgent(ctx, Agent{CanonicalName: "dup", Space: "projects", Status: "online"})
		if err != nil {
			t.Fatal(err)
		}

		_, err = st.ResolveAgentRef("dup", "projects")
		if !errors.Is(err, ErrAmbiguousAgent) {
			t.Fatalf("expected ErrAmbiguousAgent, got %v", err)
		}
		if !strings.Contains(err.Error(), a1.ID) || !strings.Contains(err.Error(), a2.ID) {
			t.Fatalf("error should list both IDs (%s, %s), got: %v", a1.ID, a2.ID, err)
		}
	})

	t.Run("held-only ties fall back deterministically", func(t *testing.T) {
		st, err := Open(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()

		_, _ = st.CreateAgent(ctx, Agent{CanonicalName: "Legacy", Space: "alpha", Status: "held", LastSeenAt: 100})
		h2, _ := st.CreateAgent(ctx, Agent{CanonicalName: "Legacy", Space: "beta", Status: "held", LastSeenAt: 200})

		got, err := st.ResolveAgentRef("legacy", "gamma")
		if err != nil || got.ID != h2.ID {
			t.Fatalf("expected most recently seen held copy %s, got (%s, %v)", h2.ID, got.ID, err)
		}
	})
}
