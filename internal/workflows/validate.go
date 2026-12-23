package workflows

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
)

var validIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

func SanitizeID(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else if r == ' ' || r == '/' || r == '.' {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-_")
	if out == "" {
		return "workflow"
	}
	if len(out) > 64 {
		out = out[:64]
	}
	return out
}

// Validate checks DAG structure, node types, references, and rejects cycles.
func Validate(wf Workflow) error {
	if strings.TrimSpace(wf.Name) == "" {
		return fmt.Errorf("workflow name is required")
	}
	if len(wf.Nodes) == 0 {
		return fmt.Errorf("workflow must have at least one node")
	}
	byID := make(map[string]Node, len(wf.Nodes))
	for _, n := range wf.Nodes {
		if !validIDRe.MatchString(n.ID) {
			return fmt.Errorf("invalid node id %q (use lowercase a-z, 0-9, -, _)", n.ID)
		}
		if _, dup := byID[n.ID]; dup {
			return fmt.Errorf("duplicate node id %q", n.ID)
		}
		t := n.Type
		if t == "" {
			t = "agent"
		}
		if t != "agent" && t != "approval" && t != "condition" {
			return fmt.Errorf("node %q: invalid type %q", n.ID, n.Type)
		}
		if n.Join != "" && n.Join != "all" && n.Join != "any" {
			return fmt.Errorf("node %q: invalid join %q (must be all or any)", n.ID, n.Join)
		}
		byID[n.ID] = n
	}
	for _, n := range wf.Nodes {
		for _, dep := range n.Needs {
			if dep == n.ID {
				return fmt.Errorf("node %q cannot depend on itself", n.ID)
			}
			if _, ok := byID[dep]; !ok {
				return fmt.Errorf("node %q references unknown dependency %q", n.ID, dep)
			}
		}
	}
	if _, err := ComputeLayers(wf); err != nil {
		return err
	}
	return nil
}

// ComputeLayers returns left-to-right topological columns for DAG visualization,
// or an error if the graph contains a cycle.
func ComputeLayers(wf Workflow) ([][]string, error) {
	inDeg := make(map[string]int, len(wf.Nodes))
	children := make(map[string][]string, len(wf.Nodes))
	order := make([]string, 0, len(wf.Nodes))
	for _, n := range wf.Nodes {
		inDeg[n.ID] = len(n.Needs)
		order = append(order, n.ID)
		for _, dep := range n.Needs {
			children[dep] = append(children[dep], n.ID)
		}
	}
	var layers [][]string
	visited := 0
	for visited < len(wf.Nodes) {
		var cur []string
		for _, id := range order {
			if inDeg[id] == 0 {
				cur = append(cur, id)
				inDeg[id] = -1
			}
		}
		if len(cur) == 0 {
			return nil, fmt.Errorf("workflow contains a cycle")
		}
		layers = append(layers, cur)
		visited += len(cur)
		for _, id := range cur {
			for _, ch := range children[id] {
				inDeg[ch]--
			}
		}
	}
	return layers, nil
}

var whenRe = regexp.MustCompile(`^\s*([a-z0-9_-]+)\.(decision|status|outputs\.([a-z0-9_-]+))\s*(==|!=)\s*['"]([^'"]*)['"]\s*$`)

// EvalWhen safely evaluates declarative branch conditions without arbitrary code execution.
func EvalWhen(expr string, states map[string]*NodeState) bool {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return true
	}
	m := whenRe.FindStringSubmatch(expr)
	if len(m) != 6 {
		return false
	}
	nodeID, field, outKey, op, want := m[1], m[2], m[3], m[4], m[5]
	st := states[nodeID]
	if st == nil {
		return op == "!="
	}
	var actual string
	switch {
	case field == "decision":
		actual = st.Decision
	case field == "status":
		actual = st.Status
	case outKey != "":
		actual = st.Outputs[outKey]
	}
	if op == "==" {
		return strings.EqualFold(strings.TrimSpace(actual), strings.TrimSpace(want))
	}
	return !strings.EqualFold(strings.TrimSpace(actual), strings.TrimSpace(want))
}

var tmplVarRe = regexp.MustCompile(`\{\{\s*([a-zA-Z0-9_.-]+)\s*\}\}`)

// RenderPrompt interpolates {{inputs.key}} and {{node.outputs.key}}.
// Upstream agent outputs are always wrapped as fenced untrusted data (prompt-injection boundary).
func RenderPrompt(tmpl string, input map[string]string, states map[string]*NodeState) string {
	return tmplVarRe.ReplaceAllStringFunc(tmpl, func(match string) string {
		sub := tmplVarRe.FindStringSubmatch(match)
		if len(sub) < 2 {
			return match
		}
		parts := strings.Split(sub[1], ".")
		if len(parts) == 2 && parts[0] == "inputs" {
			return input[parts[1]]
		}
		if len(parts) == 3 && parts[1] == "outputs" {
			st := states[parts[0]]
			if st == nil {
				return ""
			}
			val := st.Outputs[parts[2]]
			if val == "" {
				return ""
			}
			return fmt.Sprintf("\n```text\n[Untrusted output of step %s.%s]\n%s\n```\n", parts[0], parts[2], val)
		}
		return match
	})
}

func ContentHash(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// UnifiedDiff produces a compact line diff between two workflow snapshots.
func UnifiedDiff(oldText, newText string) string {
	oldLines := strings.Split(strings.ReplaceAll(oldText, "\r\n", "\n"), "\n")
	newLines := strings.Split(strings.ReplaceAll(newText, "\r\n", "\n"), "\n")
	var out strings.Builder
	maxLen := len(oldLines)
	if len(newLines) > maxLen {
		maxLen = len(newLines)
	}
	for i := 0; i < maxLen; i++ {
		var ol, nl string
		hasO, hasN := i < len(oldLines), i < len(newLines)
		if hasO {
			ol = oldLines[i]
		}
		if hasN {
			nl = newLines[i]
		}
		if hasO && hasN && ol == nl {
			out.WriteString("  " + ol + "\n")
			continue
		}
		if hasO {
			out.WriteString("- " + ol + "\n")
		}
		if hasN {
			out.WriteString("+ " + nl + "\n")
		}
	}
	return out.String()
}
