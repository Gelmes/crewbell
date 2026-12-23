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
	SourceDir       string   `json:"source_dir"`
	DryRun          bool     `json:"dry_run"`
	Spaces          int      `json:"spaces"`
	Agents          int      `json:"agents"`
	Tasks           int      `json:"tasks"`
	Rules           int      `json:"rules"`
	Schedules       int      `json:"schedules"`
	OpenInboxItems  int      `json:"open_inbox_items"`
	Counters        int      `json:"counters"`
	ResumableID     int      `json:"resumable_conversation_ids"`
	SkippedOnline   int      `json:"skipped_online_agents,omitempty"`
	Collisions      []string `json:"collisions,omitempty"`
}

type legacySchedule struct {
	ID               string  `json:"id"`
	Name             string  `json:"name"`
	Space            string  `json:"space"`
	Target           string  `json:"target"`
	Agent            string  `json:"agent"`
	AgentID          string  `json:"agent_id"`
	Cwd              string  `json:"cwd"`
	Kind             string  `json:"kind"`
	Cron             string  `json:"cron"`
	CronExpr         string  `json:"cron_expr"`
	At               float64 `json:"at"`
	AtUnix           float64 `json:"at_unix"`
	Prompt           string  `json:"prompt"`
	PromptFile       string  `json:"prompt_file"`
	Gate             string  `json:"gate"`
	GateCmd          string  `json:"gate_cmd"`
	StartIfOffline   bool    `json:"start_if_offline"`
	StartAgentIfNone bool    `json:"start_agent_if_none"`
	Created          float64 `json:"created"`
}

type legacyMessage struct {
	ID           string   `json:"id"`
	Ts           float64  `json:"ts"`
	FromAgent    string   `json:"from_agent"`
	FromName     string   `json:"from_name"`
	From         string   `json:"from"`
	To           string   `json:"to"`
	ToKind       string   `json:"to_kind"`
	Kind         string   `json:"kind"`
	Text         string   `json:"text"`
	Space        string   `json:"space"`
	TaskID       string   `json:"task_id"`
	Task         string   `json:"task"`
	Options      []string `json:"options"`
	Default      string   `json:"default"`
	DefaultValue string   `json:"default_value"`
	DefaultAt    float64  `json:"default_at"`
	ExpectsReply bool     `json:"expects_reply"`
	Handled      bool     `json:"handled"`
	InboxDone    bool     `json:"inbox_done"`
}

