package openui

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os/exec"
	"runtime"
	"time"
)

// Options configures the idempotent `crewbell open` flow.
type Options struct {
	BaseURL         string
	ExpectedVersion string
	ExpectedBuild   string
	StopOldHub      func() error
	StartHub        func() error
	MintLoginURL    func() (string, error)
	OpenBrowser     func(url string) error
	WaitTimeout     time.Duration
}

// Result reports whether the hub was already running or had to be started/replaced.
type Result struct {
	StartedHub bool
	Replaced   bool
	URL        string
}

// Open checks if the hub is already healthy. If running on the current version, it opens
// the web session directly. If running an older version, it stops and replaces it cleanly.
// If stopped, it starts the hub once, waits for /v1/health, mints a one-time login link (if configured),
// and opens the browser.
func Open(ctx context.Context, o Options) (Result, error) {
	if o.WaitTimeout <= 0 {
		o.WaitTimeout = 5 * time.Second
	}
	if o.OpenBrowser == nil {
		o.OpenBrowser = DefaultOpenBrowser
	}
	targetURL := func() string {
		if o.MintLoginURL != nil {
			if u, err := o.MintLoginURL(); err == nil && u != "" {
				return u
			}
		}
		return o.BaseURL + "/"
	}

	ok, ver, build := healthInfo(ctx, o.BaseURL)
	versionMatches := o.ExpectedVersion == "" || ver == "" || ver == o.ExpectedVersion
	buildMatches := o.ExpectedBuild == "" || build == o.ExpectedBuild
	if ok && versionMatches && buildMatches {
		u := targetURL()
		return Result{StartedHub: false, URL: u}, o.OpenBrowser(u)
	}
	replaced := false
	if ok && o.StopOldHub != nil {
		_ = o.StopOldHub()
		replaced = true
		time.Sleep(200 * time.Millisecond)
	}
	if o.StartHub == nil {
		return Result{}, fmt.Errorf("hub is not running at %s and no starter provided", o.BaseURL)
	}
	if err := o.StartHub(); err != nil {
		return Result{}, fmt.Errorf("start hub: %w", err)
	}
	deadline := time.Now().Add(o.WaitTimeout)
	for time.Now().Before(deadline) {
		if ok, _, _ := healthInfo(ctx, o.BaseURL); ok {
			u := targetURL()
			return Result{StartedHub: true, Replaced: replaced, URL: u}, o.OpenBrowser(u)
		}
		select {
		case <-ctx.Done():
			return Result{}, ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
	return Result{}, fmt.Errorf("hub did not become healthy at %s within %s", o.BaseURL, o.WaitTimeout)
}

func healthInfo(ctx context.Context, baseURL string) (bool, string, string) {
	c := &http.Client{Timeout: 800 * time.Millisecond}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/v1/health", nil)
	if err != nil {
		return false, "", ""
	}
	resp, err := c.Do(req)
	if err != nil {
		return false, "", ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, "", ""
	}
	var body struct {
		Version string `json:"version"`
		Build   string `json:"build"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&body)
	return true, body.Version, body.Build
}

// DefaultOpenBrowser launches url in the OS default browser.
func DefaultOpenBrowser(url string) error {
	switch runtime.GOOS {
	case "windows":
		return exec.Command("cmd", "/c", "start", "", url).Start()
	case "darwin":
		return exec.Command("open", url).Start()
	default:
		return exec.Command("xdg-open", url).Start()
	}
}
