package api

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
)

// validatePairCapabilities checks requested pairing capabilities and blocks
// terminal drive (and full_owner) while WebAuthn verification is still a stub.
func validatePairCapabilities(requested []string) ([]string, error) {
	if len(requested) == 0 {
		return append([]string(nil), defaultClientCapabilities...), nil
	}
	out := make([]string, 0, len(requested))
	seen := make(map[string]bool, len(requested))
	for _, raw := range requested {
		c := strings.TrimSpace(raw)
		if c == "" {
			continue
		}
		lc := strings.ToLower(c)
		if lc == "drive" || lc == "full_owner" {
			return nil, fmt.Errorf("capability %q cannot be granted while WebAuthn is not implemented", c)
		}
		if lc == "questions:answer" {
			return nil, fmt.Errorf("capability %q is off by default and can only be enabled by the owner on the PC", c)
		}
		if !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	if len(out) == 0 {
		return append([]string(nil), defaultClientCapabilities...), nil
	}
	return out, nil
}

func hostPortOf(reqHost string) string {
	if _, port, err := net.SplitHostPort(reqHost); err == nil && port != "" {
		return port
	}
	return ""
}

func normalizePairBase(raw, defaultPort string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	explicitHTTPS := strings.HasPrefix(s, "https://")
	if !strings.HasPrefix(s, "http://") && !explicitHTTPS {
		s = "http://" + s
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return ""
	}
	if !explicitHTTPS && defaultPort != "" && u.Port() == "" {
		u.Host = net.JoinHostPort(u.Hostname(), defaultPort)
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawQuery = ""
	u.Fragment = ""
	return strings.TrimRight(u.String(), "/")
}

// resolvePairURL builds the pair_url. By default it uses r.Host (loopback, e.g. 127.0.0.1:7901)
// because the hub binds only 127.0.0.1. An explicit overrideHost or CREWBELL_PUBLIC_URL/pair_base_url
// takes precedence (for example behind `tailscale serve --https=7902 http://127.0.0.1:7901`).
func resolvePairURL(reqHost, overrideHost, configuredBase, code string) (pairURL string, isLoopback bool, candidates []string) {
	port := hostPortOf(reqHost)
	cfg := normalizePairBase(configuredBase, port)
	if cfg != "" {
		candidates = []string{cfg}
	}

	var base string
	if override := normalizePairBase(overrideHost, port); override != "" {
		base = override
	} else if cfg != "" {
		base = cfg
	} else if reqHost != "" {
		base = "http://" + reqHost
	} else {
		base = "http://127.0.0.1:7901"
	}

	if u, err := url.Parse(base); err == nil {
		isLoopback = isLocalHost(u.Host)
	}
	return fmt.Sprintf("%s/pair?code=%s", strings.TrimRight(base, "/"), code), isLoopback, candidates
}

func (s *Server) configuredPairBaseURL() string {
	if env := strings.TrimSpace(os.Getenv("CREWBELL_PUBLIC_URL")); env != "" {
		return env
	}
	if s.store != nil {
		return strings.TrimSpace(s.store.GetConfig("pair_base_url", ""))
	}
	return ""
}
