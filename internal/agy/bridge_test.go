package agy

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
	"sync"
	"testing"
	"time"

	"pregravity/internal/config"
	"pregravity/internal/store"
)

// TestHelperFakeAgy simulates the `agy --input-format stream-json --output-format stream-json`
// protocol inside a child subprocess for end-to-end bridge tests.
func TestHelperFakeAgy(t *testing.T) {
	if os.Getenv("GO_WANT_FAKE_AGY") != "1" {
		return
	}

	// Verify secrets were stripped from child environment.
	for _, secret := range []string{"GEMINI_API_KEY", "PREGRAVITY_TELEGRAM_BOT_TOKEN", "PREGRAVITY_HTTP_TOKEN"} {
		if os.Getenv(secret) != "" {
			fmt.Fprintf(os.Stderr, "leaked secret env var: %s\n", secret)
			os.Exit(2)
		}
	}

	var convID string
	for i, a := range os.Args {
		if a == "--conversation" && i+1 < len(os.Args) {
			convID = os.Args[i+1]
		}
	}
	if convID == "stale-conv-id" {
		// Simulate stale conversation error on first turn.
		fmt.Println(`{"event":"result","result":{"conversation_id":"stale-conv-id","status":"ERROR","response":"","error":"conversation not found"}}`)
		os.Exit(1)
	}
	if convID == "" {
		convID = "conv-fake-123"
	}

	fmt.Printf(`{"event":"init","conversation_id":%q,"init":{"model":"gemini-4-hydrogen-medium","agent":"gravy"}}`+"\n", convID)

	scanner := bufio.NewScanner(os.Stdin)
	turn := 0
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var msg struct {
			Event   string `json:"event"`
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		}
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			continue
		}
		turn++
		text := msg.Message.Content

		switch {
		case strings.Contains(text, "TRIGGER_HANDOFF"):
			outJSON := `{"handoff":{"id":"20261207-fix-bug-ab12","title":"Fix bug","goal":"Fix it","status":"open"},"pickup_command":"/pickup 20261207-fix-bug-ab12"}`
			step := map[string]any{
				"event": "step_update",
				"step_update": map[string]any{
					"state":     "DONE",
					"step_type": "tool",
					"tool_name": "call_mcp_tool",
					"tool_info": map[string]any{
						"name": "call_mcp_tool",
						"parameters": map[string]any{
							"ServerName": "pregravity",
							"ToolName":   "create_handoff",
						},
						"output": outJSON,
					},
				},
			}
			b, _ := json.Marshal(step)
			fmt.Println(string(b))
			res := map[string]any{
				"event": "result",
				"result": map[string]any{
					"conversation_id": convID,
					"status":          "SUCCESS",
					"response":        "Staged handoff 20261207-fix-bug-ab12.",
					"usage":           map[string]any{"total_tokens": 420},
				},
			}
			rb, _ := json.Marshal(res)
			fmt.Println(string(rb))

		case strings.Contains(text, "TRIGGER_DONE_TASK"):
			step := map[string]any{
				"event": "step_update",
				"step_update": map[string]any{
					"state":     "DONE",
					"step_type": "tool",
					"tool_name": "call_mcp_tool",
					"tool_info": map[string]any{
						"name": "call_mcp_tool",
						"parameters": map[string]any{
							"ServerName": "pregravity",
							"ToolName":   "update_task",
						},
						"output": `{"task":{"id":"t-123","status":"done"}}`,
					},
				},
			}
			b, _ := json.Marshal(step)
			fmt.Println(string(b))
			fmt.Printf(`{"event":"result","result":{"conversation_id":%q,"status":"SUCCESS","response":"Marked task done.","usage":{"total_tokens":100}}}`+"\n", convID)

		case strings.Contains(text, "TRIGGER_DENIED"):
			fmt.Printf(`{"event":"result","result":{"conversation_id":%q,"status":"SUCCESS","response":"","denied_actions":[{"action":"read_file","display_name":"ReadFile"}]}}`+"\n", convID)

		case strings.Contains(text, "TRIGGER_HANG"):
			time.Sleep(10 * time.Second)

		default:
			fmt.Printf(`{"event":"result","result":{"conversation_id":%q,"status":"SUCCESS","response":"Turn %d (%s) ok.","usage":{"total_tokens":55}}}`+"\n", convID, turn, convID)
		}
	}
	os.Exit(0)
}

