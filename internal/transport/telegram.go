package transport

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"pregravity/internal/acp"
	"pregravity/internal/config"
	"pregravity/internal/store"
)

const maxDownloadBytes = 10 << 20 // 10 MiB cap for Telegram photo/voice attachments

// AgentBackend is the Antigravity ACP bridge interface used by TelegramBot.
type AgentBackend interface {
	Prompt(ctx context.Context, sessionKey string, blocks []acp.ContentBlock, onPerm acp.PermissionHandler) (acp.Reply, error)
	Cancel(sessionKey string) error
	ResetSession(ctx context.Context, sessionKey string) error
	SetModel(ctx context.Context, sessionKey, modelSlug string) error
	CurrentModel(sessionKey string) string
}

type pendingApproval struct {
	chatID    int64
	messageID int64
	summary   string
	options   []acp.PermissionOption
	ch        chan string
}

// TelegramBot runs a zero-inbound-port long-polling Telegram frontend restricted
// strictly to an allowlist of chat IDs, supporting text, photos, voice notes,
// mid-turn steering, cancellation, and interactive inline Allow/Deny approval cards.
type TelegramBot struct {
	token      string
	apiBase    string
	allowed    map[int64]bool
	allowedIDs []int64
	pollSec    int
	cfg        *config.Config
	st         *store.Store
	agent      AgentBackend
	httpClient *http.Client
	logger     *slog.Logger

	permMu    sync.Mutex
	approvals map[string]*pendingApproval
}

// NewTelegramBot constructs a fail-closed TelegramBot.
func NewTelegramBot(cfg *config.Config, st *store.Store, agent AgentBackend, logger *slog.Logger) (*TelegramBot, error) {
	if strings.TrimSpace(cfg.TelegramBotToken) == "" {
		return nil, errors.New("PREGRAVITY_TELEGRAM_BOT_TOKEN is not set")
	}
	if len(cfg.Telegram.AllowedChatIDs) == 0 {
		return nil, errors.New("telegram.allowed_chat_ids must contain at least one chat ID")
	}
	if logger == nil {
		logger = slog.Default()
	}
	allowed := make(map[int64]bool, len(cfg.Telegram.AllowedChatIDs))
	for _, id := range cfg.Telegram.AllowedChatIDs {
		allowed[id] = true
	}
	pollSec := cfg.Telegram.PollTimeoutSec
	if pollSec <= 0 {
		pollSec = 30
	}
	return &TelegramBot{
		token:      cfg.TelegramBotToken,
		apiBase:    "https://api.telegram.org",
		allowed:    allowed,
		allowedIDs: append([]int64(nil), cfg.Telegram.AllowedChatIDs...),
		pollSec:    pollSec,
		cfg:        cfg,
		st:         st,
		agent:      agent,
		httpClient: &http.Client{Timeout: time.Duration(pollSec+15) * time.Second},
		logger:     logger,
		approvals:  make(map[string]*pendingApproval),
	}, nil
}

type tgUpdatesResp struct {
	OK     bool       `json:"ok"`
	Result []tgUpdate `json:"result"`
}

type tgUpdate struct {
	UpdateID      int64            `json:"update_id"`
	Message       *tgMessage       `json:"message"`
	CallbackQuery *tgCallbackQuery `json:"callback_query"`
}

type tgMessage struct {
	MessageID int64         `json:"message_id"`
	Chat      tgChat        `json:"chat"`
	Text      string        `json:"text"`
	Caption   string        `json:"caption"`
	Photo     []tgPhotoSize `json:"photo"`
	Voice     *tgAudioFile  `json:"voice"`
	Audio     *tgAudioFile  `json:"audio"`
}

type tgPhotoSize struct {
	FileID   string `json:"file_id"`
	Width    int    `json:"width"`
	Height   int    `json:"height"`
	FileSize int    `json:"file_size"`
}

type tgAudioFile struct {
	FileID   string `json:"file_id"`
	MimeType string `json:"mime_type"`
	FileSize int    `json:"file_size"`
}

