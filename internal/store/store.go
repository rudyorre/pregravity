package store

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"pregravity/internal/cron"
)

var safeIDPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)

// Trigger represents a user-requested proactive trigger (one-shot reminder or
// recurring cron watcher) that wakes the active Antigravity thread on schedule.
type Trigger struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Prompt      string    `json:"prompt"`
	At          string    `json:"at,omitempty"`   // YYYY-MM-DD HH:MM (local) or RFC3339
	Cron        string    `json:"cron,omitempty"` // standard 5-field cron expression
	ChatID      int64     `json:"chat_id,omitempty"`
	Enabled     bool      `json:"enabled"`
	LastFiredAt time.Time `json:"last_fired_at,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
}

// MemoryMatch is a single search hit across USER.md, MEMORY.md, or journal files.
type MemoryMatch struct {
	Source string `json:"source"`
	Line   int    `json:"line"`
	Text   string `json:"text"`
}

// Handoff represents a structured escalation brief handed off to full Antigravity (`/pickup <id>`).
type Handoff struct {
	ID           string    `json:"id"`
	Title        string    `json:"title"`
	Goal         string    `json:"goal"`
	Context      string    `json:"context"`
	Constraints  string    `json:"constraints,omitempty"`
	Status       string    `json:"status"` // open, done
	CreatedAt    time.Time `json:"created_at"`
	CompletedAt  time.Time `json:"completed_at,omitempty"`
	Outcome      string    `json:"outcome,omitempty"`
	MarkdownPath string    `json:"markdown_path"`
	DoneNotePath string    `json:"done_note_path,omitempty"`
}

// Store manages all Pregravity state strictly confined to rootDir.
type Store struct {
	rootDir string
	mu      sync.Mutex
}

// Open initializes the directory layout under rootDir and returns a Store.
func Open(rootDir string) (*Store, error) {
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, fmt.Errorf("resolve data dir: %w", err)
	}
	dirs := []string{
		absRoot,
		filepath.Join(absRoot, "handoffs"),
		filepath.Join(absRoot, "journal"),
		filepath.Join(absRoot, "sessions"),
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, fmt.Errorf("create dir %s: %w", d, err)
		}
	}

	s := &Store{rootDir: absRoot}

	if _, err := os.Stat(s.UserProfilePath()); errors.Is(err, os.ErrNotExist) {
		seed := "# User Profile\n\nCurated personal preferences, travel/calendar habits, and communication style live here.\n"
		if err := atomicWriteFile(s.UserProfilePath(), []byte(seed), 0o600); err != nil {
			return nil, err
		}
	}
	if _, err := os.Stat(s.MemoryPath()); errors.Is(err, os.ErrNotExist) {
		seed := "# Memory\n\nDurable facts, ongoing errands, research threads, and standing context live here.\n"
		if err := atomicWriteFile(s.MemoryPath(), []byte(seed), 0o600); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// RootDir returns the confined root data directory.
func (s *Store) RootDir() string { return s.rootDir }

// UserProfilePath returns the path to USER.md.
func (s *Store) UserProfilePath() string { return filepath.Join(s.rootDir, "USER.md") }

// MemoryPath returns the path to MEMORY.md.
func (s *Store) MemoryPath() string { return filepath.Join(s.rootDir, "MEMORY.md") }

// HandoffsDir returns the directory containing Antigravity handoff briefs.
func (s *Store) HandoffsDir() string { return filepath.Join(s.rootDir, "handoffs") }

func (s *Store) triggersJSONPath() string { return filepath.Join(s.rootDir, "triggers.json") }

// safePath ensures rel stays strictly within s.rootDir (prevents path traversal).
func (s *Store) safePath(elems ...string) (string, error) {
	joined := filepath.Join(append([]string{s.rootDir}, elems...)...)
	cleaned := filepath.Clean(joined)
	if cleaned != s.rootDir && !strings.HasPrefix(cleaned, s.rootDir+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes data directory", cleaned)
	}
	return cleaned, nil
}

// --- Evolving Memory (USER.md, MEMORY.md, daily journal) ---

const maxMemoryBytes = 32 * 1024

// ReadUserProfile returns USER.md.
func (s *Store) ReadUserProfile() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return readCappedFile(s.UserProfilePath(), maxMemoryBytes)
}

// WriteUserProfile atomically replaces USER.md with curated profile content.
func (s *Store) WriteUserProfile(content string) error {
	content = strings.TrimSpace(content)
	if content == "" {
		return errors.New("user profile content cannot be empty")
	}
	if len(content) > maxMemoryBytes {
		return fmt.Errorf("user profile exceeds %d bytes", maxMemoryBytes)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return atomicWriteFile(s.UserProfilePath(), []byte(content+"\n"), 0o600)
}

// ReadMemory returns MEMORY.md.
func (s *Store) ReadMemory() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return readCappedFile(s.MemoryPath(), maxMemoryBytes)
}

// WriteMemory atomically replaces MEMORY.md with curated durable memory.
func (s *Store) WriteMemory(content string) error {
	content = strings.TrimSpace(content)
	if content == "" {
		return errors.New("memory content cannot be empty")
	}
	if len(content) > maxMemoryBytes {
		return fmt.Errorf("memory exceeds %d bytes", maxMemoryBytes)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return atomicWriteFile(s.MemoryPath(), []byte(content+"\n"), 0o600)
}

// AppendMemory appends a dated bullet entry to MEMORY.md.
func (s *Store) AppendMemory(entry string) error {
	entry = strings.TrimSpace(entry)
	if entry == "" {
		return errors.New("memory entry cannot be empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	existing, err := os.ReadFile(s.MemoryPath())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var b strings.Builder
	b.Write(existing)
	if len(existing) > 0 && existing[len(existing)-1] != '\n' {
		b.WriteByte('\n')
	}
	fmt.Fprintf(&b, "- [%s] %s\n", time.Now().Format("2006-01-02"), entry)
	return atomicWriteFile(s.MemoryPath(), []byte(b.String()), 0o600)
}

// AppendJournal appends a timestamped note to journal/YYYY-MM-DD.md.
func (s *Store) AppendJournal(note string) (string, error) {
	note = strings.TrimSpace(note)
	if note == "" {
		return "", errors.New("journal note cannot be empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now()
	p, err := s.safePath("journal", now.Format("2006-01-02")+".md")
	if err != nil {
		return "", err
	}
	existing, err := os.ReadFile(p)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	var b strings.Builder
	if len(existing) == 0 {
		fmt.Fprintf(&b, "# Journal — %s\n\n", now.Format("2006-01-02"))
	} else {
		b.Write(existing)
		if existing[len(existing)-1] != '\n' {
			b.WriteByte('\n')
		}
	}
	fmt.Fprintf(&b, "- **%s** %s\n", now.Format("15:04"), note)
	if err := atomicWriteFile(p, []byte(b.String()), 0o600); err != nil {
		return "", err
	}
	return p, nil
}

// ReadTodayJournal returns today's journal notes if present.
func (s *Store) ReadTodayJournal() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, err := s.safePath("journal", time.Now().Format("2006-01-02")+".md")
	if err != nil {
		return "", err
	}
	return readCappedFile(p, maxMemoryBytes)
}

// SearchMemory performs case-insensitive keyword search across USER.md, MEMORY.md,
// and all journal/*.md files (newest journal entries first).
func (s *Store) SearchMemory(query string, limit int) ([]MemoryMatch, error) {
	terms := strings.Fields(strings.ToLower(strings.TrimSpace(query)))
	if len(terms) == 0 {
		return nil, errors.New("search query cannot be empty")
	}
	if limit <= 0 {
		limit = 20
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	type fileEntry struct {
		label string
		path  string
	}
	files := []fileEntry{
		{label: "USER.md", path: s.UserProfilePath()},
		{label: "MEMORY.md", path: s.MemoryPath()},
	}
	jDir, err := s.safePath("journal")
	if err == nil {
		if entries, err := os.ReadDir(jDir); err == nil {
			var names []string
			for _, e := range entries {
				if !e.IsDir() && strings.HasSuffix(e.Name(), ".md") {
					names = append(names, e.Name())
				}
			}
			sort.Sort(sort.Reverse(sort.StringSlice(names)))
			for _, name := range names {
				if p, err := s.safePath("journal", name); err == nil {
					files = append(files, fileEntry{label: "journal/" + name, path: p})
				}
			}
		}
	}

	var matches []MemoryMatch
	for _, f := range files {
		raw, err := os.ReadFile(f.path)
		if err != nil {
			continue
		}
		lines := strings.Split(string(raw), "\n")
		for idx, line := range lines {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" {
				continue
			}
			lower := strings.ToLower(trimmed)
			allMatch := true
			for _, term := range terms {
				if !strings.Contains(lower, term) {
					allMatch = false
					break
				}
			}
			if !allMatch {
				continue
			}
			matches = append(matches, MemoryMatch{
				Source: f.label,
				Line:   idx + 1,
				Text:   trimmed,
			})
			if len(matches) >= limit {
				return matches, nil
			}
		}
	}
	return matches, nil
}

// --- Durable Proactive Triggers (one-shot reminders + recurring watchers) ---

func (s *Store) loadTriggersLocked() ([]Trigger, error) {
	raw, err := os.ReadFile(s.triggersJSONPath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []Trigger{}, nil
		}
		return nil, err
	}
	var out []Trigger
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("parse triggers.json: %w", err)
	}
	return out, nil
}

func (s *Store) saveTriggersLocked(triggers []Trigger) error {
	raw, err := json.MarshalIndent(triggers, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(s.triggersJSONPath(), append(raw, '\n'), 0o600)
}

// ParseLocalTime parses a timestamp string in loc (RFC3339 or YYYY-MM-DD HH:MM[:SS]).
func ParseLocalTime(raw string, loc *time.Location) (time.Time, bool) {
	if loc == nil {
		loc = time.Local
	}
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.In(loc), true
	}
	for _, layout := range []string{
		"2006-01-02 15:04:05",
		"2006-01-02 15:04",
		"2006-01-02T15:04:05",
		"2006-01-02T15:04",
	} {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// AddTrigger creates a durable one-shot (`at`) or recurring (`cronExpr`) trigger.
// Exactly one of at or cronExpr must be provided.
func (s *Store) AddTrigger(name, prompt, at, cronExpr string, chatID int64, loc *time.Location) (Trigger, error) {
	name = strings.TrimSpace(name)
	prompt = strings.TrimSpace(prompt)
	at = strings.TrimSpace(at)
	cronExpr = strings.TrimSpace(cronExpr)

	if prompt == "" {
		return Trigger{}, errors.New("trigger prompt is required")
	}
	if name == "" {
		name = firstWords(prompt, 40)
	}
	if (at == "" && cronExpr == "") || (at != "" && cronExpr != "") {
		return Trigger{}, errors.New("provide exactly one of 'at' (one-shot) or 'cron' (recurring)")
	}
	if at != "" {
		parsed, ok := ParseLocalTime(at, loc)
		if !ok {
			return Trigger{}, fmt.Errorf("invalid 'at' time %q (use 'YYYY-MM-DD HH:MM' local time or RFC3339)", at)
		}
		at = parsed.Format("2006-01-02 15:04")
	}
	if cronExpr != "" {
		if _, err := cron.Parse(cronExpr); err != nil {
			return Trigger{}, fmt.Errorf("invalid cron expression %q: %w", cronExpr, err)
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	triggers, err := s.loadTriggersLocked()
	if err != nil {
		return Trigger{}, err
	}
	tr := Trigger{
		ID:        "tr-" + shortRandHex(3),
		Name:      name,
		Prompt:    prompt,
		At:        at,
		Cron:      cronExpr,
		ChatID:    chatID,
		Enabled:   true,
		CreatedAt: time.Now().UTC(),
	}
	triggers = append(triggers, tr)
	if err := s.saveTriggersLocked(triggers); err != nil {
		return Trigger{}, err
	}
	return tr, nil
}

// ListTriggers returns enabled (or all) triggers.
func (s *Store) ListTriggers(includeDisabled bool) ([]Trigger, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	triggers, err := s.loadTriggersLocked()
	if err != nil {
		return nil, err
	}
	if includeDisabled {
		return triggers, nil
	}
	out := make([]Trigger, 0, len(triggers))
	for _, tr := range triggers {
		if tr.Enabled {
			out = append(out, tr)
		}
	}
	return out, nil
}

// DeleteTrigger permanently removes a trigger by ID.
func (s *Store) DeleteTrigger(id string) error {
	id = strings.TrimSpace(id)
	if !safeIDPattern.MatchString(id) {
		return fmt.Errorf("invalid trigger id %q", id)
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	triggers, err := s.loadTriggersLocked()
	if err != nil {
		return err
	}
	out := make([]Trigger, 0, len(triggers))
	found := false
	for _, tr := range triggers {
		if tr.ID == id {
			found = true
			continue
		}
		out = append(out, tr)
	}
	if !found {
		return fmt.Errorf("trigger %q not found", id)
	}
	return s.saveTriggersLocked(out)
}

// ClaimDueTriggers atomically claims any due one-shot triggers (disabling them)
// and any recurring cron triggers matching the current minute (deduped via LastFiredAt).
func (s *Store) ClaimDueTriggers(now time.Time, loc *time.Location) ([]Trigger, error) {
	if loc == nil {
		loc = time.Local
	}
	nowLocal := now.In(loc)
	nowMinute := nowLocal.Truncate(time.Minute)

	s.mu.Lock()
	defer s.mu.Unlock()

	triggers, err := s.loadTriggersLocked()
	if err != nil {
		return nil, err
	}
	var claimed []Trigger
	dirty := false

	for i := range triggers {
		if !triggers[i].Enabled {
			continue
		}
		if triggers[i].At != "" {
			dueAt, ok := ParseLocalTime(triggers[i].At, loc)
			if !ok {
				continue
			}
			if !nowLocal.Before(dueAt) {
				triggers[i].Enabled = false
				triggers[i].LastFiredAt = now.UTC()
				dirty = true
				claimed = append(claimed, triggers[i])
			}
			continue
		}
		if triggers[i].Cron != "" {
			expr, err := cron.Parse(triggers[i].Cron)
			if err != nil || !expr.Matches(nowMinute) {
				continue
			}
			if !triggers[i].LastFiredAt.IsZero() && triggers[i].LastFiredAt.In(loc).Truncate(time.Minute).Equal(nowMinute) {
				continue
			}
			triggers[i].LastFiredAt = now.UTC()
			dirty = true
			claimed = append(claimed, triggers[i])
		}
	}

	if dirty {
		if err := s.saveTriggersLocked(triggers); err != nil {
			return nil, err
		}
	}
	return claimed, nil
}

// --- ACP Session ID Persistence ---

func (s *Store) sessionIDPath(sessionKey string) (string, error) {
	if !safeIDPattern.MatchString(sessionKey) {
		return "", fmt.Errorf("invalid session key %q", sessionKey)
	}
	return s.safePath("sessions", sessionKey+".acp_id")
}

// LoadACPSessionID loads the persisted Antigravity ACP session UUID for sessionKey.
func (s *Store) LoadACPSessionID(sessionKey string) string {
	p, err := s.sessionIDPath(sessionKey)
	if err != nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	id := strings.TrimSpace(string(raw))
	if len(id) > 128 || strings.ContainsAny(id, " \t\r\n/\\") {
		return ""
	}
	return id
}

// SaveACPSessionID persists the active Antigravity ACP session UUID for sessionKey.
func (s *Store) SaveACPSessionID(sessionKey, acpSessionID string) error {
	acpSessionID = strings.TrimSpace(acpSessionID)
	if acpSessionID == "" {
		return errors.New("acp session id cannot be empty")
	}
	p, err := s.sessionIDPath(sessionKey)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return atomicWriteFile(p, []byte(acpSessionID+"\n"), 0o600)
}

// ClearACPSessionID removes the persisted ACP session UUID so the next message starts fresh.
func (s *Store) ClearACPSessionID(sessionKey string) error {
	p, err := s.sessionIDPath(sessionKey)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err = os.Remove(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// --- Handoffs (Antigravity /pickup bridge for deep repo work) ---

// CreateHandoff writes both <id>.json metadata and <id>.md briefing.
func (s *Store) CreateHandoff(title, goal, ctxSummary, constraints string) (Handoff, error) {
	title = strings.TrimSpace(title)
	goal = strings.TrimSpace(goal)
	if title == "" || goal == "" {
		return Handoff{}, errors.New("handoff title and goal are required")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().UTC()
	slug := slugify(title)
	if len(slug) > 24 {
		slug = strings.TrimRight(slug[:24], "-")
	}
	id := fmt.Sprintf("%s-%s-%s", now.Format("20060102"), slug, shortRandHex(2))

	mdPath, err := s.safePath("handoffs", id+".md")
	if err != nil {
		return Handoff{}, err
	}
	jsonPath, err := s.safePath("handoffs", id+".json")
	if err != nil {
		return Handoff{}, err
	}

	h := Handoff{
		ID:           id,
		Title:        title,
		Goal:         goal,
		Context:      strings.TrimSpace(ctxSummary),
		Constraints:  strings.TrimSpace(constraints),
		Status:       "open",
		CreatedAt:    now,
		MarkdownPath: mdPath,
	}

	if err := atomicWriteFile(mdPath, []byte(renderHandoffMarkdown(h)), 0o600); err != nil {
		return Handoff{}, err
	}
	raw, err := json.MarshalIndent(h, "", "  ")
	if err != nil {
		return Handoff{}, err
	}
	if err := atomicWriteFile(jsonPath, append(raw, '\n'), 0o600); err != nil {
		return Handoff{}, err
	}
	return h, nil
}

// ListHandoffs returns handoffs filtered by status ("", "all", "open", "done"),
// syncing completion automatically from <id>.done.md files.
func (s *Store) ListHandoffs(status string) ([]Handoff, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	entries, err := os.ReadDir(s.HandoffsDir())
	if err != nil {
		return nil, err
	}
	status = strings.ToLower(strings.TrimSpace(status))
	var out []Handoff
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		p, err := s.safePath("handoffs", e.Name())
		if err != nil {
			continue
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var h Handoff
		if err := json.Unmarshal(raw, &h); err != nil {
			continue
		}
		donePath, err := s.safePath("handoffs", h.ID+".done.md")
		if err == nil {
			if doneRaw, err := os.ReadFile(donePath); err == nil {
				h.Status = "done"
				h.DoneNotePath = donePath
				h.Outcome = strings.TrimSpace(string(doneRaw))
				if h.CompletedAt.IsZero() {
					if fi, statErr := os.Stat(donePath); statErr == nil {
						h.CompletedAt = fi.ModTime().UTC()
					}
				}
			}
		}
		if status != "" && status != "all" && h.Status != status {
			continue
		}
		out = append(out, h)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	return out, nil
}

// GetHandoff reads a single handoff by ID.
func (s *Store) GetHandoff(id string) (Handoff, error) {
	if !safeIDPattern.MatchString(id) {
		return Handoff{}, fmt.Errorf("invalid handoff id %q", id)
	}
	all, err := s.ListHandoffs("all")
	if err != nil {
		return Handoff{}, err
	}
	for _, h := range all {
		if h.ID == id {
			return h, nil
		}
	}
	return Handoff{}, fmt.Errorf("handoff %q not found", id)
}

// CompleteHandoff writes <id>.done.md with summary.
func (s *Store) CompleteHandoff(id, summary string) (Handoff, error) {
	if !safeIDPattern.MatchString(id) {
		return Handoff{}, fmt.Errorf("invalid handoff id %q", id)
	}
	h, err := s.GetHandoff(id)
	if err != nil {
		return Handoff{}, err
	}
	donePath, err := s.safePath("handoffs", id+".done.md")
	if err != nil {
		return Handoff{}, err
	}
	body := fmt.Sprintf("# Outcome — %s\n\nCompleted: %s\n\n%s\n", h.Title, time.Now().UTC().Format(time.RFC3339), strings.TrimSpace(summary))
	if err := atomicWriteFile(donePath, []byte(body), 0o600); err != nil {
		return Handoff{}, err
	}
	return s.GetHandoff(id)
}

func renderHandoffMarkdown(h Handoff) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Antigravity Handoff — %s\n\n", h.Title)
	fmt.Fprintf(&b, "- **Handoff ID:** `%s`\n", h.ID)
	fmt.Fprintf(&b, "- **Created:** %s\n\n", h.CreatedAt.Format(time.RFC3339))
	fmt.Fprintf(&b, "## Goal\n\n%s\n\n", h.Goal)
	if h.Context != "" {
		fmt.Fprintf(&b, "## Context\n\n%s\n\n", h.Context)
	}
	if h.Constraints != "" {
		fmt.Fprintf(&b, "## Constraints & Verification\n\n%s\n\n", h.Constraints)
	}
	fmt.Fprintf(&b, "## Closing the Loop\n\nWhen finished, write a brief 3-5 bullet summary to `%s.done.md` in `%s`.\n", h.ID, filepath.Dir(h.MarkdownPath))
	return b.String()
}

func readCappedFile(path string, maxBytes int) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", err
	}
	if len(raw) > maxBytes {
		raw = raw[len(raw)-maxBytes:]
	}
	return string(raw), nil
}

func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, perm); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func shortRandHex(numBytes int) string {
	b := make([]byte, numBytes)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())[:numBytes*2]
	}
	return hex.EncodeToString(b)
}

func slugify(s string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastDash = false
		} else if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
	}
	res := strings.Trim(b.String(), "-")
	if res == "" {
		return "task"
	}
	return res
}

func firstWords(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return strings.TrimSpace(s[:max])
}
