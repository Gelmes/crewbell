package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/crewbell/crewbell/internal/delivery"
	"github.com/crewbell/crewbell/internal/identity"
	"github.com/crewbell/crewbell/internal/store"
	"github.com/crewbell/crewbell/internal/version"
)

// ToolDef is one tool in Crewbell's single canonical MCP schema served to all runtimes.
type ToolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

// Server serves Crewbell's canonical MCP tools over stdio or Streamable HTTP.
type Server struct {
	store          *store.Store
	broker         *delivery.Broker
	identity       *identity.Manager
	onTaskUpdate   func(context.Context, store.Task)
	onAgentSleep   func(context.Context, string, string)
	onClearContext func(context.Context, string, string)
}

func New(st *store.Store) *Server {
	return &Server{store: st}
}

func NewWithServices(st *store.Store, broker *delivery.Broker, idMgr *identity.Manager) *Server {
	return &Server{store: st, broker: broker, identity: idMgr}
}

func (s *Server) OnTaskUpdate(fn func(context.Context, store.Task)) { s.onTaskUpdate = fn }
func (s *Server) OnAgentSleep(fn func(context.Context, string, string)) {
	s.onAgentSleep = fn
}
func (s *Server) OnClearContext(fn func(context.Context, string, string)) {
	s.onClearContext = fn
}

// Tools returns the single canonical tool schema shared by Claude Code, agy, and generic MCP clients.
func (s *Server) Tools() []ToolDef {
	str := map[string]any{"type": "string"}
	b := map[string]any{"type": "boolean"}
	obj := func(props map[string]any, req ...string) map[string]any {
		m := map[string]any{"type": "object", "properties": props}
		if len(req) > 0 {
			m["required"] = req
		}
		return m
	}
	return []ToolDef{
		{Name: "list_peers", Description: "List live peers in your space with folder, branch, status, and summary.", InputSchema: obj(map[string]any{})},
		{Name: "send_message", Description: "Message a peer by name/id, your space lead, or 'user' (reaches the Inbox by default).",
			InputSchema: obj(map[string]any{
				"to": str, "text": str, "expects_reply": b, "reply_to": str,
				"kind":          map[string]any{"type": "string", "enum": []string{"message", "task", "announcement"}},
				"options":       map[string]any{"type": "array", "items": str},
				"files":         map[string]any{"type": "array", "items": str},
				"jira":          str,
				"wake":          b,
				"task":          str,
				"parent_task":   str,
				"default":       str,
				"default_after": map[string]any{"type": "string", "description": "Wait before default applies (minimum 24h / 1d)"},
			}, "text")},
		{Name: "update_task", Description: "Update a task you own (in_progress, done, failed, cancelled) with a brief note or structured outputs.",
			InputSchema: obj(map[string]any{
				"id": str, "status": map[string]any{"type": "string", "enum": []string{"in_progress", "done", "failed", "cancelled"}},
				"note": str, "jira": str, "outputs": map[string]any{"type": "object"},
			}, "id")},
		{Name: "task", Description: "Show a task record or append a note (action: show | note).",
			InputSchema: obj(map[string]any{
				"id": str, "action": map[string]any{"type": "string", "enum": []string{"show", "note"}}, "text": str, "jira": str, "blocked": b,
			}, "id")},
		{Name: "close_thread", Description: "Close handled threads. For unanswered user Inbox items: set outcome='answered_elsewhere' (records under Answered with no FYI card), outcome='replaced' (with replaced_by id, records under Answered with no FYI card), or outcome='dropped' (default; requires reason and posts a one-line FYI).",
			InputSchema: obj(map[string]any{
				"ids":         map[string]any{"type": "array", "items": str},
				"reason":      str,
				"outcome":     map[string]any{"type": "string", "enum": []string{"dropped", "answered_elsewhere", "replaced"}},
				"replaced_by": str,
			}, "ids")},
		{Name: "set_summary", Description: "Set the short summary peers see for you.", InputSchema: obj(map[string]any{"summary": str}, "summary")},
		{Name: "set_role", Description: "Set your role description.", InputSchema: obj(map[string]any{"role": str}, "role")},
		{Name: "set_goal", Description: "Set your current goal/headline.", InputSchema: obj(map[string]any{"goal": str}, "goal")},
		{Name: "rename", Description: "Change your display name (never mutates your immutable agent_id).", InputSchema: obj(map[string]any{"name": str}, "name")},
		{Name: "sleep", Description: "Put yourself to sleep cleanly until needed again (saves an optional handoff note for your next fresh start).", InputSchema: obj(map[string]any{"handoff": str})},
		{Name: "clear_context", Description: "Stop this session and immediately restart fresh with your handoff notes and Start Context Pack.", InputSchema: obj(map[string]any{"notes": str})},
		{Name: "retire", Description: "Retire yourself (or a worker you hired) permanently once this turn ends.", InputSchema: obj(map[string]any{"agent": str, "handoff": str})},
		{Name: "rule", Description: "List active standing rules or propose a new one for owner approval.",
			InputSchema: obj(map[string]any{
				"action": map[string]any{"type": "string", "enum": []string{"list", "add"}}, "text": str,
			})},
		{Name: "propose_admin", Description: "Propose an owner-only administrative change (e.g. remove offline agent, change setting) for 1-tap Inbox approval.",
			InputSchema: obj(map[string]any{"action": str, "summary": str, "params": map[string]any{"type": "object"}}, "action", "summary")},
		{Name: "request_spawn", Description: "Ask the owner to start a new agent or worker in a folder.",
			InputSchema: obj(map[string]any{
				"dir": str, "purpose": str, "space": str, "name": str, "role": str, "worker": b,
				"cli": map[string]any{"type": "string", "enum": []string{"claude", "agy", "mcp"}},
			}, "dir", "purpose")},
		{Name: "schedule", Description: "Manage cron or one-off schedules (action: list | add | pause | resume | delete). Gated or start_if_offline schedules require owner Inbox approval.",
			InputSchema: obj(map[string]any{
				"action": map[string]any{"type": "string", "enum": []string{"list", "add", "pause", "resume", "delete"}},
				"id":     str, "name": str, "target": str, "cron_expr": str, "at_unix": map[string]any{"type": "integer"},
				"prompt": str, "prompt_file": str, "gate_cmd": str, "start_if_offline": b,
				"max_late_minutes": map[string]any{"type": "integer", "description": "Catch-up lateness limit in minutes (0 = default 60m, max 1440m / 24h)"},
			})},
		{Name: "search_decisions", Description: "Search past owner decisions and resolved Inbox items by keyword before asking the owner again.",
			InputSchema: obj(map[string]any{
				"query": str, "space": str, "limit": map[string]any{"type": "integer"},
			}, "query")},
	}
}