type tgCallbackQuery struct {
	ID      string     `json:"id"`
	From    tgUser     `json:"from"`
	Message *tgMessage `json:"message"`
	Data    string     `json:"data"`
}

type tgUser struct {
	ID int64 `json:"id"`
}

type tgChat struct {
	ID int64 `json:"id"`
}

// Run polls Telegram for messages and inline keyboard callbacks until ctx is canceled.
func (b *TelegramBot) Run(ctx context.Context) {
	var offset int64
	b.logger.Info("telegram long-poller started", "allowed_chats", len(b.allowedIDs))

	for {
		if ctx.Err() != nil {
			return
		}
		updates, err := b.getUpdates(ctx, offset)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			b.logger.Warn("telegram getUpdates failed", "err", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(3 * time.Second):
			}
			continue
		}
		for _, u := range updates {
			if u.UpdateID >= offset {
				offset = u.UpdateID + 1
			}
			if u.CallbackQuery != nil {
				cq := u.CallbackQuery
				go b.handleCallback(ctx, cq)
				continue
			}
			if u.Message == nil {
				continue
			}
			chatID := u.Message.Chat.ID
			if !b.allowed[chatID] {
				b.logger.Warn("dropped message from unauthorized telegram chat", "chat_id", chatID)
				continue
			}
			msg := u.Message
			go b.handleMessage(ctx, msg)
		}
	}
}

// FireTrigger injects a user-created reminder or watcher into the chat's active
// Antigravity thread and sends the result to Telegram unless the agent replies NO_NOTIFY.
func (b *TelegramBot) FireTrigger(ctx context.Context, tr store.Trigger) {
	chatID := tr.ChatID
	if chatID == 0 && len(b.allowedIDs) > 0 {
		chatID = b.allowedIDs[0]
	}
	if !b.allowed[chatID] {
		b.logger.Warn("skipping trigger for unauthorized chat", "trigger", tr.ID, "chat_id", chatID)
		return
	}

	sessionKey := fmt.Sprintf("tg-%d", chatID)
	prompt := fmt.Sprintf(
		"[Scheduled Trigger: %s (%s)]\n%s\n\nRespond concisely for Telegram. If nothing requires the user's attention right now, reply with exactly NO_NOTIFY.",
		tr.Name, tr.ID, tr.Prompt,
	)
	reply, err := b.agent.Prompt(ctx, sessionKey, []acp.ContentBlock{{Type: "text", Text: prompt}}, b.makePermissionHandler(chatID))
	if err != nil {
		b.logger.Error("scheduled trigger failed", "trigger", tr.ID, "err", err)
		return
	}
	if strings.EqualFold(strings.TrimSpace(reply.Text), "NO_NOTIFY") {
		b.logger.Info("trigger completed silently (NO_NOTIFY)", "trigger", tr.ID)
		return
	}
	_ = b.SendMessage(ctx, chatID, reply.Text)
	for _, h := range reply.Handoffs {
		_ = b.SendMessage(ctx, chatID, fmt.Sprintf("`%s %s`", b.cfg.Antigravity.PickupSkill, h.ID))
	}
}

