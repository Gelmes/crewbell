package webpush

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// SendOptions tunes Web Push HTTP headers (TTL, Urgency, Topic).
type SendOptions struct {
	TTL     int    // seconds; defaults to 86400
	Urgency string // very-low | low | normal | high; defaults to high
	Topic   string // optional notification replacement tag (<= 32 URL-safe chars)
}

// SendResult reports the outcome of a single push delivery attempt.
type SendResult struct {
	StatusCode int
	Gone       bool // true when push service returned 404 or 410 (subscription dead -> prune)
}

// Sender encrypts and delivers Web Push payloads using VAPID authentication.
type Sender struct {
	Client            *http.Client
	SkipEndpointCheck bool // test-only hook for local httptest.Server endpoints
}

func NewSender() *Sender {
	return &Sender{
		Client: &http.Client{
			Timeout: 10 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return errors.New("push service redirects are not allowed")
			},
		},
	}
}

// Send encrypts payload (JSON-marshaled if not []byte) and posts it to sub.Endpoint.
func (s *Sender) Send(ctx context.Context, key VAPIDKey, sub Subscription, payload any, opts SendOptions) (SendResult, error) {
	if strings.TrimSpace(sub.Endpoint) == "" {
		return SendResult{}, errors.New("subscription endpoint is empty")
	}
	if !s.SkipEndpointCheck {
		if err := ValidateEndpoint(sub.Endpoint); err != nil {
			return SendResult{}, err
		}
	}
	var raw []byte
	switch v := payload.(type) {
	case []byte:
		raw = v
	default:
		var err error
		raw, err = json.Marshal(v)
		if err != nil {
			return SendResult{}, err
		}
	}

	body, err := EncryptPayload(sub, raw)
	if err != nil {
		return SendResult{}, err
	}
	authz, err := key.SignAuthorization(sub.Endpoint, time.Now())
	if err != nil {
		return SendResult{}, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sub.Endpoint, bytes.NewReader(body))
	if err != nil {
		return SendResult{}, err
	}
	ttl := opts.TTL
	if ttl <= 0 {
		ttl = 86400
	}
	urgency := strings.TrimSpace(opts.Urgency)
	if urgency == "" {
		urgency = "high"
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Content-Encoding", "aes128gcm")
	req.Header.Set("TTL", fmt.Sprint(ttl))
	req.Header.Set("Urgency", urgency)
	req.Header.Set("Authorization", authz)
	if topic := sanitizeTopic(opts.Topic); topic != "" {
		req.Header.Set("Topic", topic)
	}

	client := s.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return SendResult{}, err
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))

	res := SendResult{
		StatusCode: resp.StatusCode,
		Gone:       resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone,
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return res, nil
	}
	return res, fmt.Errorf("push service HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
}

func sanitizeTopic(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
			if b.Len() >= 32 {
				break
			}
		}
	}
	return b.String()
}
