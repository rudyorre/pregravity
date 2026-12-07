package agy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"pregravity/internal/assistant"
	"pregravity/internal/config"
	"pregravity/internal/store"
)

var safeSessionIDPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)

// Bridge routes interactive chat sessions through the unmodified Antigravity CLI
// (`agy --input-format stream-json --output-format stream-json`) inside an
// isolated workspace confined strictly to Pregravity's MCP toolset.
type Bridge struct {
	cfg        *config.Config
	store      *store.Store
	configPath string
	exePath    string
	agyBin     string
	extraArgs  []string // optional prefix args used by tests
	logger     *slog.Logger

	workspaceDir string
	settingsPath string

	mu      sync.Mutex
	locks   map[string]*sync.Mutex
	workers map[string]*sessionWorker
}

type lineMsg struct {
	data []byte
	err  error
}

type sessionWorker struct {
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	lines    chan lineMsg
	stderr   *tailBuffer
	convID   string
	resumed  bool
	turns    int
	waitOnce sync.Once
	waitDone chan struct{}
	waitErr  error
}

type tailBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func newTailBuffer(max int) *tailBuffer {
	return &tailBuffer{max: max}
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = append([]byte(nil), t.buf[len(t.buf)-t.max:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(string(t.buf))
}

// ResolveBinary finds the agy CLI binary from configured path, PATH, or ~/.local/bin/agy.
func ResolveBinary(configured string) (string, error) {
	configured = strings.TrimSpace(configured)
	if configured != "" {
		if _, err := os.Stat(configured); err != nil {
			return "", fmt.Errorf("configured antigravity.binary %q: %w", configured, err)
		}
		return configured, nil
	}
	if p, err := exec.LookPath("agy"); err == nil {
		return p, nil
	}
	home, err := os.UserHomeDir()
	if err == nil {
		candidate := filepath.Join(home, ".local", "bin", "agy")
		if _, statErr := os.Stat(candidate); statErr == nil {
			return candidate, nil
		}
	}
	return "", errors.New("agy binary not found in PATH or ~/.local/bin/agy")
}

// NewBridge initializes the confined Antigravity workspace and returns a ready Bridge.
func NewBridge(cfg *config.Config, st *store.Store, configPath, exePath string, logger *slog.Logger) (*Bridge, error) {
	if logger == nil {
		logger = slog.Default()
	}
	agyBin, err := ResolveBinary(cfg.Antigravity.Binary)
	if err != nil {
		return nil, err
	}
	if exePath == "" {
		exePath, err = os.Executable()
		if err != nil {
			return nil, fmt.Errorf("resolve pregravity executable: %w", err)
		}
	}
	if configPath == "" {
		configPath = config.DefaultConfigPath()
	}
	wsDir, settingsPath, err := EnsureWorkspace(st.RootDir(), configPath, exePath, cfg)
	if err != nil {
		return nil, err
	}
	return &Bridge{
		cfg:          cfg,
		store:        st,
		configPath:   configPath,
		exePath:      exePath,
		agyBin:       agyBin,
		logger:       logger,
		workspaceDir: wsDir,
		settingsPath: settingsPath,
		locks:        make(map[string]*sync.Mutex),
		workers:      make(map[string]*sessionWorker),
	}, nil
}

// EnsureWorkspace writes the isolated agy workspace (.agents/agents/gravy/agent.md,
// .agents/mcp_config.json, and .agents/settings.json) strictly inside dataDir/workspace.
func EnsureWorkspace(dataDir, configPath, exePath string, cfg *config.Config) (workspaceDir, settingsPath string, err error) {
	workspaceDir = filepath.Join(dataDir, "workspace")
	agentsDir := filepath.Join(workspaceDir, ".agents", "agents", "gravy")
	if err := os.MkdirAll(agentsDir, 0o700); err != nil {
		return "", "", fmt.Errorf("create agy workspace: %w", err)
	}

	// 1. Custom Gravy agent with tools:[] and commandExecutionPolicy:off so shell,
	//    filesystem, web, and subagent tools are not even declared to the model.
	agentMD := renderGravyAgentMD(cfg)
	if err := writeAtomic(filepath.Join(agentsDir, "agent.md"), []byte(agentMD), 0o600); err != nil {
		return "", "", fmt.Errorf("write gravy agent.md: %w", err)
	}

	// 2. Workspace-scoped MCP config exposing only `pregravity mcp gravy`.
	mcpCfg := map[string]any{
		"mcpServers": map[string]any{
			"pregravity": map[string]any{
				"command": exePath,
				"args":    []string{"--config", configPath, "mcp", "gravy"},
			},
		},
	}
	mcpRaw, err := json.MarshalIndent(mcpCfg, "", "  ")
	if err != nil {
		return "", "", err
	}
	if err := writeAtomic(filepath.Join(workspaceDir, ".agents", "mcp_config.json"), append(mcpRaw, '\n'), 0o600); err != nil {
		return "", "", fmt.Errorf("write workspace mcp_config.json: %w", err)
	}

	// 3. Per-session settings override enforcing Mode 1 boundaries even if the user's
	//    personal ~/.gemini/antigravity-cli/settings.json uses always-proceed.
	denyRules := buildDenyRules()
	settings := map[string]any{
		"agentMode":               "",
		"toolPermission":          "request-review",
		"allowNonWorkspaceAccess": false,
		"permissions": map[string]any{
			"allow": []string{"mcp(pregravity/*)"},
			"deny":  denyRules,
		},
	}
	settingsRaw, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return "", "", err
	}
	settingsPath = filepath.Join(workspaceDir, ".agents", "settings.json")
	if err := writeAtomic(settingsPath, append(settingsRaw, '\n'), 0o600); err != nil {
		return "", "", fmt.Errorf("write workspace settings.json: %w", err)
	}

	return workspaceDir, settingsPath, nil
}

func renderGravyAgentMD(cfg *config.Config) string {
	var b strings.Builder
	b.WriteString("---\n")
	b.WriteString("name: gravy\n")
	b.WriteString("description: Confined personal accountability and Antigravity handoff assistant.\n")
	b.WriteString("mainAgent: true\n")
	b.WriteString("subagent: false\n")
	b.WriteString("commandExecutionPolicy: off\n")
	b.WriteString("tools: []\n")
	b.WriteString("---\n\n")
	b.WriteString(strings.TrimSpace(cfg.Persona))
	b.WriteString("\n\n")
	b.WriteString("# Telegram Delivery & Confinement Rules\n")
	b.WriteString("- You are replying directly in Telegram. Keep replies sharp, concise, and scannable.\n")
	b.WriteString("- Override any global coding-agent formatting rules: do NOT append \"Skipped/not checked\" footers, risk disclaimers, or `file://` links.\n")
	b.WriteString("- You are strictly confined: NO shell execution, NO filesystem access, NO web search, and NO source repo access.\n")
	b.WriteString("- ONLY call tools on the `pregravity` MCP server via `call_mcp_tool` with `ServerName: \"pregravity\"`. Never call any other MCP server.\n")
	fmt.Fprintf(&b, "- Antigravity Remote Control dashboard: %s (instance: %s, pickup command: `%s <id>`).\n",
		cfg.Antigravity.DashboardURL, cfg.Antigravity.InstanceName, cfg.Antigravity.PickupSkill)
	b.WriteString("- When the user wants code changes, debugging, shell commands, or deep engineering work, call `create_handoff` to stage a crisp briefing, mention the dashboard link, and note that the copyable pickup command will appear right below.\n\n")
	b.WriteString("# Pregravity MCP Tools (`ServerName: \"pregravity\"`)\n")
	b.WriteString("Call directly via `call_mcp_tool` without reading schema files:\n")
	b.WriteString("- `get_context`: `{}` — current local date/time, MEMORY.md, open tasks, pending reminders, recent handoffs, and today's journal. Call this when you need fresh state or after a gap.\n")
	b.WriteString("- `list_tasks`: `{\"status\": \"open|done|snoozed|all\"}`\n")
	b.WriteString("- `add_task`: `{\"title\": \"...\", \"notes\": \"...\", \"priority\": \"low|medium|high\", \"due\": \"YYYY-MM-DD HH:MM\"}`\n")
	b.WriteString("- `update_task`: `{\"id\": \"t-...\", \"status\": \"open|done|snoozed\", \"due\": \"...\", \"priority\": \"...\", \"notes\": \"...\"}`\n")
	b.WriteString("- `set_reminder`: `{\"message\": \"...\", \"at\": \"YYYY-MM-DD HH:MM\"}`\n")
	b.WriteString("- `list_reminders`: `{}`\n")
	b.WriteString("- `cancel_reminder`: `{\"id\": \"r-...\"}`\n")
	b.WriteString("- `append_memory`: `{\"entry\": \"...\"}`\n")
	b.WriteString("- `log_note`: `{\"note\": \"...\"}`\n")
	b.WriteString("- `create_handoff`: `{\"title\": \"...\", \"goal\": \"...\", \"context\": \"...\", \"constraints\": \"...\", \"related_tasks\": [\"t-...\"]}`\n")
	b.WriteString("- `list_handoffs`: `{\"status\": \"open|done|all\"}`\n")
	b.WriteString("- `get_quota`: `{}`\n")
	for _, sc := range cfg.MCPServers {
		if !sc.Enabled {
			continue
		}
		fmt.Fprintf(&b, "- Enabled external MCP server `%s` tools are also exposed through `pregravity` under `mcp__%s__*`.\n", sc.Name, sc.Name)
	}
	return b.String()
}

func buildDenyRules() []string {
	denySet := map[string]struct{}{
		"command(*)":     {},
		"write_file(*)":  {},
		"read_file(*)":   {},
		"execute_url(*)": {},
		"read_url(*)":    {},
		"mcp(hearsay/*)": {},
	}
	// Best-effort: explicitly deny any other global MCP servers configured in ~/.gemini/config/mcp_config.json
	// so accidental calls get a clean deny error instead of aborting headless mode on an Ask prompt.
	if home, err := os.UserHomeDir(); err == nil {
		if raw, err := os.ReadFile(filepath.Join(home, ".gemini", "config", "mcp_config.json")); err == nil {
			var parsed struct {
				MCPServers map[string]any `json:"mcpServers"`
			}
			if json.Unmarshal(raw, &parsed) == nil {
				for name := range parsed.MCPServers {
					name = strings.TrimSpace(name)
					if name != "" && name != "pregravity" {
						denySet[fmt.Sprintf("mcp(%s/*)", name)] = struct{}{}
					}
				}
			}
		}
	}
	out := make([]string, 0, len(denySet))
	for rule := range denySet {
		out = append(out, rule)
	}
	sort.Strings(out)
	return out
}

func (b *Bridge) lockSession(sessionID string) func() {
	b.mu.Lock()
	m, ok := b.locks[sessionID]
	if !ok {
		m = &sync.Mutex{}
		b.locks[sessionID] = m
	}
	b.mu.Unlock()
	m.Lock()
	return m.Unlock
}

// HandleMessage sends userText to the persistent confined `agy` stream-json session
// for sessionID, returning an assistant.Reply compatible with TelegramBot.
func (b *Bridge) HandleMessage(ctx context.Context, sessionID, userText string) (assistant.Reply, error) {
	userText = strings.TrimSpace(userText)
	if userText == "" {
		return assistant.Reply{}, nil
	}
	if !safeSessionIDPattern.MatchString(sessionID) {
		return assistant.Reply{}, fmt.Errorf("invalid session id %q", sessionID)
	}

	unlock := b.lockSession(sessionID)
	defer unlock()

	prompt := b.formatPrompt(userText)

	reply, retryFresh, err := b.runTurn(ctx, sessionID, prompt)
	if err != nil && retryFresh {
		// Stale/deleted conversation ID from a previous run: clear and retry once with a new session.
		b.logger.Warn("agy resumed session failed on first turn, retrying fresh conversation", "session", sessionID, "err", err)
		b.clearConversationID(sessionID)
		reply, _, err = b.runTurn(ctx, sessionID, prompt)
	}
	if err != nil {
		return reply, err
	}

	now := time.Now().UTC()
	if err := b.store.AppendSession(sessionID,
		store.Message{Role: "user", Text: userText, Timestamp: now},
		store.Message{Role: "model", Text: reply.Text, Timestamp: time.Now().UTC()},
	); err != nil {
		b.logger.Warn("failed to persist agy session turn", "session", sessionID, "err", err)
	}
	return reply, nil
}

func (b *Bridge) formatPrompt(userText string) string {
	loc, err := b.cfg.Location()
	if err != nil {
		loc = time.Local
	}
	now := time.Now().In(loc)
	return fmt.Sprintf("[%s]\n%s", now.Format("Mon 2006-01-02 15:04 MST"), userText)
}

func (b *Bridge) runTurn(ctx context.Context, sessionID, prompt string) (assistant.Reply, bool, error) {
	w, err := b.getOrStartWorker(sessionID)
	if err != nil {
		return assistant.Reply{}, false, err
	}

	timeout := time.Duration(b.cfg.Antigravity.TurnTimeout) * time.Second
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	turnCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Write one stream-json user message line.
	msgBytes, err := json.Marshal(map[string]any{
		"event": "user",
		"message": map[string]any{
			"content": prompt,
		},
	})
	if err != nil {
		return assistant.Reply{}, false, err
	}
	if _, err := w.stdin.Write(append(msgBytes, '\n')); err != nil {
		retryFresh := w.resumed && w.turns == 0
		b.resetWorker(sessionID, w)
		return assistant.Reply{}, retryFresh, fmt.Errorf("write prompt to agy: %w", err)
	}

	var reply assistant.Reply
	for {
		select {
		case <-turnCtx.Done():
			b.resetWorker(sessionID, w)
			return assistant.Reply{}, false, fmt.Errorf("agy turn timed out or canceled: %w", turnCtx.Err())

		case lm, ok := <-w.lines:
			if !ok {
				retryFresh := w.resumed && w.turns == 0
				stderrTail := w.stderr.String()
				b.resetWorker(sessionID, w)
				if stderrTail != "" {
					return assistant.Reply{}, retryFresh, fmt.Errorf("agy exited before completing turn: %s", stderrTail)
				}
				return assistant.Reply{}, retryFresh, errors.New("agy exited before completing turn")
			}
			if lm.err != nil {
				retryFresh := w.resumed && w.turns == 0
				stderrTail := w.stderr.String()
				b.resetWorker(sessionID, w)
				if stderrTail != "" {
					return assistant.Reply{}, retryFresh, fmt.Errorf("agy read error (%v): %s", lm.err, stderrTail)
				}
				return assistant.Reply{}, retryFresh, fmt.Errorf("agy read error: %w", lm.err)
			}

			raw := bytes.TrimSpace(lm.data)
			if len(raw) == 0 {
				continue
			}

			var ev streamEvent
			if err := json.Unmarshal(raw, &ev); err != nil {
				continue
			}

			if ev.ConversationID != "" && ev.ConversationID != w.convID {
				w.convID = ev.ConversationID
				b.saveConversationID(sessionID, w.convID)
			}

			switch ev.Event {
			case "step_update":
				if ev.StepUpdate != nil {
					b.recordStepUpdate(ev.StepUpdate, &reply)
				}

			case "result":
				if ev.Result == nil {
					continue
				}
				if ev.Result.ConversationID != "" && ev.Result.ConversationID != w.convID {
					w.convID = ev.Result.ConversationID
					b.saveConversationID(sessionID, w.convID)
				}
				if ev.Result.Status != "SUCCESS" {
					retryFresh := w.resumed && w.turns == 0
					errMsg := strings.TrimSpace(ev.Result.Error)
					if errMsg == "" {
						errMsg = fmt.Sprintf("agy returned status %s", ev.Result.Status)
					}
					b.resetWorker(sessionID, w)
					return assistant.Reply{}, retryFresh, errors.New(errMsg)
				}
				w.turns++
				reply.Text = strings.TrimSpace(ev.Result.Response)
				if reply.Text == "" {
					if len(ev.Result.DeniedActions) > 0 {
						reply.Text = "Blocked by confined Mode 1 permissions (Pregravity tools only — no shell, file, or web access)."
					} else {
						reply.Text = "Done. (No additional text returned.)"
					}
				}
				if reply.Reaction == "" {
					reply.Reaction = "👍"
				}
				if ev.Result.Usage != nil {
					reply.Tokens = ev.Result.Usage.TotalTokens
				}
				return reply, false, nil
			}
		}
	}
}

func (b *Bridge) recordStepUpdate(su *stepUpdatePayload, reply *assistant.Reply) {
	if su.StepType != "tool" || su.State != "DONE" || su.ToolInfo == nil {
		return
	}
	if su.ToolName != "call_mcp_tool" {
		return
	}
	toolName, _ := su.ToolInfo.Parameters["ToolName"].(string)
	toolName = strings.TrimSpace(toolName)
	if toolName == "" {
		return
	}
	reply.ToolCalls = append(reply.ToolCalls, toolName)
	b.logger.Info("agy executed pregravity mcp tool", "tool", toolName)

	emoji := reactionForMCPTool(toolName, su.ToolInfo.Output)
	reply.Reaction = assistant.PickHigherPriorityReaction(reply.Reaction, emoji)

	if toolName == "create_handoff" && strings.TrimSpace(su.ToolInfo.Output) != "" {
		var parsed struct {
			Handoff *store.Handoff `json:"handoff"`
		}
		if err := json.Unmarshal([]byte(su.ToolInfo.Output), &parsed); err == nil && parsed.Handoff != nil && parsed.Handoff.ID != "" {
			reply.Handoffs = append(reply.Handoffs, *parsed.Handoff)
		}
	}
}

func reactionForMCPTool(toolName, outputJSON string) string {
	switch toolName {
	case "add_task", "set_reminder":
		return "🫡"
	case "update_task":
		var parsed struct {
			Task struct {
				Status string `json:"status"`
			} `json:"task"`
		}
		if json.Unmarshal([]byte(outputJSON), &parsed) == nil && parsed.Task.Status == "done" {
			return "🎉"
		}
		return "👌"
	case "cancel_reminder", "append_memory", "log_note":
		return "👌"
	case "create_handoff":
		return "⚡"
	case "get_context", "list_tasks", "list_reminders", "list_handoffs", "get_quota":
		return ""
	default:
		lower := strings.ToLower(toolName)
		switch {
		case strings.Contains(lower, "complete_"):
			return "🎉"
		case strings.Contains(lower, "create_"):
			return "🫡"
		case strings.Contains(lower, "move_") || strings.Contains(lower, "reopen_"):
			return "👌"
		default:
			return "🤓"
		}
	}
}

func (b *Bridge) getOrStartWorker(sessionID string) (*sessionWorker, error) {
	b.mu.Lock()
	existing := b.workers[sessionID]
	b.mu.Unlock()
	if existing != nil {
		select {
		case <-existing.waitDone:
			// Previous worker already exited; fall through to respawn.
		default:
			return existing, nil
		}
	}

	args := make([]string, 0, len(b.extraArgs)+14)
	args = append(args, b.extraArgs...)
	args = append(args,
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--model", b.cfg.Antigravity.Model,
		"--agent", "gravy",
		"--settings", b.settingsPath,
		"--disable-slash-commands",
	)
	savedConvID := b.loadConversationID(sessionID)
	resumed := false
	if savedConvID != "" {
		args = append(args, "--conversation", savedConvID)
		resumed = true
	}

	cmd := exec.Command(b.agyBin, args...)
	cmd.Dir = b.workspaceDir
	cmd.Env = sanitizedEnv()

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("agy stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("agy stdout pipe: %w", err)
	}
	stderrBuf := newTailBuffer(4096)
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("start agy: %w", err)
	}

	w := &sessionWorker{
		cmd:      cmd,
		stdin:    stdin,
		lines:    make(chan lineMsg, 32),
		stderr:   stderrBuf,
		convID:   savedConvID,
		resumed:  resumed,
		waitDone: make(chan struct{}),
	}

	go func() {
		defer close(w.lines)
		r := bufio.NewReaderSize(stdout, 1<<20)
		for {
			line, err := r.ReadBytes('\n')
			if len(line) > 0 {
				w.lines <- lineMsg{data: line}
			}
			if err != nil {
				if !errors.Is(err, io.EOF) {
					w.lines <- lineMsg{err: err}
				}
				return
			}
		}
	}()

	go func() {
		w.waitOnce.Do(func() {
			w.waitErr = cmd.Wait()
			close(w.waitDone)
		})
	}()

	b.mu.Lock()
	b.workers[sessionID] = w
	b.mu.Unlock()
	b.logger.Info("started confined agy worker", "session", sessionID, "model", b.cfg.Antigravity.Model, "resumed", resumed)
	return w, nil
}

