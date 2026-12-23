package api

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/crewbell/crewbell/internal/store"
	"github.com/crewbell/crewbell/internal/webauthn"
)

type webAuthnChallengeEntry struct {
	DeviceID  string
	Purpose   string // "register" | "drive"
	RPID      string
	ExpiresAt time.Time
}

type pendingWebAuthnReg struct {
	ID         string              `json:"id"`
	InboxID    string              `json:"inbox_id,omitempty"`
	DeviceID   string              `json:"device_id"`
	DeviceName string              `json:"device_name"`
	Credential webauthn.Credential `json:"credential"`
	CreatedAt  int64               `json:"created_at"`
}

func (s *Server) routesWebAuthn() {
	s.mux.HandleFunc("POST /v1/client/webauthn/register/challenge", s.handleClientWebAuthnRegisterChallenge)
	s.mux.HandleFunc("POST /v1/client/webauthn/register", s.handleClientWebAuthnRegister)
	s.mux.HandleFunc("POST /v1/client/drive/challenge", s.handleClientDriveChallenge)
}

// webAuthnRPAndOrigins returns the configured RP ID and allowed origins.
// Per N1, it never falls back to r.Host: callers fail closed with 503 when unconfigured.
func (s *Server) webAuthnRPAndOrigins() (string, []string) {
	var origins []string
	seen := make(map[string]bool)
	addOrig := func(raw string) {
		for _, part := range strings.Split(raw, ",") {
			p := strings.TrimRight(strings.TrimSpace(part), "/")
			if p == "" {
				continue
			}
			if u, err := url.Parse(p); err == nil && u.Scheme != "" && u.Host != "" {
				norm := u.Scheme + "://" + u.Host
				if !seen[norm] {
					seen[norm] = true
					origins = append(origins, norm)
				}
			}
		}
	}
	if s.store != nil {
		addOrig(s.store.GetConfig("webauthn_origin", ""))
		addOrig(s.store.GetConfig("client_origins", ""))
		addOrig(s.store.GetConfig("pair_base_url", ""))
	}
	addOrig(os.Getenv("CREWBELL_CLIENT_ORIGINS"))
	addOrig(os.Getenv("CREWBELL_PUBLIC_URL"))

	rpID := ""
	if s.store != nil {
		rpID = strings.TrimSpace(s.store.GetConfig("webauthn_rp_id", ""))
	}
	if rpID == "" {
		rpID = strings.TrimSpace(os.Getenv("CREWBELL_WEBAUTHN_RP_ID"))
	}
	if rpID == "" && len(origins) > 0 {
		if u, err := url.Parse(origins[0]); err == nil && u.Hostname() != "" {
			rpID = u.Hostname()
		}
	}
	return rpID, origins
}

func parseDeviceCredential(dev store.Device) (webauthn.Credential, bool) {
	raw := strings.TrimSpace(dev.PublicKey)
	if raw == "" {
		return webauthn.Credential{}, false
	}
	var cred webauthn.Credential
	if strings.HasPrefix(raw, "{") && json.Unmarshal([]byte(raw), &cred) == nil && cred.PublicKey != "" {
		return cred, true
	}
	return webauthn.Credential{}, false
}

func (s *Server) mintWebAuthnChallenge(deviceID, purpose, rpID string) (string, time.Time) {
	raw := make([]byte, 32)
	_, _ = rand.Read(raw)
	challenge := base64.RawURLEncoding.EncodeToString(raw)
	exp := time.Now().Add(2 * time.Minute)
	s.webauthnMu.Lock()
	if s.waChallenges == nil {
		s.waChallenges = make(map[string]webAuthnChallengeEntry)
	}
	s.waChallenges[challenge] = webAuthnChallengeEntry{
		DeviceID:  deviceID,
		Purpose:   purpose,
		RPID:      rpID,
		ExpiresAt: exp,
	}
	s.webauthnMu.Unlock()
	return challenge, exp
}

// consumeChallengeByValue looks up and consumes the exact challenge string (N2).
func (s *Server) consumeChallengeByValue(deviceID, purpose, challenge string) (webAuthnChallengeEntry, bool) {
	if strings.TrimSpace(challenge) == "" {
		return webAuthnChallengeEntry{}, false
	}
	now := time.Now()
	s.webauthnMu.Lock()
	defer s.webauthnMu.Unlock()
	entry, ok := s.waChallenges[challenge]
	if !ok {
		return webAuthnChallengeEntry{}, false
	}
	delete(s.waChallenges, challenge)
	if now.After(entry.ExpiresAt) || entry.DeviceID != deviceID || entry.Purpose != purpose {
		return webAuthnChallengeEntry{}, false
	}
	return entry, true
}

func (s *Server) handleClientWebAuthnRegisterChallenge(w http.ResponseWriter, r *http.Request) {
	dev, _, ok := s.requireClient(w, r, "inbox:read")
	if !ok {
		return
	}
	rpID, origins := s.webAuthnRPAndOrigins()
	if rpID == "" {
		writeErr(w, http.StatusServiceUnavailable, "WebAuthn not configured (set webauthn_rp_id and webauthn_origin)")
		return
	}
	challenge, exp := s.mintWebAuthnChallenge(dev.ID, "register", rpID)
	writeJSON(w, http.StatusOK, map[string]any{
		"challenge":       challenge,
		"rp_id":           rpID,
		"allowed_origins": nonNil(origins),
		"user_id":         dev.ID,
		"user_name":       dev.Name,
		"expires_at":      exp.Unix(),
	})
}