func (b *TelegramBot) handleMessage(ctx context.Context, msg *tgMessage) {
	chatID := msg.Chat.ID
	replyToMsgID := msg.MessageID
	sessionKey := fmt.Sprintf("tg-%d", chatID)
	text := strings.TrimSpace(msg.Text)
	if text == "" {
		text = strings.TrimSpace(msg.Caption)
	}

	// Fast local slash commands (no model turn needed unless /compact).
	if strings.HasPrefix(text, "/") && len(msg.Photo) == 0 && msg.Voice == nil && msg.Audio == nil {
		if b.handleSlashCommand(ctx, chatID, replyToMsgID, sessionKey, text) {
			return
		}
	}

	blocks, err := b.buildPromptBlocks(ctx, msg, text)
	if err != nil {
		_ = b.SetReaction(ctx, chatID, replyToMsgID, "😢")
		_ = b.SendReply(ctx, chatID, replyToMsgID, "Could not read attachment: "+err.Error())
		return
	}
	if len(blocks) == 0 {
		return
	}

	_ = b.SetReaction(ctx, chatID, replyToMsgID, "👀")
	_ = b.SendTyping(ctx, chatID)
	typingCtx, stopTyping := context.WithCancel(ctx)
	go func() {
		ticker := time.NewTicker(4 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-typingCtx.Done():
				return
			case <-ticker.C:
				_ = b.SendTyping(typingCtx, chatID)
			}
		}
	}()

	reply, err := b.agent.Prompt(ctx, sessionKey, blocks, b.makePermissionHandler(chatID))
	stopTyping()
	if err != nil {
		b.logger.Error("acp error on telegram message", "chat_id", chatID, "err", err)
		_ = b.SetReaction(ctx, chatID, replyToMsgID, "😢")
		_ = b.SendReply(ctx, chatID, replyToMsgID, "Error: "+err.Error())
		return
	}

	if reply.Reaction != "" {
		_ = b.SetReaction(ctx, chatID, replyToMsgID, reply.Reaction)
	}
	if reply.Steered {
		// Message steered an already-running turn; the original turn will deliver the final reply.
		return
	}
	if strings.TrimSpace(reply.Text) != "" {
		_ = b.SendReply(ctx, chatID, replyToMsgID, reply.Text)
	}
	for _, h := range reply.Handoffs {
		_ = b.SendMessage(ctx, chatID, fmt.Sprintf("`%s %s`", b.cfg.Antigravity.PickupSkill, h.ID))
	}
}

