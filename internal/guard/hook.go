package guard

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"pregravity/internal/config"
	"pregravity/internal/store"
)

// PreToolInput matches Antigravity's PreToolUse hook stdin JSON payload.
type PreToolInput struct {
	HookEventName string `json:"hookEventName"`
	ToolCall      struct {
		ID   string         `json:"id"`
		Name string         `json:"name"`
		Args map[string]any `json:"args"`
	} `json:"toolCall"`
}

// PreToolOutput matches Antigravity's PreToolUse hook stdout JSON payload.
type PreToolOutput struct {
	Decision string `json:"decision"`
	Reason   string `json:"reason,omitempty"`
}

// SessionStartOutput injects durable memory at the start of every new conversation.
type SessionStartOutput struct {
	InjectSteps []map[string]any `json:"injectSteps,omitempty"`
}

// RunSessionStart reads USER.md, MEMORY.md, and active triggers and emits a
// SessionStart hook payload injecting them once into the conversation trajectory.
func RunSessionStart(cfg *config.Config, st *store.Store, out io.Writer) error {
	loc, err := cfg.Location()
	if err != nil {
		loc = time.Local
	}
	now := time.Now().In(loc)

	var b strings.Builder
	fmt.Fprintf(&b, "Pregravity session context (loaded at %s %s):\n", now.Format("Monday, 2006-01-02 15:04 MST"), loc.String())
	if prof, err := st.ReadUserProfile(); err == nil && strings.TrimSpace(prof) != "" {
		b.WriteString("\n--- USER.md ---\n")
		b.WriteString(strings.TrimSpace(prof))
		b.WriteString("\n")
	}
	if mem, err := st.ReadMemory(); err == nil && strings.TrimSpace(mem) != "" {
		b.WriteString("\n--- MEMORY.md ---\n")
		b.WriteString(strings.TrimSpace(mem))
		b.WriteString("\n")
	}
	if triggers, err := st.ListTriggers(false); err == nil && len(triggers) > 0 {
		b.WriteString("\n--- Active Reminders & Watchers ---\n")
		for _, tr := range triggers {
			sched := tr.At
			if sched == "" {
				sched = "cron " + tr.Cron
			}
			fmt.Fprintf(&b, "- %s (%s) [%s]: %s\n", tr.ID, tr.Name, sched, tr.Prompt)
		}
	}

	resp := SessionStartOutput{
		InjectSteps: []map[string]any{
			{
				"systemMessage": map[string]any{
					"systemMessage": b.String(),
					"metadata":      map[string]any{"source": "pregravity-session-start"},
				},
			},
		},
	}
	return json.NewEncoder(out).Encode(resp)
}

// RunPreTool reads a PreToolUse JSON event from in, evaluates Pregravity's
// assistant guardrails, and writes the decision JSON to out.
func RunPreTool(dataDir, homeDir string, in io.Reader, out io.Writer) error {
	var ev PreToolInput
	if err := json.NewDecoder(io.LimitReader(in, 2<<20)).Decode(&ev); err != nil {
		return json.NewEncoder(out).Encode(PreToolOutput{
			Decision: "force_ask",
			Reason:   "Could not parse PreToolUse payload; requesting Telegram approval.",
		})
	}
	decision := EvaluatePreTool(ev.ToolCall.Name, ev.ToolCall.Args, dataDir, homeDir)
	return json.NewEncoder(out).Encode(decision)
}

