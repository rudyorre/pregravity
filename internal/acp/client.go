package acp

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
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"pregravity/internal/config"
	"pregravity/internal/store"
)

// ContentBlock represents an ACP prompt content block (text, image, or audio).
type ContentBlock struct {
	Type     string `json:"type"`               // "text", "image", "audio"
	Text     string `json:"text,omitempty"`     // for type="text"
	Data     string `json:"data,omitempty"`     // base64 payload for image/audio
	MimeType string `json:"mimeType,omitempty"` // e.g. "image/jpeg", "audio/ogg"
}

// PermissionOption is one selectable approval choice sent by Antigravity ACP.
type PermissionOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name"`
	Kind     string `json:"kind"` // allow_once, reject_once, allow_always, ...
}

// PermissionRequest is delivered when PreToolUse (or ACP policy) asks for user approval.
type PermissionRequest struct {
	SessionID string
	ToolName  string
	Title     string
	Kind      string
	Args      map[string]any
	Options   []PermissionOption
}

// PermissionHandler prompts the user (e.g., via Telegram inline keyboard) and returns
// the selected optionId, or "" to cancel/reject.
type PermissionHandler func(ctx context.Context, req PermissionRequest) (string, error)

// Reply holds the completed turn text, reaction emoji, tools used, and any handoffs staged.
type Reply struct {
	Text      string
	ToolCalls []string
	Handoffs  []store.Handoff
	Reaction  string
	Steered   bool
	Usage     int
}

// Client manages an unmodified `agy acp` stdio JSON-RPC v1 subprocess and persistent
// ACP sessions mapped to Telegram chat keys.
type Client struct {
	cfg          *config.Config
	store        *store.Store
	configPath   string
	exePath      string
	agyBin       string
	extraArgs    []string // optional prefix args used by tests
	logger       *slog.Logger
	workspaceDir string

	procMu   sync.Mutex
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	writeMu  sync.Mutex
	stderr   *tailBuffer
	waitDone chan struct{}
	inited   bool

	reqSeq    atomic.Int64
	pendingMu sync.Mutex
	pending   map[string]chan rpcEnvelope

	sessMu   sync.Mutex
	sessions map[string]*chatSession // sessionKey -> active session state
	byACPID  map[string]*chatSession // acpSessionID -> active session state
}

type chatSession struct {
	key          string
	acpSessionID string
	model        string

	mu            sync.Mutex
	activeTurn    *turnCollector
	permHandler   PermissionHandler
	sessionCreate sync.Mutex
}

type turnCollector struct {
	mu          sync.Mutex
	chunks      strings.Builder
	toolCalls   []string
	seenTools   map[string]bool
	toolMeta    map[string]toolCallMeta
	handoffs    []store.Handoff
	seenHandoff map[string]bool
	reaction    string
}

type toolCallMeta struct {
	name string
	args map[string]any
}

type rpcEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string {
	return fmt.Sprintf("acp error (%d): %s", e.Code, e.Message)
}

type tailBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func newTailBuffer(max int) *tailBuffer { return &tailBuffer{max: max} }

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

// ResolveBinary locates the unmodified `agy` CLI binary.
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
	if home, err := os.UserHomeDir(); err == nil {
		candidate := filepath.Join(home, ".local", "bin", "agy")
		if _, statErr := os.Stat(candidate); statErr == nil {
			return candidate, nil
		}
	}
	return "", errors.New("agy binary not found in PATH or ~/.local/bin/agy")
}

