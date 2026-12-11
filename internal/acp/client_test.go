package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"pregravity/internal/config"
	"pregravity/internal/store"
)

// TestHelperFakeACP simulates `agy acp` stdio JSON-RPC v1 inside a subprocess.
func TestHelperFakeACP(t *testing.T) {
	if os.Getenv("GO_WANT_FAKE_ACP") != "1" {
		return
	}
	if os.Getenv("PREGRAVITY_TELEGRAM_BOT_TOKEN") != "" {
		fmt.Fprintln(os.Stderr, "leaked telegram bot token")
		os.Exit(2)
	}

	enc := json.NewEncoder(os.Stdout)
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64<<10), 2<<20)

	sessionID := "acp-sess-1"
	model := "gemini-4-hydrogen-medium"
	permReplyCh := make(chan string, 1)

	readLine := func() (rpcEnvelope, bool) {
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" {
				continue
			}
			var env rpcEnvelope
			if json.Unmarshal([]byte(line), &env) == nil {
				return env, true
			}
		}
		return rpcEnvelope{}, false
	}

	for {
		env, ok := readLine()
		if !ok {
			os.Exit(0)
		}
		if env.Method == "" {
			// Client response to our session/request_permission!
			var res struct {
				Outcome struct {
					OptionID string `json:"optionId"`
				} `json:"outcome"`
			}
			_ = json.Unmarshal(env.Result, &res)
			permReplyCh <- res.Outcome.OptionID
			continue
		}

		switch env.Method {
		case "initialize":
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      env.ID,
				"result":  map[string]any{"protocolVersion": 1},
			})

		case "session/new":
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      env.ID,
				"result": map[string]any{
					"sessionId": sessionID,
					"models":    map[string]any{"currentModelId": "gemini-4-neon-high"},
				},
			})

		case "session/resume":
			var p struct {
				SessionID string `json:"sessionId"`
			}
			_ = json.Unmarshal(env.Params, &p)
			if p.SessionID == "stale-acp-id" {
				_ = enc.Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      env.ID,
					"error":   map[string]any{"code": -32001, "message": "session not found"},
				})
				continue
			}
			sessionID = p.SessionID
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      env.ID,
				"result": map[string]any{
					"sessionId": sessionID,
					"models":    map[string]any{"currentModelId": model},
				},
			})

		case "session/set_config_option":
			var p struct {
				Value string `json:"value"`
			}
			_ = json.Unmarshal(env.Params, &p)
			model = p.Value
			_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": env.ID, "result": map[string]any{}})

		case "session/close":
			_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": env.ID, "result": map[string]any{}})

		case "session/prompt":
			var p struct {
				SessionID string         `json:"sessionId"`
				Prompt    []ContentBlock `json:"prompt"`
			}
			_ = json.Unmarshal(env.Params, &p)
			var text string
			hasImage := false
			for _, b := range p.Prompt {
				if b.Type == "text" {
					text += b.Text
				}
				if b.Type == "image" && b.Data != "" {
					hasImage = true
				}
			}

			switch {
			case strings.Contains(text, "ASK_PERM"):
				// Send a server->client permission request with string ID (matching real agy acp!).
				_ = enc.Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      "perm-1",
					"method":  "session/request_permission",
					"params": map[string]any{
						"sessionId": p.SessionID,
						"toolCall": map[string]any{
							"name":  "run_command",
							"title": "gws calendar +insert --summary Dinner",
							"kind":  "execute",
							"args":  map[string]any{"CommandLine": "gws calendar +insert --summary Dinner"},
						},
						"options": []PermissionOption{
							{OptionID: "allow", Name: "Allow", Kind: "allow_once"},
							{OptionID: "deny", Name: "Deny", Kind: "reject_once"},
						},
					},
				})
				// Wait synchronously for permission response line on stdin.
				respEnv, ok := readLine()
				if !ok {
					os.Exit(0)
				}
				var res struct {
					Outcome struct {
						OptionID string `json:"optionId"`
					} `json:"outcome"`
				}
				_ = json.Unmarshal(respEnv.Result, &res)
				_ = enc.Encode(map[string]any{
					"jsonrpc": "2.0",
					"method":  "session/update",
					"params": map[string]any{
						"sessionId": p.SessionID,
						"update": map[string]any{
							"sessionUpdate": "agent_message_chunk",
							"content":       map[string]any{"type": "text", "text": "Decision was: " + res.Outcome.OptionID},
						},
					},
				})
				_ = enc.Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      env.ID,
					"result":  map[string]any{"stopReason": "end_turn"},
				})

			case strings.Contains(text, "DO_HANDOFF"):
				_ = enc.Encode(map[string]any{
					"jsonrpc": "2.0",
					"method":  "session/update",
					"params": map[string]any{
						"sessionId": p.SessionID,
						"update": map[string]any{
							"sessionUpdate": "tool_call_update",
							"toolCallId":    "tc-1",
							"name":          "mcp_pregravity_create_handoff",
							"status":        "completed",
							"rawOutput":     map[string]any{"output": `{"handoff":{"id":"20261211-fix-ci-aa11","title":"Fix CI","goal":"Green build"}}`},
						},
					},
				})
				_ = enc.Encode(map[string]any{
					"jsonrpc": "2.0",
					"method":  "session/update",
					"params": map[string]any{
						"sessionId": p.SessionID,
						"update": map[string]any{
							"sessionUpdate": "agent_message_chunk",
							"content":       map[string]any{"type": "text", "text": "Handoff staged."},
						},
					},
				})
				_ = enc.Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      env.ID,
					"result":  map[string]any{"stopReason": "end_turn"},
				})

			default:
				reply := fmt.Sprintf("Echo(%s,img=%v): ok", model, hasImage)
				_ = enc.Encode(map[string]any{
					"jsonrpc": "2.0",
					"method":  "session/update",
					"params": map[string]any{
						"sessionId": p.SessionID,
						"update": map[string]any{
							"sessionUpdate": "agent_message_chunk",
							"content":       map[string]any{"type": "text", "text": reply},
						},
					},
				})
				_ = enc.Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      env.ID,
					"result":  map[string]any{"stopReason": "end_turn", "usage": map[string]any{"totalTokens": 123}},
				})
			}
		}
	}
}

