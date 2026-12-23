package autostart

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

const Label = "dev.crewbell.hub"

// Options controls where the OS login service entry is written (injectable for tests).
type Options struct {
	GOOS    string // defaults to runtime.GOOS
	HomeDir string // defaults to os.UserHomeDir()
	ExePath string // path to crewbell binary
	DataDir string // --home value passed to crewbell serve
	Port    int    // --port value passed to crewbell serve
}

// Spec describes the generated login-service file path and contents for an OS.
type Spec struct {
	Path    string
	Content string
}

// RenderSpec returns the OS-appropriate login service file path and content without touching disk.
func RenderSpec(o Options) (Spec, error) {
	goos := o.GOOS
	if goos == "" {
		goos = runtime.GOOS
	}
	home := o.HomeDir
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return Spec{}, err
		}
	}
	switch goos {
	case "darwin":
		p := filepath.Join(home, "Library", "LaunchAgents", Label+".plist")
		args := []string{o.ExePath, "serve", "--port", fmt.Sprint(o.Port), "--home", o.DataDir}
		var sb strings.Builder
		sb.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n")
		sb.WriteString("<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n")
		sb.WriteString("<plist version=\"1.0\"><dict>\n")
		fmt.Fprintf(&sb, "  <key>Label</key><string>%s</string>\n", Label)
		sb.WriteString("  <key>ProgramArguments</key><array>\n")
		for _, a := range args {
			fmt.Fprintf(&sb, "    <string>%s</string>\n", xmlEscape(a))
		}
		sb.WriteString("  </array>\n  <key>RunAtLoad</key><true/>\n  <key>KeepAlive</key><true/>\n")
		fmt.Fprintf(&sb, "  <key>StandardErrorPath</key><string>%s</string>\n", xmlEscape(filepath.Join(o.DataDir, "hub-stderr.log")))
		sb.WriteString("</dict></plist>\n")
		return Spec{Path: p, Content: sb.String()}, nil

	case "windows":
		// Per-user Windows Startup folder VBScript launches `crewbell supervise` completely hidden
		// (no console flash) so crashes automatically restart and stderr is captured to hub-stderr.log.
		p := filepath.Join(home, "AppData", "Roaming", "Microsoft", "Windows", "Start Menu", "Programs", "Startup", "Crewbell.vbs")
		cmd := fmt.Sprintf(`"%s" supervise --port %d --home "%s"`, o.ExePath, o.Port, o.DataDir)
		escaped := strings.ReplaceAll(cmd, `"`, `""`)
		content := fmt.Sprintf("Set sh = CreateObject(\"WScript.Shell\")\r\nsh.Run \"%s\", 0, False\r\n", escaped)
		return Spec{Path: p, Content: content}, nil

	default: // linux / unix: systemd user unit
		p := filepath.Join(home, ".config", "systemd", "user", "crewbell.service")
		content := fmt.Sprintf(`[Unit]
Description=Crewbell local agent hub
After=network.target

[Service]
ExecStart="%s" serve --port %d --home "%s"
Restart=on-failure
RestartSec=3

[Install]
WantedBy=default.target
`, o.ExePath, o.Port, o.DataDir)
		return Spec{Path: p, Content: content}, nil
	}
}

func Install(o Options) (string, error) {
	spec, err := RenderSpec(o)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(spec.Path), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(spec.Path, []byte(spec.Content), 0o644); err != nil {
		return "", err
	}
	return spec.Path, nil
}

func Uninstall(o Options) (string, error) {
	spec, err := RenderSpec(o)
	if err != nil {
		return "", err
	}
	if err := os.Remove(spec.Path); err != nil && !os.IsNotExist(err) {
		return "", err
	}
	return spec.Path, nil
}

func Installed(o Options) (bool, string, error) {
	spec, err := RenderSpec(o)
	if err != nil {
		return false, "", err
	}
	_, err = os.Stat(spec.Path)
	if err == nil {
		return true, spec.Path, nil
	}
	if os.IsNotExist(err) {
		return false, spec.Path, nil
	}
	return false, spec.Path, err
}

func xmlEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	return r.Replace(s)
}
