package openui

import (
	"context"
	"fmt"
	"net/http"
	"os/exec"
	"runtime"
	"time"
)

// Options configures the idempotent `crewbell open` flow.
type Options struct {
	BaseURL     string
	StartHub    func() error
	OpenBrowser func(url string) error
	WaitTimeout time.Duration
}

// Result reports whether the hub was already running or had to be started.
type Result struct {
	StartedHub bool
	URL        string
}

// Open checks if the hub is already healthy. If running, it opens the existing web session
// directly in the browser without starting a second hub. If stopped, it starts the hub once,
// waits for /v1/health, and then opens the browser.
func Open(ctx context.Context, o Options) (Result, error) {
	if o.WaitTimeout <= 0 {
		o.WaitTimeout = 5 * time.Second
	}
	if o.OpenBrowser == nil {
		o.OpenBrowser = DefaultOpenBrowser
	}
	url := o.BaseURL + "/"
	if isHealthy(ctx, o.BaseURL) {
		return Result{StartedHub: false, URL: url}, o.OpenBrowser(url)
	}
	if o.StartHub == nil {
		return Result{}, fmt.Errorf("hub is not running at %s and no starter provided", o.BaseURL)
	}
	if err := o.StartHub(); err != nil {
		return Result{}, fmt.Errorf("start hub: %w", err)
	}
	deadline := time.Now().Add(o.WaitTimeout)
	for time.Now().Before(deadline) {
		if isHealthy(ctx, o.BaseURL) {
			return Result{StartedHub: true, URL: url}, o.OpenBrowser(url)
		}
		select {
		case <-ctx.Done():
			return Result{}, ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
	return Result{}, fmt.Errorf("hub did not become healthy at %s within %s", o.BaseURL, o.WaitTimeout)
}

func isHealthy(ctx context.Context, baseURL string) bool {
	c := &http.Client{Timeout: 800 * time.Millisecond}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/v1/health", nil)
	if err != nil {
		return false
	}
	resp, err := c.Do(req)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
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