type rpcReq struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      any             `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type rpcResp struct {
	JSONRPC string    `json:"jsonrpc"`
	ID      any       `json:"id"`
	Result  any       `json:"result,omitempty"`
	Error   *rpcError `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// HandleRequest handles one JSON-RPC 2.0 MCP request on behalf of agentID (empty for anonymous/read-only).
func (s *Server) HandleRequest(ctx context.Context, agentID string, raw []byte) ([]byte, bool) {
	var req rpcReq
	if err := json.Unmarshal(raw, &req); err != nil {
		b, _ := json.Marshal(rpcResp{JSONRPC: "2.0", Error: &rpcError{Code: -32700, Message: "invalid json"}})
		return b, true
	}
	if req.ID == nil {
		return nil, false // JSON-RPC notification: no response
	}
	resp := rpcResp{JSONRPC: "2.0", ID: req.ID}
	switch req.Method {
	case "initialize":
		resp.Result = map[string]any{
			"protocolVersion": "2025-06-18",
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "crewbell", "version": version.Version},
		}
	case "ping":
		resp.Result = map[string]any{}
	case "tools/list":
		resp.Result = map[string]any{"tools": s.Tools()}
	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			resp.Error = &rpcError{Code: -32602, Message: "invalid params"}
		} else {
			txt, isErr := s.callTool(ctx, agentID, p.Name, p.Arguments)
			resp.Result = map[string]any{
				"content": []map[string]any{{"type": "text", "text": txt}},
				"isError": isErr,
			}
		}
	default:
		resp.Error = &rpcError{Code: -32601, Message: fmt.Sprintf("unknown method %q", req.Method)}
	}
	b, _ := json.Marshal(resp)
	return b, true
}

