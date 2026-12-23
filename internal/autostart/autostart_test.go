package autostart

import (
	"strings"
	"testing"
)

func TestAutostartRenderInstallUninstallAllOSes(t *testing.T) {
	for _, tc := range []struct {
		goos string
		want string
	}{
		{"windows", "supervise --port 7900"},
		{"darwin", "<key>KeepAlive</key><true/>"},
		{"linux", "Restart=on-failure"},
	} {
		tmp := t.TempDir()
		opts := Options{
			GOOS:    tc.goos,
			HomeDir: tmp,
			ExePath: "/usr/local/bin/crewbell",
			DataDir: tmp + "/.crewbell",
			Port:    7900,
		}
		spec, err := RenderSpec(opts)
		if err != nil || !strings.Contains(spec.Content, tc.want) {
			t.Fatalf("%s render failed: err=%v content=%q", tc.goos, err, spec.Content)
		}
		if _, err := Install(opts); err != nil {
			t.Fatalf("%s install: %v", tc.goos, err)
		}
		ok, _, err := Installed(opts)
		if err != nil || !ok {
			t.Fatalf("%s expected installed=true, got ok=%v err=%v", tc.goos, ok, err)
		}
		if _, err := Uninstall(opts); err != nil {
			t.Fatalf("%s uninstall: %v", tc.goos, err)
		}
		ok, _, _ = Installed(opts)
		if ok {
			t.Fatalf("%s expected installed=false after uninstall", tc.goos)
		}
	}
}
