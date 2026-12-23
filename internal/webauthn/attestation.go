package webauthn

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
)

// RegistrationResponse matches the WebAuthn navigator.credentials.create() response fields.
type RegistrationResponse struct {
	ClientDataJSON    string `json:"clientDataJSON"`
	AttestationObject string `json:"attestationObject,omitempty"`
	AuthData          string `json:"authData,omitempty"`
}

// ExtractClientDataChallenge decodes clientDataJSON and returns its challenge field
// so the server can look up the exact single-use challenge entry (N2).
func ExtractClientDataChallenge(clientDataB64 string) (string, error) {
	b, err := decodeB64(clientDataB64)
	if err != nil {
		return "", fmt.Errorf("decode clientDataJSON: %w", err)
	}
	var cd collectedClientData
	if err := json.Unmarshal(b, &cd); err != nil {
		return "", fmt.Errorf("parse clientDataJSON: %w", err)
	}
	if strings.TrimSpace(cd.Challenge) == "" {
		return "", errors.New("clientDataJSON missing challenge")
	}
	return cd.Challenge, nil
}

// VerifyRegistration verifies a WebAuthn navigator.credentials.create() response (B1/B2):
// checks type == webauthn.create, challenge, origin, rpIdHash, UP+UV+AT flags,
// and extracts credential_id + COSE public key from attestedCredentialData.
func VerifyRegistration(resp RegistrationResponse, expectedChallenge, expectedRPID string, allowedOrigins []string) (Credential, error) {
	if strings.TrimSpace(expectedChallenge) == "" {
		return Credential{}, errors.New("missing expected challenge")
	}
	if strings.TrimSpace(expectedRPID) == "" {
		return Credential{}, errors.New("WebAuthn RP ID is not configured")
	}

	cdBytes, err := decodeB64(resp.ClientDataJSON)
	if err != nil {
		return Credential{}, fmt.Errorf("decode clientDataJSON: %w", err)
	}
	var cd collectedClientData
	if err := json.Unmarshal(cdBytes, &cd); err != nil {
		return Credential{}, fmt.Errorf("parse clientDataJSON: %w", err)
	}
	if cd.Type != "webauthn.create" {
		return Credential{}, fmt.Errorf("unexpected clientData type %q (want webauthn.create)", cd.Type)
	}
	if subtle.ConstantTimeCompare([]byte(cd.Challenge), []byte(expectedChallenge)) != 1 {
		return Credential{}, errors.New("registration challenge mismatch")
	}
	if !originAllowed(cd.Origin, expectedRPID, allowedOrigins) {
		return Credential{}, fmt.Errorf("origin %q not allowed for rp_id %q", cd.Origin, expectedRPID)
	}

	var authData []byte
	if strings.TrimSpace(resp.AttestationObject) != "" {
		attBytes, err := decodeB64(resp.AttestationObject)
		if err != nil {
			return Credential{}, fmt.Errorf("decode attestationObject: %w", err)
		}
		v, _, err := cborDecode(attBytes)
		if err != nil {
			return Credential{}, fmt.Errorf("parse attestationObject CBOR: %w", err)
		}
		m, ok := v.(map[any]any)
		if !ok {
			return Credential{}, errors.New("attestationObject must be a CBOR map")
		}
		ad, ok := m["authData"].([]byte)
		if !ok {
			return Credential{}, errors.New("attestationObject missing authData bytes")
		}
		authData = ad
	} else if strings.TrimSpace(resp.AuthData) != "" {
		authData, err = decodeB64(resp.AuthData)
		if err != nil {
			return Credential{}, fmt.Errorf("decode authData: %w", err)
		}
	} else {
		return Credential{}, errors.New("attestationObject or authData is required")
	}

	if len(authData) < 55 {
		return Credential{}, errors.New("authData too short for attested credential data")
	}
	wantRPHash := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(expectedRPID))))
	if subtle.ConstantTimeCompare(authData[:32], wantRPHash[:]) != 1 {
		return Credential{}, errors.New("registration rpIdHash mismatch")
	}
	flags := authData[32]
	if flags&0x01 == 0 {
		return Credential{}, errors.New("registration user presence (UP) flag not set")
	}
	if flags&0x04 == 0 {
		return Credential{}, errors.New("registration user verification (UV) flag not set")
	}
	if flags&0x40 == 0 {
		return Credential{}, errors.New("registration attested credential data (AT) flag not set")
	}
	signCount := binary.BigEndian.Uint32(authData[33:37])
	credIDLen := int(binary.BigEndian.Uint16(authData[53:55]))
	if credIDLen == 0 || 55+credIDLen >= len(authData) {
		return Credential{}, errors.New("invalid credentialId length in authData")
	}
	credID := authData[55 : 55+credIDLen]
	coseBytes := authData[55+credIDLen:]

	spki, err := parseCOSEKeyToSPKI(coseBytes)
	if err != nil {
		return Credential{}, fmt.Errorf("parse COSE public key: %w", err)
	}
	return Credential{
		CredentialID: base64.RawURLEncoding.EncodeToString(credID),
		PublicKey:    base64.RawURLEncoding.EncodeToString(spki),
		RPID:         expectedRPID,
		SignCount:    signCount,
		Approved:     false,
	}, nil
}

