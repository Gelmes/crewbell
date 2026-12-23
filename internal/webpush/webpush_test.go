package webpush

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestVAPIDGenerateValidateAndSignJWT(t *testing.T) {
	k, err := GenerateVAPIDKey("mailto:test@crewbell.dev")
	if err != nil {
		t.Fatal(err)
	}
	if err := k.Validate(); err != nil {
		t.Fatalf("Validate failed: %v", err)
	}

	authz, err := k.SignAuthorization("https://fcm.googleapis.com/fcm/send/abc123", time.Now())
	if err != nil {
		t.Fatalf("SignAuthorization: %v", err)
	}
	if !strings.HasPrefix(authz, "vapid t=") || !strings.Contains(authz, ", k="+k.PublicKey) {
		t.Fatalf("unexpected Authorization header: %q", authz)
	}

	// Verify JWT ES256 signature against k.PublicKey
	jwtPart := strings.TrimPrefix(strings.Split(authz, ",")[0], "vapid t=")
	parts := strings.Split(jwtPart, ".")
	if len(parts) != 3 {
		t.Fatalf("expected 3 JWT segments, got %d", len(parts))
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sig) != 64 {
		t.Fatalf("expected 64-byte raw ES256 signature, got len=%d err=%v", len(sig), err)
	}
	pubRaw, _ := base64.RawURLEncoding.DecodeString(k.PublicKey)
	pub := &ecdsa.PublicKey{
		Curve: elliptic.P256(),
		X:     new(big.Int).SetBytes(pubRaw[1:33]),
		Y:     new(big.Int).SetBytes(pubRaw[33:65]),
	}
	h := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	r := new(big.Int).SetBytes(sig[:32])
	s := new(big.Int).SetBytes(sig[32:])
	if !ecdsa.Verify(pub, h[:], r, s) {
		t.Fatalf("ES256 JWT signature verification failed")
	}
}

func TestEncryptPayloadRFC8291RoundTrip(t *testing.T) {
	uaPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	authSecret := make([]byte, 16)
	_, _ = rand.Read(authSecret)

	var sub Subscription
	sub.Endpoint = "https://push.example/sub1"
	sub.Keys.P256dh = base64.RawURLEncoding.EncodeToString(uaPriv.PublicKey().Bytes())
	sub.Keys.Auth = base64.RawURLEncoding.EncodeToString(authSecret)

	want := []byte(`{"kind":"question","id":"i1","title":"Ship?","tag":"i1"}`)
	enc, err := EncryptPayload(sub, want)
	if err != nil {
		t.Fatalf("EncryptPayload: %v", err)
	}

	// Decrypt using subscriber private key per RFC 8291 to verify interoperability
	salt := enc[:16]
	rs := binary.BigEndian.Uint32(enc[16:20])
	if rs != recordSize {
		t.Fatalf("unexpected rs=%d", rs)
	}
	idLen := int(enc[20])
	asPubBytes := enc[21 : 21+idLen]
	ciphertext := enc[21+idLen:]

	asPub, err := ecdh.P256().NewPublicKey(asPubBytes)
	if err != nil {
		t.Fatalf("parse asPub: %v", err)
	}
	ecdhSecret, err := uaPriv.ECDH(asPub)
	if err != nil {
		t.Fatalf("ECDH: %v", err)
	}
	prkKey := hkdfExtract(authSecret, ecdhSecret)
	keyInfo := append([]byte("WebPush: info\x00"), uaPriv.PublicKey().Bytes()...)
	keyInfo = append(keyInfo, asPubBytes...)
	ikm := hkdfExpand(prkKey, keyInfo, 32)
	prk := hkdfExtract(salt, ikm)
	cek := hkdfExpand(prk, []byte("Content-Encoding: aes128gcm\x00"), 16)
	nonce := hkdfExpand(prk, []byte("Content-Encoding: nonce\x00"), 12)

	blk, _ := aes.NewCipher(cek)
	gcm, _ := cipher.NewGCM(blk)
	plain, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		t.Fatalf("decrypt failed: %v", err)
	}
	if len(plain) == 0 || plain[len(plain)-1] != 0x02 {
		t.Fatalf("missing RFC 8188 final delimiter 0x02")
	}
	got := plain[:len(plain)-1]
	if string(got) != string(want) {
		t.Fatalf("decrypted mismatch: got %q want %q", got, want)
	}
}

func TestSenderSentAndGoneStatus(t *testing.T) {
	k, _ := GenerateVAPIDKey("")
	uaPriv, _ := ecdh.P256().GenerateKey(rand.Reader)
	authSecret := make([]byte, 16)
	_, _ = rand.Read(authSecret)

	var gotEnc, gotAuth, gotTopic string
	var gotBodyLen int
	statusToReturn := http.StatusCreated
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotEnc = r.Header.Get("Content-Encoding")
		gotAuth = r.Header.Get("Authorization")
		gotTopic = r.Header.Get("Topic")
		b, _ := io.ReadAll(r.Body)
		gotBodyLen = len(b)
		w.WriteHeader(statusToReturn)
	}))
	defer ts.Close()

	var sub Subscription
	sub.Endpoint = ts.URL + "/send/1"
	sub.Keys.P256dh = base64.RawURLEncoding.EncodeToString(uaPriv.PublicKey().Bytes())
	sub.Keys.Auth = base64.RawURLEncoding.EncodeToString(authSecret)

	sender := NewSender()
	sender.SkipEndpointCheck = true
	res, err := sender.Send(context.Background(), k, sub, map[string]any{"kind": "question", "tag": "i1"}, SendOptions{Topic: "i1"})
	if err != nil || res.StatusCode != 201 || res.Gone {
		t.Fatalf("expected 201 sent, got res=%+v err=%v", res, err)
	}
	if gotEnc != "aes128gcm" || !strings.HasPrefix(gotAuth, "vapid t=") || gotTopic != "i1" || gotBodyLen == 0 {
		t.Fatalf("unexpected headers/body: enc=%q auth=%q topic=%q len=%d", gotEnc, gotAuth, gotTopic, gotBodyLen)
	}

	// 410 Gone marks subscription for pruning
	statusToReturn = http.StatusGone
	res, err = sender.Send(context.Background(), k, sub, map[string]any{"kind": "close", "tag": "i1"}, SendOptions{Topic: "i1"})
	if err == nil || !res.Gone || res.StatusCode != 410 {
		t.Fatalf("expected 410 Gone, got res=%+v err=%v", res, err)
	}
}

func TestValidateEndpointBlocksSSRFAndAllowsPushServices(t *testing.T) {
	for _, good := range []string{
		"https://fcm.googleapis.com/fcm/send/abc",
		"https://updates.push.services.mozilla.com/wpush/v2/xyz",
		"https://wns2-bl2p.notify.windows.com/w/?token=abc",
		"https://web.push.apple.com/QABCD",
		"https://api.push.apple.com/3/device/abc",
	} {
		if err := ValidateEndpoint(good); err != nil {
			t.Fatalf("expected %q to be allowed, got: %v", good, err)
		}
	}
	for _, bad := range []string{
		"http://127.0.0.1:7920/push",
		"https://127.0.0.1:7899/v1/inbox",
		"https://192.168.1.10/push",
		"http://fcm.googleapis.com/fcm/send/abc",
		"https://localhost/push",
		"https://evil.example/push",
		"https://fcm.googleapis.com.evil.example/push",
	} {
		if err := ValidateEndpoint(bad); err == nil {
			t.Fatalf("expected %q to be rejected as SSRF/invalid", bad)
		}
	}
}