// ImportV09 reads legacy peerlink v0.9 JSON state files strictly read-only from srcDir
// and imports them idempotently into st (preserving IDs, counters, conversation IDs,
// paused schedules, open Inbox items with timers, and never clobbering already-online agents).
func ImportV09(ctx context.Context, srcDir string, st *store.Store, dryRun bool) (Report, error) {
	rep := Report{SourceDir: srcDir, DryRun: dryRun}

	// 1. Read legacy files (strictly read-only; missing files are tolerated cleanly).
	var cfg struct {
		FolderSpaces map[string]string `json:"folder_spaces"`
		SpaceParents map[string]string `json:"space_parents"`
		SpaceLeads   map[string]string `json:"space_leads"`
	}
	readJSONFile(filepath.Join(srcDir, "config.json"), &cfg)

	var agentsMap map[string]struct {
		ID       string  `json:"id"`
		Name     string  `json:"name"`
		Cwd      string  `json:"cwd"`
		SID      string  `json:"sid"`
		Role     string  `json:"role"`
		Summary  string  `json:"summary"`
		Headline string  `json:"headline"`
		IsWorker bool    `json:"is_worker"`
		HiredBy  string  `json:"hired_by"`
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

	schedulesList := readLegacySchedules(filepath.Join(srcDir, "schedules.json"))

	var msgsList []legacyMessage
	readJSONFile(filepath.Join(srcDir, "messages.json"), &msgsList)

	var openInboxMsgs []legacyMessage
	for _, m := range msgsList {
		isUser := strings.EqualFold(m.To, "user") || strings.EqualFold(m.ToKind, "user")
		if isUser && !m.Handled && !m.InboxDone && strings.TrimSpace(m.Text) != "" {
			openInboxMsgs = append(openInboxMsgs, m)
		}
	}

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
	rep.Schedules = len(schedulesList)
	rep.OpenInboxItems = len(openInboxMsgs)
	rep.Counters = len(counters)

	seenName := map[string]string{}
	nameToID := map[string]string{}
	for id, a := range agentsMap {
		if a.ID == "" {
			a.ID = id
		}
		if strings.TrimSpace(a.SID) != "" {
			rep.ResumableID++
		}
		sp := strings.ToLower(nonEmpty(cfg.FolderSpaces[a.Cwd], "default"))
		nm := nonEmpty(a.Name, a.ID)
		nameToID[strings.ToLower(nm)] = a.ID
		key := sp + "\x00" + strings.ToLower(nm)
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
		lead := strings.TrimSpace(cfg.SpaceLeads[sp])
		if mapped, ok := nameToID[strings.ToLower(lead)]; ok {
			lead = mapped
		}
		if err := st.UpsertSpace(ctx, store.Space{
			Name:      sp,
			Parent:    cfg.SpaceParents[sp],
			LeadAgent: lead,
			CreatedAt: now,
		}); err != nil {
			return rep, err
		}
	}

	for id, a := range agentsMap {
		if a.ID == "" {
			a.ID = id
		}
		sp := nonEmpty(cfg.FolderSpaces[a.Cwd], "default")
		cli := "claude"
		if strings.HasPrefix(a.SID, "agy-") {
			cli = "agy"
		}
		// Idempotent re-import: never clobber an already-online Crewbell agent.
		if existing, err := st.GetAgent(a.ID); err == nil {
			if existing.Status == "online" {
				rep.SkippedOnline++
				continue
			}
			_, _ = st.UpdateAgentFields(ctx, a.ID, func(ag *store.Agent) {
				if a.SID != "" {
					ag.LastConversationID = a.SID
				}
				if a.Role != "" {
					ag.Role = a.Role
				}
				if a.Summary != "" {
					ag.Summary = a.Summary
				}
				if a.Headline != "" {
					ag.Headline = a.Headline
				}
			})
			continue
		}
		if _, err := st.CreateAgent(ctx, store.Agent{
			ID:                 a.ID,
			CanonicalName:      nonEmpty(a.Name, a.ID),
			Space:              sp,
			Cwd:                a.Cwd,
			Role:               a.Role,
			Summary:            a.Summary,
			Headline:           a.Headline,
			CLIKind:            cli,
			IsWorker:           a.IsWorker,
			HiredBy:            a.HiredBy,
			PermissionMode:     "ask",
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
		if _, err := st.GetTask(t.ID); err == nil {
			continue // idempotent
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
				continue // idempotent
			}
			return rep, err
		}
	}

	// Schedules: ALWAYS imported paused (Enabled: false) so nothing double-fires.
	// Gated or spawning schedules require the owner's Inbox approval before activating.
	for _, sc := range schedulesList {
		if sc.ID != "" {
			if _, err := st.GetSchedule(sc.ID); err == nil {
				continue // idempotent
			}
		}
		cronExpr := nonEmpty(sc.CronExpr, sc.Cron)
		atUnix := int64(sc.AtUnix)
		if atUnix == 0 && sc.At > 0 {
			atUnix = int64(sc.At)
		}
		kind := nonEmpty(sc.Kind, "cron")
		if atUnix > 0 && cronExpr == "" {
			kind = "at"
		}
		gate := nonEmpty(sc.GateCmd, sc.Gate)
		startOff := sc.StartIfOffline || sc.StartAgentIfNone
		target := nonEmpty(sc.AgentID, nonEmpty(sc.Target, sc.Agent))
		if mapped, ok := nameToID[strings.ToLower(target)]; ok {
			target = mapped
		}
		needsApproval := gate != "" || startOff
		approval := "approved"
		if needsApproval {
			approval = "pending_approval"
		}
		created, err := st.CreateSchedule(ctx, store.Schedule{
			ID:             sc.ID,
			Name:           nonEmpty(sc.Name, sc.ID),
			Space:          nonEmpty(sc.Space, "default"),
			TargetAgentID:  target,
			TargetName:     nonEmpty(sc.Target, sc.Agent),
			Cwd:            sc.Cwd,
			Kind:           kind,
			CronExpr:       cronExpr,
			AtUnix:         atUnix,
			Prompt:         sc.Prompt,
			PromptFile:     sc.PromptFile,
			GateCmd:        gate,
			StartIfOffline: startOff,
			Enabled:        false, // Always paused on import
			ApprovalStatus: approval,
			CreatedBy:      "import",
			CreatedAt:      tsOr(sc.Created, now),
		})
		if err != nil {
			return rep, err
		}
		if needsApproval {
			_, _ = st.CreateInboxItem(ctx, store.InboxItem{
				Kind:    "schedule_approval",
				Space:   created.Space,
				RefID:   created.ID,
				Title:   fmt.Sprintf("Approve imported schedule %s (%s)", created.ID, created.Name),
				Body:    fmt.Sprintf("Imported paused from peerlink. gate_cmd=%q start_if_offline=%v cron=%q", gate, startOff, cronExpr),
				Options: []string{"Approve", "Deny"},
			})
		}
	}

	// Open Inbox items with timers (default/default_at) and linked task_id.
	existingInbox, _ := st.ListInbox("")
	seenRef := map[string]bool{}
	for _, it := range existingInbox {
		if it.RefID != "" {
			seenRef[it.RefID] = true
		}
	}
	for _, m := range openInboxMsgs {
		ref := nonEmpty(m.ID, m.TaskID)
		if ref != "" && seenRef[ref] {
			continue // idempotent
		}
		title := strings.TrimSpace(strings.SplitN(m.Text, "\n", 2)[0])
		if len(title) > 120 {
			title = title[:119] + "…"
		}
		taskRef := nonEmpty(m.TaskID, m.Task)
		payload, _ := json.Marshal(map[string]any{"legacy_msg_id": m.ID, "task_id": taskRef})
		_, err := st.CreateInboxItem(ctx, store.InboxItem{
			Kind:         "question",
			AgentID:      nonEmpty(m.FromAgent, m.From),
			Space:        nonEmpty(m.Space, "default"),
			RefID:        ref,
			Title:        title,
			Body:         m.Text,
			PayloadJSON:  string(payload),
			Options:      m.Options,
			DefaultValue: nonEmpty(m.DefaultValue, m.Default),
			DefaultAt:    int64(m.DefaultAt),
			CreatedAt:    tsOr(m.Ts, now),
		})
		if err != nil {
			return rep, err
		}
		if ref != "" {
			seenRef[ref] = true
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

func readLegacySchedules(path string) []legacySchedule {
	b, err := os.ReadFile(path)
	if err != nil || len(b) == 0 {
		return nil
	}
	var list []legacySchedule
	if json.Unmarshal(b, &list) == nil && len(list) > 0 {
		return list
	}
	var byID map[string]legacySchedule
	if json.Unmarshal(b, &byID) == nil && len(byID) > 0 {
		out := make([]legacySchedule, 0, len(byID))
		for id, sc := range byID {
			if sc.ID == "" {
				sc.ID = id
			}
			out = append(out, sc)
		}
		return out
	}
	return nil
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

func nonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return strings.TrimSpace(a)
	}
	return strings.TrimSpace(b)
}
