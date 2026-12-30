package ondemand

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/crewbell/crewbell/internal/store"
)

const (
	DefaultDayEndCutoff  = "03:30"
	DefaultMaxLiveAgents = 12
	MinIdleTimeoutHours  = 2
	DefaultContextLimit  = 120000
	MaxContextPackChars  = 2400
)

// ValidRunStyle reports whether s is one of Crewbell's five supported run styles.
func ValidRunStyle(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "workday", "always-on", "wake-on-message", "scheduled", "one-shot":
		return true
	default:
		return false
	}
}

// ParseHHMM parses "HH:MM" (24-hour clock). Falls back to 03:30 on invalid input.
func ParseHHMM(hhmm string) (int, int, bool) {
	parts := strings.Split(strings.TrimSpace(hhmm), ":")
	if len(parts) != 2 {
		return 3, 30, false
	}
	h, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 3, 30, false
	}
	return h, m, true
}

// WorkdayKey returns the cutoff-adjusted workday date ("YYYY-MM-DD") in t's timezone.
// Example: with cutoff "03:30", 2026-12-23 01:00 belongs to workday "2026-12-22".
func WorkdayKey(t time.Time, cutoffHHMM string) string {
	ch, cm, ok := ParseHHMM(cutoffHHMM)
	if !ok {
		ch, cm = 3, 30
	}
	if t.Hour() < ch || (t.Hour() == ch && t.Minute() < cm) {
		return t.AddDate(0, 0, -1).Format("2006-01-02")
	}
	return t.Format("2006-01-02")
}

// ChooseLaunchMode decides between "resume" (same conversation) and "fresh" (new conversation + Start Context Pack).
func ChooseLaunchMode(a store.Agent, now time.Time, cutoffHHMM string, forceFresh bool) string {
	if forceFresh || strings.TrimSpace(a.LastConversationID) == "" {
		return "fresh"
	}
	if a.LastSessionDay != "" && a.LastSessionDay != WorkdayKey(now, cutoffHHMM) {
		return "fresh"
	}
	limit := a.ContextLimitTokens
	if limit <= 0 {
		limit = DefaultContextLimit
	}
	if a.ContextTokens >= limit {
		return "fresh"
	}
	return "resume"
}

// NeedsAgentHandoff reports whether sleeping this agent should ask for an agent-written handoff
// (true when the next start will be fresh; false for mid-day resume sleeps where a fast snapshot suffices).
func NeedsAgentHandoff(a store.Agent, reason string, now time.Time, cutoffHHMM string) bool {
	switch reason {
	case "day_end", "one_shot":
		return true
	}
	return ChooseLaunchMode(a, now, cutoffHHMM, false) == "fresh"
}

// BuildContextPack assembles a deterministic, compact Start Context Pack for fresh agent launches.
func BuildContextPack(st *store.Store, a store.Agent) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Start Context Pack for %s (%s)\n", a.CanonicalName, a.ID)
	fmt.Fprintf(&b, "- Space: %s | Run style: %s\n", a.Space, a.RunStyle)
	if a.Role != "" {
		fmt.Fprintf(&b, "- Role: %s\n", a.Role)
	}
	if a.Summary != "" {
		fmt.Fprintf(&b, "- Summary: %s\n", a.Summary)
	}

	// Project notes from space description + optional <cwd>/CREWBELL.md excerpt.
	var notes []string
	if sp, err := st.GetSpace(a.Space); err == nil && strings.TrimSpace(sp.Description) != "" {
		notes = append(notes, strings.TrimSpace(sp.Description))
	}
	if a.Cwd != "" {
		if raw, err := os.ReadFile(filepath.Join(a.Cwd, "CREWBELL.md")); err == nil {
			txt := strings.TrimSpace(string(raw))
			if len(txt) > 600 {
				txt = txt[:599] + "…"
			}
			if txt != "" {
				notes = append(notes, txt)
			}
		}
	}
	if len(notes) > 0 {
		b.WriteString("\n## Project Notes\n")
		b.WriteString(strings.Join(notes, "\n"))
		b.WriteString("\n")
	}

	// Open / in-progress tasks owned by this agent.
	if tasks, err := st.ListTasks(a.Space); err == nil {
		var mine []store.Task
		for _, t := range tasks {
			if t.OwnerAgentID == a.ID && (t.Status == "open" || t.Status == "in_progress") {
				mine = append(mine, t)
			}
		}
		if len(mine) > 0 {
			b.WriteString("\n## Open Tasks\n")
			for _, t := range mine {
				note := ""
				if len(t.Notes) > 0 {
					note = " — " + t.Notes[len(t.Notes)-1].Text
				}
				fmt.Fprintf(&b, "- %s [%s]: %s%s\n", t.ID, t.Status, t.Title, note)
			}
		}
	}

	// Latest handoff note.
	if h, err := st.LatestHandoff(a.ID); err == nil && strings.TrimSpace(h.Summary) != "" {
		ts := time.Unix(h.CreatedAt, 0).Format("2006-01-02 15:04")
		fmt.Fprintf(&b, "\n## Last Handoff (%s · %s · %s)\n%s\n", ts, h.Reason, h.Source, strings.TrimSpace(h.Summary))
	}

	// Active standing rules.
	if rules, err := st.ListRules(a.Space, true); err == nil && len(rules) > 0 {
		b.WriteString("\n## Active Rules\n")
		for _, r := range rules {
			fmt.Fprintf(&b, "- %s: %s\n", r.ID, r.Text)
		}
	}

	out := strings.TrimSpace(b.String())
	return trimRunes(out, MaxContextPackChars)
}

