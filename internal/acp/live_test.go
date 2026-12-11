package acp

import (
	"bytes"
	"context"
	"encoding/base64"
	"image"
	"image/color"
	"image/png"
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

// TestLiveACPIntegration exercises Pregravity v2 end-to-end against the real unmodified
// `agy acp` binary and a compiled `pregravity` binary. Gated by PREGRAVITY_LIVE_ACP=1.
func TestLiveACPIntegration(t *testing.T) {
	if os.Getenv("PREGRAVITY_LIVE_ACP") != "1" {
		t.Skip("set PREGRAVITY_LIVE_ACP=1 to run live integration test against real agy acp")
	}

	exePath := os.Getenv("PREGRAVITY_TEST_BIN")
	if exePath == "" {
		t.Fatal("PREGRAVITY_TEST_BIN must point to the built pregravity binary")
	}
	if _, err := os.Stat(exePath); err != nil {
		t.Fatalf("PREGRAVITY_TEST_BIN %q: %v", exePath, err)
	}

	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	cfgPath := filepath.Join(tmp, "config.json")

	cfg := config.Default()
	cfg.DataDir = dataDir
	cfg.Telegram.AllowedChatIDs = []int64{42}
	cfg.Antigravity.Model = "gemini-4-hydrogen-low"
	cfg.Antigravity.TurnTimeout = 120
	cfg.Browser.Enabled = false
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}

	st, err := store.Open(dataDir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if err := st.WriteUserProfile("# User Profile\n- Favorite coffee: Cortado\n- Home airport: SFO\n"); err != nil {
		t.Fatalf("write USER.md: %v", err)
	}
	if err := st.AppendMemory("Comparing summer trips to Kyoto"); err != nil {
		t.Fatalf("append MEMORY.md: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	client, err := NewClient(cfg, st, cfgPath, exePath, logger)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer client.Close()

	// Build a valid 24x24 solid red PNG image block.
	img := image.NewRGBA(image.Rect(0, 0, 24, 24))
	for y := 0; y < 24; y++ {
		for x := 0; x < 24; x++ {
			img.Set(x, y, color.RGBA{R: 220, G: 20, B: 20, A: 255})
		}
	}
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}

	// Turn 1: Verify SessionStart context (USER.md), image input, and eager pregravity MCP auto-allow.
	ctx1, cancel1 := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel1()

	var turn1Perms []PermissionRequest
	var permMu sync.Mutex
	reply1, err := client.Prompt(ctx1, "tg-42", []ContentBlock{
		{
			Type: "text",
			Text: "Do three quick things and answer concisely: " +
				"(1) State my favorite coffee from USER.md in your session context. " +
				"(2) State the dominant color of the attached image. " +
				"(3) Call your pregravity MCP tool `set_trigger` to create a one-shot trigger named 'live-test-ping' with at='2030-01-01T10:00:00Z' and prompt='ping'.",
		},
		{
			Type:     "image",
			Data:     base64.StdEncoding.EncodeToString(pngBuf.Bytes()),
			MimeType: "image/png",
		},
	}, func(ctx context.Context, req PermissionRequest) (string, error) {
		permMu.Lock()
		turn1Perms = append(turn1Perms, req)
		permMu.Unlock()
		t.Logf("Turn 1 unexpected permission prompt: tool=%q title=%q args=%v", req.ToolName, req.Title, req.Args)
		return req.Options[0].OptionID, nil
	})
	if err != nil {
		t.Fatalf("Turn 1 Prompt failed: %v", err)
	}
	t.Logf("Turn 1 reply: %s", reply1.Text)
	t.Logf("Turn 1 tools: %v reaction=%q", reply1.ToolCalls, reply1.Reaction)
	if len(reply1.ToolCalls) == 0 {
		t.Errorf("expected Turn 1 reply.ToolCalls to record set_trigger")
	}
	if reply1.Reaction != "🫡" {
		t.Errorf("expected Turn 1 reaction 🫡 for set_trigger, got %q", reply1.Reaction)
	}

	lower1 := strings.ToLower(reply1.Text)
	if !strings.Contains(lower1, "cortado") {
		t.Errorf("expected Turn 1 reply to reference Cortado from USER.md SessionStart hook, got: %s", reply1.Text)
	}
	if !strings.Contains(lower1, "red") {
		t.Errorf("expected Turn 1 reply to identify red image, got: %s", reply1.Text)
	}
	triggers, err := st.ListTriggers(true)
	if err != nil {
		t.Fatalf("ListTriggers: %v", err)
	}
	foundTrigger := false
	for _, tr := range triggers {
		if tr.Name == "live-test-ping" {
			foundTrigger = true
		}
	}
	if !foundTrigger {
		t.Errorf("expected pregravity MCP set_trigger to create 'live-test-ping', got triggers: %+v", triggers)
	}
	if len(turn1Perms) > 0 {
		t.Errorf("expected 0 permission prompts on Turn 1 (pregravity MCP should be auto-allowed), got %d: %+v", len(turn1Perms), turn1Perms)
	}

	// Turn 2: Verify PreToolUse `force_ask` pops up ACP session/request_permission on run_command,
	// and executes cleanly once allowed.
	ctx2, cancel2 := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel2()

	var turn2Perms []PermissionRequest
	reply2, err := client.Prompt(ctx2, "tg-42", []ContentBlock{
		{
			Type: "text",
			Text: "Execute the shell command `echo pregravity_gate_ok` right now using run_command and reply with its exact stdout.",
		},
	}, func(ctx context.Context, req PermissionRequest) (string, error) {
		permMu.Lock()
		turn2Perms = append(turn2Perms, req)
		permMu.Unlock()
		t.Logf("Turn 2 permission prompt received: tool=%q title=%q options=%+v", req.ToolName, req.Title, req.Options)
		for _, opt := range req.Options {
			if strings.Contains(opt.Kind, "allow") {
				return opt.OptionID, nil
			}
		}
		return req.Options[0].OptionID, nil
	})
	if err != nil {
		t.Fatalf("Turn 2 Prompt failed: %v", err)
	}
	t.Logf("Turn 2 reply: %s", reply2.Text)
	if len(turn2Perms) == 0 {
		t.Fatalf("expected PreToolUse force_ask to trigger ACP session/request_permission for run_command, got 0 prompts")
	}
	if !strings.Contains(reply2.Text, "pregravity_gate_ok") {
		t.Errorf("expected Turn 2 reply to include 'pregravity_gate_ok', got: %s", reply2.Text)
	}

	// Turn 3: Verify persisted ACP session ID resumes cleanly across a fresh Client process!
	savedID := st.LoadACPSessionID("tg-42")
	if savedID == "" {
		t.Fatal("expected persisted ACP session ID for chat:live")
	}
	client.Close()

	client2, err := NewClient(cfg, st, cfgPath, exePath, logger)
	if err != nil {
		t.Fatalf("NewClient 2: %v", err)
	}
	defer client2.Close()

	ctx3, cancel3 := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel3()
	reply3, err := client2.Prompt(ctx3, "tg-42", []ContentBlock{
		{
			Type: "text",
			Text: "What exact token did the shell command echo in our previous message?",
		},
	}, nil)
	if err != nil {
		t.Fatalf("Turn 3 resumed Prompt failed: %v", err)
	}
	t.Logf("Turn 3 resumed reply: %s", reply3.Text)
	if !strings.Contains(reply3.Text, "pregravity_gate_ok") {
		t.Errorf("expected resumed session to remember 'pregravity_gate_ok', got: %s", reply3.Text)
	}
	if gotID := st.LoadACPSessionID("tg-42"); gotID != savedID {
		t.Errorf("expected session/resume to keep ACP session ID %q, got %q", savedID, gotID)
	}
}