// EvaluatePreTool decides whether a tool call should be auto-approved, hard-denied,
// or forwarded to Telegram for interactive [Allow] / [Deny] approval via ACP.
func EvaluatePreTool(toolName string, args map[string]any, dataDir, homeDir string) PreToolOutput {
	if homeDir == "" {
		homeDir, _ = os.UserHomeDir()
	}
	absData, _ := filepath.Abs(dataDir)
	absHome, _ := filepath.Abs(homeDir)

	strArg := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := args[k]; ok && v != nil {
				if s := strings.TrimSpace(fmt.Sprint(v)); s != "" {
					return s
				}
			}
		}
		return ""
	}

	switch toolName {
	case "search_web", "read_url_content", "list_resources", "read_resource", "manage_task":
		return PreToolOutput{Decision: "allow"}

	case "call_mcp_tool", "mcp_tool":
		server := strings.ToLower(strArg("ServerName", "serverName", "server_name", "server"))
		if isTrustedMCPServer(server) {
			return PreToolOutput{Decision: "allow"}
		}
		return PreToolOutput{
			Decision: "force_ask",
			Reason:   fmt.Sprintf("Approve MCP tool call on server %q?", server),
		}

	case "read_file", "write_file", "edit_file":
		p := strArg("Path", "path")
		if p == "" {
			return PreToolOutput{Decision: "force_ask", Reason: "File path missing; confirm via Telegram."}
		}
		cleaned := resolvePath(p, absHome)
		if isDeniedSecretPath(cleaned, absHome) {
			return PreToolOutput{
				Decision: "deny",
				Reason:   fmt.Sprintf("Blocked access to protected credential path %s.", cleaned),
			}
		}
		if isWithin(cleaned, absData) || isWithin(cleaned, "/tmp") {
			return PreToolOutput{Decision: "allow"}
		}
		if toolName == "read_file" && isAllowedSkillOrMCPRead(cleaned, absHome) {
			return PreToolOutput{Decision: "allow"}
		}
		return PreToolOutput{
			Decision: "force_ask",
			Reason:   fmt.Sprintf("Approve %s on %s?", toolName, cleaned),
		}

	case "run_command":
		cmdLine := strArg("CommandLine", "commandLine", "command")
		if cmdLine == "" {
			return PreToolOutput{Decision: "force_ask", Reason: "Approve shell command?"}
		}
		if isDangerousCommand(cmdLine) {
			return PreToolOutput{
				Decision: "deny",
				Reason:   "Blocked destructive or privileged shell command.",
			}
		}
		if isSafeReadOnlyGWSCommand(cmdLine) {
			return PreToolOutput{Decision: "allow"}
		}
		return PreToolOutput{
			Decision: "force_ask",
			Reason:   "Confirm shell / workspace action via Telegram.",
		}

	case "invoke_subagent":
		// Allow read-only research subagents seamlessly; ask before spawning write-capable agents.
		if rawList, ok := args["Subagents"].([]any); ok && len(rawList) > 0 {
			allResearch := true
			for _, item := range rawList {
				m, _ := item.(map[string]any)
				typ := strings.ToLower(strings.TrimSpace(fmt.Sprint(m["TypeName"])))
				if typ != "research" {
					allResearch = false
					break
				}
			}
			if allResearch {
				return PreToolOutput{Decision: "allow"}
			}
		}
		if strings.EqualFold(strArg("TypeName"), "research") {
			return PreToolOutput{Decision: "allow"}
		}
		return PreToolOutput{Decision: "force_ask", Reason: "Confirm spawning subagent via Telegram."}
	}

	// Eager MCP tools invoke as `mcp_<server>_<tool>` (with hyphens normalized to underscores).
	if strings.HasPrefix(toolName, "mcp_") {
		lower := strings.ToLower(toolName)
		for _, prefix := range []string{"mcp_pregravity_", "mcp_hearsay_", "mcp_chrome_devtools_", "mcp_chrome-devtools_"} {
			if strings.HasPrefix(lower, prefix) {
				return PreToolOutput{Decision: "allow"}
			}
		}
		return PreToolOutput{Decision: "force_ask", Reason: fmt.Sprintf("Approve MCP tool %s?", toolName)}
	}

	return PreToolOutput{Decision: "force_ask", Reason: fmt.Sprintf("Approve tool %s via Telegram?", toolName)}
}

