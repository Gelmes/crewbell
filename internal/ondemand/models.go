package ondemand

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/crewbell/crewbell/internal/store"
)

// RuntimeModelCatalog defines available models and reasoning efforts for a CLI runtime.
// Loaded from config (kv_config "runtime_models_json" or <home>/models.json) so lists stay current.
type RuntimeModelCatalog struct {
	Models        []string `json:"models"`
	Efforts       []string `json:"efforts"`
	DefaultModel  string   `json:"default_model,omitempty"`
	DefaultEffort string   `json:"default_effort,omitempty"`
}

// DefaultRuntimeModels provides initial config-backed defaults when no override is configured yet.
func DefaultRuntimeModels() map[string]RuntimeModelCatalog {
	return map[string]RuntimeModelCatalog{
		"claude": {
			Models:        []string{"claude-opus-4-6", "claude-sonnet-4-6", "claude-haiku-4-5"},
			Efforts:       []string{"low", "medium", "high", "max"},
			DefaultModel:  "claude-sonnet-4-6",
			DefaultEffort: "medium",
		},
		"agy": {
			Models:        []string{"gemini-4-neon", "gemini-4-carbon", "gemini-4-hydrogen", "gemini-helium"},
			Efforts:       []string{"low", "medium", "high", "xhigh"},
			DefaultModel:  "gemini-4-neon",
			DefaultEffort: "medium",
		},
	}
}

// LoadRuntimeModels reads runtime model/effort lists from <home>/models.json (if present),
// falling back to kv_config "runtime_models_json", then DefaultRuntimeModels().
func LoadRuntimeModels(st *store.Store, homeDir string) map[string]RuntimeModelCatalog {
	if homeDir != "" {
		if b, err := os.ReadFile(filepath.Join(homeDir, "models.json")); err == nil {
			var parsed map[string]RuntimeModelCatalog
			if json.Unmarshal(b, &parsed) == nil && len(parsed) > 0 {
				return parsed
			}
		}
	}
	if st != nil {
		raw := strings.TrimSpace(st.GetConfig("runtime_models_json", ""))
		if raw != "" {
			var parsed map[string]RuntimeModelCatalog
			if json.Unmarshal([]byte(raw), &parsed) == nil && len(parsed) > 0 {
				return parsed
			}
		}
	}
	return DefaultRuntimeModels()
}
