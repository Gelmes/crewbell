package webpush

import (
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"strings"
	"time"
)

const DefaultSubject = "mailto:crewbell@localhost"

// VAPIDKey holds a P-256 VAPID keypair encoded in standard unpadded base64url
// (65-byte uncompressed public key, 32-byte raw private scalar).
type VAPIDKey struct {
	PublicKey  string `json:"publicKey"`
	PrivateKey string `json:"privateKey"`
	Subject    string `json:"subject"`
}

// GenerateVAPIDKey generates a fresh P-256 VAPID keypair.
func GenerateVAPIDKey(subject string) (VAPIDKey, error) {
	priv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return VAPIDKey{}, err
	}
	sub := strings.TrimSpace(subject)
	if sub == "" {
		sub = DefaultSubject
	}
	return VAPIDKey{
		PublicKey:  base64.RawURLEncoding.EncodeToString(priv.PublicKey().Bytes()),
		PrivateKey: base64.RawURLEncoding.EncodeToString(priv.Bytes()),
		Subject:    sub,
	}, nil
}

// Validate checks that k contains a valid P-256 VAPID keypair and matching public/private keys.
func (k VAPIDKey) Validate() error {
	_, _, err := k.parseKeys()
	return err
}

func (k VAPIDKey) parseKeys() (*ecdsa.PrivateKey, []byte, error) {
	privRaw, err := decodeB64URL(k.PrivateKey)
	if err != nil || len(privRaw) != 32 {
		return nil, nil, errors.New("invalid VAPID privateKey (expected 32-byte base64url P-256 scalar)")
	}
	ecdhPriv, err := ecdh.P256().NewPrivateKey(privRaw)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid VAPID privateKey: %w", err)
	}
	derivedPub := ecdhPriv.PublicKey().Bytes()

	pubRaw, err := decodeB64URL(k.PublicKey)
	if err != nil || len(pubRaw) != 65 || pubRaw[0] != 0x04 {
		return nil, nil, errors.New("invalid VAPID publicKey (expected 65-byte uncompressed base64url P-256 point)")
	}
	if string(pubRaw) != string(derivedPub) {
		return nil, nil, errors.New("VAPID publicKey does not match privateKey")
	}

	x := new(big.Int).SetBytes(pubRaw[1:33])
	y := new(big.Int).SetBytes(pubRaw[33:65])
	d := new(big.Int).SetBytes(privRaw)
	ecdsaPriv := &ecdsa.PrivateKey{
		PublicKey: ecdsa.PublicKey{Curve: elliptic.P256(), X: x, Y: y},
		D:         d,
	}
	return ecdsaPriv, pubRaw, nil
}

// SignAuthorization builds an RFC 8292 `vapid t=<jwt>, k=<pub>` Authorization header for endpoint.
func (k VAPIDKey) SignAuthorization(endpoint string, now time.Time) (string, error) {
	ecdsaPriv, pubRaw, err := k.parseKeys()
	if err != nil {
		return "", err
	}
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", errors.New("invalid push endpoint URL")
	}
	aud := u.Scheme + "://" + u.Host
	sub := strings.TrimSpace(k.Subject)
	if sub == "" {
		sub = DefaultSubject
	}

	hdrJSON, _ := json.Marshal(map[string]string{"typ": "JWT", "alg": "ES256"})
	claimsJSON, _ := json.Marshal(map[string]any{
		"aud": aud,
		"exp": now.Add(12 * time.Hour).Unix(),
		"sub": sub,
	})
	signingInput := base64.RawURLEncoding.EncodeToString(hdrJSON) + "." + base64.RawURLEncoding.EncodeToString(claimsJSON)
	hash := sha256.Sum256([]byte(signingInput))
	r, s, err := ecdsa.Sign(rand.Reader, ecdsaPriv, hash[:])
	if err != nil {
		return "", err
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])

	jwt := signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
	pubB64 := base64.RawURLEncoding.EncodeToString(pubRaw)
	return fmt.Sprintf("vapid t=%s, k=%s", jwt, pubB64), nil
}

func decodeB64URL(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	s = strings.TrimRight(s, "=")
	s = strings.ReplaceAll(s, "+", "-")
	s = strings.ReplaceAll(s, "/", "_")
	return base64.RawURLEncoding.DecodeString(s)
}