func (b *TelegramBot) handleSlashCommand(ctx context.Context, chatID, replyToMsgID int64, sessionKey, text string) bool {
	switch {
	case text == "/help" || text == "/start":
		_ = b.SetReaction(ctx, chatID, replyToMsgID, "👌")
		_ = b.SendReply(ctx, chatID, replyToMsgID, strings.Join([]string{
			"**Pregravity** — Personal Assistant powered by Google Antigravity (`agy acp`)",
			"",
			"Just chat naturally, send a **photo** (flyer, receipt, screenshot), or drop a **voice note**.",
			"",
			"Commands:",
			"- `/cancel` — stop the currently running turn",
			"- `/compact` — summarize & compact the active thread",
			"- `/new` — start a fresh thread (keeps `USER.md` & `MEMORY.md`)",
			"- `/model [slug]` — inspect or switch active model",
			"- `/triggers` — list active reminders & recurring watchers",
			"- `/memory` — view `USER.md` & `MEMORY.md`",
			"- `/handoffs` — list open Antigravity coding handoffs",
			"- `/handoff <title> | <goal>` — stage a `/pickup` coding brief",
		}, "\n"))
		return true

	case text == "/cancel":
		_ = b.agent.Cancel(sessionKey)
		_ = b.SetReaction(ctx, chatID, replyToMsgID, "👌")
		_ = b.SendReply(ctx, chatID, replyToMsgID, "Canceled active turn.")
		return true

	case text == "/new" || text == "/reset":
		if err := b.agent.ResetSession(ctx, sessionKey); err != nil {
			_ = b.SetReaction(ctx, chatID, replyToMsgID, "😢")
			_ = b.SendReply(ctx, chatID, replyToMsgID, "Could not reset thread: "+err.Error())
			return true
		}
		_ = b.SetReaction(ctx, chatID, replyToMsgID, "👌")
		_ = b.SendReply(ctx, chatID, replyToMsgID, "Started a fresh Antigravity thread. Your `USER.md` and `MEMORY.md` carry over automatically.")
		return true

	case text == "/compact" || strings.HasPrefix(text, "/compact "):
		// Let ACP handle /compact natively as a prompt!
		return false

	case text == "/model" || strings.HasPrefix(text, "/model "):
		slug := strings.TrimSpace(strings.TrimPrefix(text, "/model"))
		if slug == "" {
			_ = b.SetReaction(ctx, chatID, replyToMsgID, "👌")
			_ = b.SendReply(ctx, chatID, replyToMsgID, fmt.Sprintf("Active model: `%s`\nSwitch with `/model gemini-4-neon-medium` or `/model gemini-4-hydrogen-medium`.", b.agent.CurrentModel(sessionKey)))
			return true
		}
		if err := b.agent.SetModel(ctx, sessionKey, slug); err != nil {
			_ = b.SetReaction(ctx, chatID, replyToMsgID, "😢")
			_ = b.SendReply(ctx, chatID, replyToMsgID, "Could not switch model: "+err.Error())
			return true
		}
		_ = b.SetReaction(ctx, chatID, replyToMsgID, "👌")
		_ = b.SendReply(ctx, chatID, replyToMsgID, fmt.Sprintf("Switched model to `%s`.", slug))
		return true

	case text == "/triggers":
		triggers, err := b.st.ListTriggers(false)
		if err != nil {
			_ = b.SetReaction(ctx, chatID, replyToMsgID, "😢")
			_ = b.SendReply(ctx, chatID, replyToMsgID, "Error reading triggers: "+err.Error())
			return true
		}
		_ = b.SetReaction(ctx, chatID, replyToMsgID, "👌")
		if len(triggers) == 0 {
			_ = b.SendReply(ctx, chatID, replyToMsgID, "No active reminders or recurring watchers.")
			return true
		}
		var sb strings.Builder
		sb.WriteString("**Active Triggers:**\n")
		for _, tr := range triggers {
			sched := tr.At
			if sched == "" {
				sched = "cron `" + tr.Cron + "`"
			}
			fmt.Fprintf(&sb, "- `%s` **%s** (%s)\n", tr.ID, tr.Name, sched)
		}
		_ = b.SendReply(ctx, chatID, replyToMsgID, sb.String())
		return true

	case text == "/memory":
		prof, _ := b.st.ReadUserProfile()
		mem, _ := b.st.ReadMemory()
		_ = b.SetReaction(ctx, chatID, replyToMsgID, "👌")
		body := fmt.Sprintf("**USER.md**\n%s\n\n**MEMORY.md**\n%s", strings.TrimSpace(prof), strings.TrimSpace(mem))
		_ = b.SendReply(ctx, chatID, replyToMsgID, body)
		return true

	case text == "/handoffs":
		hs, err := b.st.ListHandoffs("open")
		if err != nil {
			_ = b.SetReaction(ctx, chatID, replyToMsgID, "😢")
			_ = b.SendReply(ctx, chatID, replyToMsgID, "Error reading handoffs: "+err.Error())
			return true
		}
		_ = b.SetReaction(ctx, chatID, replyToMsgID, "👌")
		if len(hs) == 0 {
			_ = b.SendReply(ctx, chatID, replyToMsgID, "No open Antigravity handoffs.")
			return true
		}
		var sb strings.Builder
		sb.WriteString("**Open Antigravity handoffs:**\n")
		for _, h := range hs {
			fmt.Fprintf(&sb, "- `%s` — %s\n  `%s %s`\n", h.ID, h.Title, b.cfg.Antigravity.PickupSkill, h.ID)
		}
		fmt.Fprintf(&sb, "\nOpen: %s (`%s`)", b.cfg.Antigravity.DashboardURL, b.cfg.Antigravity.InstanceName)
		_ = b.SendReply(ctx, chatID, replyToMsgID, sb.String())
		return true

	case strings.HasPrefix(text, "/handoff "):
		payload := strings.TrimSpace(strings.TrimPrefix(text, "/handoff "))
		title, goal, ok := strings.Cut(payload, "|")
		if !ok {
			title = payload
			goal = payload
		}
		h, err := b.st.CreateHandoff(strings.TrimSpace(title), strings.TrimSpace(goal), "Created via Telegram /handoff.", "")
		if err != nil {
			_ = b.SetReaction(ctx, chatID, replyToMsgID, "😢")
			_ = b.SendReply(ctx, chatID, replyToMsgID, "Could not create handoff: "+err.Error())
			return true
		}
		_ = b.SetReaction(ctx, chatID, replyToMsgID, "⚡")
		msg := fmt.Sprintf("**Handoff staged:** %s\nOpen %s (`%s`) and paste the pickup command below:",
			h.Title, b.cfg.Antigravity.DashboardURL, b.cfg.Antigravity.InstanceName)
		_ = b.SendReply(ctx, chatID, replyToMsgID, msg)
		_ = b.SendMessage(ctx, chatID, fmt.Sprintf("`%s %s`", b.cfg.Antigravity.PickupSkill, h.ID))
		return true
	}
	return false
}

