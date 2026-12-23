package api

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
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
	RPID      string
	ExpiresAt time.Time
}

func (s *Server) routesWebAuthn() {
	s.mux.HandleFunc("POST /v1/client/webauthn/register", s.handleClientWebAuthnRegister)
	s.mux.HandleFunc("POST /v1/client/drive/challenge", s.handleClientDriveChallenge)
}

func (s *Server) webAuthnRPAndOrigins(r *http.Request) (string, []string) {
	var origins []string
	addOrig := func(raw string) {
		for _, part := range strings.Split(raw, ",") {
			p := strings.TrimRight(strings.TrimSpace(part), "/")
			if p == "" {
				continue
			}
			if u, err := url.Parse(p); err == nil && u.Scheme != "" && u.Host != "" {
				origins = append(origins, u.Scheme+"://"+u.Host)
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
	if rpID == "" && r != nil && r.Host != "" {
		if u, err := url.Parse("http://" + r.Host); err == nil && u.Hostname() != "" {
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
	return webauthn.Credential{PublicKey: raw}, true
}

func (s *Server) handleClientWebAuthnRegister(w http.ResponseWriter, r *http.Request) {
	dev, isOwner, ok := s.requireClient(w, r, "inbox:read")
	if !ok {
		return
	}
	var body struct {
		CredentialID string `json:"credential_id"`
		PublicKey    string `json:"public_key"`
	}
	if err := readJSON(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, err := webauthn.ParsePublicKey(body.PublicKey); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid WebAuthn public_key: "+err.Error())
		return
	}
	rpID, _ := s.webAuthnRPAndOrigins(r)
	cred := webauthn.Credential{
		CredentialID: strings.TrimSpace(body.CredentialID),
		PublicKey:    strings.TrimSpace(body.PublicKey),
		RPID:         rpID,
	}
	if !isOwner {
		b, _ := json.Marshal(cred)
		if err := s.store.UpdateDevicePublicKey(r.Context(), dev.ID, string(b)); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	s.log.Info("device.webauthn_register", "device", dev.ID, "rp_id", rpID)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"device_id":     dev.ID,
		"credential_id": cred.CredentialID,
		"rp_id":         rpID,
	})
}

func (s *Server) handleClientDriveChallenge(w http.ResponseWriter, r *http.Request) {
	dev, _, ok := s.requireClient(w, r, "drive")
	if !ok {
		return
	}
	raw := make([]byte, 32)
	_, _ = rand.Read(raw)
	challenge := base64.RawURLEncoding.EncodeToString(raw)
	rpID, origins := s.webAuthnRPAndOrigins(r)
	exp := time.Now().Add(2 * time.Minute)

	s.webauthnMu.Lock()
	if s.waChallenges == nil {
		s.waChallenges = make(map[string]webAuthnChallengeEntry)
	}
	s.waChallenges[challenge] = webAuthnChallengeEntry{
		DeviceID:  dev.ID,
		RPID:      rpID,
		ExpiresAt: exp,
	}
	s.webauthnMu.Unlock()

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

func (s *Server) consumeDriveChallenge(deviceID string) (string, webAuthnChallengeEntry, bool) {
	now := time.Now()
	s.webauthnMu.Lock()
	defer s.webauthnMu.Unlock()
	for ch, entry := range s.waChallenges {
		if now.After(entry.ExpiresAt) {
			delete(s.waChallenges, ch)
			continue
		}
		if entry.DeviceID == deviceID {
			delete(s.waChallenges, ch)
			return ch, entry, true
		}
	}
	return "", webAuthnChallengeEntry{}, false
}
