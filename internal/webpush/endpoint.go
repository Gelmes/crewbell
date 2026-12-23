package webpush

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
)

var allowedPushHostExact = map[string]bool{
	"fcm.googleapis.com": true,
	"web.push.apple.com": true,
}

var allowedPushHostSuffixes = []string{
	".push.services.mozilla.com",
	".notify.windows.com",
	".push.apple.com",
}

// ValidateEndpoint enforces HTTPS-only delivery to known browser Web Push services,
// blocking SSRF against localhost, IP literals, private networks, and arbitrary hosts.
func ValidateEndpoint(endpoint string) error {
	raw := strings.TrimSpace(endpoint)
	if raw == "" {
		return errors.New("push subscription endpoint is required")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid push endpoint URL: %w", err)
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return errors.New("push endpoint must use https")
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" {
		return errors.New("push endpoint missing host")
	}
	if net.ParseIP(host) != nil {
		return errors.New("push endpoint IP literals are not allowed")
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return errors.New("push endpoint local hosts are not allowed")
	}
	if allowedPushHostExact[host] {
		return nil
	}
	for _, suf := range allowedPushHostSuffixes {
		if strings.HasSuffix(host, suf) && len(host) > len(suf) {
			return nil
		}
	}
	return fmt.Errorf("push endpoint host %q is not an allowed Web Push service", host)
}