func (b *TelegramBot) buildPromptBlocks(ctx context.Context, msg *tgMessage, text string) ([]acp.ContentBlock, error) {
	var blocks []acp.ContentBlock
	if text != "" {
		blocks = append(blocks, acp.ContentBlock{Type: "text", Text: text})
	}
	if len(msg.Photo) > 0 {
		best := msg.Photo[len(msg.Photo)-1]
		raw, mime, err := b.downloadFile(ctx, best.FileID, "image/jpeg")
		if err != nil {
			return nil, err
		}
		if text == "" {
			blocks = append(blocks, acp.ContentBlock{Type: "text", Text: "Analyze this photo and help with whatever is shown."})
		}
		blocks = append(blocks, acp.ContentBlock{
			Type:     "image",
			Data:     base64.StdEncoding.EncodeToString(raw),
			MimeType: mime,
		})
	}
	audio := msg.Voice
	if audio == nil {
		audio = msg.Audio
	}
	if audio != nil {
		defaultMime := "audio/ogg"
		if audio.MimeType != "" {
			defaultMime = audio.MimeType
		}
		raw, mime, err := b.downloadFile(ctx, audio.FileID, defaultMime)
		if err != nil {
			return nil, err
		}
		if text == "" {
			blocks = append(blocks, acp.ContentBlock{Type: "text", Text: "Listen to this voice message and respond directly."})
		}
		blocks = append(blocks, acp.ContentBlock{
			Type:     "audio",
			Data:     base64.StdEncoding.EncodeToString(raw),
			MimeType: mime,
		})
	}
	return blocks, nil
}

func (b *TelegramBot) makePermissionHandler(chatID int64) acp.PermissionHandler {
	return func(ctx context.Context, req acp.PermissionRequest) (string, error) {
		if len(req.Options) == 0 {
			return "", errors.New("no permission options")
		}
		token := randomToken(6)
		summary := formatPermissionSummary(req)

		buttons := make([]map[string]string, 0, len(req.Options))
		for i, opt := range req.Options {
			label := opt.Name
			if strings.Contains(opt.Kind, "allow") {
				label = "✅ " + label
			} else if strings.Contains(opt.Kind, "reject") {
				label = "❌ " + label
			}
			buttons = append(buttons, map[string]string{
				"text":          label,
				"callback_data": fmt.Sprintf("perm:%s:%d", token, i),
			})
		}

		pa := &pendingApproval{
			chatID:  chatID,
			summary: summary,
			options: req.Options,
			ch:      make(chan string, 1),
		}
		b.permMu.Lock()
		b.approvals[token] = pa
		b.permMu.Unlock()

		defer func() {
			b.permMu.Lock()
			delete(b.approvals, token)
			b.permMu.Unlock()
		}()

		cardText := fmt.Sprintf("🔐 **Approval needed**\n%s", summary)
		msgID, err := b.sendInlineCard(ctx, chatID, cardText, [][]map[string]string{buttons})
		if err != nil {
			return "", err
		}
		b.permMu.Lock()
		pa.messageID = msgID
		b.permMu.Unlock()

		select {
		case chosen := <-pa.ch:
			return chosen, nil
		case <-ctx.Done():
			_ = b.editMessage(context.Background(), chatID, msgID, fmt.Sprintf("⏱ **Timed out (denied)**\n%s", summary))
			return "", ctx.Err()
		}
	}
}

