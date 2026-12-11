package config

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// TelegramConfig configures the long-polling Telegram frontend.
// The bot token is read strictly from PREGRAVITY_TELEGRAM_BOT_TOKEN (never stored in JSON).
type TelegramConfig struct {
	Enabled        bool    `json:"enabled"`
	AllowedChatIDs []int64 `json:"allowed_chat_ids"`
	PollTimeoutSec int     `json:"poll_timeout_sec"`
}

// AntigravityConfig configures the unmodified Antigravity CLI (`agy acp`) harness
// and handoff metadata for escalating deep coding tasks to full Antigravity workspaces.
type AntigravityConfig struct {
	Binary       string `json:"binary,omitempty"`           // path to agy binary (auto-detected if empty)
	Model        string `json:"model,omitempty"`            // default model slug (default: gemini-4-hydrogen-medium)
	TurnTimeout  int    `json:"turn_timeout_sec,omitempty"` // per-turn timeout in seconds (default: 300s)
	Sandbox      bool   `json:"sandbox"`                    // run agy acp with --sandbox
	DashboardURL string `json:"dashboard_url"`
	InstanceName string `json:"instance_name"`
	PickupSkill  string `json:"pickup_skill"`
}

// BrowserConfig configures optional headless browser automation via chrome-devtools-mcp.
type BrowserConfig struct {
	Enabled        bool   `json:"enabled"`
	ExecutablePath string `json:"executable_path,omitempty"` // auto-detected (Chrome / Playwright headless shell) if empty
}

// Config is the top-level Pregravity v2 configuration.
type Config struct {
	DataDir          string            `json:"data_dir"`
	Timezone         string            `json:"timezone"`
	Persona          string            `json:"persona"`
	Antigravity      AntigravityConfig `json:"antigravity"`
	Browser          BrowserConfig     `json:"browser"`
	Telegram         TelegramConfig    `json:"telegram"`
	TelegramBotToken string            `json:"-"`
}

// DefaultConfigDir returns ~/.config/pregravity.
func DefaultConfigDir() string {
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "pregravity")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".pregravity"
	}
	return filepath.Join(home, ".config", "pregravity")
}

// DefaultDataDir returns ~/.local/share/pregravity.
func DefaultDataDir() string {
	if xdg := os.Getenv("XDG_DATA_HOME"); xdg != "" {
		return filepath.Join(xdg, "pregravity")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".pregravity-data"
	}
	return filepath.Join(home, ".local", "share", "pregravity")
}

// DefaultConfigPath returns ~/.config/pregravity/config.json.
func DefaultConfigPath() string {
	return filepath.Join(DefaultConfigDir(), "config.json")
}

// DefaultEnvPath returns ~/.config/pregravity/env.
func DefaultEnvPath() string {
	return filepath.Join(DefaultConfigDir(), "env")
}

// DefaultPersona is the personal assistant voice (never a nagging accountability bot).
const DefaultPersona = "You are Gravy, a sharp, warm, resourceful personal assistant running on Pregravity over Telegram. Help with research, travel and flights, calendar, tasks, docs, reminders, and quick questions on the go. Evolve over time by remembering preferences and context cleanly in USER.md and MEMORY.md. Be concise, natural, and direct — never nag or fabricate tool results."

// Default returns a sensible baseline v2 configuration.
func Default() *Config {
	return &Config{
		DataDir:  DefaultDataDir(),
		Timezone: "Local",
		Persona:  DefaultPersona,
		Antigravity: AntigravityConfig{
			Model:        "gemini-4-hydrogen-medium",
			TurnTimeout:  300,
			Sandbox:      false,
			DashboardURL: "https://antigravity.google.com",
			InstanceName: "devbox",
			PickupSkill:  "/pickup",
		},
		Browser: BrowserConfig{
			Enabled: true,
		},
		Telegram: TelegramConfig{
			Enabled:        false,
			AllowedChatIDs: []int64{},
			PollTimeoutSec: 30,
		},
	}
}

// LoadEnvFile reads KEY=VALUE pairs from an env file without overwriting existing env vars.
func LoadEnvFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		if k == "" {
			continue
		}
		if _, exists := os.LookupEnv(k); !exists {
			_ = os.Setenv(k, v)
		}
	}
	return scanner.Err()
}

// Load reads config from path, overlays secrets from environment, and validates invariants.
func Load(path string) (*Config, error) {
	if path == "" {
		path = DefaultConfigPath()
	}
	_ = LoadEnvFile(filepath.Join(filepath.Dir(path), "env"))

	cfg := Default()
	data, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("read config %s: %w", path, err)
		}
	} else {
		if err := json.Unmarshal(data, cfg); err != nil {
			return nil, fmt.Errorf("parse config %s: %w", path, err)
		}
	}

	cfg.DataDir = expandHome(cfg.DataDir)
	if cfg.DataDir == "" {
		cfg.DataDir = DefaultDataDir()
	}
	if strings.TrimSpace(cfg.Persona) == "" {
		cfg.Persona = DefaultPersona
	}
	cfg.Antigravity.Binary = expandHome(strings.TrimSpace(cfg.Antigravity.Binary))
	if strings.TrimSpace(cfg.Antigravity.Model) == "" {
		cfg.Antigravity.Model = "gemini-4-hydrogen-medium"
	}
	if cfg.Antigravity.TurnTimeout <= 0 {
		cfg.Antigravity.TurnTimeout = 300
	}
	if cfg.Antigravity.DashboardURL == "" {
		cfg.Antigravity.DashboardURL = "https://antigravity.google.com"
	}
	if cfg.Antigravity.PickupSkill == "" {
		cfg.Antigravity.PickupSkill = "/pickup"
	}
	cfg.Browser.ExecutablePath = expandHome(strings.TrimSpace(cfg.Browser.ExecutablePath))
	if cfg.Telegram.PollTimeoutSec <= 0 {
		cfg.Telegram.PollTimeoutSec = 30
	}

	cfg.TelegramBotToken = strings.TrimSpace(os.Getenv("PREGRAVITY_TELEGRAM_BOT_TOKEN"))

	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Save writes cfg to path atomically with 0600 permissions.
func Save(path string, cfg *Config) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Location resolves cfg.Timezone to a *time.Location.
func (c *Config) Location() (*time.Location, error) {
	if c.Timezone == "" || strings.EqualFold(c.Timezone, "local") {
		return time.Local, nil
	}
	return time.LoadLocation(c.Timezone)
}

// Validate checks structural and fail-closed security invariants.
func (c *Config) Validate() error {
	if _, err := c.Location(); err != nil {
		return fmt.Errorf("invalid timezone %q: %w", c.Timezone, err)
	}
	if c.Telegram.Enabled && len(c.Telegram.AllowedChatIDs) == 0 {
		return errors.New("telegram.enabled is true, but telegram.allowed_chat_ids is empty (fail-closed for security)")
	}
	return nil
}

func expandHome(p string) string {
	if p == "" || !strings.HasPrefix(p, "~") {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return p
	}
	if p == "~" {
		return home
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(home, p[2:])
	}
	return p
}
