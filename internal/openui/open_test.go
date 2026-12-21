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