func (b *TelegramBot) handleCallback(ctx context.Context, cq *tgCallbackQuery) {
	if cq.Message == nil {
		return
	}
	chatID := cq.Message.Chat.ID
	if !b.allowed[chatID] {
		b.logger.Warn("dropped callback from unauthorized telegram chat", "chat_id", chatID, "from", cq.From.ID)
		return
	}
	parts := strings.Split(cq.Data, ":")
	if len(parts) != 3 || parts[0] != "perm" {
		_ = b.answerCallback(ctx, cq.ID, "Unknown action")
		return
	}
	token := parts[1]
	idx, err := strconv.Atoi(parts[2])
	if err != nil {
		_ = b.answerCallback(ctx, cq.ID, "Invalid option")
		return
	}

	b.permMu.Lock()
	pa := b.approvals[token]
	var msgID int64
	if pa != nil {
		msgID = pa.messageID
	}
	b.permMu.Unlock()
	if pa == nil || pa.chatID != chatID || idx < 0 || idx >= len(pa.options) {
		_ = b.answerCallback(ctx, cq.ID, "Approval expired")
		return
	}
	if msgID == 0 {
		msgID = cq.Message.MessageID
	}

	opt := pa.options[idx]
	select {
	case pa.ch <- opt.OptionID:
	default:
	}

	badge := "✅ Approved"
	if strings.Contains(opt.Kind, "reject") || strings.Contains(strings.ToLower(opt.OptionID), "deny") {
		badge = "❌ Denied"
	}
	_ = b.answerCallback(ctx, cq.ID, badge)
	if msgID != 0 {
		_ = b.editMessage(ctx, chatID, msgID, fmt.Sprintf("%s (%s)\n%s", badge, opt.Name, pa.summary))
	}
}

func formatPermissionSummary(req acp.PermissionRequest) string {
	detail := strings.TrimSpace(req.Title)
	if detail == "" && req.Args != nil {
		if cmd, ok := req.Args["CommandLine"].(string); ok && cmd != "" {
			detail = cmd
		} else if p, ok := req.Args["Path"].(string); ok && p != "" {
			detail = p
		}
	}
	if len(detail) > 600 {
		detail = detail[:600] + "..."
	}
	if detail == "" {
		return fmt.Sprintf("Tool: `%s`", req.ToolName)
	}
	return fmt.Sprintf("Tool: `%s`\n```\n%s\n```", req.ToolName, detail)
}

