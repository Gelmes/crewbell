package migrate

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/crewbell/crewbell/internal/store"
)

// Report summarizes what a read-only v0.9 import found (and wrote, unless DryRun is true).
type Report struct {
	SourceDir       string           `json:"source_dir"`
	DryRun          bool             `json:"dry_run"`
	Spaces          int              `json:"spaces"`
	Agents          int              `json:"agents"`
	Tasks           int              `json:"tasks"`
	Rules           int              `json:"rules"`
	Schedules       int              `json:"schedules"`
	SchedulesActive int              `json:"schedules_active"`
	SchedulesDone   int              `json:"schedules_done"`
	OpenInboxItems       int              `json:"open_inbox_items"`
	SkippedInboxMirrored int              `json:"skipped_inbox_mirrored,omitempty"`
	ResolvedInboxHistory int              `json:"resolved_inbox_history,omitempty"`
	Counters        map[string]int64 `json:"counters,omitempty"`
	ResumableID       int              `json:"resumable_conversation_ids"`
	SkippedOnline     int              `json:"skipped_online_agents,omitempty"`
	RetiredDuplicates []string         `json:"retired_duplicates,omitempty"`
	Collisions        []string         `json:"collisions,omitempty"`
}

type legacyAgent struct {
	ID       string  `json:"id"`
	Name     string  `json:"name"`
	Cwd      string  `json:"cwd"`
	SID      string  `json:"sid"`
	Role     string  `json:"role"`
	Summary  string  `json:"summary"`
	Headline string  `json:"headline"`
	Terminal string  `json:"terminal"`
	IsWorker bool    `json:"is_worker"`
	HiredBy  string  `json:"hired_by"`
	Seen     float64 `json:"seen"`
	Created  float64 `json:"created"`
	Active   any     `json:"active"`
}

type legacyTaskNote struct {
	By      string  `json:"by"`
	Text    string  `json:"text"`
	Blocked bool    `json:"blocked"`
	Ts      float64 `json:"ts"`
}

// flexibleStringList unmarshals a JSON field that may be either a string ("PROJ-42"),
// a list of strings (["PROJ-42"] or []), or null.
type flexibleStringList []string

func (f *flexibleStringList) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*f = nil
		return nil
	}
	if strings.HasPrefix(trimmed, "[") {
		var list []string
		if err := json.Unmarshal(data, &list); err != nil {
			return err
		}
		*f = list
		return nil
	}
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	if strings.TrimSpace(s) != "" {
		*f = []string{s}
	} else {
		*f = nil
	}
	return nil
}

func (f flexibleStringList) First() string {
	for _, s := range f {
		if t := strings.TrimSpace(s); t != "" {
			return t
		}
	}
	return ""
}

type legacyTask struct {
	ID         string             `json:"id"`
	Parent     string             `json:"parent"`
	Owner      string             `json:"owner"`
	OwnerID    string             `json:"owner_id"`
	OwnerAgent string             `json:"owner_agent"`
	OwnerCwd   string             `json:"owner_cwd"`
	Space      string             `json:"space"`
	Status     string             `json:"status"`
	Title      string             `json:"title"`
	Text       string             `json:"text"`
	Note       string             `json:"note"`
	Jira       flexibleStringList `json:"jira"`
	Msg        string             `json:"msg"`
	Log        []legacyTaskNote   `json:"log"`
	Notes      []legacyTaskNote   `json:"notes"`
	Created    float64            `json:"created"`
	Updated    float64            `json:"updated"`
}

type legacyRule struct {
	ID         string          `json:"id"`
	Space      string          `json:"space"`
	Text       string          `json:"text"`
	Status     string          `json:"status"`
	ProposedBy string          `json:"proposed_by"`
	Requester  json.RawMessage `json:"requester"`
	Created    float64         `json:"created"`
}