func parseCOSEKeyToSPKI(data []byte) ([]byte, error) {
	v, _, err := cborDecode(data)
	if err != nil {
		return nil, err
	}
	m, ok := v.(map[any]any)
	if !ok {
		return nil, errors.New("COSE key must be a CBOR map")
	}
	kty, _ := toInt64(m[int64(1)])
	switch kty {
	case 2: // EC2 (P-256 / ES256)
		crv, _ := toInt64(m[int64(-1)])
		if crv != 1 {
			return nil, fmt.Errorf("unsupported EC2 curve %d (want P-256=1)", crv)
		}
		xb, okX := m[int64(-2)].([]byte)
		yb, okY := m[int64(-3)].([]byte)
		if !okX || !okY || len(xb) != 32 || len(yb) != 32 {
			return nil, errors.New("invalid EC2 P-256 x/y coordinates")
		}
		pub := &ecdsa.PublicKey{
			Curve: elliptic.P256(),
			X:     new(big.Int).SetBytes(xb),
			Y:     new(big.Int).SetBytes(yb),
		}
		return x509.MarshalPKIXPublicKey(pub)
	case 3: // RSA (RS256)
		nb, okN := m[int64(-1)].([]byte)
		eb, okE := m[int64(-2)].([]byte)
		if !okN || !okE || len(nb) < 128 || len(eb) == 0 || len(eb) > 8 {
			return nil, errors.New("invalid RSA COSE key parameters")
		}
		eVal := int(new(big.Int).SetBytes(eb).Int64())
		if eVal <= 1 {
			return nil, errors.New("invalid RSA exponent")
		}
		pub := &rsa.PublicKey{N: new(big.Int).SetBytes(nb), E: eVal}
		return x509.MarshalPKIXPublicKey(pub)
	default:
		return nil, fmt.Errorf("unsupported COSE key type %d", kty)
	}
}

func toInt64(v any) (int64, bool) {
	n, ok := v.(int64)
	return n, ok
}

const (
	maxCBORDepth = 16
	maxCBORBytes = 64 * 1024
)

// Minimal RFC 8949 CBOR decoder covering WebAuthn attestationObject & COSE_Key structures.
func cborDecode(data []byte) (any, int, error) {
	if len(data) > maxCBORBytes {
		return nil, 0, errors.New("CBOR input exceeds size limit")
	}
	return cborDecodeDepth(data, 0)
}