func trimRunes(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	if maxRunes <= 1 {
		return "…"
	}
	return string(r[:maxRunes-1]) + "…"
}

const MaxTurnContextChars = 1800

// BuildTurnContext assembles a compact per-session / per-turn context injection
// (standing rules, space & role, open threads owed/waiting, open tasks, and live roster)
// so resumed agents never lose sight of rules or open threads.
func BuildTurnContext(st *store.Store, a store.Agent) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[Crewbell Context] %s (%s) | space: %s", a.CanonicalName, a.ID, a.Space)
	if a.Role != "" {
		fmt.Fprintf(&b, " | role: %s", a.Role)
	}
	b.WriteString("\n")

	if rules, err := st.ListRules(a.Space, true); err == nil && len(rules) > 0 {
		b.WriteString("Standing rules:\n")
		for _, r := range rules {
			fmt.Fprintf(&b, "- %s: %s\n", r.ID, r.Text)
		}
	}

	if owed, waiting, err := st.ListOpenThreads(a.ID); err == nil {
		if len(owed) > 0 {
			b.WriteString("You owe a reply:\n")
			for _, th := range owed {
				fmt.Fprintf(&b, "- cb:%s from %s: %s\n", th.ID, th.FromName, trimRunes(th.Text, 120))
			}
		}
		if len(waiting) > 0 {
			b.WriteString("Waiting on:\n")
			for _, th := range waiting {
				fmt.Fprintf(&b, "- cb:%s to %s: %s\n", th.ID, th.ToRef, trimRunes(th.Text, 120))
			}
		}
	}

	if tasks, err := st.ListTasks(a.Space); err == nil {
		var mine []string
		for _, t := range tasks {
			if t.OwnerAgentID == a.ID && (t.Status == "open" || t.Status == "in_progress") {
				mine = append(mine, fmt.Sprintf("%s [%s]: %s", t.ID, t.Status, t.Title))
			}
		}
		if len(mine) > 0 {
			b.WriteString("Open tasks: " + strings.Join(mine, "; ") + "\n")
		}
	}

	if peers, err := st.ListAgents(a.Space); err == nil {
		var roster []string
		for _, p := range peers {
			if p.ID == a.ID {
				continue
			}
			roster = append(roster, fmt.Sprintf("%s (%s:%s)", p.CanonicalName, p.ID, p.Status))
		}
		if len(roster) > 0 {
			b.WriteString("Peers: " + strings.Join(roster, ", ") + "\n")
		}
	}

	out := strings.TrimSpace(b.String())
	return trimRunes(out, MaxTurnContextChars)
}

// ParseClaudeTranscriptUsage reads a Claude Code JSONL transcript and returns:
//   - contextTokens: last assistant message's input_tokens + cache_read_input_tokens + cache_creation_input_tokens (exact current context)
//   - totalIn, totalOut: cumulative token usage across all assistant messages in the transcript
func ParseClaudeTranscriptUsage(path string) (contextTokens, totalIn, totalOut int64, ok bool) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, 0, false
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var entry struct {
			Type    string `json:"type"`
			Message struct {
				Role  string `json:"role"`
				Usage struct {
					InputTokens              int64 `json:"input_tokens"`
					CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
					CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
					OutputTokens             int64 `json:"output_tokens"`
				} `json:"usage"`
			} `json:"message"`
		}
		if json.Unmarshal([]byte(line), &entry) != nil {
			continue
		}
		u := entry.Message.Usage
		ctxTok := u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens
		if ctxTok == 0 && u.OutputTokens == 0 {
			continue
		}
		if entry.Type == "assistant" || entry.Message.Role == "assistant" {
			contextTokens = ctxTok
			totalIn += ctxTok
			totalOut += u.OutputTokens
			ok = true
		}
	}
	return contextTokens, totalIn, totalOut, ok
}

// SampleProcessTreeRAMMB returns approximate RSS/WorkingSet in MB for pid and its direct/descendant processes.
// Returns 0 if pid <= 0 or sampling fails (never errors out the Cost endpoint).
func SampleProcessTreeRAMMB(pid int) int {
	if pid <= 0 {
		return 0
	}
	if runtime.GOOS == "windows" {
		script := fmt.Sprintf(
			`$p=Get-CimInstance Win32_Process | Select-Object ProcessId,ParentProcessId,WorkingSetSize;`+
				`$seen=@{%d=$true};$changed=$true;`+
				`while($changed){$changed=$false;foreach($x in $p){if($seen[$x.ParentProcessId] -and -not $seen[$x.ProcessId]){$seen[$x.ProcessId]=$true;$changed=$true}}};`+
				`$sum=($p | Where-Object {$seen[$_.ProcessId]} | Measure-Object -Property WorkingSetSize -Sum).Sum;`+
				`[int]([math]::Round([double]$sum / 1MB))`, pid)
		cmd := exec.Command("powershell", "-NoProfile", "-Command", script)
		hideChildWindow(cmd)
		out, err := cmd.Output()
		if err != nil {
			return 0
		}
		n, _ := strconv.Atoi(strings.TrimSpace(string(out)))
		return n
	}
	// Unix best-effort fallback for pid itself.
	out, err := exec.Command("ps", "-o", "rss=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return 0
	}
	kb, _ := strconv.Atoi(strings.TrimSpace(string(out)))
	return (kb + 512) / 1024
}
