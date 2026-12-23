package openui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestOpenAlreadyRunningDoesNotStartHub(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	var started, opened int
	res, err := Open(context.Background(), Options{
		BaseURL:     ts.URL,
		StartHub:    func() error { started++; return nil },
		OpenBrowser: func(url string) error { opened++; return nil },
	})
	if err != nil || res.StartedHub || started != 0 || opened != 1 {
		t.Fatalf("expected reuse of running hub: res=%+v started=%d opened=%d err=%v", res, started, opened, err)
	}
}

func TestOpenColdStartLaunchesHubOnceThenOpensBrowser(t *testing.T) {
	var healthy atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !healthy.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	var started, opened int
	res, err := Open(context.Background(), Options{
		BaseURL: ts.URL,
		StartHub: func() error {
			started++
			healthy.Store(true)
			return nil
		},
		OpenBrowser: func(url string) error { opened++; return nil },
		WaitTimeout: 2 * time.Second,
	})
	if err != nil || !res.StartedHub || started != 1 || opened != 1 {
		t.Fatalf("expected cold start then open: res=%+v started=%d opened=%d err=%v", res, started, opened, err)
	}
}

func TestOpenReplacesHubOnBuildMismatch(t *testing.T) {
	var currentBuild atomic.Value
	currentBuild.Store("0.1.0-dev+oldbuild")
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"version":"0.1.0-dev","build":"` + currentBuild.Load().(string) + `"}`))
	}))
	defer ts.Close()

	var stopped, started, opened int
	res, err := Open(context.Background(), Options{
		BaseURL:         ts.URL,
		ExpectedVersion: "0.1.0-dev",
		ExpectedBuild:   "0.1.0-dev+newbuild",
		StopOldHub:      func() error { stopped++; return nil },
		StartHub: func() error {
			started++
			currentBuild.Store("0.1.0-dev+newbuild")
			return nil
		},
		OpenBrowser: func(url string) error { opened++; return nil },
		WaitTimeout: 2 * time.Second,
	})
	if err != nil || !res.Replaced || !res.StartedHub || stopped != 1 || started != 1 || opened != 1 {
		t.Fatalf("expected hub replacement on build mismatch: res=%+v stopped=%d started=%d opened=%d err=%v", res, stopped, started, opened, err)
	}
}
