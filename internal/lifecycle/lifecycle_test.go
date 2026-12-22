package lifecycle

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crewbell/crewbell/internal/api"
	"github.com/crewbell/crewbell/internal/events"
	"github.com/crewbell/crewbell/internal/store"
)

func TestStopIdempotentWhenNotRunning(t *testing.T) {
	res, err := Stop(context.Background(), Options{
		BaseURL: "http://127.0.0.1:1",
		HubKey:  "any",
	})
	if err != nil || res.WasRunning || !res.Stopped {
		t.Fatalf("expected idempotent stop when not running: res=%+v err=%v", res, err)
	}
}

func TestStopRejectsWrongKeyAndGracefullyStopsWithValidKey(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := api.NewWithKey(st, log, "secret-hub-key")

	var down atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		srv.ServeHTTP(w, r)
	}))
	defer ts.Close()
	srv.OnShutdown(func() { down.Store(true) })

	// Wrong key is refused (401).
	if _, err := Stop(context.Background(), Options{
		BaseURL:     ts.URL,
		HubKey:      "wrong-key",
		WaitTimeout: time.Second,
	}); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("expected 401 error for wrong key, got %v", err)
	}

	// Valid key gracefully stops the hub.
	res, err := Stop(context.Background(), Options{
		BaseURL:     ts.URL,
		HubKey:      "secret-hub-key",
		WaitTimeout: 2 * time.Second,
	})
	if err != nil || !res.WasRunning || !res.Stopped {
		t.Fatalf("expected clean stop: res=%+v err=%v", res, err)
	}
}

func TestRestartStopsOldAndStartsNewHub(t *testing.T) {
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	log, _ := events.Open("")
	srv := api.NewWithKey(st, log, "restart-key")

	var running atomic.Bool
	running.Store(true)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !running.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		srv.ServeHTTP(w, r)
	}))
	defer ts.Close()
	srv.OnShutdown(func() { running.Store(false) })

	var starts int
	res, err := Restart(context.Background(), Options{
		BaseURL: ts.URL,
		HubKey:  "restart-key",
		StartHub: func() error {
			starts++
			running.Store(true)
			return nil
		},
		WaitTimeout: 2 * time.Second,
	})
	if err != nil || !res.WasRunning || !res.Started || starts != 1 {
		t.Fatalf("expected clean restart: res=%+v starts=%d err=%v", res, starts, err)
	}
}
