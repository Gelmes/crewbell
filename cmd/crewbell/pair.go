package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/crewbell/crewbell/internal/api"
	"github.com/crewbell/crewbell/internal/version"
)

func runPair(args []string) {
	fs := flag.NewFlagSet("pair", flag.ExitOnError)
	port := fs.Int("port", version.DefaultPort, "hub port")
	home := fs.String("home", defaultHome(), "data directory")
	host := fs.String("host", "", "optional LAN or Tailscale host/URL for pair_url")
	asJSON := fs.Bool("json", false, "output raw JSON")
	_ = fs.Parse(args)

	hubKey, err := api.LoadOrCreateHubKey(*home)
	if err != nil {
		fmt.Fprintf(os.Stderr, "crewbell pair: hub key: %v\n", err)
		os.Exit(1)
	}
	payload, _ := json.Marshal(map[string]any{"host": strings.TrimSpace(*host)})
	req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d/v1/devices/pair-code", *port), bytes.NewReader(payload))
	if err != nil {
		fmt.Fprintf(os.Stderr, "crewbell pair: %v\n", err)
		os.Exit(1)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Crewbell-Key", hubKey)

	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "crewbell pair: hub unreachable at 127.0.0.1:%d (%v)\n", *port, err)
		os.Exit(1)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(os.Stderr, "crewbell pair: HTTP %d: %s\n", resp.StatusCode, strings.TrimSpace(string(body)))
		os.Exit(1)
	}
	if *asJSON {
		fmt.Println(strings.TrimSpace(string(body)))
		return
	}
	var out struct {
		Code           string   `json:"code"`
		PairURL        string   `json:"pair_url"`
		ExpiresAt      int64    `json:"expires_at"`
		IsLoopback     bool     `json:"is_loopback"`
		ReachableHosts []string `json:"reachable_hosts"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		fmt.Fprintf(os.Stderr, "crewbell pair: decode response: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("Pair code: %s\n", out.Code)
	fmt.Printf("Pair URL:  %s\n", out.PairURL)
	if out.ExpiresAt > 0 {
		fmt.Printf("Expires:   %s (10m)\n", time.Unix(out.ExpiresAt, 0).Format(time.RFC3339))
	}
}