func cborDecodeDepth(data []byte, depth int) (any, int, error) {
	if depth > maxCBORDepth {
		return nil, 0, errors.New("CBOR nesting depth exceeded")
	}
	if len(data) == 0 {
		return nil, 0, errors.New("unexpected end of CBOR data")
	}
	ib := data[0]
	major := ib >> 5
	ai := ib & 0x1f
	pos := 1

	readUint := func() (uint64, error) {
		switch {
		case ai < 24:
			return uint64(ai), nil
		case ai == 24:
			if pos+1 > len(data) {
				return 0, errors.New("truncated CBOR uint8")
			}
			v := uint64(data[pos])
			pos++
			return v, nil
		case ai == 25:
			if pos+2 > len(data) {
				return 0, errors.New("truncated CBOR uint16")
			}
			v := uint64(binary.BigEndian.Uint16(data[pos : pos+2]))
			pos += 2
			return v, nil
		case ai == 26:
			if pos+4 > len(data) {
				return 0, errors.New("truncated CBOR uint32")
			}
			v := uint64(binary.BigEndian.Uint32(data[pos : pos+4]))
			pos += 4
			return v, nil
		case ai == 27:
			if pos+8 > len(data) {
				return 0, errors.New("truncated CBOR uint64")
			}
			v := binary.BigEndian.Uint64(data[pos : pos+8])
			pos += 8
			return v, nil
		default:
			return 0, fmt.Errorf("unsupported CBOR additional info %d", ai)
		}
	}

	switch major {
	case 0: // unsigned int
		v, err := readUint()
		return int64(v), pos, err
	case 1: // negative int: -1 - n
		v, err := readUint()
		return -1 - int64(v), pos, err
	case 2: // byte string
		n, err := readUint()
		if err != nil || n > uint64(len(data)-pos) {
			return nil, 0, errors.New("truncated CBOR bytes")
		}
		out := append([]byte(nil), data[pos:pos+int(n)]...)
		return out, pos + int(n), nil
	case 3: // text string
		n, err := readUint()
		if err != nil || n > uint64(len(data)-pos) {
			return nil, 0, errors.New("truncated CBOR text")
		}
		out := string(data[pos : pos+int(n)])
		return out, pos + int(n), nil
	case 4: // array
		n, err := readUint()
		if err != nil {
			return nil, 0, err
		}
		if n > uint64(len(data)-pos) {
			return nil, 0, errors.New("CBOR array length exceeds input")
		}
		arr := make([]any, 0, int(n))
		for i := uint64(0); i < n; i++ {
			elem, used, err := cborDecodeDepth(data[pos:], depth+1)
			if err != nil {
				return nil, 0, err
			}
			arr = append(arr, elem)
			pos += used
		}
		return arr, pos, nil
	case 5: // map
		n, err := readUint()
		if err != nil {
			return nil, 0, err
		}
		if n > uint64(len(data)-pos)/2 {
			return nil, 0, errors.New("CBOR map length exceeds input")
		}
		m := make(map[any]any, int(n))
		for i := uint64(0); i < n; i++ {
			k, usedK, err := cborDecodeDepth(data[pos:], depth+1)
			if err != nil {
				return nil, 0, err
			}
			switch k.(type) {
			case int64, string:
			default:
				return nil, 0, errors.New("unsupported CBOR map key type")
			}
			pos += usedK
			val, usedV, err := cborDecodeDepth(data[pos:], depth+1)
			if err != nil {
				return nil, 0, err
			}
			pos += usedV
			m[k] = val
		}
		return m, pos, nil
	case 7: // simple values (false, true, null)
		switch ai {
		case 20:
			return false, pos, nil
		case 21:
			return true, pos, nil
		case 22, 23:
			return nil, pos, nil
		default:
			return nil, pos, fmt.Errorf("unsupported CBOR simple value %d", ai)
		}
	default:
		return nil, 0, fmt.Errorf("unsupported CBOR major type %d", major)
	}
}
