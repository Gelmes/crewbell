package webauthn

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"strings"
)

// Credential stores a paired device's registered WebAuthn public key and sign counter.
type Credential struct {
	CredentialID string `json:"credential_id"`
	PublicKey    string `json:"public_key"` // SPKI DER (base64url/base64), PEM, or 65-byte raw P-256 point
	RPID         string `json:"rp_id,omitempty"`
	SignCount    uint32 `json:"sign_count,omitempty"`
	Approved     bool   `json:"approved,omitempty"`
}

// Assertion matches the WebAuthn navigator.credentials.get() response fields encoded as base64url.
type Assertion struct {
	CredentialID      string `json:"credential_id,omitempty"`
	ClientDataJSON    string `json:"clientDataJSON"`
	AuthenticatorData string `json:"authenticatorData"`
	Signature         string `json:"signature"`
}

type collectedClientData struct {
	Type      string `json:"type"`
	Challenge string `json:"challenge"`
	Origin    string `json:"origin"`
}

// ParsePublicKey validates and parses a WebAuthn public key (SPKI DER base64url/base64, PEM, or raw P-256 point).
func ParsePublicKey(raw string) (crypto.PublicKey, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, errors.New("empty public key")
	}
	if strings.HasPrefix(s, "-----BEGIN ") {
		blk, _ := pem.Decode([]byte(s))
		if blk == nil {
			return nil, errors.New("invalid PEM public key")
		}
		pub, err := x509.ParsePKIXPublicKey(blk.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse PEM SPKI: %w", err)
		}
		return validateKeyType(pub)
	}
	b, err := decodeB64(s)
	if err != nil {
		return nil, fmt.Errorf("decode public key: %w", err)
	}
	if len(b) == 65 && b[0] == 0x04 {
		return &ecdsa.PublicKey{
			Curve: elliptic.P256(),
			X:     new(big.Int).SetBytes(b[1:33]),
			Y:     new(big.Int).SetBytes(b[33:65]),
		}, nil
	}
	pub, err := x509.ParsePKIXPublicKey(b)
	if err != nil {
		return nil, fmt.Errorf("parse SPKI public key: %w", err)
	}
	return validateKeyType(pub)
}

func validateKeyType(pub crypto.PublicKey) (crypto.PublicKey, error) {
	switch pub.(type) {
	case *ecdsa.PublicKey, *rsa.PublicKey:
		return pub, nil
	default:
		return nil, fmt.Errorf("unsupported WebAuthn key type %T (expected ECDSA or RSA)", pub)
	}
}

// VerifyAssertion cryptographically verifies a WebAuthn assertion for drive step-up unlock.
func VerifyAssertion(cred Credential, a Assertion, expectedChallenge, expectedRPID string, allowedOrigins []string) (uint32, error) {
	if strings.TrimSpace(expectedChallenge) == "" {
		return 0, errors.New("missing expected challenge")
	}
	if strings.TrimSpace(expectedRPID) == "" {
		return 0, errors.New("WebAuthn RP ID is not configured")
	}
	if cred.CredentialID != "" && a.CredentialID != "" && cred.CredentialID != a.CredentialID {
		return 0, errors.New("credential_id mismatch")
	}
	pub, err := ParsePublicKey(cred.PublicKey)
	if err != nil {
		return 0, fmt.Errorf("registered public key: %w", err)
	}

	clientDataBytes, err := decodeB64(a.ClientDataJSON)
	if err != nil {
		return 0, fmt.Errorf("decode clientDataJSON: %w", err)
	}
	var cd collectedClientData
	if err := json.Unmarshal(clientDataBytes, &cd); err != nil {
		return 0, fmt.Errorf("parse clientDataJSON: %w", err)
	}
	if cd.Type != "webauthn.get" {
		return 0, fmt.Errorf("unexpected clientData type %q", cd.Type)
	}
	if subtle.ConstantTimeCompare([]byte(cd.Challenge), []byte(expectedChallenge)) != 1 {
		return 0, errors.New("challenge mismatch")
	}
	if !originAllowed(cd.Origin, expectedRPID, allowedOrigins) {
		return 0, fmt.Errorf("origin %q not allowed for rp_id %q", cd.Origin, expectedRPID)
	}

	authData, err := decodeB64(a.AuthenticatorData)
	if err != nil || len(authData) < 37 {
		return 0, errors.New("invalid authenticatorData (must be >= 37 bytes)")
	}
	wantRPHash := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(expectedRPID))))
	if subtle.ConstantTimeCompare(authData[:32], wantRPHash[:]) != 1 {
		return 0, errors.New("rpIdHash mismatch")
	}
	flags := authData[32]
	if flags&0x01 == 0 {
		return 0, errors.New("user presence (UP) flag not set")
	}
	if flags&0x04 == 0 {
		return 0, errors.New("user verification (UV) flag not set")
	}
	signCount := binary.BigEndian.Uint32(authData[33:37])
	// N8: if stored signCount > 0, any non-advancing value (including 0) indicates a likely clone.
	if cred.SignCount > 0 && signCount <= cred.SignCount {
		return 0, fmt.Errorf("signCount did not advance (%d <= %d)", signCount, cred.SignCount)
	}

	sig, err := decodeB64(a.Signature)
	if err != nil || len(sig) == 0 {
		return 0, errors.New("invalid signature encoding")
	}
	clientDataHash := sha256.Sum256(clientDataBytes)
	signed := make([]byte, 0, len(authData)+len(clientDataHash))
	signed = append(signed, authData...)
	signed = append(signed, clientDataHash[:]...)
	digest := sha256.Sum256(signed)

	switch k := pub.(type) {
	case *ecdsa.PublicKey:
		if ecdsa.VerifyASN1(k, digest[:], sig) {
			return signCount, nil
		}
		if len(sig) == 64 {
			r := new(big.Int).SetBytes(sig[:32])
			s := new(big.Int).SetBytes(sig[32:])
			if ecdsa.Verify(k, digest[:], r, s) {
				return signCount, nil
			}
		}
		return 0, errors.New("ECDSA signature verification failed")
	case *rsa.PublicKey:
		if err := rsa.VerifyPKCS1v15(k, crypto.SHA256, digest[:], sig); err != nil {
			return 0, errors.New("RSA signature verification failed")
		}
		return signCount, nil
	default:
		return 0, errors.New("unsupported key type")
	}
}

func originAllowed(orig, rpID string, allowedOrigins []string) bool {
	o := strings.TrimRight(strings.TrimSpace(orig), "/")
	if o == "" {
		return false
	}
	if len(allowedOrigins) > 0 {
		for _, a := range allowedOrigins {
			if strings.EqualFold(strings.TrimRight(strings.TrimSpace(a), "/"), o) {
				return true
			}
		}
		return false
	}
	u, err := url.Parse(o)
	if err != nil || u.Hostname() == "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	rp := strings.ToLower(strings.TrimSpace(rpID))
	return host == rp || strings.HasSuffix(host, "."+rp)
}

func decodeB64(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	s = strings.TrimRight(s, "=")
	s = strings.ReplaceAll(s, "+", "-")
	s = strings.ReplaceAll(s, "/", "_")
	return base64.RawURLEncoding.DecodeString(s)
}
