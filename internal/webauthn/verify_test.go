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

	// Non-advancing signCount rejected (including 0 when stored > 0: N8)
	stale := makeTestAssertion(t, priv, cred.RPID, origin, challenge, 1)
	if _, err := VerifyAssertion(cred, stale, challenge, cred.RPID, []string{origin}); err == nil {
		t.Fatalf("expected error on non-advancing signCount")
	}
	zeroCount := makeTestAssertion(t, priv, cred.RPID, origin, challenge, 0)
	if _, err := VerifyAssertion(cred, zeroCount, challenge, cred.RPID, []string{origin}); err == nil {
		t.Fatalf("expected error when signCount drops to 0")
	}

	// UP without UV rejected (B2)
	noUVBytes, _ := base64.RawURLEncoding.DecodeString(a.AuthenticatorData)
	noUVBytes[32] = 0x01 // UP only, no UV
	cdBytes, _ := base64.RawURLEncoding.DecodeString(a.ClientDataJSON)
	cdHash := sha256.Sum256(cdBytes)
	signed := append(append([]byte(nil), noUVBytes...), cdHash[:]...)
	digest := sha256.Sum256(signed)
	sigNoUV, _ := ecdsa.SignASN1(rand.Reader, priv, digest[:])
	noUVAssertion := Assertion{
		CredentialID:      a.CredentialID,
		ClientDataJSON:    a.ClientDataJSON,
		AuthenticatorData: base64.RawURLEncoding.EncodeToString(noUVBytes),
		Signature:         base64.RawURLEncoding.EncodeToString(sigNoUV),
	}
	if _, err := VerifyAssertion(cred, noUVAssertion, challenge, cred.RPID, []string{origin}); err == nil {
		t.Fatalf("expected error when UV flag is not set")
	}
}

func TestVerifyRegistrationCBORAttestation(t *testing.T) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	rpID := "hub.tail0000.ts.net"
	origin := "https://hub.tail0000.ts.net:7902"
	challenge := "reg-challenge-xyz"

	// Build minimal CBOR COSE_Key map for EC2 P-256: {1: 2, 3: -7, -1: 1, -2: x, -3: y}
	xb := make([]byte, 32)
	yb := make([]byte, 32)
	priv.PublicKey.X.FillBytes(xb)
	priv.PublicKey.Y.FillBytes(yb)
	coseKey := []byte{
		0xa5,       // map(5)
		0x01, 0x02, // 1: 2 (EC2)
		0x03, 0x26, // 3: -7 (ES256)
		0x20, 0x01, // -1: 1 (P-256)
		0x21, 0x58, 0x20, // -2: bytes(32)
	}
	coseKey = append(coseKey, xb...)
	coseKey = append(coseKey, 0x22, 0x58, 0x20) // -3: bytes(32)
	coseKey = append(coseKey, yb...)

	// Build authData: rpIdHash(32) || flags(0x45 = UP|UV|AT) || signCount(4) || aaguid(16) || credIDLen(2) || credID || coseKey
	rpHash := sha256.Sum256([]byte(rpID))
	credID := []byte("phone-cred-id-1")
	authData := make([]byte, 0, 55+len(credID)+len(coseKey))
	authData = append(authData, rpHash[:]...)
	authData = append(authData, 0x45) // UP | UV | AT
	authData = append(authData, 0, 0, 0, 1)
	authData = append(authData, make([]byte, 16)...)
	authData = append(authData, byte(len(credID)>>8), byte(len(credID)))
	authData = append(authData, credID...)
	authData = append(authData, coseKey...)

	// Build CBOR attestationObject: {"fmt": "none", "authData": authData}
	attObj := []byte{0xa2, 0x63, 'f', 'm', 't', 0x64, 'n', 'o', 'n', 'e', 0x68, 'a', 'u', 't', 'h', 'D', 'a', 't', 'a', 0x58, byte(len(authData))}
	attObj = append(attObj, authData...)

	cdBytes, _ := json.Marshal(map[string]string{
		"type":      "webauthn.create",
		"challenge": challenge,
		"origin":    origin,
	})
	cred, err := VerifyRegistration(RegistrationResponse{
		ClientDataJSON:    base64.RawURLEncoding.EncodeToString(cdBytes),
		AttestationObject: base64.RawURLEncoding.EncodeToString(attObj),
	}, challenge, rpID, []string{origin})
	if err != nil {
		t.Fatalf("VerifyRegistration failed: %v", err)
	}
	if cred.Approved || cred.PublicKey == "" || cred.CredentialID == "" {
		t.Fatalf("unexpected registered cred: %+v", cred)
	}

	// Verify an assertion signed by priv succeeds against the extracted COSE key!
	a := makeTestAssertion(t, priv, rpID, origin, "unlock-ch", 2)
	a.CredentialID = cred.CredentialID
	if sc, err := VerifyAssertion(cred, a, "unlock-ch", rpID, []string{origin}); err != nil || sc != 2 {
		t.Fatalf("assertion against extracted COSE key failed: sc=%d err=%v", sc, err)
	}
}
