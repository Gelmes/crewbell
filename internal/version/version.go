package version

const (
	// Version is the single source of truth for Crewbell's release version.
	Version = "0.1.0-dev"
	// ProtocolVersion is negotiated via X-Crewbell-Protocol (N-1 compatibility window).
	ProtocolVersion = 1
	// DefaultPort avoids conflicting with legacy peerlink (7899) and Tailscale (:7900).
	DefaultPort = 7901
	// DefaultDataDirName is the user-home data directory name (~/.crewbell).
	DefaultDataDirName = ".crewbell"
)