// ServeStdio runs the MCP server line-by-line over stdin/stdout.
func (s *Server) ServeStdio(ctx context.Context, agentID string, r io.Reader, w io.Writer) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if out, ok := s.HandleRequest(ctx, agentID, []byte(line)); ok {
			if _, err := fmt.Fprintf(w, "%s\n", out); err != nil {
				return err
			}
		}
	}
	return sc.Err()
}

func (s *Server) callTool(ctx context.Context, agentID, name string, args map[string]any) (string, bool) {
	strArg := func(k string) string {
		if v, ok := args[k]; ok && v != nil {
			return strings.TrimSpace(fmt.Sprint(v))
		}
		return ""
	}
	switch name {
	case "list_peers":
		space := ""
		if agentID != "" {
			if me, err := s.store.GetAgent(agentID); err == nil {
				space = me.Space
			}
		}
		peers, err := s.store.ListAgents(space)
		if err != nil {
			return "error listing peers: " + err.Error(), true
		}
		var lines []string
		for _, p := range peers {
			if p.ID == agentID {
				continue
			}
			extra := ""
			if p.Role != "" {
				extra += " | role: " + p.Role
			}
			if p.Branch != "" {
				extra += " | branch: " + p.Branch
			}
			lines = append(lines, fmt.Sprintf("- %s (%s): %s [%s]%s - %s", p.CanonicalName, p.ID, p.Cwd, p.Status, extra, p.Summary))
		}
		if len(lines) == 0 {
			return "No peers registered in this space.", false
		}
		return strings.Join(lines, "\n"), false

	case "set_summary":
		if agentID == "" {
			return "agent authentication required", true
		}
		if _, err := s.store.UpdateAgentFields(ctx, agentID, func(a *store.Agent) { a.Summary = strArg("summary") }); err != nil {
			return err.Error(), true
		}
		return "Summary updated.", false

	case "set_role":
		if agentID == "" {
			return "agent authentication required", true
		}
		if _, err := s.store.UpdateAgentFields(ctx, agentID, func(a *store.Agent) { a.Role = strArg("role") }); err != nil {
			return err.Error(), true
		}
		return "Role updated.", false

	case "set_goal":
		if agentID == "" {
			return "agent authentication required", true
		}
		if _, err := s.store.UpdateAgentFields(ctx, agentID, func(a *store.Agent) { a.Headline = strArg("goal") }); err != nil {
			return err.Error(), true
		}
		return "Goal updated.", false

	case "rename":
		if agentID == "" {
			return "agent authentication required", true
		}
		n := strArg("name")
		if n == "" {
			return "name is required", true
		}
		if _, err := s.store.UpdateAgentFields(ctx, agentID, func(a *store.Agent) { a.CanonicalName = n }); err != nil {
			return err.Error(), true
		}
		return fmt.Sprintf("Renamed to %s (id %s unchanged).", n, agentID), false

	case "update_task":
		tid := strArg("id")
		if tid == "" {
			return "task id is required", true
		}
		var note *store.TaskNote
		txt := strArg("note")
		if jira := strArg("jira"); jira != "" {
			txt = strings.TrimSpace(fmt.Sprintf("[Jira %s] %s", jira, txt))
		}
		if outs, ok := args["outputs"].(map[string]any); ok && len(outs) > 0 {
			raw, _ := json.Marshal(outs)
			txt = strings.TrimSpace(txt + " outputs=" + string(raw))
		}
		if txt != "" {
			note = &store.TaskNote{By: agentID, Text: txt}
		}
		t, err := s.store.UpdateTaskStatus(ctx, tid, strArg("status"), note)
		if err != nil {
			return err.Error(), true
		}
		if s.onTaskUpdate != nil {
			s.onTaskUpdate(ctx, t)
		}
		return fmt.Sprintf("Task %s is now %s.", t.ID, t.Status), false

	case "task":
		tid := strArg("id")
		if strArg("action") == "note" || (strArg("action") == "" && (strArg("text") != "" || strArg("jira") != "")) {
			blocked, _ := args["blocked"].(bool)
			txt := strArg("text")
			if jira := strArg("jira"); jira != "" {
				txt = strings.TrimSpace(fmt.Sprintf("[Jira %s] %s", jira, txt))
			}
			t, err := s.store.UpdateTaskStatus(ctx, tid, "", &store.TaskNote{By: agentID, Text: txt, Blocked: blocked})
			if err != nil {
				return err.Error(), true
			}
			return fmt.Sprintf("Note added to %s.", t.ID), false
		}
		t, err := s.store.GetTask(tid)
		if err != nil {
			return err.Error(), true
		}
		b, _ := json.MarshalIndent(t, "", "  ")
		return string(b), false

	case "rule":
		if strArg("action") == "add" && strArg("text") != "" {
			space := strings.ToLower(strings.TrimSpace(strArg("space")))
			proposerName := agentID
			if ag, gErr := s.store.GetAgent(agentID); gErr == nil {
				if ag.CanonicalName != "" {
					proposerName = ag.CanonicalName
				}
				if space == "" && strings.TrimSpace(ag.Space) != "" {
					space = strings.ToLower(strings.TrimSpace(ag.Space))
				}
			}
			if space == "" || space == "global" || space == "all" || space == "*" {
				space = "*"
			}
			r, err := s.store.CreateRule(ctx, store.Rule{Space: space, Text: strArg("text"), ProposedBy: agentID, Status: "pending"})
			if err != nil {
				return err.Error(), true
			}
			scopeLabel := "all spaces"
			if r.Space != "" && r.Space != "*" {
				scopeLabel = "space " + r.Space
			}
			it, _ := s.store.CreateInboxItem(ctx, store.InboxItem{
				Kind:    "rule_proposal",
				AgentID: agentID,
				Space:   r.Space,
				RefID:   r.ID,
				Title:   fmt.Sprintf("%s proposed rule %s (%s)", proposerName, r.ID, scopeLabel),
				Body:    r.Text,
				Options: []string{"Approve", "Reject"},
			})
			return fmt.Sprintf("Rule %s proposed for %s and waiting for owner approval in Inbox (%s).", r.ID, scopeLabel, it.ID), false
		}
		var rules []store.Rule
		var err error
		if agentID != "" {
			agentSpace := ""
			if ag, gErr := s.store.GetAgent(agentID); gErr == nil {
				agentSpace = strings.TrimSpace(ag.Space)
			}
			if agentSpace != "" {
				rules, err = s.store.ListRules(agentSpace, true)
			} else {
				var all []store.Rule
				all, err = s.store.ListRules("", true)
				if err == nil {
					for _, r := range all {
						if r.Space == "" || r.Space == "*" {
							rules = append(rules, r)
						}
					}
				}
			}
		} else {
			rules, err = s.store.ListRules("", true)
		}
		if err != nil {
			return err.Error(), true
		}
		if len(rules) == 0 {
			return "No active standing rules.", false
		}
		var out []string
		for _, r := range rules {
			out = append(out, fmt.Sprintf("- %s: %s", r.ID, r.Text))
		}
		return strings.Join(out, "\n"), false

	case "propose_admin":
		summary := strArg("summary")
		action := strArg("action")
		if action == "" || summary == "" {
			return "action and summary are required", true
		}
		payload, _ := json.Marshal(args)
		it, err := s.store.CreateInboxItem(ctx, store.InboxItem{
			Kind:        "proposal",
			AgentID:     agentID,
			Title:       summary,
			Body:        fmt.Sprintf("Proposed admin action: %s", action),
			PayloadJSON: string(payload),
		})
		if err != nil {
			return err.Error(), true
		}
		return fmt.Sprintf("Admin proposal %s queued for owner approval in Inbox.", it.ID), false

	case "send_message":
		if s.broker == nil {
			return "delivery broker not attached", true
		}
		text := strArg("text")
		if text == "" {
			return "text is required", true
		}
		fromName := agentID
		callerSpace := ""
		if a, err := s.store.GetAgent(agentID); err == nil {
			fromName = a.CanonicalName
			callerSpace = a.Space
		}
		to := strArg("to")
		toKind, toRef := "agent", to
		if strings.EqualFold(to, "user") || to == "" {
			toKind, toRef = "user", "user"
		} else if strings.HasPrefix(strings.ToLower(to), "space:") {
			toKind, toRef = "space", strings.TrimPrefix(to, "space:")
		} else {
			// Resolve peer by exact ID or canonical name, preferring live agents over held copies.
			resolved, err := s.store.ResolveAgentRef(to, callerSpace)
			if errors.Is(err, store.ErrAmbiguousAgent) {
				return err.Error(), true
			}
			if err == nil {
				toRef = resolved.ID
			}
		}
		expects, _ := args["expects_reply"].(bool)
		var opts []string
		if rawOpts, ok := args["options"].([]any); ok {
			for _, o := range rawOpts {
				opts = append(opts, fmt.Sprint(o))
			}
		}
		var files []string
		if rawFiles, ok := args["files"].([]any); ok {
			for _, f := range rawFiles {
				files = append(files, fmt.Sprint(f))
			}
		}
		if jira := strArg("jira"); jira != "" {
			text = fmt.Sprintf("[Jira %s] %s", jira, text)
		}
		wake := true
		if wv, ok := args["wake"].(bool); ok {
			wake = wv
		}
		taskID := strArg("task")
		kind := strArg("kind")
		if kind == "task" && toKind == "agent" && taskID == "" {
			space := "default"
			if a, err := s.store.GetAgent(toRef); err == nil && a.Space != "" {
				space = a.Space
			}
			title := strings.TrimSpace(strings.SplitN(text, "\n", 2)[0])
			if len(title) > 120 {
				title = title[:119] + "…"
			}
			if created, err := s.store.CreateTask(ctx, store.Task{
				Space:            space,
				Title:            title,
				OwnerAgentID:     toRef,
				RequesterAgentID: agentID,
				ParentID:         strArg("parent_task"),
			}); err == nil {
				taskID = created.ID
				text = fmt.Sprintf("[Task %s] %s", taskID, text)
			}
		}
		heldTarget := ""
		if toKind == "agent" {
			if targetAg, err := s.store.GetAgent(toRef); err == nil && targetAg.Status == "held" {
				heldTarget = targetAg.CanonicalName
				wake = false
			}
		}
		defaultVal := strArg("default")
		defaultAfterRaw := strArg("default_after")
		var defaultAt int64
		if defaultAfterRaw != "" {
			if defaultVal == "" {
				return "default is required when default_after is set", true
			}
			dur, pErr := parseDefaultAfterDuration(defaultAfterRaw)
			if pErr != nil {
				return pErr.Error(), true
			}
			if int64(dur.Seconds()) < store.MinDefaultDelaySeconds {
				return "inbox-safety policy: default_after must be at least 24h", true
			}
			defaultAt = time.Now().Unix() + int64(dur.Seconds())
		}
		sent, err := s.broker.Send(ctx, delivery.Message{
			FromAgentID:  agentID,
			FromName:     fromName,
			ToKind:       toKind,
			ToRef:        toRef,
			Kind:         kind,
			Text:         text,
			ExpectsReply: expects,
			ReplyTo:      strArg("reply_to"),
			TaskID:       taskID,
			Options:      opts,
			Files:        files,
			Wake:         wake,
			DefaultValue: defaultVal,
			DefaultAt:    defaultAt,
		})
		if err != nil {
			return err.Error(), true
		}
		if heldTarget != "" {
			return fmt.Sprintf("Queued (%s) for %s — %s is still on peerlink (held) and will not auto-start until released.", sent.ID, heldTarget, heldTarget), false
		}
		if taskID != "" {
			return fmt.Sprintf("Sent (%s) to %s (task %s).", sent.ID, to, taskID), false
		}
		return fmt.Sprintf("Sent (%s) to %s.", sent.ID, to), false

	case "close_thread":
		if s.broker == nil {
			return "delivery broker not attached", true
		}
		var ids []string
		if rawIDs, ok := args["ids"].([]any); ok {
			for _, x := range rawIDs {
				ids = append(ids, fmt.Sprint(x))
			}
		}
		closed, err := s.broker.CloseThreadsWithOptions(ctx, agentID, ids, delivery.CloseThreadOptions{
			Reason:     strArg("reason"),
			Outcome:    strArg("outcome"),
			ReplacedBy: strArg("replaced_by"),
		})
		if err != nil {
			return err.Error(), true
		}
		return fmt.Sprintf("Closed: %s.", strings.Join(closed, ", ")), false

	case "sleep":
		if agentID == "" {
			return "agent authentication required", true
		}
		handoff := strArg("handoff")
		if s.onAgentSleep != nil {
			go s.onAgentSleep(context.Background(), agentID, handoff)
		}
		if handoff != "" {
			return "Handoff recorded; putting session to sleep cleanly.", false
		}
		return "Putting session to sleep cleanly.", false

	case "clear_context":
		if agentID == "" {
			return "agent authentication required", true
		}
		notes := strArg("notes")
		if notes != "" {
			_, _ = s.store.CreateHandoff(ctx, store.AgentHandoff{
				AgentID: agentID, Reason: "clear_context", Source: "agent_written", Summary: notes,
			})
		}
		if s.onClearContext != nil {
			go s.onClearContext(context.Background(), agentID, notes)
		}
		return "Context cleared; restarting fresh immediately with your handoff notes and Start Context Pack.", false

	case "retire":
		if s.identity == nil || agentID == "" {
			return "agent authentication required", true
		}
		if handoff := strArg("handoff"); handoff != "" {
			_, _ = s.store.CreateHandoff(ctx, store.AgentHandoff{
				AgentID: agentID, Reason: "agent_retire", Source: "agent_written", Summary: handoff,
			})
		}
		target := strArg("agent")
		if target == "" || target == agentID {
			if err := s.identity.Retire(ctx, agentID); err != nil {
				return err.Error(), true
			}
			return "Retired cleanly.", false
		}
		a, err := s.store.GetAgent(target)
		if err != nil || a.HiredBy != agentID {
			return "an agent may only retire itself or a worker it hired", true
		}
		if err := s.identity.Retire(ctx, target); err != nil {
			return err.Error(), true
		}
		return fmt.Sprintf("Retired worker %s.", target), false

	case "request_spawn":
		dir, purpose := strArg("dir"), strArg("purpose")
		if dir == "" || purpose == "" {
			return "dir and purpose are required", true
		}
		payload, _ := json.Marshal(map[string]any{
			"dir": dir, "purpose": purpose, "space": strArg("space"), "name": strArg("name"),
			"role": strArg("role"), "cli_kind": strArg("cli"), "by": agentID,
		})
		it, err := s.store.CreateInboxItem(ctx, store.InboxItem{
			Kind: "spawn", AgentID: agentID, Space: strArg("space"),
			Title: fmt.Sprintf("Start %s in %s", strArg("name"), dir), Body: purpose,
			PayloadJSON: string(payload), Options: []string{"Approve & Launch", "Deny"},
		})
		if err != nil {
			return err.Error(), true
		}
		return fmt.Sprintf("Spawn request %s queued in Inbox for owner approval.", it.ID), false

	case "schedule":
		act := strings.ToLower(strArg("action"))
		if act == "" || act == "list" {
			list, err := s.store.ListSchedules("")
			if err != nil {
				return err.Error(), true
			}
			if len(list) == 0 {
				return "No schedules configured.", false
			}
			var lines []string
			for _, sc := range list {
				spec := sc.CronExpr
				if sc.Kind == "at" {
					spec = fmt.Sprintf("at:%d", sc.AtUnix)
				}
				lines = append(lines, fmt.Sprintf("- %s (%s): %s [%s, enabled=%v, approval=%s]", sc.ID, sc.Name, spec, sc.TargetName, sc.Enabled, sc.ApprovalStatus))
			}
			return strings.Join(lines, "\n"), false
		}
		switch act {
		case "add":
			target := strArg("target")
			space := "default"
			cwd := ""
			if agentID != "" {
				if me, err := s.store.GetAgent(agentID); err == nil {
					space = me.Space
					cwd = me.Cwd
					if target == "" {
						target = me.ID
					}
				}
			}
			gate := strArg("gate_cmd")
			startOff, _ := args["start_if_offline"].(bool)
			var atUnix int64
			if v, ok := args["at_unix"].(float64); ok {
				atUnix = int64(v)
			}
			var maxLate int
			if v, ok := args["max_late_minutes"].(float64); ok {
				maxLate = int(v)
			}
			needsApproval := gate != "" || startOff
			approval := "approved"
			enabled := true
			if needsApproval {
				approval = "pending_approval"
				enabled = false
			}
			sc, err := s.store.CreateSchedule(ctx, store.Schedule{
				Name: strArg("name"), Space: space, TargetAgentID: target, TargetName: target, Cwd: cwd,
				CronExpr: strArg("cron_expr"), AtUnix: atUnix, Prompt: strArg("prompt"), PromptFile: strArg("prompt_file"),
				GateCmd: gate, StartIfOffline: startOff, MaxLateMinutes: maxLate, Enabled: enabled, ApprovalStatus: approval, CreatedBy: agentID,
			})
			if err != nil {
				return err.Error(), true
			}
			if needsApproval {
				reqName := agentID
				if ag, err := s.store.GetAgent(agentID); err == nil && ag.CanonicalName != "" {
					reqName = ag.CanonicalName
				}
				summary := strings.TrimSpace(sc.Name)
				if pl := strings.TrimSpace(sc.Prompt); pl != "" {
					if idx := strings.IndexAny(pl, "\r\n"); idx >= 0 {
						pl = strings.TrimSpace(pl[:idx])
					}
					if len([]rune(pl)) > 90 {
						pl = string([]rune(pl)[:89]) + "…"
					}
					summary = pl
				}
				when := fmt.Sprintf("cron %q (local time)", sc.CronExpr)
				if sc.Kind == "at" && sc.AtUnix > 0 {
					when = "once at " + time.Unix(sc.AtUnix, 0).Local().Format("2006-01-02 15:04 MST")
				}
				var parts []string
				parts = append(parts, fmt.Sprintf("Requested by: %s (%s)", reqName, agentID))
				parts = append(parts, fmt.Sprintf("Runs: %s", when))
				if summary != "" {
					parts = append(parts, fmt.Sprintf("Summary: %s", summary))
				}
				if startOff {
					parts = append(parts, "Wakes agent if sleeping.")
				}
				if gate != "" {
					parts = append(parts, "Includes a pre-run gate check.")
				}
				it, _ := s.store.CreateInboxItem(ctx, store.InboxItem{
					Kind: "schedule_approval", AgentID: agentID, Space: space, RefID: sc.ID,
					Title:   fmt.Sprintf("%s wants to schedule %s: %s", reqName, sc.ID, summary),
					Body:    strings.Join(parts, "\n"),
					Options: []string{"Approve", "Deny"},
				})
				return fmt.Sprintf("Schedule %s created (paused) and queued in Inbox (%s) for owner approval.", sc.ID, it.ID), false
			}
			return fmt.Sprintf("Schedule %s created and enabled.", sc.ID), false
		case "pause", "resume":
			id := strArg("id")
			if id == "" {
				return "id is required", true
			}
			if errMsg := s.checkScheduleManagePermission(agentID, id); errMsg != "" {
				return errMsg, true
			}
			en := act == "resume"
			if _, err := s.store.UpdateSchedule(ctx, id, func(sc *store.Schedule) { sc.Enabled = en }); err != nil {
				return err.Error(), true
			}
			return fmt.Sprintf("Schedule %s %sd.", id, act), false
		case "delete":
			id := strArg("id")
			if id == "" {
				return "id is required", true
			}
			if errMsg := s.checkScheduleManagePermission(agentID, id); errMsg != "" {
				return errMsg, true
			}
			if err := s.store.DeleteSchedule(ctx, id); err != nil {
				return err.Error(), true
			}
			return fmt.Sprintf("Schedule %s deleted.", id), false
		default:
			return "unknown schedule action (list|add|pause|resume|delete)", true
		}

	case "search_decisions":
		q := strArg("query")
		if q == "" {
			return "query is required", true
		}
		limit := 20
		if v, ok := args["limit"].(float64); ok && int(v) > 0 && int(v) <= 50 {
			limit = int(v)
		}
		hits, err := s.store.SearchInbox(store.InboxSearchFilter{
			Tab:   "decisions",
			Query: q,
			Space: strArg("space"),
			Limit: limit,
		})
		if err != nil {
			return "search failed: " + err.Error(), true
		}
		if len(hits) == 0 {
			return fmt.Sprintf("No past decisions matched %q.", q), false
		}
		var sb strings.Builder
		for _, h := range hits {
			ts := time.Unix(h.Item.ResolvedAt, 0).UTC().Format("2006-01-02")
			if h.Item.ResolvedAt == 0 {
				ts = time.Unix(h.Item.CreatedAt, 0).UTC().Format("2006-01-02")
			}
			taskNote := ""
			if h.TaskID != "" {
				taskNote = fmt.Sprintf(" [task %s]", h.TaskID)
			}
			sb.WriteString(fmt.Sprintf("- %s (%s, %s%s): %s -> Decision: %s\n",
				h.Item.ID, ts, h.Item.Space, taskNote, h.Item.Title, h.Item.Resolution))
		}
		return strings.TrimSpace(sb.String()), false

	default:
		return fmt.Sprintf("unknown tool %q", name), true
	}
}

