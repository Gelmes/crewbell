package webauthn

import "testing"

func TestCBORDecodeBoundsDepthAndKeyTypes(t *testing.T) {
	// Huge array count (0x9a 0xff 0xff 0xff 0xff) must fail without OOM.
	if _, _, err := cborDecode([]byte{0x9a, 0xff, 0xff, 0xff, 0xff}); err == nil {
		t.Fatalf("expected error on oversized CBOR array count")
	}
	// Huge map count (0xba 0xff 0xff 0xff 0xff) must fail without OOM.
	if _, _, err := cborDecode([]byte{0xba, 0xff, 0xff, 0xff, 0xff}); err == nil {
		t.Fatalf("expected error on oversized CBOR map count")
	}
	// uint64 overflow byte string length (0x5b 0xff*8) must fail cleanly.
	if _, _, err := cborDecode([]byte{0x5b, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}); err == nil {
		t.Fatalf("expected error on uint64 byte string overflow")
	}
	// Deeply nested arrays (> maxCBORDepth=16) must fail without stack overflow.
	deep := make([]byte, 32)
	for i := range deep {
		deep[i] = 0x81 // array(1)
	}
	if _, _, err := cborDecode(deep); err == nil {
		t.Fatalf("expected error on CBOR nesting depth > 16")
	}
	// Unhashable map key ([]byte: 0xa1 0x41 0x01 0x01) must return error, never panic.
	if _, _, err := cborDecode([]byte{0xa1, 0x41, 0x01, 0x01}); err == nil {
		t.Fatalf("expected error on []byte CBOR map key")
	}
}

func FuzzCBORDecode(f *testing.F) {
	f.Add([]byte{0xa2, 0x63, 'f', 'm', 't', 0x64, 'n', 'o', 'n', 'e', 0x68, 'a', 'u', 't', 'h', 'D', 'a', 't', 'a', 0x40})
	f.Add([]byte{0x9a, 0xff, 0xff, 0xff, 0xff})
	f.Add([]byte{0xba, 0x7f, 0xff, 0xff, 0xff})
	f.Add([]byte{0xa1, 0x41, 0x01, 0x01})
	f.Add([]byte{0x81, 0x81, 0x81, 0x81, 0x81, 0x81, 0x81, 0x81, 0x81, 0x81, 0x81, 0x81, 0x81, 0x81, 0x81, 0x81, 0x81, 0x81})
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _, _ = cborDecode(data)
		_, _ = parseCOSEKeyToSPKI(data)
	})
}