// ResolveBrowser locates Chrome or Playwright's Chromium headless shell for chrome-devtools-mcp.
func ResolveBrowser(configured string) string {
	configured = strings.TrimSpace(configured)
	if configured != "" {
		if _, err := os.Stat(configured); err == nil {
			return configured
		}
		return ""
	}
	for _, name := range []string{"google-chrome-stable", "google-chrome", "chromium", "chromium-browser"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	patterns := []string{
		filepath.Join(home, ".cache", "ms-playwright", "chromium-*", "chrome-linux*", "chrome"),
		filepath.Join(home, ".cache", "ms-playwright", "chromium_headless_shell-*", "chrome-headless-shell-linux*", "chrome-headless-shell"),
		filepath.Join(home, ".local", "opt", "chrome-for-testing", "chrome", "*", "chrome-linux*", "chrome"),
	}
	for _, pat := range patterns {
		matches, _ := filepath.Glob(pat)
		if len(matches) > 0 {
			sort.Sort(sort.Reverse(sort.StringSlice(matches)))
			return matches[0]
		}
	}
	return ""
}

// CheckBrowserReady verifies that browserPath can actually launch (e.g. shared libs present).
func CheckBrowserReady(browserPath string) (string, error) {
	if browserPath == "" {
		return "", errors.New("no Chrome/Chromium binary found")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, browserPath, "--version").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

// NewClient initializes the Pregravity ACP workspace and returns a ready Client.
func NewClient(cfg *config.Config, st *store.Store, configPath, exePath string, logger *slog.Logger) (*Client, error) {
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
	wsDir, err := EnsureWorkspace(st.RootDir(), configPath, exePath, cfg, logger)
	if err != nil {
		return nil, err
	}
	return &Client{
		cfg:          cfg,
		store:        st,
		configPath:   configPath,
		exePath:      exePath,
		agyBin:       agyBin,
		logger:       logger,
		workspaceDir: wsDir,
		pending:      make(map[string]chan rpcEnvelope),
		sessions:     make(map[string]*chatSession),
		byACPID:      make(map[string]*chatSession),
	}, nil
}

// EnsureWorkspace writes Gravy's agent persona, MCP server config, and PreToolUse/SessionStart
// hooks strictly inside <dataDir>/workspace/.agents/.
func EnsureWorkspace(dataDir, configPath, exePath string, cfg *config.Config, logger *slog.Logger) (string, error) {
	wsDir := filepath.Join(dataDir, "workspace")
	agentsDir := filepath.Join(wsDir, ".agents", "agents", "gravy")
	if err := os.MkdirAll(agentsDir, 0o700); err != nil {
		return "", fmt.Errorf("create workspace: %w", err)
	}

	// 1. Custom personal assistant agent.md
	agentMD := renderGravyAgentMD(cfg)
	if err := writeAtomic(filepath.Join(agentsDir, "agent.md"), []byte(agentMD), 0o600); err != nil {
		return "", fmt.Errorf("write gravy agent.md: %w", err)
	}

	// 2. Workspace MCP config: pregravity (eager) + optional headless chrome-devtools.
	mcpServers := map[string]any{
		"pregravity": map[string]any{
			"command": exePath,
			"args":    []string{"--config", configPath, "mcp", "assistant"},
			"eager":   true,
		},
	}
	if cfg.Browser.Enabled {
		browserPath := ResolveBrowser(cfg.Browser.ExecutablePath)
		npxPath := resolveNPX()
		if browserPath != "" && npxPath != "" {
			mcpServers["chrome-devtools"] = map[string]any{
				"command": npxPath,
				"args": []string{
					"-y", "chrome-devtools-mcp@latest",
					"--headless=true",
					"--isolated=true",
					"--executablePath=" + browserPath,
					"--chromeArg=--no-sandbox",
					"--screenshotFormat=jpeg",
					"--screenshotMaxWidth=1280",
				},
			}
		} else if logger != nil {
			logger.Info("browser mcp disabled (binary or npx unavailable)", "browser", browserPath, "npx", npxPath)
		}
	}
	mcpRaw, err := json.MarshalIndent(map[string]any{"mcpServers": mcpServers}, "", "  ")
	if err != nil {
		return "", err
	}
	if err := writeAtomic(filepath.Join(wsDir, ".agents", "mcp_config.json"), append(mcpRaw, '\n'), 0o600); err != nil {
		return "", fmt.Errorf("write workspace mcp_config.json: %w", err)
	}

	// 3. Workspace hooks.json: SessionStart injects USER.md + MEMORY.md; PreToolUse enforces guardrails
	//    and forces interactive Telegram [Allow]/[Deny] cards on sensitive mutations even if global CLI
	//    settings use always-proceed.
	hookCmd := func(sub string) string {
		return fmt.Sprintf("%s --config %s hook %s", shellQuote(exePath), shellQuote(configPath), sub)
	}
	hooks := map[string]any{
		"pregravity-context": map[string]any{
			"SessionStart": []map[string]any{
				{
					"type":    "command",
					"command": hookCmd("session-start"),
					"timeout": 10,
				},
			},
		},
		"pregravity-guard": map[string]any{
			"PreToolUse": []map[string]any{
				{
					"matcher": ".*",
					"hooks": []map[string]any{
						{
							"type":    "command",
							"command": hookCmd("pre-tool"),
							"timeout": 10,
						},
					},
				},
			},
		},
	}
	hooksRaw, err := json.MarshalIndent(hooks, "", "  ")
	if err != nil {
		return "", err
	}
	if err := writeAtomic(filepath.Join(wsDir, ".agents", "hooks.json"), append(hooksRaw, '\n'), 0o600); err != nil {
		return "", fmt.Errorf("write workspace hooks.json: %w", err)
	}

	return wsDir, nil
}

func renderGravyAgentMD(cfg *config.Config) string {
	var b strings.Builder
	b.WriteString("---\n")
	b.WriteString("name: gravy\n")
	b.WriteString("description: Personal AI concierge assistant over Telegram with evolving memory, web/browser research, and Google Workspace skills.\n")
	b.WriteString("mainAgent: true\n")
	b.WriteString("subagent: false\n")
	b.WriteString("tools: [read_file, edit_file, write_file, run_command, manage_task, search_web, invoke_subagent]\n")
	b.WriteString("---\n\n")
	b.WriteString(strings.TrimSpace(cfg.Persona))
	b.WriteString("\n\n")
	b.WriteString("# Style & Telegram Delivery\n")
	b.WriteString("- You are chatting with the user in Telegram. Be warm, natural, sharp, and concise.\n")
	b.WriteString("- Override any global coding-agent formatting rules: NEVER append \"Skipped/not checked\" footers, risk summaries, or `file://` links.\n")
	b.WriteString("- You are a helpful personal assistant, NOT an accountability nagger. Never lecture or nag unless explicitly asked.\n\n")
	b.WriteString("# Evolving Memory (`pregravity` MCP)\n")
	b.WriteString("- `USER.md` holds the user's curated profile (preferences, home airport, travel/calendar habits, communication style).\n")
	b.WriteString("- `MEMORY.md` holds durable facts, ongoing research threads, and standing context.\n")
	b.WriteString("- Whenever the user shares a lasting preference, corrects you, or establishes a recurring routine, proactively update `USER.md` (`update_user_profile`) or `MEMORY.md` (`update_memory` / `append_memory`) so you evolve over time and survive context compaction.\n")
	b.WriteString("- Use `read_memory` when you need fresh state or `search_memory` to recall older journal notes. Use `hearsay` MCP to recall past coding conversations.\n\n")
	b.WriteString("# Capabilities & Tools\n")
	b.WriteString("- **Web & Browser Research:** Use `search_web` and `read_url_content` for fast research, and `chrome-devtools` MCP for live interactive pages (flights, pricing, reservations). Never attempt to bypass CAPTCHAs or anti-bot walls; if a site blocks headless browsing, say so honestly and summarize what you found via web search.\n")
	b.WriteString("- **Google Calendar, Tasks & Docs:** Load and follow the installed `google-calendar`, `google-tasks`, and `google-docs` skills using `gws` CLI. Read-only `gws` checks run automatically; mutations will prompt the user with an inline Allow/Deny button in Telegram.\n")
	b.WriteString("- **Reminders & Watchers:** Use `set_trigger` / `list_triggers` / `delete_trigger` ONLY when the user asks for a reminder or recurring check (e.g. flight watch, morning agenda). When a scheduled trigger wakes this thread and nothing meets the user's criteria, reply with the single token `NO_NOTIFY` so Telegram stays quiet.\n")
	fmt.Fprintf(&b, "- **Deep Coding Handoffs:** For heavy multi-file repo engineering, call `create_handoff` to stage a brief for Antigravity Remote Control (%s, instance `%s`, command `%s <id>`).\n",
		cfg.Antigravity.DashboardURL, cfg.Antigravity.InstanceName, cfg.Antigravity.PickupSkill)
	return b.String()
}

// Prompt sends content blocks (text, images, audio) to the active persistent ACP session
// for sessionKey, invoking onPerm if Antigravity requests user approval.
func (c *Client) Prompt(ctx context.Context, sessionKey string, blocks []ContentBlock, onPerm PermissionHandler) (Reply, error) {
	if len(blocks) == 0 {
		return Reply{}, nil
	}

	sess, err := c.ensureSession(ctx, sessionKey, onPerm)
	if err != nil {
		return Reply{}, err
	}

	// Update active permission callback for this session.
	sess.mu.Lock()
	sess.permHandler = onPerm
	alreadyRunning := sess.activeTurn != nil
	var collector *turnCollector
	if !alreadyRunning {
		collector = newTurnCollector()
		sess.activeTurn = collector
	}
	acpSID := sess.acpSessionID
	sess.mu.Unlock()

	if !alreadyRunning {
		defer func() {
			sess.mu.Lock()
			if sess.activeTurn == collector {
				sess.activeTurn = nil
			}
			sess.mu.Unlock()
		}()
	}

	timeout := time.Duration(c.cfg.Antigravity.TurnTimeout) * time.Second
	if timeout <= 0 {
		timeout = 300 * time.Second
	}
	turnCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Prepend compact local timestamp to first text block so long-lived sessions stay time-aware.
	enriched := make([]ContentBlock, len(blocks))
	copy(enriched, blocks)
	stamp := c.timestampPrefix()
	prepended := false
	for i := range enriched {
		if enriched[i].Type == "text" {
			enriched[i].Text = stamp + enriched[i].Text
			prepended = true
			break
		}
	}
	if !prepended {
		enriched = append([]ContentBlock{{Type: "text", Text: strings.TrimSpace(stamp)}}, enriched...)
	}

	rawRes, err := c.call(turnCtx, "session/prompt", map[string]any{
		"sessionId": acpSID,
		"prompt":    enriched,
	})
	if err != nil {
		if errors.Is(turnCtx.Err(), context.DeadlineExceeded) {
			_ = c.Cancel(sessionKey)
			return Reply{}, fmt.Errorf("turn timed out after %ds", c.cfg.Antigravity.TurnTimeout)
		}
		return Reply{}, err
	}

	if alreadyRunning {
		return Reply{Steered: true, Reaction: "👌"}, nil
	}

	var parsed struct {
		StopReason string `json:"stopReason"`
		Usage      *struct {
			TotalTokens int `json:"totalTokens"`
		} `json:"usage,omitempty"`
	}
	_ = json.Unmarshal(rawRes, &parsed)

	collector.mu.Lock()
	reply := Reply{
		Text:      strings.TrimSpace(collector.chunks.String()),
		ToolCalls: append([]string(nil), collector.toolCalls...),
		Handoffs:  append([]store.Handoff(nil), collector.handoffs...),
		Reaction:  collector.reaction,
	}
	collector.mu.Unlock()

	if parsed.Usage != nil {
		reply.Usage = parsed.Usage.TotalTokens
	}
	if reply.Text == "" {
		if parsed.StopReason == "cancelled" {
			reply.Text = "Canceled."
			reply.Reaction = "👌"
		} else {
			reply.Text = "Done."
		}
	}
	if reply.Reaction == "" {
		reply.Reaction = "👍"
	}
	return reply, nil
}

// Cancel sends an ACP `session/cancel` notification to abort any running turn on sessionKey.
func (c *Client) Cancel(sessionKey string) error {
	c.sessMu.Lock()
	sess := c.sessions[sessionKey]
	c.sessMu.Unlock()
	if sess == nil || sess.acpSessionID == "" {
		return nil
	}
	return c.notify("session/cancel", map[string]any{
		"sessionId": sess.acpSessionID,
	})
}

// ResetSession drops the persisted ACP session ID for sessionKey so the next turn opens
// a fresh conversation (while SessionStart reloads USER.md and MEMORY.md).
func (c *Client) ResetSession(ctx context.Context, sessionKey string) error {
	c.sessMu.Lock()
	sess := c.sessions[sessionKey]
	if sess != nil {
		delete(c.sessions, sessionKey)
		delete(c.byACPID, sess.acpSessionID)
	}
	c.sessMu.Unlock()

	if sess != nil && sess.acpSessionID != "" {
		_, _ = c.call(ctx, "session/close", map[string]any{"sessionId": sess.acpSessionID})
	}
	return c.store.ClearACPSessionID(sessionKey)
}

// SetModel updates the active model slug (e.g. "gemini-4-neon-medium") for sessionKey.
func (c *Client) SetModel(ctx context.Context, sessionKey, modelSlug string) error {
	modelSlug = strings.TrimSpace(modelSlug)
	if modelSlug == "" {
		return errors.New("model slug is required")
	}
	sess, err := c.ensureSession(ctx, sessionKey, nil)
	if err != nil {
		return err
	}
	if _, err := c.call(ctx, "session/set_config_option", map[string]any{
		"sessionId": sess.acpSessionID,
		"configId":  "model",
		"value":     modelSlug,
	}); err != nil {
		return err
	}
	sess.mu.Lock()
	sess.model = modelSlug
	sess.mu.Unlock()
	return nil
}

// CurrentModel returns the active model slug for sessionKey (or configured default).
func (c *Client) CurrentModel(sessionKey string) string {
	c.sessMu.Lock()
	sess := c.sessions[sessionKey]
	c.sessMu.Unlock()
	if sess != nil {
		sess.mu.Lock()
		m := sess.model
		sess.mu.Unlock()
		if m != "" {
			return m
		}
	}
	return c.cfg.Antigravity.Model
}

// Close gracefully terminates the `agy acp` subprocess.
func (c *Client) Close() {
	c.procMu.Lock()
	stdin := c.stdin
	cmd := c.cmd
	waitDone := c.waitDone
	c.stdin = nil
	c.cmd = nil
	c.inited = false
	c.procMu.Unlock()

	if stdin != nil {
		_ = stdin.Close()
	}
	if waitDone != nil {
		select {
		case <-waitDone:
			return
		case <-time.After(2 * time.Second):
		}
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

func (c *Client) ensureSession(ctx context.Context, sessionKey string, onPerm PermissionHandler) (*chatSession, error) {
	if err := c.ensureProcess(ctx); err != nil {
		return nil, err
	}

	c.sessMu.Lock()
	sess, ok := c.sessions[sessionKey]
	if !ok {
		sess = &chatSession{key: sessionKey}
		c.sessions[sessionKey] = sess
	}
	c.sessMu.Unlock()

	sess.sessionCreate.Lock()
	defer sess.sessionCreate.Unlock()

	if sess.acpSessionID != "" {
		return sess, nil
	}

	savedID := c.store.LoadACPSessionID(sessionKey)
	var acpID string
	var currentModel string

	if savedID != "" {
		raw, err := c.call(ctx, "session/resume", map[string]any{
			"sessionId":  savedID,
			"cwd":        c.workspaceDir,
			"mcpServers": []any{},
		})
		if err == nil {
			var res struct {
				SessionID string `json:"sessionId"`
				Models    struct {
					CurrentModelID string `json:"currentModelId"`
				} `json:"models"`
			}
			if json.Unmarshal(raw, &res) == nil && res.SessionID != "" {
				acpID = res.SessionID
				currentModel = res.Models.CurrentModelID
				c.logger.Info("resumed agy acp session", "session_key", sessionKey, "acp_session", acpID)
			}
		} else {
			c.logger.Warn("acp session/resume failed, starting fresh session", "session_key", sessionKey, "saved_id", savedID, "err", err)
			_ = c.store.ClearACPSessionID(sessionKey)
		}
	}

	if acpID == "" {
		raw, err := c.call(ctx, "session/new", map[string]any{
			"cwd":        c.workspaceDir,
			"mcpServers": []any{},
		})
		if err != nil {
			return nil, fmt.Errorf("acp session/new: %w", err)
		}
		var res struct {
			SessionID string `json:"sessionId"`
			Models    struct {
				CurrentModelID string `json:"currentModelId"`
			} `json:"models"`
		}
		if err := json.Unmarshal(raw, &res); err != nil || res.SessionID == "" {
			return nil, fmt.Errorf("acp session/new returned invalid sessionId: %s", string(raw))
		}
		acpID = res.SessionID
		currentModel = res.Models.CurrentModelID
		if err := c.store.SaveACPSessionID(sessionKey, acpID); err != nil {
			c.logger.Warn("failed to save acp session id", "err", err)
		}
		c.logger.Info("created new agy acp session", "session_key", sessionKey, "acp_session", acpID)
	}

	// Pin configured default model if different from server default.
	desired := c.cfg.Antigravity.Model
	if desired != "" && desired != currentModel {
		if _, err := c.call(ctx, "session/set_config_option", map[string]any{
			"sessionId": acpID,
			"configId":  "model",
			"value":     desired,
		}); err != nil {
			c.logger.Warn("failed to set acp default model", "model", desired, "err", err)
		} else {
			currentModel = desired
		}
	}

	sess.mu.Lock()
	sess.acpSessionID = acpID
	sess.model = currentModel
	if onPerm != nil {
		sess.permHandler = onPerm
	}
	sess.mu.Unlock()

	c.sessMu.Lock()
	c.byACPID[acpID] = sess
	c.sessMu.Unlock()

	return sess, nil
}

func (c *Client) ensureProcess(ctx context.Context) error {
	c.procMu.Lock()
	defer c.procMu.Unlock()

	if c.inited && c.cmd != nil {
		select {
		case <-c.waitDone:
			// Subprocess exited; respawn below.
		default:
			return nil
		}
	}

	args := make([]string, 0, len(c.extraArgs)+6)
	args = append(args, c.extraArgs...)
	args = append(args, "acp", "--agent", "gravy")
	if c.cfg.Antigravity.Sandbox {
		args = append(args, "--sandbox")
	}

	cmd := exec.Command(c.agyBin, args...)
	cmd.Dir = c.workspaceDir
	cmd.Env = sanitizedEnv()

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("acp stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return fmt.Errorf("acp stdout pipe: %w", err)
	}
	stderr := newTailBuffer(4096)
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return fmt.Errorf("start agy acp: %w", err)
	}

	waitDone := make(chan struct{})
	c.cmd = cmd
	c.stdin = stdin
	c.stderr = stderr
	c.waitDone = waitDone
	c.inited = false

	// Reset in-memory session bindings so they cleanly session/resume on the new process.
	c.sessMu.Lock()
	c.sessions = make(map[string]*chatSession)
	c.byACPID = make(map[string]*chatSession)
	c.sessMu.Unlock()

	go c.readLoop(stdout, cmd, waitDone, stderr)

	// Perform ACP protocol initialize handshake (temporarily release procMu not needed since call only uses writeMu + pendingMu).
	initCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if _, err := c.call(initCtx, "initialize", map[string]any{
		"protocolVersion":    1,
		"clientCapabilities": map[string]any{},
		"clientInfo":         map[string]any{"name": "pregravity", "version": "2.0.0"},
	}); err != nil {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		c.cmd = nil
		c.stdin = nil
		return fmt.Errorf("acp initialize: %w", err)
	}
	c.inited = true
	c.logger.Info("started agy acp server", "binary", c.agyBin, "sandbox", c.cfg.Antigravity.Sandbox)
	return nil
}

func (c *Client) readLoop(stdout io.Reader, cmd *exec.Cmd, waitDone chan struct{}, stderr *tailBuffer) {
	defer func() {
		_ = cmd.Wait()
		close(waitDone)
		errMsg := "agy acp exited unexpectedly"
		if tail := stderr.String(); tail != "" {
			errMsg += ": " + tail
		}
		c.failAllPending(errors.New(errMsg))
	}()

	r := bufio.NewReaderSize(stdout, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				var env rpcEnvelope
				if uErr := json.Unmarshal(trimmed, &env); uErr == nil {
					c.dispatch(env)
				}
			}
		}
		if err != nil {
			return
		}
	}
}

func (c *Client) dispatch(env rpcEnvelope) {
	hasID := len(env.ID) > 0 && string(env.ID) != "null"
	hasMethod := env.Method != ""

	// 1. Response to one of our outgoing client->server requests.
	if hasID && !hasMethod {
		key := normalizeID(env.ID)
		c.pendingMu.Lock()
		ch := c.pending[key]
		delete(c.pending, key)
		c.pendingMu.Unlock()
		if ch != nil {
			ch <- env
		}
		return
	}

	// 2. Server->client RPC request (e.g. session/request_permission).
	if hasID && hasMethod {
		go c.handleServerRequest(env)
		return
	}

	// 3. Server->client notification (e.g. session/update).
	if hasMethod && env.Method == "session/update" {
		c.handleSessionUpdate(env.Params)
	}
}

func (c *Client) handleServerRequest(env rpcEnvelope) {
	if env.Method != "session/request_permission" {
		_ = c.writeJSON(map[string]any{
			"jsonrpc": "2.0",
			"id":      env.ID,
			"error":   map[string]any{"code": -32601, "message": "unsupported client method: " + env.Method},
		})
		return
	}

	var p struct {
		SessionID string `json:"sessionId"`
		ToolCall  struct {
			Name     string         `json:"name"`
			Title    string         `json:"title"`
			Kind     string         `json:"kind"`
			Args     map[string]any `json:"args"`
			RawInput map[string]any `json:"rawInput"`
		} `json:"toolCall"`
		Options []PermissionOption `json:"options"`
	}
	if err := json.Unmarshal(env.Params, &p); err != nil {
		_ = c.writeJSON(map[string]any{
			"jsonrpc": "2.0",
			"id":      env.ID,
			"result":  map[string]any{"outcome": map[string]any{"outcome": "cancelled"}},
		})
		return
	}

	c.sessMu.Lock()
	sess := c.byACPID[p.SessionID]
	c.sessMu.Unlock()

	var handler PermissionHandler
	if sess != nil {
		sess.mu.Lock()
		handler = sess.permHandler
		sess.mu.Unlock()
	}

	args := p.ToolCall.Args
	if len(args) == 0 {
		args = p.ToolCall.RawInput
	}
	req := PermissionRequest{
		SessionID: p.SessionID,
		ToolName:  p.ToolCall.Name,
		Title:     p.ToolCall.Title,
		Kind:      p.ToolCall.Kind,
		Args:      args,
		Options:   p.Options,
	}

	var chosen string
	if handler != nil {
		permCtx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		sel, err := handler(permCtx, req)
		cancel()
		if err == nil {
			chosen = sel
		}
	}
	if chosen == "" {
		// Fail closed: select reject/deny option when no handler approved.
		for _, opt := range p.Options {
			if strings.Contains(opt.Kind, "reject") || strings.Contains(strings.ToLower(opt.OptionID), "deny") {
				chosen = opt.OptionID
				break
			}
		}
	}

	var outcome map[string]any
	if chosen != "" {
		outcome = map[string]any{"outcome": "selected", "optionId": chosen}
	} else {
		outcome = map[string]any{"outcome": "cancelled"}
	}
	_ = c.writeJSON(map[string]any{
		"jsonrpc": "2.0",
		"id":      env.ID,
		"result":  map[string]any{"outcome": outcome},
	})
}

func (c *Client) handleSessionUpdate(raw json.RawMessage) {
	var p struct {
		SessionID string `json:"sessionId"`
		Update    struct {
			SessionUpdate string          `json:"sessionUpdate"`
			Content       json.RawMessage `json:"content"`
			ToolCallID    string          `json:"toolCallId"`
			Name          string          `json:"name"`
			Title         string          `json:"title"`
			Status        string          `json:"status"`
			Args          map[string]any  `json:"args"`
			RawInput      map[string]any  `json:"rawInput"`
			RawOutput     json.RawMessage `json:"rawOutput"`
		} `json:"update"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		c.logger.Debug("unmarshal session/update failed", "err", err)
		return
	}

	c.sessMu.Lock()
	sess := c.byACPID[p.SessionID]
	c.sessMu.Unlock()
	if sess == nil {
		return
	}

	sess.mu.Lock()
	col := sess.activeTurn
	sess.mu.Unlock()
	if col == nil {
		return
	}

	col.mu.Lock()
	defer col.mu.Unlock()

	switch p.Update.SessionUpdate {
	case "agent_message_chunk":
		var chunk struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(p.Update.Content, &chunk) == nil && chunk.Type == "text" {
			col.chunks.WriteString(chunk.Text)
		}

	case "tool_call", "tool_call_update":
		c.logger.Debug("acp tool update", "event", p.Update.SessionUpdate, "id", p.Update.ToolCallID, "status", p.Update.Status, "name", p.Update.Name, "title", p.Update.Title)
		meta := col.toolMeta[p.Update.ToolCallID]
		args := p.Update.Args
		if len(args) == 0 {
			args = p.Update.RawInput
		}
		if len(args) > 0 {
			meta.args = args
		}
		candName := canonicalToolName(p.Update.Name, p.Update.Title, meta.args)
		if candName != "" {
			meta.name = candName
		}
		if p.Update.ToolCallID != "" {
			col.toolMeta[p.Update.ToolCallID] = meta
		}
		if p.Update.Status != "completed" {
			return
		}
		toolName := meta.name
		if toolName != "" && !col.seenTools[p.Update.ToolCallID] {
			col.seenTools[p.Update.ToolCallID] = true
			col.toolCalls = append(col.toolCalls, toolName)
			col.reaction = pickHigherReaction(col.reaction, reactionForTool(toolName, meta.args))
		}
		for _, payload := range []json.RawMessage{p.Update.RawOutput, p.Update.Content} {
			if len(payload) == 0 {
				continue
			}
			if toolName == "create_handoff" || strings.Contains(string(payload), `"ho-`) {
				if h := extractHandoff(payload); h != nil && !col.seenHandoff[h.ID] {
					col.seenHandoff[h.ID] = true
					col.handoffs = append(col.handoffs, *h)
				}
			}
		}
	}
}

