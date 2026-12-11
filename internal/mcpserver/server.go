package mcpserver

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"pregravity/internal/config"
	"pregravity/internal/store"
)

// Server exposes Pregravity's evolving memory, durable triggers, and Antigravity
// handoffs as a zero-dependency stdio MCP server (`pregravity mcp assistant`).
type Server struct {
	cfg   *config.Config
	store *store.Store
}

// New constructs a Server backed by cfg and st.
func New(cfg *config.Config, st *store.Store) *Server {
	return &Server{cfg: cfg, store: st}
}

// ServeStdio handles newline-delimited JSON-RPC 2.0 MCP messages on in/out.
func (s *Server) ServeStdio(ctx context.Context, in io.Reader, out io.Writer) error {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 64<<10), 2<<20)
	enc := json.NewEncoder(out)

	for scanner.Scan() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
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
				"serverInfo":      map[string]any{"name": "pregravity", "version": "2.0"},
			})

		case "tools/list":
			writeResult(map[string]any{"tools": toolSpecs()})

		case "tools/call":
			var p struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			if err := json.Unmarshal(req.Params, &p); err != nil {
				writeErr(-32602, "invalid params")
				continue
			}
			res, err := s.callTool(p.Name, p.Arguments)
			if err != nil {
				writeResult(map[string]any{
					"isError": true,
					"content": []any{map[string]any{"type": "text", "text": err.Error()}},
				})
				continue
			}
			payload, _ := json.Marshal(res)
			writeResult(map[string]any{
				"content": []any{map[string]any{"type": "text", "text": string(payload)}},
			})

		default:
			writeErr(-32601, fmt.Sprintf("unsupported method %q", req.Method))
		}
	}
	return scanner.Err()
}

func (s *Server) callTool(name string, args map[string]any) (map[string]any, error) {
	strArg := func(k string) string {
		if args == nil {
			return ""
		}
		if v, ok := args[k]; ok && v != nil {
			return strings.TrimSpace(fmt.Sprint(v))
		}
		return ""
	}
	intArg := func(k string, def int) int {
		if args == nil {
			return def
		}
		if f, ok := args[k].(float64); ok {
			return int(f)
		}
		return def
	}

	loc, err := s.cfg.Location()
	if err != nil {
		loc = time.Local
	}

	switch name {
	case "read_memory":
		prof, _ := s.store.ReadUserProfile()
		mem, _ := s.store.ReadMemory()
		journal, _ := s.store.ReadTodayJournal()
		triggers, _ := s.store.ListTriggers(false)
		return map[string]any{
			"now":             time.Now().In(loc).Format("Monday, 2006-01-02 15:04 MST"),
			"timezone":        loc.String(),
			"user_profile":    strings.TrimSpace(prof),
			"memory":          strings.TrimSpace(mem),
			"today_journal":   strings.TrimSpace(journal),
			"active_triggers": triggers,
		}, nil

	case "update_user_profile":
		if err := s.store.WriteUserProfile(strArg("content")); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "path": s.store.UserProfilePath()}, nil

	case "update_memory":
		if err := s.store.WriteMemory(strArg("content")); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "path": s.store.MemoryPath()}, nil

	case "append_memory":
		if err := s.store.AppendMemory(strArg("entry")); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true}, nil

	case "log_note":
		p, err := s.store.AppendJournal(strArg("note"))
		if err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "path": p}, nil

	case "search_memory":
		matches, err := s.store.SearchMemory(strArg("query"), intArg("limit", 15))
		if err != nil {
			return nil, err
		}
		return map[string]any{"matches": matches, "count": len(matches)}, nil

	case "set_trigger":
		var chatID int64
		if len(s.cfg.Telegram.AllowedChatIDs) > 0 {
			chatID = s.cfg.Telegram.AllowedChatIDs[0]
		}
		tr, err := s.store.AddTrigger(strArg("name"), strArg("prompt"), strArg("at"), strArg("cron"), chatID, loc)
		if err != nil {
			return nil, err
		}
		return map[string]any{"trigger": tr}, nil

	case "list_triggers":
		includeAll, _ := args["include_disabled"].(bool)
		triggers, err := s.store.ListTriggers(includeAll)
		if err != nil {
			return nil, err
		}
		return map[string]any{"triggers": triggers, "count": len(triggers)}, nil

	case "delete_trigger":
		if err := s.store.DeleteTrigger(strArg("id")); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true}, nil

	case "create_handoff":
		h, err := s.store.CreateHandoff(strArg("title"), strArg("goal"), strArg("context"), strArg("constraints"))
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"handoff":        h,
			"dashboard_url":  s.cfg.Antigravity.DashboardURL,
			"instance_name":  s.cfg.Antigravity.InstanceName,
			"pickup_command": fmt.Sprintf("%s %s", s.cfg.Antigravity.PickupSkill, h.ID),
		}, nil

	case "list_handoffs":
		hs, err := s.store.ListHandoffs(strArg("status"))
		if err != nil {
			return nil, err
		}
		return map[string]any{"handoffs": hs, "count": len(hs)}, nil

	default:
		return nil, fmt.Errorf("unknown tool %q", name)
	}
}