func (b *Bridge) resetWorker(sessionID string, w *sessionWorker) {
	b.mu.Lock()
	if b.workers[sessionID] == w {
		delete(b.workers, sessionID)
	}
	b.mu.Unlock()
	stopWorker(w, 2*time.Second)
}

// Close gracefully shuts down all active agy worker processes.
func (b *Bridge) Close() {
	b.mu.Lock()
	workers := make([]*sessionWorker, 0, len(b.workers))
	for id, w := range b.workers {
		workers = append(workers, w)
		delete(b.workers, id)
	}
	b.mu.Unlock()

	for _, w := range workers {
		stopWorker(w, 2*time.Second)
	}
}

func stopWorker(w *sessionWorker, grace time.Duration) {
	if w == nil {
		return
	}
	if w.stdin != nil {
		_ = w.stdin.Close()
	}
	select {
	case <-w.waitDone:
		return
	case <-time.After(grace):
	}
	if w.cmd != nil && w.cmd.Process != nil {
		_ = w.cmd.Process.Kill()
	}
	select {
	case <-w.waitDone:
	case <-time.After(1 * time.Second):
	}
}

func (b *Bridge) convIDPath(sessionID string) string {
	return filepath.Join(b.store.RootDir(), "sessions", sessionID+".agy_id")
}