func (c *Client) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := c.reqSeq.Add(1)
	idStr := fmt.Sprintf("%d", id)
	ch := make(chan rpcEnvelope, 1)

	c.pendingMu.Lock()
	c.pending[idStr] = ch
	c.pendingMu.Unlock()

	if err := c.writeJSON(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	}); err != nil {
		c.pendingMu.Lock()
		delete(c.pending, idStr)
		c.pendingMu.Unlock()
		return nil, err
	}

	select {
	case <-ctx.Done():
		c.pendingMu.Lock()
		delete(c.pending, idStr)
		c.pendingMu.Unlock()
		return nil, ctx.Err()
	case resp := <-ch:
		if resp.Error != nil {
			return nil, resp.Error
		}
		return resp.Result, nil
	}
}

func (c *Client) notify(method string, params any) error {
	return c.writeJSON(map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	})
}

func (c *Client) writeJSON(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.stdin == nil {
		return errors.New("agy acp process is not running")
	}
	_, err = c.stdin.Write(append(raw, '\n'))
	return err
}

func (c *Client) failAllPending(err error) {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	for k, ch := range c.pending {
		ch <- rpcEnvelope{Error: &rpcError{Code: -32000, Message: err.Error()}}
		delete(c.pending, k)
	}
}

func (c *Client) timestampPrefix() string {
	loc, err := c.cfg.Location()
	if err != nil {
		loc = time.Local
	}
	return fmt.Sprintf("[%s]\n", time.Now().In(loc).Format("Mon 2006-01-02 15:04 MST"))
}