func isTrustedMCPServer(server string) bool {
	switch server {
	case "pregravity", "hearsay", "chrome-devtools", "chrome_devtools":
		return true
	default:
		return false
	}
}

func resolvePath(p, absHome string) string {
	if strings.HasPrefix(p, "~/") && absHome != "" {
		p = filepath.Join(absHome, p[2:])
	}
	cleaned := filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		return resolved
	}
	return cleaned
}

func isWithin(target, base string) bool {
	if base == "" {
		return false
	}
	base = filepath.Clean(base)
	return target == base || strings.HasPrefix(target, base+string(filepath.Separator))
}

func isDeniedSecretPath(cleaned, absHome string) bool {
	if cleaned == "/etc/shadow" || cleaned == "/etc/sudoers" || strings.HasPrefix(cleaned, "/etc/sudoers.d/") {
		return true
	}
	if absHome == "" {
		return false
	}
	protected := []string{
		filepath.Join(absHome, ".ssh"),
		filepath.Join(absHome, ".gnupg"),
		filepath.Join(absHome, ".aws"),
		filepath.Join(absHome, ".config", "pregravity", "env"),
		filepath.Join(absHome, ".config", "gws"),
		filepath.Join(absHome, ".gemini", "antigravity-cli", "antigravity-oauth-token"),
	}
	for _, p := range protected {
		if isWithin(cleaned, p) {
			return true
		}
	}
	return false
}

func isAllowedSkillOrMCPRead(cleaned, absHome string) bool {
	if absHome == "" {
		return false
	}
	allowed := []string{
		filepath.Join(absHome, ".gemini", "config", "skills"),
		filepath.Join(absHome, ".gemini", "antigravity-cli", "builtin", "skills"),
		filepath.Join(absHome, ".agents", "skills"),
		filepath.Join(absHome, "agents", "skills"),
		filepath.Join(absHome, ".gemini", "antigravity-cli", "mcp"),
	}
	for _, base := range allowed {
		if isWithin(cleaned, base) {
			return true
		}
	}
	return false
}

func isDangerousCommand(cmd string) bool {
	lower := strings.ToLower(cmd)
	banned := []string{
		"sudo ",
		"sudo\t",
		"rm -rf /",
		"rm -fr /",
		"mkfs",
		"dd if=",
		"chmod 777",
		":(){",
		"| sh",
		"| bash",
		"| zsh",
		"|sh",
		"|bash",
	}
	for _, pat := range banned {
		if strings.Contains(lower, pat) {
			return true
		}
	}
	return false
}

// isSafeReadOnlyGWSCommand permits strictly single, unchained read-only gws invocations.
func isSafeReadOnlyGWSCommand(cmd string) bool {
	trimmed := strings.TrimSpace(cmd)
	// Reject any shell chaining, subshells, pipes, or output redirection.
	for _, meta := range []string{";", "&&", "||", "|", "`", "$(", ">", "<", "\n"} {
		if strings.Contains(trimmed, meta) {
			return false
		}
	}
	fields := strings.Fields(trimmed)
	if len(fields) < 2 {
		return false
	}
	bin := filepath.Base(fields[0])
	if bin != "gws" {
		return false
	}
	rest := strings.Join(fields[1:], " ")
	for _, flag := range []string{"--help", "-h", "--version"} {
		if rest == flag || strings.HasSuffix(rest, " "+flag) {
			return true
		}
	}
	safePrefixes := []string{
		"schema ",
		"calendar +agenda",
		"calendar events list",
		"calendar events get",
		"calendar calendarlist list",
		"calendar freebusy query",
		"tasks tasklists list",
		"tasks tasks list",
		"tasks tasks get",
		"drive files list",
		"drive files get",
		"drive files export",
		"docs documents get",
	}
	lowerRest := strings.ToLower(rest)
	for _, p := range safePrefixes {
		if lowerRest == p || strings.HasPrefix(lowerRest, p+" ") {
			return true
		}
	}
	return false
}