func toolSpecs() []map[string]any {
	return []map[string]any{
		{
			"name":        "read_memory",
			"description": "Read the user's curated USER.md profile, durable MEMORY.md, today's journal, active triggers, and current local date/time.",
			"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
			"annotations": map[string]any{"readOnlyHint": true, "destructiveHint": false, "idempotentHint": true},
		},
		{
			"name":        "update_user_profile",
			"description": "Replace USER.md with an updated, curated markdown profile of the user's preferences, travel/calendar habits, and style. Read USER.md first so you merge cleanly instead of losing entries.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"content": map[string]any{"type": "string", "description": "Full updated markdown content for USER.md."},
				},
				"required": []string{"content"},
			},
		},
		{
			"name":        "update_memory",
			"description": "Replace MEMORY.md with curated, pruned durable facts, ongoing errands, and research threads. Read MEMORY.md first so you merge cleanly.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"content": map[string]any{"type": "string", "description": "Full updated markdown content for MEMORY.md."},
				},
				"required": []string{"content"},
			},
		},
		{
			"name":        "append_memory",
			"description": "Quickly append a single dated durable fact or preference bullet to MEMORY.md.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"entry": map[string]any{"type": "string", "description": "Concise durable fact to remember."},
				},
				"required": []string{"entry"},
			},
		},
		{
			"name":        "log_note",
			"description": "Append a timestamped episodic note to today's journal.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"note": map[string]any{"type": "string", "description": "Note to record in today's journal."},
				},
				"required": []string{"note"},
			},
		},
		{
			"name":        "search_memory",
			"description": "Search USER.md, MEMORY.md, and all past daily journals by keyword.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{"type": "string", "description": "Space-separated search keywords."},
					"limit": map[string]any{"type": "integer", "description": "Max matches to return (default 15)."},
				},
				"required": []string{"query"},
			},
			"annotations": map[string]any{"readOnlyHint": true, "destructiveHint": false, "idempotentHint": true},
		},
		{
			"name":        "set_trigger",
			"description": "Schedule a durable one-shot reminder ('at') OR recurring watcher/check-in ('cron') that wakes this active Telegram thread with 'prompt'. Only create triggers when the user asks.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name":   map[string]any{"type": "string", "description": "Short human label (e.g. 'Tokyo flight watch' or 'Call dentist')."},
					"prompt": map[string]any{"type": "string", "description": "Self-contained instruction to execute when the trigger fires (may instruct NO_NOTIFY when a watch condition isn't met)."},
					"at":     map[string]any{"type": "string", "description": "One-shot local time as 'YYYY-MM-DD HH:MM' or RFC3339 (mutually exclusive with cron)."},
					"cron":   map[string]any{"type": "string", "description": "Standard 5-field cron expression in user's local timezone, e.g. '0 9 * * *' (mutually exclusive with at)."},
				},
				"required": []string{"name", "prompt"},
			},
		},
		{
			"name":        "list_triggers",
			"description": "List active user-created reminders and recurring watchers.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"include_disabled": map[string]any{"type": "boolean", "description": "Include already-fired one-shot triggers."},
				},
			},
			"annotations": map[string]any{"readOnlyHint": true, "destructiveHint": false, "idempotentHint": true},
		},
		{
			"name":        "delete_trigger",
			"description": "Delete a reminder or recurring trigger by ID (e.g. tr-a1b2c3).",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id": map[string]any{"type": "string", "description": "Trigger ID to remove."},
				},
				"required": []string{"id"},
			},
		},
		{
			"name":        "create_handoff",
			"description": "Stage a clean Markdown handoff brief for a full Antigravity coding workspace (/pickup <id>) when the user wants deep multi-file repo engineering.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"title":       map[string]any{"type": "string", "description": "Short handoff title."},
					"goal":        map[string]any{"type": "string", "description": "What Antigravity should accomplish."},
					"context":     map[string]any{"type": "string", "description": "Relevant background or repos."},
					"constraints": map[string]any{"type": "string", "description": "Optional guardrails or checks."},
				},
				"required": []string{"title", "goal"},
			},
		},
		{
			"name":        "list_handoffs",
			"description": "List Antigravity handoffs and check for completed (.done.md) outcomes.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"status": map[string]any{"type": "string", "description": "Filter by open, done, or all."},
				},
			},
			"annotations": map[string]any{"readOnlyHint": true, "destructiveHint": false, "idempotentHint": true},
		},
	}
}