// parseDefaultAfterDuration parses durations like "24h", "48h", "2d", "3d", or "1d12h".
func parseDefaultAfterDuration(raw string) (time.Duration, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return 0, fmt.Errorf("default_after is empty")
	}
	if idx := strings.IndexByte(s, 'd'); idx > 0 && !strings.ContainsAny(s[:idx], "hms") {
		nStr := strings.TrimSpace(s[:idx])
		var days float64
		if _, err := fmt.Sscanf(nStr, "%f", &days); err != nil || days <= 0 {
			return 0, fmt.Errorf("invalid default_after %q (use e.g. 24h, 2d, or 1d12h)", raw)
		}
		total := time.Duration(days * float64(24*time.Hour))
		rest := strings.TrimSpace(s[idx+1:])
		if rest != "" {
			extra, err := time.ParseDuration(rest)
			if err != nil || extra < 0 {
				return 0, fmt.Errorf("invalid default_after %q (use e.g. 24h, 2d, or 1d12h)", raw)
			}
			total += extra
		}
		return total, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("invalid default_after %q (use e.g. 24h, 2d, or 1d12h)", raw)
	}
	return d, nil
}

// checkScheduleManagePermission enforces that only the schedule's target agent,
// creator, space lead, or owner (agentID == "") may pause, resume, or delete it.
func (s *Server) checkScheduleManagePermission(agentID, schedID string) string {
	if strings.TrimSpace(agentID) == "" {
		return "" // owner
	}
	sc, err := s.store.GetSchedule(schedID)
	if errors.Is(err, store.ErrNotFound) {
		return "schedule not found"
	}
	if err != nil {
		return err.Error()
	}
	if sc.TargetAgentID == agentID || sc.CreatedBy == agentID {
		return ""
	}
	if spaces, err := s.store.ListSpaces(); err == nil {
		for _, sp := range spaces {
			if strings.EqualFold(sp.Name, sc.Space) && sp.LeadAgent == agentID {
				return ""
			}
		}
	}
	return fmt.Sprintf("permission denied: only the target agent, space lead, or owner may modify schedule %s", sc.ID)
}