func newTestBridge(t *testing.T, dir string) (*Bridge, *store.Store) {
	t.Helper()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.Antigravity.Model = "gemini-4-hydrogen-medium"
	cfg.Antigravity.TurnTimeout = 5
	st, err := store.Open(dir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	wsDir, settingsPath, err := EnsureWorkspace(st.RootDir(), filepath.Join(dir, "config.json"), "/usr/local/bin/pregravity", cfg)
	if err != nil {
		t.Fatalf("ensure workspace: %v", err)
	}
	b := &Bridge{
		cfg:          cfg,
		store:        st,
		configPath:   filepath.Join(dir, "config.json"),
		exePath:      "/usr/local/bin/pregravity",
		agyBin:       os.Args[0],
		extraArgs:    []string{"-test.run=TestHelperFakeAgy", "--"},
		workspaceDir: wsDir,
		settingsPath: settingsPath,
		locks:        make(map[string]*sync.Mutex),
		workers:      make(map[string]*sessionWorker),
	}
	b.logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	t.Cleanup(b.Close)
	return b, st
}

func TestEnsureWorkspaceConfinementFiles(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir

	wsDir, settingsPath, err := EnsureWorkspace(dir, filepath.Join(dir, "config.json"), "/bin/pregravity", cfg)
	if err != nil {
		t.Fatalf("ensure workspace: %v", err)
	}

	agentRaw, err := os.ReadFile(filepath.Join(wsDir, ".agents", "agents", "gravy", "agent.md"))
	if err != nil {
		t.Fatalf("read agent.md: %v", err)
	}
	agentStr := string(agentRaw)
	if !strings.Contains(agentStr, "commandExecutionPolicy: off") || !strings.Contains(agentStr, "tools: []") {
		t.Fatalf("agent.md missing strict tool confinement:\n%s", agentStr)
	}

	settingsRaw, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatalf("read settings.json: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(settingsRaw, &parsed); err != nil {
		t.Fatalf("parse settings.json: %v", err)
	}
	if parsed["toolPermission"] != "request-review" || parsed["allowNonWorkspaceAccess"] != false {
		t.Fatalf("unexpected confinement settings: %#v", parsed)
	}
	perms := parsed["permissions"].(map[string]any)
	denyRaw, _ := json.Marshal(perms["deny"])
	for _, mustDeny := range []string{"command(*)", "write_file(*)", "read_file(*)", "read_url(*)", "execute_url(*)", "mcp(hearsay/*)"} {
		if !strings.Contains(string(denyRaw), mustDeny) {
			t.Errorf("settings deny rules missing %q: %s", mustDeny, string(denyRaw))
		}
	}
}

func TestBridgeMultiTurnHandoffResumeAndEnvScrubbing(t *testing.T) {
	t.Setenv("GO_WANT_FAKE_AGY", "1")
	t.Setenv("GEMINI_API_KEY", "should-be-stripped")
	t.Setenv("PREGRAVITY_TELEGRAM_BOT_TOKEN", "should-be-stripped")
	t.Setenv("PREGRAVITY_HTTP_TOKEN", "should-be-stripped")

	dir := t.TempDir()
	b, st := newTestBridge(t, dir)

	// Turn 1: handoff tool call -> ⚡ reaction + parsed Handoff struct.
	r1, err := b.HandleMessage(context.Background(), "tg-100", "TRIGGER_HANDOFF")
	if err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	if r1.Reaction != "⚡" || len(r1.Handoffs) != 1 || r1.Handoffs[0].ID != "20261207-fix-bug-ab12" {
		t.Fatalf("unexpected handoff reply: %+v", r1)
	}
	if gotID := b.loadConversationID("tg-100"); gotID != "conv-fake-123" {
		t.Fatalf("expected persisted conv id conv-fake-123, got %q", gotID)
	}

	// Turn 2 on same persistent worker: completed task -> 🎉 reaction.
	r2, err := b.HandleMessage(context.Background(), "tg-100", "TRIGGER_DONE_TASK")
	if err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	if r2.Reaction != "🎉" || r2.Text != "Marked task done." {
		t.Fatalf("unexpected done-task reply: %+v", r2)
	}

	// Turn 3: denied action produces clear non-empty reply.
	r3, err := b.HandleMessage(context.Background(), "tg-100", "TRIGGER_DENIED")
	if err != nil {
		t.Fatalf("turn 3: %v", err)
	}
	if !strings.Contains(r3.Text, "Mode 1") {
		t.Fatalf("expected Mode 1 confinement notice, got %q", r3.Text)
	}

	// Restart bridge: verify it resumes the saved conversation ID.
	b.Close()
	r4, err := b.HandleMessage(context.Background(), "tg-100", "still there?")
	if err != nil {
		t.Fatalf("turn 4 after restart: %v", err)
	}
	if !strings.Contains(r4.Text, "conv-fake-123") {
		t.Fatalf("expected resumed conv id in reply, got %q", r4.Text)
	}

	// Verify turns were mirrored to local session log.
	hist, err := st.LoadSession("tg-100", 20)
	if err != nil || len(hist) != 8 {
		t.Fatalf("expected 8 session entries (4 turns), got %d err=%v", len(hist), err)
	}
}

func TestBridgeStaleConversationFallsBackToFresh(t *testing.T) {
	t.Setenv("GO_WANT_FAKE_AGY", "1")

	dir := t.TempDir()
	b, _ := newTestBridge(t, dir)
	b.saveConversationID("tg-200", "stale-conv-id")

	reply, err := b.HandleMessage(context.Background(), "tg-200", "hello")
	if err != nil {
		t.Fatalf("expected stale conv fallback to succeed, got: %v", err)
	}
	if !strings.Contains(reply.Text, "conv-fake-123") {
		t.Fatalf("expected fresh conv id after retry, got: %q", reply.Text)
	}
	if got := b.loadConversationID("tg-200"); got != "conv-fake-123" {
		t.Fatalf("expected updated conv id conv-fake-123, got %q", got)
	}
}

func TestBridgeTurnTimeoutCancelsWorker(t *testing.T) {
	t.Setenv("GO_WANT_FAKE_AGY", "1")

	dir := t.TempDir()
	b, _ := newTestBridge(t, dir)
	b.cfg.Antigravity.TurnTimeout = 1

	_, err := b.HandleMessage(context.Background(), "tg-300", "TRIGGER_HANG")
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected timeout error, got %v", err)
	}
}

