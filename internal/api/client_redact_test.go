package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewbell/crewbell/internal/delivery"
	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/launcher"
	"github.com/crewbell/crewbell/internal/store"
)

type secretScreenLauncher struct {
	screen string
}

func (l *secretScreenLauncher) Name() string    { return "fake-secret-screen" }
func (l *secretScreenLauncher) Available() bool { return true }
func (l *secretScreenLauncher) Launch(context.Context, launcher.Spec) (launcher.Handle, error) {
	return launcher.Handle{Backend: "fake-secret-screen", TerminalRef: "t-sec"}, nil
}
func (l *secretScreenLauncher) Send(context.Context, string, string) error   { return nil }
func (l *secretScreenLauncher) Read(context.Context, string) (string, error) { return l.screen, nil }
func (l *secretScreenLauncher) Keys(context.Context, string, ...string) error {
	return nil
}
func (l *secretScreenLauncher) Stop(context.Context, string) error { return nil }
func (l *secretScreenLauncher) Inspect(context.Context, string) (launcher.TerminalInfo, error) {
	return launcher.TerminalInfo{State: "live", Status: "idle"}, nil
}

func TestClientTranscriptAndTerminalReadRedactSecrets(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, err := events.Open(filepath.Join(t.TempDir(), "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()

	srv := New(st, log)
	ctx := context.Background()

	// Build made-up keys from pieces at runtime so static secret scanners do not flag test fixtures.
	fakeOpenAI := "sk" + "-" + "fake998877665544332211"
	fakeStripe := "sk" + "_" + "live" + "_" + "FakeStripeKey123456"
	fakeGitLab := "gl" + "pat" + "-" + "FakeGitLabToken12345"
	fakeNPM := "np" + "m_" + "FakeNpmToken1234567890abcdef"
	fakeCrewTok := "to" + "k_a1_g2_abcdef0123456789"
	fakeGH := "gh" + "p_" + "FakeToken0123456789abcdef"
	fakeBearerVal := "FakeBearer" + "SecretToken987654"
	fakeBearer := "Bearer " + fakeBearerVal
	fakeBasicVal := "dXNlcjpzdXBl" + "cnNlY3JldHBhc3M="
	fakeBasic := "Authorization: Basic " + fakeBasicVal
	fakeEnvVal := "fake_env_" + "secret_value_12345"
	fakeEnv := "CREWBELL_TOKEN=" + fakeEnvVal
	fakeQuotedDBVal := "fakeQuoted" + "DbPass99"
	fakeQuotedDB := `DB_PASSWORD="` + fakeQuotedDBVal + `"`
	fakeQuotedExportVal := "fakeSingle" + "QuotedTok77"
	fakeQuotedExport := `export API_TOKEN='` + fakeQuotedExportVal + `'`
	fakeJSONKey := "fakeJson" + "ApiKey44"
	fakeJSONPass := "fakeJson" + "Password88"
	fakeJSON := `{"api_key": "` + fakeJSONKey + `", "password": "` + fakeJSONPass + `"}`
	fakeFlagVal := "fakeCli" + "FlagPass55"
	fakeFlag := "--password " + fakeFlagVal
	fakeURLPass := "fakeUrl" + "Pass66"
	fakeURL := "postgres://dbuser:" + fakeURLPass + "@db.example.internal:5432/app"
	pemBegin := "-----" + "BEGIN " + "RSA PRIVATE KEY" + "-----"
	pemEnd := "-----" + "END " + "RSA PRIVATE KEY" + "-----"
	pemLine1 := "MIIFake" + "PrivateKeyBodyLine1"
	fakePEM := strings.Join([]string{pemBegin, pemLine1, "MIIFake" + "PrivateKeyBodyLine2", pemEnd}, "\n")
	fakeEntropy := "aB3dE6fG9hI2jK5l" + "M8nO1pQ4rS7tU0vW3xY6"
	safePath := "internal/api/routes_client_handler_v2/example_file.go"
	safeHash := "0123456789abcdef0123456789abcdef01234567"

	rawScreen := strings.Join([]string{
		"Running tests in workspace...",
		"export " + fakeEnv,
		"Authorization: " + fakeBearer,
		fakeBasic,
		"key=" + fakeOpenAI,
		"stripe=" + fakeStripe,
		"gl=" + fakeGitLab,
		"npm=" + fakeNPM,
		"launch=" + fakeCrewTok,
		"gh=" + fakeGH,
		fakeQuotedDB,
		fakeQuotedExport,
		fakeJSON,
		"cli " + fakeFlag,
		"dsn=" + fakeURL,
		fakePEM,
		"raw=" + fakeEntropy,
		"edited " + safePath + " at " + safeHash,
		"Safe status line: all green",
	}, "\n")

	srv.SetLauncher(&secretScreenLauncher{screen: rawScreen}, "http://127.0.0.1:7901")

	ag, err := st.CreateAgent(ctx, store.Agent{
		CanonicalName: "Secret-Worker", Space: "work", Cwd: t.TempDir(),
		CLIKind: "claude", RunStyle: "workday", Status: "online",
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.setTerminal(ag.ID, "t-sec")

	// Store a message containing made-up secrets, a file path, and a commit hash.
	if _, err := srv.broker.Send(ctx, delivery.Message{
		FromAgentID: ag.ID,
		FromName:    ag.CanonicalName,
		ToKind:      "user",
		ToRef:       "user",
		Text: strings.Join([]string{
			"Debug note: " + fakeEnv,
			fakeJSON,
			fakeURL,
			fakeFlag,
			fakeOpenAI,
			fakeBearer,
			"Checked " + safePath + " commit " + safeHash + " (normal text stays)",
		}, "\n"),
	}); err != nil {
		t.Fatalf("broker.Send: %v", err)
	}

	// Register a paired phone device with agents:read.
	devTok := "test-phone-token-redact-001"
	if _, err := st.CreateDevice(ctx, store.Device{
		ID:           "d-redact",
		Name:         "Test Phone",
		TokenHash:    hashClientToken(devTok),
		Capabilities: []string{"agents:read"},
	}); err != nil {
		t.Fatalf("CreateDevice: %v", err)
	}

	callClient := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7901"+path, nil)
		req.Header.Set("Authorization", "Bearer "+devTok)
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		return rr
	}

	forbidden := []string{
		fakeOpenAI, fakeStripe, fakeGitLab, fakeNPM, fakeCrewTok, fakeGH,
		fakeBearerVal, fakeBasicVal, fakeEnvVal, fakeQuotedDBVal, fakeQuotedExportVal,
		fakeJSONKey, fakeJSONPass, fakeFlagVal, fakeURLPass, pemLine1, fakeEntropy,
	}

	// 1. GET /v1/client/sessions/{id}/transcript: both screen and messages must be redacted,
	// while normal file paths remain readable and 40-char hashes are shortened to 8 chars + ellipsis.
	rrT := callClient("/v1/client/sessions/" + ag.ID + "/transcript")
	if rrT.Code != http.StatusOK {
		t.Fatalf("transcript returned %d: %s", rrT.Code, rrT.Body.String())
	}
	var tResp struct {
		Screen   string `json:"screen"`
		Messages []struct {
			Text string `json:"text"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(rrT.Body.Bytes(), &tResp); err != nil {
		t.Fatalf("decode transcript: %v", err)
	}
	for _, secret := range forbidden {
		if strings.Contains(tResp.Screen, secret) {
			t.Fatalf("transcript screen leaked secret %q:\n%s", secret, tResp.Screen)
		}
	}
	if !strings.Contains(tResp.Screen, "[REDACTED]") ||
		!strings.Contains(tResp.Screen, "[REDACTED PRIVATE KEY]") ||
		!strings.Contains(tResp.Screen, safePath) ||
		!strings.Contains(tResp.Screen, "01234567…") ||
		!strings.Contains(tResp.Screen, "Safe status line: all green") {
		t.Fatalf("expected redactions + preserved path + shortened hash in transcript screen, got:\n%s", tResp.Screen)
	}
	if len(tResp.Messages) != 1 {
		t.Fatalf("expected 1 message in transcript, got %d", len(tResp.Messages))
	}
	for _, secret := range forbidden {
		if strings.Contains(tResp.Messages[0].Text, secret) {
			t.Fatalf("transcript message leaked secret %q:\n%s", secret, tResp.Messages[0].Text)
		}
	}
	if !strings.Contains(tResp.Messages[0].Text, "[REDACTED]") ||
		!strings.Contains(tResp.Messages[0].Text, safePath) ||
		!strings.Contains(tResp.Messages[0].Text, "01234567…") ||
		!strings.Contains(tResp.Messages[0].Text, "(normal text stays)") {
		t.Fatalf("expected redactions + preserved path + shortened hash in transcript message, got:\n%s", tResp.Messages[0].Text)
	}

	// 2. GET /v1/client/agents/{id}/terminal: screen must also be redacted.
	rrTerm := callClient("/v1/client/agents/" + ag.ID + "/terminal")
	if rrTerm.Code != http.StatusOK {
		t.Fatalf("terminal read returned %d: %s", rrTerm.Code, rrTerm.Body.String())
	}
	var termResp struct {
		Screen string `json:"screen"`
	}
	if err := json.Unmarshal(rrTerm.Body.Bytes(), &termResp); err != nil {
		t.Fatalf("decode terminal read: %v", err)
	}
	for _, secret := range forbidden {
		if strings.Contains(termResp.Screen, secret) {
			t.Fatalf("client terminal read leaked secret %q:\n%s", secret, termResp.Screen)
		}
	}
	if !strings.Contains(termResp.Screen, "[REDACTED]") || !strings.Contains(termResp.Screen, "Safe status line: all green") {
		t.Fatalf("expected [REDACTED] and safe text in terminal read, got:\n%s", termResp.Screen)
	}
}