func (s *Server) handleClientWebAuthnRegister(w http.ResponseWriter, r *http.Request) {
	dev, isOwner, ok := s.requireClient(w, r, "inbox:read")
	if !ok {
		return
	}
	rpID, origins := s.webAuthnRPAndOrigins()
	if rpID == "" {
		writeErr(w, http.StatusServiceUnavailable, "WebAuthn not configured (set webauthn_rp_id and webauthn_origin)")
		return
	}
	var body webauthn.RegistrationResponse
	if err := readJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	chVal, err := webauthn.ExtractClientDataChallenge(body.ClientDataJSON)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	entry, ok := s.consumeChallengeByValue(dev.ID, "register", chVal)
	if !ok {
		writeErr(w, http.StatusForbidden, "missing or expired registration challenge (call POST /v1/client/webauthn/register/challenge)")
		return
	}
	if entry.RPID != "" {
		rpID = entry.RPID
	}
	cred, err := webauthn.VerifyRegistration(body, chVal, rpID, origins)
	if err != nil {
		s.log.Warn("device.webauthn_register_denied", "device", dev.ID, "error", err.Error())
		writeErr(w, http.StatusForbidden, "WebAuthn registration failed: "+err.Error())
		return
	}
	if isOwner {
		cred.Approved = true
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": "active", "credential_id": cred.CredentialID, "rp_id": rpID})
		return
	}

	pendingKey := "pending_webauthn_" + dev.ID
	if prevRaw := strings.TrimSpace(s.store.GetConfig(pendingKey, "")); prevRaw != "" {
		var prev pendingWebAuthnReg
		if json.Unmarshal([]byte(prevRaw), &prev) == nil && prev.InboxID != "" {
			_, _ = s.store.ResolveInboxItem(r.Context(), prev.InboxID, "superseded")
		}
	}

	pendingID := "wa_" + randomHex(6)
	replacing := ""
	if existing, has := parseDeviceCredential(dev); has && existing.Approved {
		replacing = " This replaces its existing passkey and closes any active drive window."
	}
	item, err := s.store.CreateInboxItem(r.Context(), store.InboxItem{
		Kind:    "webauthn_approval",
		AgentID: dev.ID,
		Space:   "default",
		RefID:   pendingID,
		Title:   fmt.Sprintf("Approve passkey for %s?", dev.Name),
		Body:    fmt.Sprintf("Device %s (%s) registered a WebAuthn passkey (rp_id=%s, fp:%s).%s", dev.Name, dev.ID, rpID, keyFingerprint(cred.PublicKey), replacing),
		Options: []string{"Approve", "Reject"},
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	pend := pendingWebAuthnReg{
		ID:         pendingID,
		InboxID:    item.ID,
		DeviceID:   dev.ID,
		DeviceName: dev.Name,
		Credential: cred,
		CreatedAt:  time.Now().Unix(),
	}
	b, _ := json.Marshal(pend)
	if err := s.store.SetConfig(r.Context(), pendingKey, string(b)); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.log.Info("device.webauthn_pending", "device", dev.ID, "inbox", item.ID, "rp_id", rpID)
	writeJSON(w, http.StatusAccepted, map[string]any{
		"ok":            true,
		"status":        "pending",
		"inbox_id":      item.ID,
		"credential_id": cred.CredentialID,
		"rp_id":         rpID,
		"message":       "Waiting for OK on the hub",
	})
}

func (s *Server) handleWebAuthnApprovalResolved(ctx context.Context, resolved store.InboxItem) {
	if resolved.AgentID == "" {
		return
	}
	pendingKey := "pending_webauthn_" + resolved.AgentID
	raw := strings.TrimSpace(s.store.GetConfig(pendingKey, ""))
	if raw == "" {
		return
	}
	var pend pendingWebAuthnReg
	if json.Unmarshal([]byte(raw), &pend) != nil || (resolved.RefID != "" && pend.ID != resolved.RefID) {
		return
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(resolved.Resolution)), "approve") {
		pend.Credential.Approved = true
		b, _ := json.Marshal(pend.Credential)
		if err := s.store.UpdateDevicePublicKey(ctx, pend.DeviceID, string(b)); err != nil {
			s.log.Error("device.webauthn_save_failed", "device", pend.DeviceID, "error", err.Error())
			return
		}
		// B3: clear any open drive window whenever a credential is installed or replaced.
		_ = s.store.UpdateDeviceDriveUnlock(ctx, pend.DeviceID, 0)
		_ = s.store.SetConfig(ctx, pendingKey, "")
		s.log.Info("device.webauthn_approved", "device", pend.DeviceID, "inbox", resolved.ID)
		return
	}
	_ = s.store.SetConfig(ctx, pendingKey, "")
	s.log.Info("device.webauthn_rejected", "device", pend.DeviceID, "inbox", resolved.ID)
}

func (s *Server) handleClientDriveChallenge(w http.ResponseWriter, r *http.Request) {
	dev, _, ok := s.requireClient(w, r, "drive")
	if !ok {
		return
	}
	rpID, origins := s.webAuthnRPAndOrigins()
	if rpID == "" {
		writeErr(w, http.StatusServiceUnavailable, "WebAuthn not configured (set webauthn_rp_id and webauthn_origin)")
		return
	}
	challenge, exp := s.mintWebAuthnChallenge(dev.ID, "drive", rpID)
	var allowCreds []string
	if cred, has := parseDeviceCredential(dev); has && cred.CredentialID != "" {
		allowCreds = []string{cred.CredentialID}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"challenge":         challenge,
		"rp_id":             rpID,
		"allowed_origins":   nonNil(origins),
		"allow_credentials": nonNil(allowCreds),
		"expires_at":        exp.Unix(),
	})
}
