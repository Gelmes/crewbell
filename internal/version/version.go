package version

import (
	"runtime/debug"
	"strings"
)

const (
	// ProtocolVersion is negotiated via X-Crewbell-Protocol (N-1 compatibility window).
	ProtocolVersion = 1
	// DefaultPort avoids conflicting with legacy peerlink (7899) and Tailscale (:7900).
	DefaultPort = 7901
	// DefaultDataDirName is the user-home data directory name (~/.crewbell).
	DefaultDataDirName = ".crewbell"
)

var (
	// Version is the semantic release version (overridable via -ldflags).
	Version = "0.1.0-dev"
	// BuildStamp is an optional explicit build identifier (overridable via -ldflags).
	BuildStamp = ""
	buildID    = computeBuildID()
)

// BuildID returns a build-specific identifier (e.g. "0.1.0-dev+2e5b3ce") derived from
// BuildStamp or Go's embedded VCS build info so `crewbell open` detects newer binaries.
func BuildID() string { return buildID }

func computeBuildID() string {
	if s := strings.TrimSpace(BuildStamp); s != "" {
		return Version + "+" + s
	}
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return Version
	}
	var rev, modified string
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			modified = s.Value
		}
	}
	if rev == "" {
		return Version
	}
	if len(rev) > 8 {
		rev = rev[:8]
	}
	if modified == "true" {
		return Version + "+" + rev + "-dirty"
	}
	return Version + "+" + rev
}