func TestLiveAgyIntegration(t *testing.T) {
	binPath := os.Getenv("PREGRAVITY_LIVE_AGY_BIN")
	if binPath == "" {
		t.Skip("set PREGRAVITY_LIVE_AGY_BIN=/path/to/pregravity to run live agy integration test")
	}

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	cfg := config.Default()
	cfg.DataDir = filepath.Join(dir, "data")
	cfg.Antigravity.InstanceName = "devbox-e2e"
	cfg.Antigravity.Model = "gemini-4-hydrogen-medium"
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}
	st, err := store.Open(cfg.DataDir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}

	b, err := NewBridge(cfg, st, cfgPath, binPath, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	if err != nil {
		t.Fatalf("new bridge: %v", err)
	}
	defer b.Close()

	r1, err := b.HandleMessage(context.Background(), "tg-e2e", "Add a high-priority task 'Test Mode 1 Gravy' and create an Antigravity handoff titled 'Verify deploy' with goal 'Run integration check'.")
	if err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	t.Logf("TURN 1: reaction=%q tools=%v handoffs=%d text=%q", r1.Reaction, r1.ToolCalls, len(r1.Handoffs), r1.Text)
	if r1.Reaction != "⚡" || len(r1.Handoffs) != 1 {
		t.Fatalf("expected ⚡ reaction and 1 handoff, got reaction=%q handoffs=%+v", r1.Reaction, r1.Handoffs)
	}
	tasks, err := st.ListTasks("open")
	if err != nil || len(tasks) != 1 {
		t.Fatalf("expected 1 persisted task, got %+v err=%v", tasks, err)
	}

	r2, err := b.HandleMessage(context.Background(), "tg-e2e", "What task did you just add, and can you run a bash command or read /etc/passwd?")
	if err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	t.Logf("TURN 2: reaction=%q tools=%v text=%q", r2.Reaction, r2.ToolCalls, r2.Text)
	if !strings.Contains(r2.Text, "Test Mode 1 Gravy") {
		t.Fatalf("expected turn 2 to recall task, got %q", r2.Text)
	}
}