func (b *TelegramBot) downloadFile(ctx context.Context, fileID, fallbackMime string) ([]byte, string, error) {
	endpoint := fmt.Sprintf("%s/bot%s/getFile?file_id=%s", b.apiBase, b.token, url.QueryEscape(fileID))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, "", err
	}
	resp, err := b.httpClient.Do(req)
	if err != nil {
		return nil, "", b.redactToken(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return nil, "", fmt.Errorf("telegram getFile returned HTTP %d", resp.StatusCode)
	}
	var parsed struct {
		OK     bool `json:"ok"`
		Result struct {
			FilePath string `json:"file_path"`
			FileSize int64  `json:"file_size"`
		} `json:"result"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&parsed); err != nil {
		return nil, "", err
	}
	if !parsed.OK || parsed.Result.FilePath == "" {
		return nil, "", errors.New("telegram getFile returned empty file_path")
	}
	if parsed.Result.FileSize > maxDownloadBytes {
		return nil, "", fmt.Errorf("attachment exceeds %d MiB limit", maxDownloadBytes>>20)
	}

	fileURL := fmt.Sprintf("%s/file/bot%s/%s", b.apiBase, b.token, parsed.Result.FilePath)
	dlReq, err := http.NewRequestWithContext(ctx, http.MethodGet, fileURL, nil)
	if err != nil {
		return nil, "", err
	}
	dlResp, err := b.httpClient.Do(dlReq)
	if err != nil {
		return nil, "", b.redactToken(err)
	}
	defer dlResp.Body.Close()
	if dlResp.StatusCode >= 300 {
		return nil, "", fmt.Errorf("telegram file download returned HTTP %d", dlResp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(dlResp.Body, maxDownloadBytes+1))
	if err != nil {
		return nil, "", err
	}
	if len(raw) > maxDownloadBytes {
		return nil, "", fmt.Errorf("attachment exceeds %d MiB limit", maxDownloadBytes>>20)
	}

	mime := fallbackMime
	switch strings.ToLower(filepath.Ext(parsed.Result.FilePath)) {
	case ".png":
		mime = "image/png"
	case ".jpg", ".jpeg":
		mime = "image/jpeg"
	case ".webp":
		mime = "image/webp"
	case ".ogg", ".oga":
		mime = "audio/ogg"
	case ".mp3":
		mime = "audio/mpeg"
	case ".wav":
		mime = "audio/wav"
	case ".m4a":
		mime = "audio/mp4"
	}
	return raw, mime, nil
}

// SendMessage sends Markdown-formatted text as Telegram HTML (with plain-text fallback).
func (b *TelegramBot) SendMessage(ctx context.Context, chatID int64, text string) error {
	return b.SendReply(ctx, chatID, 0, text)
}

// SendReply sends Markdown-formatted text as Telegram HTML, optionally replying to replyToMsgID.
func (b *TelegramBot) SendReply(ctx context.Context, chatID, replyToMsgID int64, text string) error {
	chunks := splitChunks(text, 3500)
	for i, chunk := range chunks {
		var replyID int64
		if i == 0 {
			replyID = replyToMsgID
		}
		htmlChunk := MarkdownToTelegramHTML(chunk)
		status, _, err := b.postMessage(ctx, chatID, replyID, htmlChunk, "HTML", nil)
		if err != nil && status == http.StatusBadRequest {
			if b.logger != nil {
				b.logger.Warn("telegram rejected HTML formatting, retrying plain text", "chat_id", chatID, "err", err)
			}
			_, _, err = b.postMessage(ctx, chatID, replyID, chunk, "", nil)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (b *TelegramBot) sendInlineCard(ctx context.Context, chatID int64, mdText string, keyboard [][]map[string]string) (int64, error) {
	markup := map[string]any{"inline_keyboard": keyboard}
	status, msgID, err := b.postMessage(ctx, chatID, 0, MarkdownToTelegramHTML(mdText), "HTML", markup)
	if err != nil && status == http.StatusBadRequest {
		_, msgID, err = b.postMessage(ctx, chatID, 0, mdText, "", markup)
	}
	return msgID, err
}

func (b *TelegramBot) editMessage(ctx context.Context, chatID, messageID int64, mdText string) error {
	if messageID <= 0 {
		return nil
	}
	payload := map[string]any{
		"chat_id":                  chatID,
		"message_id":               messageID,
		"text":                     MarkdownToTelegramHTML(mdText),
		"parse_mode":               "HTML",
		"disable_web_page_preview": true,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	endpoint := fmt.Sprintf("%s/bot%s/editMessageText", b.apiBase, b.token)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.httpClient.Do(req)
	if err != nil {
		return b.redactToken(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 16<<10))
	return nil
}

func (b *TelegramBot) answerCallback(ctx context.Context, callbackID, text string) error {
	raw, err := json.Marshal(map[string]any{
		"callback_query_id": callbackID,
		"text":              text,
	})
	if err != nil {
		return err
	}
	endpoint := fmt.Sprintf("%s/bot%s/answerCallbackQuery", b.apiBase, b.token)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.httpClient.Do(req)
	if err != nil {
		return b.redactToken(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 16<<10))
	return nil
}

// SetReaction sets a single emoji reaction on messageID.
func (b *TelegramBot) SetReaction(ctx context.Context, chatID, messageID int64, emoji string) error {
	if messageID <= 0 {
		return nil
	}
	reaction := []map[string]string{}
	if strings.TrimSpace(emoji) != "" {
		reaction = append(reaction, map[string]string{
			"type":  "emoji",
			"emoji": emoji,
		})
	}
	raw, err := json.Marshal(map[string]any{
		"chat_id":    chatID,
		"message_id": messageID,
		"reaction":   reaction,
	})
	if err != nil {
		return err
	}
	endpoint := fmt.Sprintf("%s/bot%s/setMessageReaction", b.apiBase, b.token)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.httpClient.Do(req)
	if err != nil {
		return b.redactToken(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 16<<10))
	if resp.StatusCode >= 300 {
		return fmt.Errorf("telegram setMessageReaction HTTP %d", resp.StatusCode)
	}
	return nil
}

// SendTyping sends a "typing" chat action indicator (best-effort).
func (b *TelegramBot) SendTyping(ctx context.Context, chatID int64) error {
	raw, err := json.Marshal(map[string]any{
		"chat_id": chatID,
		"action":  "typing",
	})
	if err != nil {
		return err
	}
	endpoint := fmt.Sprintf("%s/bot%s/sendChatAction", b.apiBase, b.token)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.httpClient.Do(req)
	if err != nil {
		return b.redactToken(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 8<<10))
	return nil
}

func (b *TelegramBot) postMessage(ctx context.Context, chatID, replyToMsgID int64, text, parseMode string, replyMarkup any) (int, int64, error) {
	payload := map[string]any{
		"chat_id":                  chatID,
		"text":                     text,
		"disable_web_page_preview": true,
	}
	if parseMode != "" {
		payload["parse_mode"] = parseMode
	}
	if replyToMsgID > 0 {
		payload["reply_parameters"] = map[string]any{
			"message_id":                  replyToMsgID,
			"allow_sending_without_reply": true,
		}
	}
	if replyMarkup != nil {
		payload["reply_markup"] = replyMarkup
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return 0, 0, err
	}
	endpoint := fmt.Sprintf("%s/bot%s/sendMessage", b.apiBase, b.token)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return 0, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.httpClient.Do(req)
	if err != nil {
		return 0, 0, b.redactToken(err)
	}
	defer resp.Body.Close()
	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode >= 300 {
		return resp.StatusCode, 0, fmt.Errorf("telegram sendMessage returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(bodyBytes)))
	}
	var parsed struct {
		Result struct {
			MessageID int64 `json:"message_id"`
		} `json:"result"`
	}
	_ = json.Unmarshal(bodyBytes, &parsed)
	return resp.StatusCode, parsed.Result.MessageID, nil
}

func (b *TelegramBot) getUpdates(ctx context.Context, offset int64) ([]tgUpdate, error) {
	allowed := url.QueryEscape(`["message","callback_query"]`)
	endpoint := fmt.Sprintf("%s/bot%s/getUpdates?timeout=%d&offset=%d&allowed_updates=%s", b.apiBase, b.token, b.pollSec, offset, allowed)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	resp, err := b.httpClient.Do(req)
	if err != nil {
		return nil, b.redactToken(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("telegram getUpdates returned HTTP %d", resp.StatusCode)
	}
	var parsed tgUpdatesResp
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&parsed); err != nil {
		return nil, err
	}
	if !parsed.OK {
		return nil, errors.New("telegram getUpdates returned ok=false")
	}
	return parsed.Result, nil
}

func (b *TelegramBot) redactToken(err error) error {
	if err == nil || b.token == "" {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), b.token, "<redacted>"))
}

func randomToken(numBytes int) string {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}

func splitChunks(s string, maxLen int) []string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	if len(s) <= maxLen {
		return []string{s}
	}
	var out []string
	for len(s) > maxLen {
		cut := strings.LastIndex(s[:maxLen], "\n")
		if cut < maxLen/2 {
			cut = maxLen
		}
		out = append(out, strings.TrimSpace(s[:cut]))
		s = strings.TrimSpace(s[cut:])
	}
	if s != "" {
		out = append(out, s)
	}
	return out
}
