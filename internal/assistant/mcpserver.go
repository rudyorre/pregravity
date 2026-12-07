package assistant

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"
)

// ServeStdioMCP runs a zero-dependency MCP stdio server exposing Pregravity's
// strictly confined accountability and handoff toolset (plus any vetted MCP
// tools attached via SetMCPManager). Intended for unmodified Antigravity CLI
// sessions (`pregravity mcp gravy`) so Gravy never needs shell or file tools.
func (a *Assistant) ServeStdioMCP(ctx context.Context, in io.Reader, out io.Writer) error {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 64<<10), 2<<20)
	enc := json.NewEncoder(out)

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var req struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id,omitempty"`
			Method  string          `json:"method"`
			Params  json.RawMessage `json:"params,omitempty"`
		}
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			continue
		}
		// Notifications have no id and expect no reply.
		if len(req.ID) == 0 || string(req.ID) == "null" {
			continue
		}

		writeResult := func(res any) {
			_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": res})
		}
		writeErr := func(code int, msg string) {
			_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": code, "message": msg}})
		}

		switch req.Method {
		case "initialize":
			writeResult(map[string]any{
				"protocolVersion": "2024-11-05",
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "pregravity", "version": "1.0"},
			})

		case "tools/list":
			writeResult(map[string]any{"tools": a.mcpToolList()})

		case "tools/call":
			var p struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			if err := json.Unmarshal(req.Params, &p); err != nil {
				writeErr(-32602, "invalid params")
				continue
			}
			res := a.callMCPTool(ctx, p.Name, p.Arguments)
			payload, _ := json.Marshal(res)
			if errMsg, isErr := res["error"].(string); isErr && errMsg != "" {
				writeResult(map[string]any{
					"isError": true,
					"content": []any{map[string]any{"type": "text", "text": errMsg}},
				})
				continue
			}
			writeResult(map[string]any{
				"content": []any{map[string]any{"type": "text", "text": string(payload)}},
			})

		default:
			writeErr(-32601, fmt.Sprintf("unsupported method %q", req.Method))
		}
	}
	return scanner.Err()
}

func (a *Assistant) mcpToolList() []map[string]any {
	tools := []map[string]any{
		{
			"name":        "get_context",
			"description": "Return current local date/time, durable MEMORY.md, open tasks, pending reminders, recent Antigravity handoffs, and today's journal.",
			"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
			"annotations": map[string]any{"readOnlyHint": true, "destructiveHint": false, "idempotentHint": true},
		},
	}
	for _, decl := range a.toolDeclarations() {
		tools = append(tools, map[string]any{
			"name":        decl.Name,
			"description": decl.Description,
			"inputSchema": convertGeminiSchemaToMCP(decl.Parameters),
		})
	}
	return tools
}

func (a *Assistant) callMCPTool(ctx context.Context, name string, args map[string]any) map[string]any {
	if name == "get_context" {
		return a.buildContextSnapshot()
	}
	res, _, _ := a.executeTool(ctx, name, args)
	return res
}

func (a *Assistant) buildContextSnapshot() map[string]any {
	loc, err := a.cfg.Location()
	if err != nil {
		loc = time.Local
	}
	now := time.Now().In(loc)
	snap := map[string]any{
		"now":          now.Format("Monday, 2006-01-02 15:04 MST"),
		"timezone":     loc.String(),
		"dashboard":    a.cfg.Antigravity.DashboardURL,
		"instance":     a.cfg.Antigravity.InstanceName,
		"pickup_skill": a.cfg.Antigravity.PickupSkill,
	}
	if mem, err := a.store.ReadMemory(); err == nil {
		snap["memory"] = strings.TrimSpace(mem)
	}
	if tasks, err := a.store.ListTasks("open"); err == nil {
		snap["open_tasks"] = tasks
	}
	if rems, err := a.store.ListReminders(false); err == nil {
		snap["pending_reminders"] = rems
	}
	if handoffs, err := a.store.ListHandoffs("all"); err == nil {
		if len(handoffs) > 6 {
			handoffs = handoffs[:6]
		}
		snap["recent_handoffs"] = handoffs
	}
	if journal, err := a.store.ReadTodayJournal(); err == nil {
		snap["today_journal"] = strings.TrimSpace(journal)
	}
	return snap
}

func convertGeminiSchemaToMCP(schema map[string]any) map[string]any {
	if len(schema) == 0 {
		return map[string]any{"type": "object", "properties": map[string]any{}}
	}
	out := make(map[string]any, len(schema))
	for k, v := range schema {
		switch k {
		case "type":
			if s, ok := v.(string); ok {
				out[k] = strings.ToLower(s)
			}
		case "properties":
			if props, ok := v.(map[string]any); ok {
				cp := make(map[string]any, len(props))
				for pk, pv := range props {
					if pm, ok := pv.(map[string]any); ok {
						cp[pk] = convertGeminiSchemaToMCP(pm)
					}
				}
				out[k] = cp
			}
		case "items":
			if im, ok := v.(map[string]any); ok {
				out[k] = convertGeminiSchemaToMCP(im)
			}
		default:
			out[k] = v
		}
	}
	if _, ok := out["type"]; !ok {
		out["type"] = "object"
	}
	return out
}

// PickHigherPriorityReaction returns whichever Telegram emoji reaction has
// higher visual priority across multiple tool calls in a single turn.
func PickHigherPriorityReaction(current, candidate string) string {
	return pickHigherPriorityReaction(current, candidate)
}