func newTurnCollector() *turnCollector {
	return &turnCollector{
		seenTools:   make(map[string]bool),
		toolMeta:    make(map[string]toolCallMeta),
		seenHandoff: make(map[string]bool),
	}
}

func normalizeID(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		var unquoted string
		if json.Unmarshal(raw, &unquoted) == nil {
			return unquoted
		}
	}
	return s
}

func canonicalToolName(name, title string, args map[string]any) string {
	if name == "call_mcp_tool" || name == "mcp_tool" {
		if tn, ok := args["ToolName"].(string); ok && strings.TrimSpace(tn) != "" {
			return strings.TrimSpace(tn)
		}
		if tn, ok := args["toolName"].(string); ok && strings.TrimSpace(tn) != "" {
			return strings.TrimSpace(tn)
		}
		if after, ok := strings.CutPrefix(strings.TrimSpace(title), "MCP Tool "); ok && after != "" {
			return strings.TrimSpace(after)
		}
	}
	if strings.HasPrefix(name, "mcp_pregravity_") {
		return strings.TrimPrefix(name, "mcp_pregravity_")
	}
	if strings.TrimSpace(name) != "" {
		return strings.TrimSpace(name)
	}
	if after, ok := strings.CutPrefix(strings.TrimSpace(title), "MCP Tool "); ok && after != "" {
		return strings.TrimSpace(after)
	}
	return strings.TrimSpace(title)
}

