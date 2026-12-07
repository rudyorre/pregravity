package assistant

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"pregravity/internal/config"
	"pregravity/internal/store"
)

func TestServeStdioMCPToolsAndExecution(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.Antigravity.InstanceName = "devbox-mcp"

	st, err := store.Open(dir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	asst := New(cfg, st, nil, nil)

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"add_task","arguments":{"title":"Ship Mode 1","priority":"high"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"get_context","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"create_handoff","arguments":{"title":"Debug build","goal":"Fix linker error"}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"run_shell","arguments":{"cmd":"whoami"}}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := asst.ServeStdioMCP(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("serve mcp: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 6 {
		t.Fatalf("expected 6 JSON-RPC responses (notification skipped), got %d:\n%s", len(lines), out.String())
	}

	// Verify tools/list includes get_context + native tools with lowercase JSON schema types.
	var listResp struct {
		Result struct {
			Tools []struct {
				Name        string         `json:"name"`
				InputSchema map[string]any `json:"inputSchema"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[1]), &listResp); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}
	found := map[string]bool{}
	for _, tl := range listResp.Result.Tools {
		found[tl.Name] = true
		if typ, _ := tl.InputSchema["type"].(string); typ != "object" {
			t.Fatalf("tool %s expected lowercase schema type \"object\", got %q", tl.Name, typ)
		}
	}
	for _, want := range []string{"get_context", "add_task", "update_task", "set_reminder", "create_handoff", "append_memory", "log_note"} {
		if !found[want] {
			t.Errorf("tools/list missing %q", want)
		}
	}

	// Verify add_task persisted to store.
	tasks, err := st.ListTasks("open")
	if err != nil || len(tasks) != 1 || tasks[0].Title != "Ship Mode 1" {
		t.Fatalf("expected persisted task from MCP add_task, got %+v err=%v", tasks, err)
	}

	// Verify get_context returns the newly created task.
	if !strings.Contains(lines[3], "Ship Mode 1") || !strings.Contains(lines[3], "devbox-mcp") {
		t.Fatalf("get_context missing expected snapshot data: %s", lines[3])
	}

	// Verify create_handoff returned pickup_command and persisted handoff.
	if !strings.Contains(lines[4], "pickup_command") {
		t.Fatalf("create_handoff missing pickup_command: %s", lines[4])
	}
	hs, err := st.ListHandoffs("open")
	if err != nil || len(hs) != 1 {
		t.Fatalf("expected 1 open handoff, got %+v err=%v", hs, err)
	}

	// Verify disallowed tool fails cleanly with isError=true.
	if !strings.Contains(lines[5], `"isError":true`) {
		t.Fatalf("expected disallowed tool to return isError=true, got: %s", lines[5])
	}
}