type legacySchedule struct {
	ID               string  `json:"id"`
	Name             string  `json:"name"`
	Space            string  `json:"space"`
	Target           string  `json:"target"`
	Agent            string  `json:"agent"`
	AgentID          string  `json:"agent_id"`
	Folder           string  `json:"folder"`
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
	Start            bool    `json:"start"`
	StartIfOffline   bool    `json:"start_if_offline"`
	StartAgentIfNone bool    `json:"start_agent_if_none"`
	Status           string  `json:"status"`
	LastRun          float64 `json:"last_run"`
	NextRun          float64 `json:"next_run"`
	Runs             int     `json:"runs"`
	Note             string  `json:"note"`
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
	Status       string   `json:"status"`
	Text         string   `json:"text"`
	Space        string   `json:"space"`
	FromSpace    string   `json:"from_space"`
	ToSpace      string   `json:"to_space"`
	TaskID       string   `json:"task_id"`
	Task         string   `json:"task"`
	Options      []string `json:"options"`
	Default      string   `json:"default"`
	DefaultValue string   `json:"default_value"`
	DefaultAt    float64  `json:"default_at"`
	ExpectsReply bool     `json:"expects_reply"`
	ReplyTo      string   `json:"reply_to"`
	Handled      bool     `json:"handled"`
	InboxDone    bool     `json:"inbox_done"`
	DefaultDone  bool     `json:"default_done"`
}

