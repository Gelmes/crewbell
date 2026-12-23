package webauthn

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"testing"
)

func makeTestAssertion(t *testing.T, priv *ecdsa.PrivateKey, rpID, origin, challenge string, signCount uint32) Assertion {
	t.Helper()
	cdBytes, _ := json.Marshal(map[string]string{
		"type":      "webauthn.get",
		"challenge": challenge,
		"origin":    origin,
	})
	rpHash := sha256.Sum256([]byte(rpID))
	authData := make([]byte, 37)
	copy(authData[:32], rpHash[:])
	authData[32] = 0x05 // UP | UV
	binary.BigEndian.PutUint32(authData[33:37], signCount)

	cdHash := sha256.Sum256(cdBytes)
	signed := append(append([]byte(nil), authData...), cdHash[:]...)
	digest := sha256.Sum256(signed)
	sig, err := ecdsa.SignASN1(rand.Reader, priv, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return Assertion{
		CredentialID:      "cred-1",
		ClientDataJSON:    base64.RawURLEncoding.EncodeToString(cdBytes),
		AuthenticatorData: base64.RawURLEncoding.EncodeToString(authData),
		Signature:         base64.RawURLEncoding.EncodeToString(sig),
	}
}

func TestVerifyAssertionES256SuccessAndRejectsBadInputs(t *testing.T) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	spki, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	cred := Credential{
		CredentialID: "cred-1",
		PublicKey:    base64.RawURLEncoding.EncodeToString(spki),
		RPID:         "hub.tail0000.ts.net",
		SignCount:    1,
	}

	challenge := "test-challenge-123"
	origin := "https://hub.tail0000.ts.net:7902"
	a := makeTestAssertion(t, priv, cred.RPID, origin, challenge, 2)

	sc, err := VerifyAssertion(cred, a, challenge, cred.RPID, []string{origin})
	if err != nil || sc != 2 {
		t.Fatalf("expected valid assertion with signCount=2, got sc=%d err=%v", sc, err)
	}

	// Wrong challenge rejected
	if _, err := VerifyAssertion(cred, a, "wrong-challenge", cred.RPID, []string{origin}); err == nil {
		t.Fatalf("expected error on challenge mismatch")
	}

	// Wrong origin rejected
	if _, err := VerifyAssertion(cred, a, challenge, cred.RPID, []string{"https://other.example"}); err == nil {
		t.Fatalf("expected error on origin mismatch")
	}

	// Non-advancing signCount rejected
	stale := makeTestAssertion(t, priv, cred.RPID, origin, challenge, 1)
	if _, err := VerifyAssertion(cred, stale, challenge, cred.RPID, []string{origin}); err == nil {
		t.Fatalf("expected error on non-advancing signCount")
	}
}