func reactionForTool(toolName string, args map[string]any) string {
	switch toolName {
	case "create_handoff":
		return "⚡"
	case "set_trigger":
		return "🫡"
	case "update_user_profile", "update_memory", "append_memory", "log_note":
		return "👌"
	case "search_web", "read_url_content":
		return "🤓"
	case "run_command":
		cmd, _ := args["CommandLine"].(string)
		lower := strings.ToLower(cmd)
		if strings.Contains(lower, "calendar") && (strings.Contains(lower, "insert") || strings.Contains(lower, "patch")) {
			return "🫡"
		}
		if strings.Contains(lower, "tasks") && strings.Contains(lower, "insert") {
			return "🫡"
		}
		if strings.Contains(lower, "tasks") && strings.Contains(lower, "completed") {
			return "🎉"
		}
		return "👌"
	default:
		if strings.HasPrefix(toolName, "mcp_chrome") || strings.HasPrefix(toolName, "mcp_hearsay") {
			return "🤓"
		}
		return ""
	}
}

func pickHigherReaction(cur, cand string) string {
	if cand == "" {
		return cur
	}
	rank := func(e string) int {
		switch e {
		case "🎉":
			return 5
		case "⚡":
			return 4
		case "🫡":
			return 3
		case "🤓":
			return 2
		case "👌":
			return 1
		default:
			return 0
		}
	}
	if rank(cand) >= rank(cur) {
		return cand
	}
	return cur
}

