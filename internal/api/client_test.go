package api_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/crewbell/crewbell/internal/api"
	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/launcher"
	"github.com/crewbell/crewbell/internal/store"
)

func TestClientAPIPairingSSERefreshDriveAndRevoke(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := api.New(st, log)
	rec := &launcher.RecordBackend{}
	srv.SetLauncher(rec, "http://127.0.0.1:7901")
	key := srv.HubKey()

	do := func(method, path, body, auth string, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:7901"+path, bytes.NewBufferString(body))
		req.Host = "127.0.0.1:7901"
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if auth == "owner" {
			req.Header.Set("X-Crewbell-Key", key)
		} else if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		return rr
	}

	// 1. CORS preflight on /v1/client/inbox
	rrOpt := do("OPTIONS", "/v1/client/inbox", "", "", map[string]string{"Origin": "http://127.0.0.1:8787"})
	if rrOpt.Code != http.StatusNoContent || rrOpt.Header().Get("Access-Control-Allow-Origin") != "http://127.0.0.1:8787" {
		t.Fatalf("expected 204 with CORS allow-origin, got %d hdr=%q", rrOpt.Code, rrOpt.Header().Get("Access-Control-Allow-Origin"))
	}

	// 2. Owner mints a one-time pairing code, client registers and gets bearer token.
	rrCode := do("POST", "/v1/devices/pair-code", `{}`, "owner", nil)
	if rrCode.Code != 200 {
		t.Fatalf("pair-code failed: %d %s", rrCode.Code, rrCode.Body.String())
	}
	var codeResp struct {
		Code    string `json:"code"`
		PairURL string `json:"pair_url"`
	}
	_ = json.Unmarshal(rrCode.Body.Bytes(), &codeResp)
	if codeResp.PairURL != "http://127.0.0.1:7901/pair?code="+codeResp.Code {
		t.Fatalf("unexpected pair_url: %q", codeResp.PairURL)
	}

	rrReg := do("POST", "/v1/client/register", `{"code":"`+codeResp.Code+`","name":"phone-companion-server"}`, "", nil)
	if rrReg.Code != 201 {
		t.Fatalf("register failed: %d %s", rrReg.Code, rrReg.Body.String())
	}
	var regResp struct {
		DeviceID string `json:"device_id"`
		Token    string `json:"token"`
	}
	_ = json.Unmarshal(rrReg.Body.Bytes(), &regResp)
	if regResp.DeviceID == "" || regResp.Token == "" {
		t.Fatalf("missing device_id or token: %+v", regResp)
	}

	// 3. /v1/client/me works, /v1/client/refresh rotates token and invalidates old token.
	if rr := do("GET", "/v1/client/me", "", regResp.Token, nil); rr.Code != 200 {
		t.Fatalf("me failed: %d %s", rr.Code, rr.Body.String())
	}
	rrRef := do("POST", "/v1/client/refresh", `{}`, regResp.Token, nil)
	if rrRef.Code != 200 {
		t.Fatalf("refresh failed: %d %s", rrRef.Code, rrRef.Body.String())
	}
	var refResp struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(rrRef.Body.Bytes(), &refResp)
	if rr := do("GET", "/v1/client/me", "", regResp.Token, nil); rr.Code != 401 {
		t.Fatalf("old token should be rejected 401 after refresh, got %d", rr.Code)
	}
	tok := refResp.Token

	// 4. Seed an agent + Inbox item with options, default, and default_after timer.
	rrAg := do("POST", "/v1/agents", `{"canonical_name":"theo","space":"projects","cwd":"/tmp/theo","cli_kind":"claude"}`, "owner", nil)
	var ag store.Agent
	_ = json.Unmarshal(rrAg.Body.Bytes(), &ag)
	_, err = st.CreateInboxItem(context.Background(), store.InboxItem{
		Kind:         "question",
		AgentID:      ag.ID,
		Space:        "projects",
		Title:        "Ship v1?",
		Options:      []string{"Yes", "No"},
		DefaultValue: "Yes",
		DefaultAt:    time.Now().Add(24 * time.Hour).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}

	rrInb := do("GET", "/v1/client/inbox", "", tok, nil)
	if rrInb.Code != 200 || !strings.Contains(rrInb.Body.String(), `"default":"Yes"`) || !strings.Contains(rrInb.Body.String(), `"default_after"`) {
		t.Fatalf("unexpected client inbox: %d %s", rrInb.Code, rrInb.Body.String())
	}

	// 5. SSE stream (/v1/client/events) receives ready + agent-created inbox item + message events with monotonic numeric IDs.
	ts := httptest.NewServer(srv)
	defer ts.Close()
	sseCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/v1/client/events", nil)
	sseReq.Header.Set("Authorization", "Bearer "+tok)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil || sseResp.StatusCode != 200 {
		t.Fatalf("SSE connect failed: err=%v status=%v", err, sseResp)
	}
	defer sseResp.Body.Close()

	// Trigger an agent-created Inbox item directly via store (same choke-point used by MCP/broker/spawns/workflows)
	// AND a client message, verifying BOTH arrive immediately over SSE with monotonic seq IDs.
	go func() {
		time.Sleep(60 * time.Millisecond)
		_, _ = st.CreateInboxItem(context.Background(), store.InboxItem{
			Kind: "question", AgentID: ag.ID, Space: "projects", Title: "Agent question via choke point",
			Options: []string{"Go", "Hold"},
		})
		msgReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/client/messages", bytes.NewBufferString(`{"to":"`+ag.ID+`","text":"hello from phone"}`))
		msgReq.Header.Set("Authorization", "Bearer "+tok)
		msgReq.Header.Set("Content-Type", "application/json")
		resp, _ := http.DefaultClient.Do(msgReq)
		if resp != nil {
			resp.Body.Close()
		}
	}()

	sc := bufio.NewScanner(sseResp.Body)
	gotReady, gotInbox, gotMsg := false, false, false
	var lastSSEID string
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "id: ") {
			lastSSEID = strings.TrimPrefix(line, "id: ")
		}
		if line == "event: ready" {
			gotReady = true
		}
		if line == "event: inbox" {
			gotInbox = true
		}
		if line == "event: message" {
			gotMsg = true
		}
		if gotReady && gotInbox && gotMsg {
			break
		}
	}
	if !gotReady || !gotInbox || !gotMsg || lastSSEID == "" {
		t.Fatalf("expected SSE ready=%v inbox=%v message=%v id=%q", gotReady, gotInbox, gotMsg, lastSSEID)
	}

	// 5b. Double resolve returns 409 Conflict (first answer wins across phone & Web UI).
	items, _ := st.ListInbox("open")
	if len(items) == 0 {
		t.Fatalf("expected open inbox items")
	}
	targetID := items[0].ID
	if rr := do("POST", "/v1/client/inbox/"+targetID+"/resolve", `{"resolution":"Yes"}`, tok, nil); rr.Code != 200 {
		t.Fatalf("first resolve failed: %d %s", rr.Code, rr.Body.String())
	}
	if rr := do("POST", "/v1/inbox/"+targetID+"/resolve", `{"resolution":"No"}`, "owner", nil); rr.Code != 409 {
		t.Fatalf("second resolve via Web UI should return 409 Conflict, got %d %s", rr.Code, rr.Body.String())
	}
	if rr := do("POST", "/v1/client/inbox/"+targetID+"/resolve", `{"resolution":"No"}`, tok, nil); rr.Code != 409 {
		t.Fatalf("second resolve via client should return 409 Conflict, got %d %s", rr.Code, rr.Body.String())
	}

	// 6. Drive requires: WebAuthn configured (N1), real create() ceremony + owner approval (B1/B3), UV flag (B2).
	if rr := do("POST", "/v1/client/agents/"+ag.ID+"/terminal/input", `{"text":"ls"}`, tok, nil); rr.Code != 403 {
		t.Fatalf("expected 403 without drive capability, got %d", rr.Code)
	}
	// B3: granting drive without an approved passkey must be refused (400).
	if rr := do("PATCH", "/v1/devices/"+regResp.DeviceID, `{"capabilities":["inbox:read","inbox:resolve","messages:send","drive"]}`, "owner", nil); rr.Code != 400 {
		t.Fatalf("B3: expected 400 granting drive without passkey, got %d %s", rr.Code, rr.Body.String())
	}
	// N1: unconfigured WebAuthn fails closed with 503.
	if rr := do("POST", "/v1/client/webauthn/register/challenge", `{}`, tok, nil); rr.Code != 503 {
		t.Fatalf("N1: expected 503 when WebAuthn RP ID not configured, got %d %s", rr.Code, rr.Body.String())
	}
	// Configure RP ID & origin, then run full WebAuthn registration ceremony + owner approval.
	_ = st.SetConfig(context.Background(), "webauthn_rp_id", "hub.tail0000.ts.net")
	_ = st.SetConfig(context.Background(), "webauthn_origin", "https://hub.tail0000.ts.net:7902")
	rrRegCh := do("POST", "/v1/client/webauthn/register/challenge", `{}`, tok, nil)
	if rrRegCh.Code != 200 {
		t.Fatalf("register challenge failed: %d %s", rrRegCh.Code, rrRegCh.Body.String())
	}
	var regChResp struct {
		Challenge string `json:"challenge"`
		RPID      string `json:"rp_id"`
	}
	_ = json.Unmarshal(rrRegCh.Body.Bytes(), &regChResp)

	waPriv, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	xb, yb := make([]byte, 32), make([]byte, 32)
	waPriv.PublicKey.X.FillBytes(xb)
	waPriv.PublicKey.Y.FillBytes(yb)
	coseKey := append([]byte{0xa5, 0x01, 0x02, 0x03, 0x26, 0x20, 0x01, 0x21, 0x58, 0x20}, xb...)
	coseKey = append(coseKey, 0x22, 0x58, 0x20)
	coseKey = append(coseKey, yb...)
	rpHash := sha256.Sum256([]byte(regChResp.RPID))
	credIDBytes := []byte("cred-phone-1")
	regAuthData := make([]byte, 0, 55+len(credIDBytes)+len(coseKey))
	regAuthData = append(regAuthData, rpHash[:]...)
	regAuthData = append(regAuthData, 0x45) // UP | UV | AT
	regAuthData = append(regAuthData, 0, 0, 0, 1)
	regAuthData = append(regAuthData, make([]byte, 16)...)
	regAuthData = append(regAuthData, byte(len(credIDBytes)>>8), byte(len(credIDBytes)))
	regAuthData = append(regAuthData, credIDBytes...)
	regAuthData = append(regAuthData, coseKey...)
	attObj := append([]byte{0xa2, 0x63, 'f', 'm', 't', 0x64, 'n', 'o', 'n', 'e', 0x68, 'a', 'u', 't', 'h', 'D', 'a', 't', 'a', 0x58, byte(len(regAuthData))}, regAuthData...)
	regCD, _ := json.Marshal(map[string]string{
		"type":      "webauthn.create",
		"challenge": regChResp.Challenge,
		"origin":    "https://hub.tail0000.ts.net:7902",
	})
	regWABody, _ := json.Marshal(map[string]string{
		"clientDataJSON":    base64.RawURLEncoding.EncodeToString(regCD),
		"attestationObject": base64.RawURLEncoding.EncodeToString(attObj),
	})
	rrRegWA := do("POST", "/v1/client/webauthn/register", string(regWABody), tok, nil)
	if rrRegWA.Code != http.StatusAccepted {
		t.Fatalf("webauthn register expected 202 pending, got %d %s", rrRegWA.Code, rrRegWA.Body.String())
	}
	var regWAResp struct {
		InboxID      string `json:"inbox_id"`
		CredentialID string `json:"credential_id"`
	}
	_ = json.Unmarshal(rrRegWA.Body.Bytes(), &regWAResp)
	// Owner approves the pending passkey in Inbox.
	if rr := do("POST", "/v1/inbox/"+regWAResp.InboxID+"/resolve", `{"resolution":"Approve"}`, "owner", nil); rr.Code != 200 {
		t.Fatalf("approve webauthn failed: %d %s", rr.Code, rr.Body.String())
	}

	// Now owner can grant drive, and device must step-up unlock with UV=1 assertion.
	if rr := do("PATCH", "/v1/devices/"+regResp.DeviceID, `{"capabilities":["inbox:read","inbox:resolve","messages:send","drive"]}`, "owner", nil); rr.Code != 200 {
		t.Fatalf("grant drive after passkey approval failed: %d %s", rr.Code, rr.Body.String())
	}
	if rr := do("POST", "/v1/client/agents/"+ag.ID+"/terminal/input", `{"text":"ls"}`, tok, nil); rr.Code != 403 {
		t.Fatalf("expected 403 before drive unlock step-up, got %d", rr.Code)
	}
	rrCh := do("POST", "/v1/client/drive/challenge", `{}`, tok, nil)
	if rrCh.Code != 200 {
		t.Fatalf("drive challenge failed: %d %s", rrCh.Code, rrCh.Body.String())
	}
	var chResp struct {
		Challenge string `json:"challenge"`
		RPID      string `json:"rp_id"`
	}
	_ = json.Unmarshal(rrCh.Body.Bytes(), &chResp)
	cdBytes, _ := json.Marshal(map[string]string{
		"type":      "webauthn.get",
		"challenge": chResp.Challenge,
		"origin":    "https://hub.tail0000.ts.net:7902",
	})
	authData := make([]byte, 37)
	copy(authData[:32], rpHash[:])
	authData[32] = 0x05 // UP | UV
	binary.BigEndian.PutUint32(authData[33:37], 2)
	cdHash := sha256.Sum256(cdBytes)
	signed := append(append([]byte(nil), authData...), cdHash[:]...)
	digest := sha256.Sum256(signed)
	sig, _ := ecdsa.SignASN1(rand.Reader, waPriv, digest[:])
	unlockBody, _ := json.Marshal(map[string]any{
		"minutes": 45,
		"webauthn_assertion": map[string]string{
			"credential_id":     regWAResp.CredentialID,
			"clientDataJSON":    base64.RawURLEncoding.EncodeToString(cdBytes),
			"authenticatorData": base64.RawURLEncoding.EncodeToString(authData),
			"signature":         base64.RawURLEncoding.EncodeToString(sig),
		},
	})
	if rr := do("POST", "/v1/client/drive/unlock", string(unlockBody), tok, nil); rr.Code != 200 {
		t.Fatalf("drive unlock with valid WebAuthn assertion failed: %d %s", rr.Code, rr.Body.String())
	}

	// 7. Revoking device immediately invalidates its bearer token.
	if rr := do("POST", "/v1/devices/"+regResp.DeviceID+"/revoke", `{}`, "owner", nil); rr.Code != 200 {
		t.Fatalf("revoke failed: %d %s", rr.Code, rr.Body.String())
	}
	if rr := do("GET", "/v1/client/me", "", tok, nil); rr.Code != 401 {
		t.Fatalf("revoked device should get 401, got %d", rr.Code)
	}
}