// ImportV09 reads legacy peerlink v0.9 JSON/JSONL state files strictly read-only from srcDir
// and imports them idempotently into st (preserving IDs, derived counters, conversation IDs,
// roles, task logs, paused/done schedules, open Inbox items with timers, and never clobbering online agents).
func ImportV09(ctx context.Context, srcDir string, st *store.Store, dryRun bool) (Report, error) {
	rep := Report{SourceDir: srcDir, DryRun: dryRun, Counters: map[string]int64{}}

	// 1. Read config.json (folder_spaces, agent_spaces, space_parents, space_leads, sessions[<sid>]).
	var cfg struct {
		FolderSpaces map[string]string `json:"folder_spaces"`
		AgentSpaces  map[string]string `json:"agent_spaces"`
		SpaceParents map[string]string `json:"space_parents"`
		SpaceLeads   map[string]string `json:"space_leads"`
		Sessions     map[string]struct {
			Nickname string `json:"nickname"`
			Role     string `json:"role"`
		} `json:"sessions"`
	}
	readJSONFile(filepath.Join(srcDir, "config.json"), &cfg)

	// 2. Read agents.json: supports real peerlink 0.9.170 {"agents":[...],"seq":N} AND legacy map format.
	agentsList, agentSeq := readLegacyAgents(filepath.Join(srcDir, "agents.json"))

	// 3. Read tasks.json, rules.json, schedules.json, and messages.jsonl (+ .1 / messages.json).
	var tasksList []legacyTask
	readJSONFile(filepath.Join(srcDir, "tasks.json"), &tasksList)

	var rulesList []legacyRule
	readJSONFile(filepath.Join(srcDir, "rules.json"), &rulesList)

	schedulesList := readLegacySchedules(filepath.Join(srcDir, "schedules.json"))
	mergedMsgs, maxMsgNum := readLegacyMessages(srcDir)

	repliedTo := map[string]bool{}
	replyMsgByTarget := map[string]legacyMessage{}
	for _, m := range mergedMsgs {
		if rt := strings.TrimSpace(m.ReplyTo); rt != "" {
			repliedTo[rt] = true
			if _, exists := replyMsgByTarget[rt]; !exists {
				replyMsgByTarget[rt] = m
			}
		}
	}
	var openInboxMsgs []legacyMessage
	var closedInboxMsgs []legacyMessage
	for _, m := range mergedMsgs {
		isUser := strings.EqualFold(m.To, "user") || strings.EqualFold(m.ToKind, "user")
		closed := m.Handled || m.InboxDone || m.DefaultDone || repliedTo[m.ID] ||
			strings.EqualFold(m.Status, "closed") ||
			strings.EqualFold(m.Status, "handled") ||
			strings.EqualFold(m.Status, "resolved")
		if isUser && strings.TrimSpace(m.Text) != "" {
			if closed {
				closedInboxMsgs = append(closedInboxMsgs, m)
			} else {
				openInboxMsgs = append(openInboxMsgs, m)
			}
		}
	}

	// Derive counters from legacy counters.json (if any) + max numeric IDs seen + agents.seq.
	counters := map[string]int64{}
	readJSONFile(filepath.Join(srcDir, "counters.json"), &counters)
	bumpCounter := func(name string, n int64) {
		if n > counters[name] {
			counters[name] = n
		}
	}
	bumpCounter("agent", agentSeq)
	bumpCounter("msg", maxMsgNum)
	for _, a := range agentsList {
		bumpCounter("agent", trailingNumber(a.ID))
	}
	for _, t := range tasksList {
		bumpCounter("task", trailingNumber(t.ID))
	}
	for _, r := range rulesList {
		bumpCounter("rule", trailingNumber(r.ID))
	}
	for _, sc := range schedulesList {
		bumpCounter("schedule", trailingNumber(sc.ID))
		stLower := strings.ToLower(strings.TrimSpace(sc.Status))
		if stLower == "done" || stLower == "cancelled" {
			rep.SchedulesDone++
		} else {
			rep.SchedulesActive++
		}
	}

	// Collect unique spaces.
	spaceNames := map[string]struct{}{}
	addSpace := func(sp string) {
		sp = strings.ToLower(strings.TrimSpace(sp))
		if sp != "" {
			spaceNames[sp] = struct{}{}
		}
	}
	for _, sp := range cfg.FolderSpaces {
		addSpace(sp)
	}
	for _, sp := range cfg.AgentSpaces {
		addSpace(sp)
	}
	for sp := range cfg.SpaceParents {
		addSpace(sp)
	}
	for sp := range cfg.SpaceLeads {
		addSpace(sp)
	}
	for _, t := range tasksList {
		addSpace(t.Space)
	}

	resolveAgentSpace := func(a legacyAgent) string {
		if sp := cfg.AgentSpaces[a.ID]; sp != "" {
			return sp
		}
		if sp := cfg.AgentSpaces[a.Name]; sp != "" {
			return sp
		}
		if sp := cfg.FolderSpaces[a.Cwd]; sp != "" {
			return sp
		}
		return "default"
	}

	rep.Spaces = len(spaceNames)
	rep.Agents = len(agentsList)
	rep.Tasks = len(tasksList)
	rep.Rules = len(rulesList)
	rep.Schedules = len(schedulesList)
	rep.OpenInboxItems = len(openInboxMsgs)
	rep.ResolvedInboxHistory = len(closedInboxMsgs)
	rep.Counters = counters

	// Pick the most-recently-seen record per (space, lower(name)) as the live (held) resumable agent;
	// older duplicate records are marked to be imported as retired (history only, not resumable).
	agentRecency := func(a legacyAgent) float64 {
		best := a.Seen
		if f, ok := a.Active.(float64); ok && f > best {
			best = f
		}
		if a.Created > best {
			best = a.Created
		}
		return best
	}
	winnerByKey := map[string]legacyAgent{}
	for _, a := range agentsList {
		sp := strings.ToLower(resolveAgentSpace(a))
		nm := nonEmpty(a.Name, a.ID)
		if a.SID != "" {
			if sess, ok := cfg.Sessions[a.SID]; ok && sess.Nickname != "" && a.Name == "" {
				nm = sess.Nickname
			}
		}
		key := sp + "\x00" + strings.ToLower(nm)
		if prev, exists := winnerByKey[key]; !exists || agentRecency(a) > agentRecency(prev) {
			winnerByKey[key] = a
		}
	}
	retiredDup := map[string]bool{}
	nameToID := map[string]string{}
	for _, a := range agentsList {
		sp := strings.ToLower(resolveAgentSpace(a))
		nm := nonEmpty(a.Name, a.ID)
		if a.SID != "" {
			if sess, ok := cfg.Sessions[a.SID]; ok && sess.Nickname != "" && a.Name == "" {
				nm = sess.Nickname
			}
		}
		key := sp + "\x00" + strings.ToLower(nm)
		win := winnerByKey[key]
		if win.ID != a.ID {
			retiredDup[a.ID] = true
			rep.RetiredDuplicates = append(rep.RetiredDuplicates, fmt.Sprintf("agent %s (%q in %s) retired in favor of newer %s", a.ID, nm, sp, win.ID))
			continue
		}
		if strings.TrimSpace(a.SID) != "" {
			rep.ResumableID++
		}
		nameToID[strings.ToLower(nm)] = a.ID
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

	// Preload existing non-held Crewbell agents so already-moved agents (online, offline, sleeping, stuck, retired)
	// are NEVER duplicated, held, or overwritten by a re-import.
	protectedByName := map[string]bool{}
	protectedBySID := map[string]bool{}
	if existingAgents, err := st.ListAgents(""); err == nil {
		for _, ea := range existingAgents {
			if ea.RetiredAt == 0 && !strings.EqualFold(strings.TrimSpace(ea.Status), "held") {
				protectedByName[strings.ToLower(strings.TrimSpace(ea.CanonicalName))] = true
				if ea.LastConversationID != "" {
					protectedBySID[ea.LastConversationID] = true
				}
			}
		}
	}

	for _, a := range agentsList {
		sp := resolveAgentSpace(a)
		role := a.Role
		nm := nonEmpty(a.Name, a.ID)
		if a.SID != "" {
			if sess, ok := cfg.Sessions[a.SID]; ok {
				if role == "" {
					role = sess.Role
				}
				if a.Name == "" && sess.Nickname != "" {
					nm = sess.Nickname
				}
			}
		}
		cli := "claude"
		if strings.HasPrefix(a.SID, "agy-") {
			cli = "agy"
		}
		// Never duplicate or clobber an agent that is already moved off held on Crewbell (by ID, name, or SID).
		if !retiredDup[a.ID] && (protectedByName[strings.ToLower(strings.TrimSpace(nm))] || (a.SID != "" && protectedBySID[a.SID])) {
			rep.SkippedOnline++
			continue
		}
		// Idempotent re-import: ONLY touch existing agents whose status is still "held".
		if existing, err := st.GetAgent(a.ID); err == nil {
			if !strings.EqualFold(strings.TrimSpace(existing.Status), "held") {
				if existing.Status == "online" {
					rep.SkippedOnline++
				}
				continue
			}
			_, _ = st.UpdateAgentFields(ctx, a.ID, func(ag *store.Agent) {
				if a.SID != "" {
					ag.LastConversationID = a.SID
				}
				if role != "" {
					ag.Role = role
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
		isRetired := retiredDup[a.ID]
		status := "held" // Imported agents ALWAYS start held so they never auto-start while still on peerlink!
		sid := a.SID
		var retiredAt int64
		if isRetired {
			status = "retired"
			sid = "" // Stale duplicate: kept for history, never resumable.
			retiredAt = now
		}
		if _, err := st.CreateAgent(ctx, store.Agent{
			ID:                 a.ID,
			CanonicalName:      nm,
			Space:              sp,
			Cwd:                a.Cwd,
			Role:               role,
			Summary:            a.Summary,
			Headline:           a.Headline,
			CLIKind:            cli,
			IsWorker:           a.IsWorker,
			HiredBy:            a.HiredBy,
			PermissionMode:     "ask",
			LastConversationID: sid,
			Status:             status,
			CreatedAt:          tsOr(a.Created, now),
			LastSeenAt:         tsOr(a.Seen, now),
			RetiredAt:          retiredAt,
		}); err != nil {
			if err == store.ErrNameTaken {
				rep.Collisions = append(rep.Collisions, fmt.Sprintf("agent %s (%s in space %s): name collision", a.ID, nm, sp))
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
		rawNotes := t.Log
		if len(rawNotes) == 0 {
			rawNotes = t.Notes
		}
		notes := make([]store.TaskNote, 0, len(rawNotes)+1)
		for _, n := range rawNotes {
			notes = append(notes, store.TaskNote{By: n.By, Text: n.Text, Blocked: n.Blocked, Ts: tsOr(n.Ts, now)})
		}
		if strings.TrimSpace(t.Note) != "" && len(notes) == 0 {
			notes = append(notes, store.TaskNote{By: "import", Text: strings.TrimSpace(t.Note), Ts: tsOr(t.Updated, now)})
		}
		owner := nonEmpty(t.OwnerAgent, nonEmpty(t.OwnerID, t.Owner))
		if mapped, ok := nameToID[strings.ToLower(owner)]; ok {
			owner = mapped
		}
		title := nonEmpty(t.Title, firstLine(t.Text, 120))
		if jira := t.Jira.First(); jira != "" && !strings.Contains(title, jira) {
			title = fmt.Sprintf("[%s] %s", jira, title)
		}
		if _, err := st.CreateTask(ctx, store.Task{
			ID:           t.ID,
			ParentID:     t.Parent,
			OwnerAgentID: owner,
			Space:        nonEmpty(t.Space, "default"),
			Status:       nonEmpty(t.Status, "open"),
			Title:        title,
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
		propBy := r.ProposedBy
		if propBy == "" && len(r.Requester) > 0 {
			var s string
			if json.Unmarshal(r.Requester, &s) == nil {
				propBy = s
			} else {
				var obj struct {
					Name string `json:"name"`
					ID   string `json:"id"`
				}
				if json.Unmarshal(r.Requester, &obj) == nil {
					propBy = nonEmpty(obj.ID, obj.Name)
				}
			}
		}
		if _, err := st.CreateRule(ctx, store.Rule{
			ID:         r.ID,
			Space:      r.Space,
			Text:       r.Text,
			Status:     nonEmpty(r.Status, "active"),
			ProposedBy: propBy,
			CreatedAt:  tsOr(r.Created, now),
		}); err != nil {
			if strings.Contains(err.Error(), "UNIQUE constraint failed: rules.id") {
				continue // idempotent
			}
			return rep, err
		}
	}

	// Schedules:
	// - "done" / "cancelled" schedules are imported as finished (LastStatus=status, LastRunAt preserved, Enabled=false)
	//   so unpausing active schedules NEVER re-fires completed one-offs!
	// - "active" schedules are imported PAUSED (Enabled: false); gated/start schedules queue owner Inbox approval.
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
		startOff := sc.Start || sc.StartIfOffline || sc.StartAgentIfNone
		cwd := nonEmpty(sc.Folder, sc.Cwd)
		target := nonEmpty(sc.AgentID, nonEmpty(sc.Target, sc.Agent))
		if mapped, ok := nameToID[strings.ToLower(target)]; ok {
			target = mapped
		}
		stLower := strings.ToLower(strings.TrimSpace(sc.Status))
		isFinished := stLower == "done" || stLower == "cancelled"
		lastRunAt := int64(sc.LastRun)
		if isFinished && lastRunAt == 0 {
			lastRunAt = now // guarantee done one-offs never look unfired
		}
		lastStatus := ""
		if isFinished {
			lastStatus = stLower
		}
		lastNote := strings.TrimSpace(sc.Note)
		if sc.Runs > 0 {
			lastNote = strings.TrimSpace(fmt.Sprintf("runs=%d %s", sc.Runs, lastNote))
		}
		needsApproval := !isFinished && (gate != "" || startOff)
		approval := "approved"
		if isFinished {
			approval = stLower
		} else if needsApproval {
			approval = "pending_approval"
		}
		_, err := st.CreateSchedule(ctx, store.Schedule{
			ID:             sc.ID,
			Name:           nonEmpty(sc.Name, sc.ID),
			Space:          nonEmpty(sc.Space, nonEmpty(cfg.FolderSpaces[cwd], "default")),
			TargetAgentID:  target,
			TargetName:     nonEmpty(sc.Agent, sc.Target),
			Cwd:            cwd,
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
			LastRunAt:      lastRunAt,
			LastStatus:     lastStatus,
			LastNote:       lastNote,
			CreatedAt:      tsOr(sc.Created, now),
		})
		if err != nil {
			return rep, err
		}
		// Never flood the Inbox with imported schedule_approval items during Batches 1-2a;
		// schedules move in Batch 2b once paused in peerlink. Done/cancelled schedules are never offered.
	}

	// Open Inbox items with timers (default/default_at) and linked task_id.
	// Skip importing Inbox items whenever mirrored peerlink cards already exist, so re-import never duplicates them.
	existingInbox, _ := st.ListInbox("")
	seenRef := map[string]bool{}
	hasMirroredCards := false
	for _, it := range existingInbox {
		if it.RefID != "" {
			seenRef[it.RefID] = true
		}
		if strings.Contains(it.PayloadJSON, `"via":"peerlink"`) || strings.Contains(it.PayloadJSON, `"via": "peerlink"`) {
			hasMirroredCards = true
		}
	}
	if hasMirroredCards {
		rep.SkippedInboxMirrored = len(openInboxMsgs)
		openInboxMsgs = nil
		closedInboxMsgs = nil
	}
	for _, m := range openInboxMsgs {
		ref := nonEmpty(m.ID, m.TaskID)
		if ref != "" && seenRef[ref] {
			continue // idempotent
		}
		title := firstLine(m.Text, 120)
		taskRef := nonEmpty(m.TaskID, m.Task)
		payload, _ := json.Marshal(map[string]any{"legacy_msg_id": m.ID, "task_id": taskRef})
		itemKind := "fyi"
		if strings.EqualFold(m.Kind, "task") {
			itemKind = "task"
		} else if m.ExpectsReply || len(m.Options) > 0 {
			itemKind = "question"
		}
		_, err := st.CreateInboxItem(ctx, store.InboxItem{
			Kind:         itemKind,
			AgentID:      nonEmpty(m.FromAgent, m.From),
			Space:        nonEmpty(m.Space, nonEmpty(m.FromSpace, "default")),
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

	// Resolved / dismissed peerlink Inbox history (idempotent by ref_id) so past decisions are searchable.
	for _, m := range closedInboxMsgs {
		ref := nonEmpty(m.ID, m.TaskID)
		if ref != "" && seenRef[ref] {
			continue
		}
		title := firstLine(m.Text, 120)
		taskRef := nonEmpty(m.TaskID, m.Task)
		payload, _ := json.Marshal(map[string]any{
			"legacy_msg_id":    m.ID,
			"task_id":          taskRef,
			"from_name":        m.FromName,
			"imported_history": true,
		})
		itemKind := "fyi"
		if strings.EqualFold(m.Kind, "task") {
			itemKind = "task"
		} else if m.ExpectsReply || len(m.Options) > 0 {
			itemKind = "question"
		}
		createdAt := tsOr(m.Ts, now)
		resolvedAt := createdAt
		resolution := "dismissed"
		status := "dismissed"
		if repMsg, ok := replyMsgByTarget[m.ID]; ok && strings.TrimSpace(repMsg.Text) != "" {
			resolution = strings.TrimSpace(repMsg.Text)
			resolvedAt = tsOr(repMsg.Ts, createdAt)
			status = "resolved"
		} else if m.DefaultDone && nonEmpty(m.DefaultValue, m.Default) != "" {
			resolution = nonEmpty(m.DefaultValue, m.Default)
			status = "resolved"
		} else if itemKind == "question" || itemKind == "task" {
			status = "resolved"
		}
		agentID := nonEmpty(m.FromAgent, m.From)
		if mapped, ok := nameToID[strings.ToLower(strings.TrimSpace(m.FromName))]; ok && mapped != "" {
			agentID = mapped
		}
		defVal := nonEmpty(m.DefaultValue, m.Default)
		defAt := int64(m.DefaultAt)
		if defVal != "" && (defAt == 0 || defAt-createdAt < store.MinDefaultDelaySeconds) {
			defAt = createdAt + store.MinDefaultDelaySeconds
		}
		_, err := st.CreateInboxItem(ctx, store.InboxItem{
			Kind:         itemKind,
			AgentID:      agentID,
			Space:        nonEmpty(m.Space, nonEmpty(m.FromSpace, "default")),
			RefID:        ref,
			Title:        title,
			Body:         m.Text,
			PayloadJSON:  string(payload),
			Options:      m.Options,
			DefaultValue: defVal,
			DefaultAt:    defAt,
			Status:       status,
			Resolution:   resolution,
			CreatedAt:    createdAt,
			ResolvedAt:   resolvedAt,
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
				if v <= 0 {
					continue
				}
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

func readLegacyAgents(path string) ([]legacyAgent, int64) {
	b, err := os.ReadFile(path)
	if err != nil || len(b) == 0 {
		return nil, 0
	}
	// Real peerlink 0.9.170 shape: {"agents": [...], "sessions": {...}, "seq": 54, "succeeded_by": {...}}
	var wrapped struct {
		Agents []legacyAgent `json:"agents"`
		Seq    int64         `json:"seq"`
	}
	if json.Unmarshal(b, &wrapped) == nil && len(wrapped.Agents) > 0 {
		return wrapped.Agents, wrapped.Seq
	}
	// Fallback: legacy map[id]agent shape
	var byID map[string]legacyAgent
	if json.Unmarshal(b, &byID) == nil && len(byID) > 0 {
		out := make([]legacyAgent, 0, len(byID))
		for id, a := range byID {
			if a.ID == "" {
				a.ID = id
			}
			out = append(out, a)
		}
		return out, 0
	}
	return nil, 0
}

// readLegacyMessages merges append-only messages.jsonl.1 + messages.jsonl by id in order
// (falling back to messages.json for legacy fixtures).
func readLegacyMessages(srcDir string) ([]legacyMessage, int64) {
	merged := map[string]map[string]any{}
	var order []string
	var maxNum int64

	ingestJSONL := func(path string) {
		f, err := os.Open(path)
		if err != nil {
			return
		}
		defer f.Close()
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			var raw map[string]any
			if json.Unmarshal([]byte(line), &raw) != nil {
				continue
			}
			id, _ := raw["id"].(string)
			if id == "" {
				continue
			}
			if n := trailingNumber(id); n > maxNum {
				maxNum = n
			}
			cur, exists := merged[id]
			if !exists {
				cur = make(map[string]any, len(raw))
				merged[id] = cur
				order = append(order, id)
			}
			for k, v := range raw {
				cur[k] = v
			}
		}
	}

	ingestJSONL(filepath.Join(srcDir, "messages.jsonl.1"))
	ingestJSONL(filepath.Join(srcDir, "messages.jsonl"))

	if len(order) > 0 {
		out := make([]legacyMessage, 0, len(order))
		for _, id := range order {
			b, err := json.Marshal(merged[id])
			if err != nil {
				continue
			}
			var m legacyMessage
			if json.Unmarshal(b, &m) == nil {
				out = append(out, m)
			}
		}
		return out, maxNum
	}

	var fallback []legacyMessage
	readJSONFile(filepath.Join(srcDir, "messages.json"), &fallback)
	for _, m := range fallback {
		if n := trailingNumber(m.ID); n > maxNum {
			maxNum = n
		}
	}
	return fallback, maxNum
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

func trailingNumber(id string) int64 {
	i := len(id)
	for i > 0 && id[i-1] >= '0' && id[i-1] <= '9' {
		i--
	}
	if i == len(id) {
		return 0
	}
	n, _ := strconv.ParseInt(id[i:], 10, 64)
	return n
}

func firstLine(s string, max int) string {
	s = strings.TrimSpace(strings.SplitN(s, "\n", 2)[0])
	if len(s) > max {
		return s[:max-1] + "…"
	}
	return s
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
