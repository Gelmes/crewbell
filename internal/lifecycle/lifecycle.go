package lifecycle

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"time"
)

// Options configures graceful Stop and Restart of a local Crewbell hub.
type Options struct {
	BaseURL     string
	HubKey      string
	Home        string // when set, Stop/Restart also wait for hub.lock to be released
	StartHub    func() error
	WaitTimeout time.Duration
}

type StopResult struct {
	WasRunning bool
	Stopped    bool
}

type RestartResult struct {
	WasRunning bool
	Started    bool
}

func isHubLockHeld(home string) (bool, HubLockInfo) {
	if home == "" {
		return false, HubLockInfo{}
	}
	st, _ := InspectHubLock(home)
	return st.Present && st.Alive, st.Info
}

// Stop sends an authenticated POST /v1/shutdown to the running hub and waits until it stops
// responding and (when Home is set) releases hub.lock.
// If the hub is already stopped and no live process holds hub.lock, it returns WasRunning=false, nil (idempotent).
func Stop(ctx context.Context, o Options) (StopResult, error) {
	if o.WaitTimeout <= 0 {
		o.WaitTimeout = 10 * time.Second
	}
	if !isHealthy(ctx, o.BaseURL) {
		held, info := isHubLockHeld(o.Home)
		if !held {
			return StopResult{WasRunning: false, Stopped: true}, nil
		}
		// HTTP is already down (e.g. hub mid-shutdown), but hub.lock is still held by a live PID:
		// wait until the lock is released or WaitTimeout expires.
		deadline := time.Now().Add(o.WaitTimeout)
		for time.Now().Before(deadline) {
			if h, cur := isHubLockHeld(o.Home); !h {
				return StopResult{WasRunning: true, Stopped: true}, nil
			} else {
				info = cur
			}
			select {
			case <-ctx.Done():
				return StopResult{WasRunning: true}, ctx.Err()
			case <-time.After(100 * time.Millisecond):
			}
		}
		return StopResult{WasRunning: true}, fmt.Errorf("hub.lock in %s is still held by pid %d after %s", o.Home, info.PID, o.WaitTimeout)
	}
	if o.HubKey == "" {
		return StopResult{WasRunning: true}, fmt.Errorf("hub key is required to stop Crewbell")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.BaseURL+"/v1/shutdown", bytes.NewBufferString("{}"))
	if err != nil {
		return StopResult{WasRunning: true}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Crewbell-Key", o.HubKey)

	c := &http.Client{Timeout: 3 * time.Second}
	resp, err := c.Do(req)
	if err != nil {
		// Connection reset during shutdown can mean the hub closed HTTP right away;
		// fall through to the wait loop below so we still wait for hub.lock release.
		if isHealthy(ctx, o.BaseURL) {
			return StopResult{WasRunning: true}, fmt.Errorf("shutdown request failed: %w", err)
		}
	} else {
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return StopResult{WasRunning: true}, fmt.Errorf("shutdown refused (HTTP %d): check hub.key", resp.StatusCode)
		}
		if resp.StatusCode >= 300 {
			return StopResult{WasRunning: true}, fmt.Errorf("shutdown returned HTTP %d", resp.StatusCode)
		}
	}

	deadline := time.Now().Add(o.WaitTimeout)
	for time.Now().Before(deadline) {
		if !isHealthy(ctx, o.BaseURL) {
			if held, _ := isHubLockHeld(o.Home); !held {
				return StopResult{WasRunning: true, Stopped: true}, nil
			}
		}
		select {
		case <-ctx.Done():
			return StopResult{WasRunning: true}, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	if held, info := isHubLockHeld(o.Home); held {
		return StopResult{WasRunning: true}, fmt.Errorf("hub at %s did not release hub.lock (pid %d) within %s", o.BaseURL, info.PID, o.WaitTimeout)
	}
	return StopResult{WasRunning: true}, fmt.Errorf("hub at %s did not stop within %s", o.BaseURL, o.WaitTimeout)
}

// Restart gracefully stops any running hub, waits for hub.lock release (when Home is set),
// launches a fresh one via StartHub, and waits for /v1/health.
func Restart(ctx context.Context, o Options) (RestartResult, error) {
	if o.WaitTimeout <= 0 {
		o.WaitTimeout = 10 * time.Second
	}
	if o.StartHub == nil {
		return RestartResult{}, fmt.Errorf("StartHub callback is required for restart")
	}
	st, err := Stop(ctx, o)
	if err != nil {
		return RestartResult{WasRunning: st.WasRunning}, err
	}
	if err := o.StartHub(); err != nil {
		return RestartResult{WasRunning: st.WasRunning}, fmt.Errorf("start hub: %w", err)
	}
	deadline := time.Now().Add(o.WaitTimeout)
	for time.Now().Before(deadline) {
		if isHealthy(ctx, o.BaseURL) {
			return RestartResult{WasRunning: st.WasRunning, Started: true}, nil
		}
		select {
		case <-ctx.Done():
			return RestartResult{WasRunning: st.WasRunning}, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return RestartResult{WasRunning: st.WasRunning}, fmt.Errorf("restarted hub at %s did not become healthy within %s", o.BaseURL, o.WaitTimeout)
}

func isHealthy(ctx context.Context, baseURL string) bool {
	c := &http.Client{Timeout: 500 * time.Millisecond}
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