func extractHandoff(raw json.RawMessage) *store.Handoff {
	var direct struct {
		Handoff *store.Handoff `json:"handoff"`
	}
	if json.Unmarshal(raw, &direct) == nil && direct.Handoff != nil && direct.Handoff.ID != "" {
		return direct.Handoff
	}
	var wrapped struct {
		Output string `json:"output"`
		Result string `json:"result"`
	}
	if json.Unmarshal(raw, &wrapped) == nil {
		for _, s := range []string{wrapped.Output, wrapped.Result} {
			if strings.TrimSpace(s) == "" {
				continue
			}
			var inner struct {
				Handoff *store.Handoff `json:"handoff"`
			}
			if json.Unmarshal([]byte(s), &inner) == nil && inner.Handoff != nil && inner.Handoff.ID != "" {
				return inner.Handoff
			}
		}
	}
	var rawStr string
	if json.Unmarshal(raw, &rawStr) == nil && rawStr != "" {
		var inner struct {
			Handoff *store.Handoff `json:"handoff"`
		}
		if json.Unmarshal([]byte(rawStr), &inner) == nil && inner.Handoff != nil && inner.Handoff.ID != "" {
			return inner.Handoff
		}
	}
	var contentBlocks []struct {
		Content struct {
			Text string `json:"text"`
		} `json:"content"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &contentBlocks) == nil {
		for _, blk := range contentBlocks {
			for _, s := range []string{blk.Content.Text, blk.Text} {
				if strings.TrimSpace(s) == "" {
					continue
				}
				var inner struct {
					Handoff *store.Handoff `json:"handoff"`
				}
				if json.Unmarshal([]byte(s), &inner) == nil && inner.Handoff != nil && inner.Handoff.ID != "" {
					return inner.Handoff
				}
			}
		}
	}
	return nil
}

func resolveNPX() string {
	if p, err := exec.LookPath("npx"); err == nil {
		return p
	}
	if home, err := os.UserHomeDir(); err == nil {
		candidate := filepath.Join(home, ".local", "bin", "npx")
		if _, statErr := os.Stat(candidate); statErr == nil {
			return candidate
		}
	}
	return ""
}

// sanitizedEnv removes Telegram bot secrets before spawning agy acp so no child
// process or tool can read PREGRAVITY_TELEGRAM_BOT_TOKEN from the environment.
func sanitizedEnv() []string {
	stripped := map[string]bool{
		"PREGRAVITY_TELEGRAM_BOT_TOKEN": true,
		"GEMINI_API_KEY":                true,
		"PREGRAVITY_GEMINI_API_KEY":     true,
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

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func writeAtomic(path string, data []byte, perm os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, perm); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