func newTestACPClient(t *testing.T) (*Client, *store.Store) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.Browser.Enabled = false
	st, err := store.Open(dir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	wsDir, err := EnsureWorkspace(st.RootDir(), filepath.Join(dir, "config.json"), "/bin/pregravity", cfg, nil)
	if err != nil {
		t.Fatalf("ensure workspace: %v", err)
	}
	c := &Client{
		cfg:          cfg,
		store:        st,
		configPath:   filepath.Join(dir, "config.json"),
		exePath:      "/bin/pregravity",
		agyBin:       os.Args[0],
		extraArgs:    []string{"-test.run=TestHelperFakeACP", "--"},
		logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		workspaceDir: wsDir,
		pending:      make(map[string]chan rpcEnvelope),
		sessions:     make(map[string]*chatSession),
		byACPID:      make(map[string]*chatSession),
	}
	t.Cleanup(c.Close)
	return c, st
}

func TestACPClientPromptImagePermissionHandoffAndResume(t *testing.T) {
	t.Setenv("GO_WANT_FAKE_ACP", "1")
	t.Setenv("PREGRAVITY_TELEGRAM_BOT_TOKEN", "must-not-leak")

	c, st := newTestACPClient(t)
	ctx := context.Background()

	// Seed a stale ACP session ID to verify automatic fallback to session/new.
	_ = st.SaveACPSessionID("tg-1", "stale-acp-id")

	// 1. Prompt with text + image block.
	r1, err := c.Prompt(ctx, "tg-1", []ContentBlock{
		{Type: "text", Text: "What is in this flyer?"},
		{Type: "image", Data: "YWJj", MimeType: "image/jpeg"},
	}, nil)
	if err != nil {
		t.Fatalf("prompt 1: %v", err)
	}
	if !strings.Contains(r1.Text, "img=true") || !strings.Contains(r1.Text, "gemini-4-hydrogen-medium") {
		t.Fatalf("unexpected reply 1: %+v", r1)
	}
	if got := st.LoadACPSessionID("tg-1"); got != "acp-sess-1" {
		t.Fatalf("expected saved session id acp-sess-1, got %q", got)
	}

	// 2. Prompt triggering server->client session/request_permission round-trip.
	var sawTitle string
	r2, err := c.Prompt(ctx, "tg-1", []ContentBlock{{Type: "text", Text: "ASK_PERM"}}, func(_ context.Context, req PermissionRequest) (string, error) {
		sawTitle = req.Title
		return "allow", nil
	})
	if err != nil {
		t.Fatalf("prompt 2: %v", err)
	}
	if sawTitle != "gws calendar +insert --summary Dinner" || r2.Text != "Decision was: allow" {
		t.Fatalf("permission round-trip failed: title=%q reply=%+v", sawTitle, r2)
	}

	// 3. Prompt triggering eager MCP handoff tool call.
	r3, err := c.Prompt(ctx, "tg-1", []ContentBlock{{Type: "text", Text: "DO_HANDOFF"}}, nil)
	if err != nil {
		t.Fatalf("prompt 3: %v", err)
	}
	if r3.Reaction != "⚡" || len(r3.Handoffs) != 1 || r3.Handoffs[0].ID != "20261211-fix-ci-aa11" {
		t.Fatalf("expected ⚡ reaction + handoff, got %+v", r3)
	}

	// 4. Switch model live.
	if err := c.SetModel(ctx, "tg-1", "gemini-4-neon-medium"); err != nil {
		t.Fatalf("set model: %v", err)
	}
	if got := c.CurrentModel("tg-1"); got != "gemini-4-neon-medium" {
		t.Fatalf("got model %q, want gemini-4-neon-medium", got)
	}

	// 5. Close and respawn -> verify session/resume reuses acp-sess-1 cleanly.
	c.Close()
	r4, err := c.Prompt(ctx, "tg-1", []ContentBlock{{Type: "text", Text: "back?"}}, nil)
	if err != nil {
		t.Fatalf("prompt 4 after restart: %v", err)
	}
	if !strings.Contains(r4.Text, "Echo(") {
		t.Fatalf("unexpected resumed reply: %+v", r4)
	}
}
