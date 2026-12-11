package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"pregravity/internal/config"
	"pregravity/internal/store"
)

func TestServeStdioMemoryTriggersAndHandoff(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.Telegram.AllowedChatIDs = []int64{777}
	st, err := store.Open(dir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}

	srv := New(cfg, st)
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"update_user_profile","arguments":{"content":"# User Profile\n- Home airport: SFO"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"set_trigger","arguments":{"name":"Tokyo fares","prompt":"Check SFO->NRT fares","cron":"0 9 * * *"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"search_memory","arguments":{"query":"SFO"}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"create_handoff","arguments":{"title":"Fix auth","goal":"Clean up token refresh"}}}`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"nonexistent","arguments":{}}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := srv.ServeStdio(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("serve stdio: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 7 {
		t.Fatalf("expected 7 responses, got %d:\n%s", len(lines), out.String())
	}

	var listResp struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[1]), &listResp); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}
	if len(listResp.Result.Tools) < 10 {
		t.Fatalf("expected >=10 assistant tools, got %d", len(listResp.Result.Tools))
	}

	if !strings.Contains(lines[4], "USER.md") {
		t.Fatalf("expected search_memory to match USER.md, got: %s", lines[4])
	}
	if !strings.Contains(lines[5], "pickup_command") {
		t.Fatalf("expected create_handoff pickup_command, got: %s", lines[5])
	}
	if !strings.Contains(lines[6], `"isError":true`) {
		t.Fatalf("expected unknown tool isError=true, got: %s", lines[6])
	}

	triggers, err := st.ListTriggers(false)
	if err != nil || len(triggers) != 1 || triggers[0].ChatID != 777 {
		t.Fatalf("expected 1 persisted trigger for chat 777, got %+v err=%v", triggers, err)
	}
}