func (b *Bridge) loadConversationID(sessionID string) string {
	raw, err := os.ReadFile(b.convIDPath(sessionID))
	if err != nil {
		return ""
	}
	id := strings.TrimSpace(string(raw))
	if len(id) > 128 || strings.ContainsAny(id, " \t\r\n/\\") {
		return ""
	}
	return id
}

func (b *Bridge) saveConversationID(sessionID, convID string) {
	convID = strings.TrimSpace(convID)
	if convID == "" {
		return
	}
	_ = writeAtomic(b.convIDPath(sessionID), []byte(convID+"\n"), 0o600)
}

func (b *Bridge) clearConversationID(sessionID string) {
	_ = os.Remove(b.convIDPath(sessionID))
}

// sanitizedEnv strips Pregravity API keys and bot tokens so agy relies solely on
// the user's Antigravity subscription OAuth and child processes never inherit secrets.
func sanitizedEnv() []string {
	stripped := map[string]bool{
		"GEMINI_API_KEY":                true,
		"PREGRAVITY_GEMINI_API_KEY":     true,
		"PREGRAVITY_TELEGRAM_BOT_TOKEN": true,
		"PREGRAVITY_NTFY_TOKEN":         true,
		"PREGRAVITY_HTTP_TOKEN":         true,
	}
	env := os.Environ()
	out := make([]string, 0, len(env))
	for _, kv := range env {
		k, _, ok := strings.Cut(kv, "=")
		if ok && stripped[k] {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func writeAtomic(path string, data []byte, perm os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, perm); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

type streamEvent struct {
	Event          string             `json:"event"`
	ConversationID string             `json:"conversation_id"`
	StepUpdate     *stepUpdatePayload `json:"step_update,omitempty"`
	Result         *resultPayload     `json:"result,omitempty"`
}

type stepUpdatePayload struct {
	State    string           `json:"state"`
	StepType string           `json:"step_type"`
	ToolName string           `json:"tool_name"`
	ToolInfo *toolInfoPayload `json:"tool_info,omitempty"`
}

type toolInfoPayload struct {
	Name       string         `json:"name"`
	Parameters map[string]any `json:"parameters"`
	Output     string         `json:"output"`
}

type resultPayload struct {
	ConversationID string `json:"conversation_id"`
	Status         string `json:"status"`
	Response       string `json:"response"`
	Error          string `json:"error"`
	Usage          *struct {
		TotalTokens int `json:"total_tokens"`
	} `json:"usage,omitempty"`
	DeniedActions []struct {
		Action      string `json:"action"`
		DisplayName string `json:"display_name"`
	} `json:"denied_actions,omitempty"`
}
