package launcher

import (
	"context"
	"strings"
	"testing"
)

func TestHerdrBuildArgvClaudeAndAgy(t *testing.T) {
	h := &HerdrBackend{
		HCPath:     "/bin/hc",
		ClaudePath: "/bin/claude",
		AgyPath:    "/bin/agy",
		RunCmd: func(_ context.Context, _ string, _ ...string) ([]byte, error) {
			return []byte(`{"address":"t99"}`), nil
		},
	}

	// Claude launch
	sp := Spec{
		AgentID: "a1", Name: "api", Space: "acme", Dir: "/projects/acme/api",
		CLIKind: "claude", Token: "tok_a1_g1_abc", BaseURL: "http://127.0.0.1:7900", CrewbellEx: "/bin/crewbell",
	}
	argv, err := h.BuildArgv(sp)
	if err != nil {
		t.Fatalf("claude BuildArgv: %v", err)
	}
	joined := strings.Join(argv, " ")
	for _, want := range []string{"--bg", "--name api", "crewbell.agent=a1", "CREWBELL_TOKEN=tok_a1_g1_abc", "/bin/claude"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in argv: %s", want, joined)
		}
	}

	// agy resumed launch
	sp.CLIKind = "agy"
	sp.ResumeID = "agy-1111-2222"
	handle, err := h.Launch(context.Background(), sp)
	if err != nil || handle.TerminalRef != "t99" {
		t.Fatalf("agy Launch failed: handle=%+v err=%v", handle, err)
	}
	cmdStr := strings.Join(handle.Command, " ")
	if !strings.Contains(cmdStr, "/bin/agy --no-server --conversation 1111-2222") {
		t.Fatalf("unexpected agy command: %s", cmdStr)
	}
}
