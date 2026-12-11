package transport

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"pregravity/internal/acp"
	"pregravity/internal/config"
	"pregravity/internal/store"
)

type fakeAgent struct {
	mu          sync.Mutex
	model       string
	lastBlocks  []acp.ContentBlock
	askPerm     bool
	replyText   string
	canceledKey string
	resetKey    string
}

func (f *fakeAgent) Prompt(ctx context.Context, sessionKey string, blocks []acp.ContentBlock, onPerm acp.PermissionHandler) (acp.Reply, error) {
	f.mu.Lock()
	f.lastBlocks = blocks
	ask := f.askPerm
	text := f.replyText
	f.mu.Unlock()

	if ask && onPerm != nil {
		opt, err := onPerm(ctx, acp.PermissionRequest{
			SessionID: sessionKey,
			ToolName:  "run_command",
			Title:     "gws calendar +insert --summary Dinner",
			Options: []acp.PermissionOption{
				{OptionID: "allow", Name: "Allow", Kind: "allow_once"},
				{OptionID: "deny", Name: "Deny", Kind: "reject_once"},
			},
		})
		if err != nil {
			return acp.Reply{}, err
		}
		return acp.Reply{Text: "Perm result: " + opt, Reaction: "🫡"}, nil
	}
	return acp.Reply{Text: text, Reaction: "👍"}, nil
}

func (f *fakeAgent) Cancel(sessionKey string) error {
	f.mu.Lock()
	f.canceledKey = sessionKey
	f.mu.Unlock()
	return nil
}

func (f *fakeAgent) ResetSession(_ context.Context, sessionKey string) error {
	f.mu.Lock()
	f.resetKey = sessionKey
	f.mu.Unlock()
	return nil
}

func (f *fakeAgent) SetModel(_ context.Context, _, slug string) error {
	f.mu.Lock()
	f.model = slug
	f.mu.Unlock()
	return nil
}

func (f *fakeAgent) CurrentModel(_ string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.model == "" {
		return "gemini-4-hydrogen-medium"
	}
	return f.model
}

func TestSplitChunks(t *testing.T) {
	text := strings.Repeat("line\n", 100)
	chunks := splitChunks(text, 80)
	if len(chunks) < 5 {
		t.Fatalf("expected multiple chunks, got %d", len(chunks))
	}
	for i, c := range chunks {
		if len(c) > 80 {
			t.Errorf("chunk %d exceeded maxLen: %d", i, len(c))
		}
	}
}

func TestTelegramSendReplyHTMLFallbackAndTokenRedaction(t *testing.T) {
	var requests []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		requests = append(requests, payload)
		if txt, _ := payload["text"].(string); strings.Contains(txt, "TRIGGER_400") && payload["parse_mode"] == "HTML" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"ok":false,"description":"Bad Request"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":99}}`))
	}))
	defer srv.Close()

	bot := &TelegramBot{
		token:      "test-token",
		apiBase:    srv.URL,
		httpClient: srv.Client(),
	}

	if err := bot.SendReply(context.Background(), 42, 777, "**Bold** and *italic* `code`"); err != nil {
		t.Fatalf("send reply: %v", err)
	}
	if requests[0]["parse_mode"] != "HTML" || requests[0]["text"] != "<b>Bold</b> and <i>italic</i> <code>code</code>" {
		t.Fatalf("unexpected rendered HTML: %#v", requests[0])
	}

	if err := bot.SendReply(context.Background(), 42, 888, "**TRIGGER_400**"); err != nil {
		t.Fatalf("fallback send reply failed: %v", err)
	}
	if _, hasParseMode := requests[2]["parse_mode"]; hasParseMode {
		t.Fatalf("expected fallback retry to omit parse_mode")
	}

	// Token must never leak in network errors.
	bot.token = "123456:SECRET_TOKEN_XYZ"
	bot.apiBase = "http://127.0.0.1:1"
	_, err := bot.getUpdates(context.Background(), 0)
	if err == nil || strings.Contains(err.Error(), "SECRET_TOKEN_XYZ") {
		t.Fatalf("expected redacted network error, got: %v", err)
	}
}

func TestTelegramInlineApprovalAndPhotoFlow(t *testing.T) {
	var mu sync.Mutex
	var callbackDataCh = make(chan string, 1)
	var sentTexts []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/getFile"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"file_path":"photos/flyer.jpg","file_size":4}}`))
		case strings.Contains(r.URL.Path, "/file/bot"):
			_, _ = w.Write([]byte("JPEG"))
		case strings.Contains(r.URL.Path, "/sendMessage"):
			var payload map[string]any
			_ = json.NewDecoder(r.Body).Decode(&payload)
			mu.Lock()
			if txt, ok := payload["text"].(string); ok {
				sentTexts = append(sentTexts, txt)
			}
			mu.Unlock()
			if rm, ok := payload["reply_markup"].(map[string]any); ok {
				if kb, ok := rm["inline_keyboard"].([]any); ok && len(kb) > 0 {
					row := kb[0].([]any)
					btn0 := row[0].(map[string]any)
					if cb, ok := btn0["callback_data"].(string); ok {
						select {
						case callbackDataCh <- cb:
						default:
						}
					}
				}
			}
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":501}}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	cfg.Telegram.Enabled = true
	cfg.Telegram.AllowedChatIDs = []int64{42}
	cfg.TelegramBotToken = "bot-tok"
	st, err := store.Open(dir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}

	ag := &fakeAgent{askPerm: true}
	bot, err := NewTelegramBot(cfg, st, ag, nil)
	if err != nil {
		t.Fatalf("new bot: %v", err)
	}
	bot.apiBase = srv.URL
	bot.httpClient = srv.Client()

	// Simulate clicking Allow as soon as the approval card arrives.
	go func() {
		cbData := <-callbackDataCh
		bot.handleCallback(context.Background(), &tgCallbackQuery{
			ID:      "cq-1",
			From:    tgUser{ID: 42},
			Message: &tgMessage{MessageID: 501, Chat: tgChat{ID: 42}},
			Data:    cbData,
		})
	}()

	bot.handleMessage(context.Background(), &tgMessage{
		MessageID: 10,
		Chat:      tgChat{ID: 42},
		Caption:   "Add this event to my calendar",
		Photo:     []tgPhotoSize{{FileID: "file-img-1", Width: 800, Height: 600}},
	})

	ag.mu.Lock()
	gotBlocks := ag.lastBlocks
	ag.mu.Unlock()
	if len(gotBlocks) != 2 || gotBlocks[1].Type != "image" || gotBlocks[1].MimeType != "image/jpeg" {
		t.Fatalf("expected text + image content blocks, got %+v", gotBlocks)
	}

	mu.Lock()
	allSent := strings.Join(sentTexts, "\n")
	mu.Unlock()
	if !strings.Contains(allSent, "Perm result: allow") {
		t.Fatalf("expected approved reply in Telegram messages, got:\n%s", allSent)
	}
}
