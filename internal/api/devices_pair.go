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

// isTailscaleIP reports whether ip falls in the Tailscale CGNAT range (100.64.0.0/10).
func isTailscaleIP(ip net.IP) bool {
	ip4 := ip.To4()
	return ip4 != nil && ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127
}

// isPrivateLANIP reports whether ip is an RFC1918 private IPv4 address.
func isPrivateLANIP(ip net.IP) bool {
	ip4 := ip.To4()
	if ip4 == nil {
		return false
	}
	return ip4[0] == 10 ||
		(ip4[0] == 172 && ip4[1] >= 16 && ip4[1] <= 31) ||
		(ip4[0] == 192 && ip4[1] == 168)
}

// detectReachableIPs returns non-loopback, non-link-local IPv4 addresses on active interfaces,
// ordered with Tailscale addresses first, then private LAN addresses, then other IPv4s.
func detectReachableIPs() []net.IP {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var all []net.IP
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			var ip net.IP
			switch v := a.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			ip4 := ip.To4()
			if ip4 == nil || ip4.IsLoopback() || ip4.IsLinkLocalUnicast() || ip4.IsLinkLocalMulticast() {
				continue
			}
			all = append(all, ip4)
		}
	}
	return orderReachableIPs(all)
}

func orderReachableIPs(ips []net.IP) []net.IP {
	var ts, lan, other []net.IP
	seen := make(map[string]bool, len(ips))
	for _, ip := range ips {
		ip4 := ip.To4()
		if ip4 == nil || ip4.IsLoopback() || ip4.IsLinkLocalUnicast() {
			continue
		}
		k := ip4.String()
		if seen[k] {
			continue
		}
		seen[k] = true
		switch {
		case isTailscaleIP(ip4):
			ts = append(ts, ip4)
		case isPrivateLANIP(ip4):
			lan = append(lan, ip4)
		default:
			other = append(other, ip4)
		}
	}
	out := make([]net.IP, 0, len(ts)+len(lan)+len(other))
	out = append(out, ts...)
	out = append(out, lan...)
	out = append(out, other...)
	return out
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
	if !strings.HasPrefix(s, "http://") && !strings.HasPrefix(s, "https://") {
		s = "http://" + s
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return ""
	}
	if defaultPort != "" && u.Port() == "" {
		u.Host = net.JoinHostPort(u.Hostname(), defaultPort)
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawQuery = ""
	u.Fragment = ""
	return strings.TrimRight(u.String(), "/")
}

func buildCandidateBases(ips []net.IP, port string) []string {
	ordered := orderReachableIPs(ips)
	out := make([]string, 0, len(ordered))
	for _, ip := range ordered {
		host := ip.String()
		if port != "" {
			host = net.JoinHostPort(host, port)
		}
		out = append(out, "http://"+host)
	}
	return out
}

// resolvePairURL builds the pair_url. By default it uses r.Host (loopback, e.g. 127.0.0.1:7901)
// because phone-companion makes hub calls locally while the hub stays on loopback.
// An explicit overrideHost or CREWBELL_PUBLIC_URL/pair_base_url takes precedence when proxied.
func resolvePairURL(reqHost, overrideHost, configuredBase, code string, ips []net.IP) (pairURL string, isLoopback bool, candidates []string) {
	port := hostPortOf(reqHost)
	candidates = buildCandidateBases(ips, port)

	var base string
	if override := normalizePairBase(overrideHost, port); override != "" {
		base = override
	} else if cfg := normalizePairBase(configuredBase, port); cfg != "" {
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
