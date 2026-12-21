package migrate

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/crewbell/crewbell/internal/store"
)

// Report summarizes what a read-only v0.9 import found (and wrote, unless DryRun is true).
type Report struct {
	SourceDir   string   `json:"source_dir"`
	DryRun      bool     `json:"dry_run"`
	Spaces      int      `json:"spaces"`
	Agents      int      `json:"agents"`
	Tasks       int      `json:"tasks"`
	Rules       int      `json:"rules"`
	Counters    int      `json:"counters"`
	ResumableID int      `json:"resumable_conversation_ids"`
	Collisions  []string `json:"collisions,omitempty"`
}

// ImportV09 reads legacy peerlink v0.9 JSON state files strictly read-only from srcDir
// and imports them into st (preserving IDs, counters, and each agent's last_conversation_id).
func ImportV09(ctx context.Context, srcDir string, st *store.Store, dryRun bool) (Report, error) {
	rep := Report{SourceDir: srcDir, DryRun: dryRun}

	// 1. Read legacy files (missing files are tolerated cleanly).
	var cfg struct {
		FolderSpaces map[string]string `json:"folder_spaces"`
		SpaceParents map[string]string `json:"space_parents"`
		SpaceLeads   map[string]string `json:"space_leads"`
	}
	readJSONFile(filepath.Join(srcDir, "config.json"), &cfg)

	var agentsMap map[string]struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		Cwd      string `json:"cwd"`
		SID      string `json:"sid"`
		Summary  string `json:"summary"`
		Headline string `json:"headline"`
		Seen     float64 `json:"seen"`
		Created  float64 `json:"created"`
	}
	readJSONFile(filepath.Join(srcDir, "agents.json"), &agentsMap)

	var tasksList []struct {
		ID         string `json:"id"`
		Parent     string `json:"parent"`
		OwnerAgent string `json:"owner_agent"`
		OwnerCwd   string `json:"owner_cwd"`
		Space      string `json:"space"`
		Status     string `json:"status"`
		Title      string `json:"title"`
		Notes      []struct {
			By      string  `json:"by"`
			Text    string  `json:"text"`
			Blocked bool    `json:"blocked"`
			Ts      float64 `json:"ts"`
		} `json:"notes"`
		Created float64 `json:"created"`
		Updated float64 `json:"updated"`
	}
	readJSONFile(filepath.Join(srcDir, "tasks.json"), &tasksList)

	var rulesList []struct {
		ID         string  `json:"id"`
		Space      string  `json:"space"`
		Text       string  `json:"text"`
		Status     string  `json:"status"`
		ProposedBy string  `json:"proposed_by"`
		Created    float64 `json:"created"`
	}
	readJSONFile(filepath.Join(srcDir, "rules.json"), &rulesList)

	var counters map[string]int64
	readJSONFile(filepath.Join(srcDir, "counters.json"), &counters)

	// Collect unique spaces.
	spaceNames := map[string]struct{}{}
	for _, sp := range cfg.FolderSpaces {
		if sp != "" {
			spaceNames[strings.ToLower(sp)] = struct{}{}
		}
	}
	for sp := range cfg.SpaceParents {
		spaceNames[strings.ToLower(sp)] = struct{}{}
	}
	for sp := range cfg.SpaceLeads {
		spaceNames[strings.ToLower(sp)] = struct{}{}
	}

	rep.Spaces = len(spaceNames)
	rep.Agents = len(agentsMap)
	rep.Tasks = len(tasksList)
	rep.Rules = len(rulesList)
	rep.Counters = len(counters)
	seenName := map[string]string{}
	for id, a := range agentsMap {
		if a.ID == "" {
			a.ID = id
		}
		if strings.TrimSpace(a.SID) != "" {
			rep.ResumableID++
		}
		sp := strings.ToLower(nonEmpty(cfg.FolderSpaces[a.Cwd], "default"))
		key := sp + "\x00" + strings.ToLower(nonEmpty(a.Name, a.ID))
		if prev, dup := seenName[key]; dup {
			rep.Collisions = append(rep.Collisions, fmt.Sprintf("agent %s collides with %s on name %q in space %s", a.ID, prev, a.Name, sp))
		} else {
			seenName[key] = a.ID
		}
	}
	if dryRun {
		return rep, nil
	}
	if st == nil {
		return rep, fmt.Errorf("target store is nil")
	}

	now := time.Now().Unix()
	for sp := range spaceNames {
		if err := st.UpsertSpace(ctx, store.Space{
			Name:      sp,
			Parent:    cfg.SpaceParents[sp],
			LeadAgent: cfg.SpaceLeads[sp],
			CreatedAt: now,
		}); err != nil {
			return rep, err
		}
	}

	for id, a := range agentsMap {
		if a.ID == "" {
			a.ID = id
		}
		sp := cfg.FolderSpaces[a.Cwd]
		if sp == "" {
			sp = "default"
		}
		cli := "claude"
		if strings.HasPrefix(a.SID, "agy-") {
			cli = "agy"
		}
		if _, err := st.CreateAgent(ctx, store.Agent{
			ID:                 a.ID,
			CanonicalName:      nonEmpty(a.Name, a.ID),
			Space:              sp,
			Cwd:                a.Cwd,
			Summary:            a.Summary,
			Headline:           a.Headline,
			CLIKind:            cli,
			LastConversationID: a.SID,
			Status:             "offline",
			CreatedAt:          tsOr(a.Created, now),
			LastSeenAt:         tsOr(a.Seen, now),
		}); err != nil {
			if err == store.ErrNameTaken {
				rep.Collisions = append(rep.Collisions, fmt.Sprintf("agent %s (%s in space %s): name collision", a.ID, a.Name, sp))
				continue
			}
			return rep, err
		}
	}

	for _, t := range tasksList {
		if t.ID == "" {
			continue
		}
		notes := make([]store.TaskNote, 0, len(t.Notes))
		for _, n := range t.Notes {
			notes = append(notes, store.TaskNote{By: n.By, Text: n.Text, Blocked: n.Blocked, Ts: tsOr(n.Ts, now)})
		}
		if _, err := st.CreateTask(ctx, store.Task{
			ID:           t.ID,
			ParentID:     t.Parent,
			OwnerAgentID: t.OwnerAgent,
			Space:        nonEmpty(t.Space, "default"),
			Status:       nonEmpty(t.Status, "open"),
			Title:        t.Title,
			Notes:        notes,
			CreatedAt:    tsOr(t.Created, now),
		}); err != nil {
			if strings.Contains(err.Error(), "UNIQUE constraint failed: tasks.id") {
				rep.Collisions = append(rep.Collisions, fmt.Sprintf("task %s: already exists", t.ID))
				continue
			}
			return rep, err
		}
	}

	for _, r := range rulesList {
		if r.ID == "" || strings.TrimSpace(r.Text) == "" {
			continue
		}
		if _, err := st.CreateRule(ctx, store.Rule{
			ID:         r.ID,
			Space:      r.Space,
			Text:       r.Text,
			Status:     nonEmpty(r.Status, "active"),
			ProposedBy: r.ProposedBy,
			CreatedAt:  tsOr(r.Created, now),
		}); err != nil {
			if strings.Contains(err.Error(), "UNIQUE constraint failed: rules.id") {
				rep.Collisions = append(rep.Collisions, fmt.Sprintf("rule %s: already exists", r.ID))
				continue
			}
			return rep, err
		}
	}

	if len(counters) > 0 {
		if err := st.WriteTx(ctx, func(tx *sql.Tx) error {
			for k, v := range counters {
				if _, err := tx.Exec(`
					INSERT INTO counters(name, val) VALUES(?, ?)
					ON CONFLICT(name) DO UPDATE SET val = MAX(counters.val, excluded.val)`, k, v); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return rep, err
		}
	}
	return rep, nil
}

func readJSONFile(path string, dst any) {
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	_ = json.Unmarshal(b, dst)
}

func tsOr(f float64, fallback int64) int64 {
	if f > 0 {
		return int64(f)
	}
	return fallback
}

func nonEmpty(s, fallback string) string {
	if strings.TrimSpace(s) != "" {
		return s
	}
	return fallback
}
