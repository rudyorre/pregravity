package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"pregravity/internal/acp"
	"pregravity/internal/config"
	"pregravity/internal/guard"
	"pregravity/internal/mcpserver"
	"pregravity/internal/store"
	"pregravity/internal/transport"
	"pregravity/skills"
)

var version = "v2-dev"

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	var configPath string
	args := os.Args[1:]
	for len(args) >= 2 && (args[0] == "-c" || args[0] == "--config") {
		configPath = args[1]
		args = args[2:]
	}
	if len(args) == 0 {
		printUsage()
		os.Exit(1)
	}

	cmd := args[0]
	subArgs := args[1:]

	var err error
	switch cmd {
	case "init":
		err = cmdInit(configPath)
	case "daemon":
		err = cmdDaemon(configPath)
	case "mcp":
		err = cmdMCP(configPath, subArgs)
	case "hook":
		err = cmdHook(configPath, subArgs)
	case "triggers":
		err = cmdTriggers(configPath, subArgs)
	case "handoffs":
		err = cmdHandoffs(configPath, subArgs)
	case "install-skill":
		err = cmdInstallSkill()
	case "doctor":
		err = cmdDoctor(configPath)
	case "version", "-v", "--version":
		fmt.Printf("pregravity %s\n", version)
		return
	case "help", "-h", "--help":
		printUsage()
		return
	default:
		fmt.Fprintf(os.Stderr, "unknown command: %s\n\n", cmd)
		printUsage()
		os.Exit(1)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Println(`pregravity — lightweight Telegram & trigger wrapper around Google Antigravity (agy acp)

Usage:
  pregravity [--config PATH] <command> [args]

Commands:
  init            Bootstrap config, 0600 env template, memory files, and /pickup skill
  daemon          Run the Telegram frontend + durable trigger watcher over agy acp
  mcp             Run built-in stdio MCP server ('pregravity mcp assistant')
  hook            Run built-in Antigravity workspace hooks ('session-start' | 'pre-tool')
  triggers        Manage user-created reminders/watchers (list | delete <id>)
  handoffs        Manage Antigravity coding handoffs (list | show <id> | done <id> <summary>)
  install-skill   Install the Antigravity /pickup skill to ~/.gemini/config/skills/pickup/
  doctor          Verify config, agy CLI, headless browser, gws CLI, and Telegram setup
  version         Print version`)
}

func cmdInit(configPath string) error {
	if configPath == "" {
		configPath = config.DefaultConfigPath()
	}
	cfg := config.Default()
	if inst := detectAgyInstanceName(); inst != "" {
		cfg.Antigravity.InstanceName = inst
	}

	if _, err := os.Stat(configPath); errors.Is(err, os.ErrNotExist) {
		if err := config.Save(configPath, cfg); err != nil {
			return fmt.Errorf("save config: %w", err)
		}
		fmt.Printf("Created config: %s\n", configPath)
	} else {
		fmt.Printf("Config already exists (kept): %s\n", configPath)
		if loaded, err := config.Load(configPath); err == nil {
			cfg = loaded
		}
	}

	envPath := filepath.Join(filepath.Dir(configPath), "env")
	if _, err := os.Stat(envPath); errors.Is(err, os.ErrNotExist) {
		template := strings.Join([]string{
			"# Pregravity secrets (chmod 0600 — never committed to git)",
			"# Telegram bot token from @BotFather:",
			"PREGRAVITY_TELEGRAM_BOT_TOKEN=",
			"",
		}, "\n")
		if err := os.WriteFile(envPath, []byte(template), 0o600); err != nil {
			return fmt.Errorf("create env file: %w", err)
		}
		fmt.Printf("Created env template (0600): %s\n", envPath)
	} else {
		fmt.Printf("Env file already exists (kept): %s\n", envPath)
	}

	st, err := store.Open(cfg.DataDir)
	if err != nil {
		return err
	}
	fmt.Printf("Initialized data dir: %s (USER.md, MEMORY.md)\n", st.RootDir())

	if err := cmdInstallSkill(); err != nil {
		fmt.Fprintf(os.Stderr, "warning: could not install /pickup skill: %v\n", err)
	}
	fmt.Println("\nNext: set PREGRAVITY_TELEGRAM_BOT_TOKEN, enable telegram in config.json, and run `pregravity doctor`.")
	return nil
}

func cmdInstallSkill() error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	dir := filepath.Join(home, ".gemini", "config", "skills", "pickup")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create skill dir: %w", err)
	}
	dest := filepath.Join(dir, "SKILL.md")
	if err := os.WriteFile(dest, skills.PickupSkillMD, 0o644); err != nil {
		return fmt.Errorf("write skill: %w", err)
	}
	fmt.Printf("Installed Antigravity /pickup skill: %s\n", dest)
	return nil
}

func cmdDaemon(configPath string) error {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	if configPath == "" {
		configPath = config.DefaultConfigPath()
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	if !cfg.Telegram.Enabled {
		return errors.New("telegram.enabled is false; enable Telegram in config.json before starting the daemon")
	}

	st, err := store.Open(cfg.DataDir)
	if err != nil {
		return err
	}
	loc, err := cfg.Location()
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	acpClient, err := acp.NewClient(cfg, st, configPath, "", logger)
	if err != nil {
		return fmt.Errorf("init agy acp client: %w", err)
	}
	defer acpClient.Close()

	tg, err := transport.NewTelegramBot(cfg, st, acpClient, logger)
	if err != nil {
		return fmt.Errorf("init telegram: %w", err)
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		tg.Run(ctx)
	}()

	// Durable user-created trigger watcher (one-shot reminders + recurring watchers).
	// Starts empty; fires into the active Antigravity thread only when the user creates triggers.
	wg.Add(1)
	go func() {
		defer wg.Done()
		checkTriggers := func() {
			due, err := st.ClaimDueTriggers(time.Now(), loc)
			if err != nil {
				logger.Error("trigger check failed", "err", err)
				return
			}
			for _, tr := range due {
				tCopy := tr
				logger.Info("firing user trigger", "id", tCopy.ID, "name", tCopy.Name)
				go tg.FireTrigger(ctx, tCopy)
			}
		}
		checkTriggers()
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				checkTriggers()
			}
		}
	}()

	logger.Info("pregravity v2 daemon started",
		"model", cfg.Antigravity.Model,
		"data_dir", st.RootDir(),
		"browser_enabled", cfg.Browser.Enabled,
		"allowed_chats", len(cfg.Telegram.AllowedChatIDs),
	)

	<-ctx.Done()
	logger.Info("shutting down pregravity daemon...")
	wg.Wait()
	return nil
}

func cmdMCP(configPath string, args []string) error {
	if len(args) == 0 || (args[0] != "assistant" && args[0] != "gravy") {
		return errors.New("usage: pregravity mcp assistant")
	}
	if configPath == "" {
		configPath = config.DefaultConfigPath()
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	st, err := store.Open(cfg.DataDir)
	if err != nil {
		return err
	}
	srv := mcpserver.New(cfg, st)
	return srv.ServeStdio(context.Background(), os.Stdin, os.Stdout)
}

func cmdHook(configPath string, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: pregravity hook <session-start|pre-tool>")
	}
	if configPath == "" {
		configPath = config.DefaultConfigPath()
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	switch args[0] {
	case "session-start":
		st, err := store.Open(cfg.DataDir)
		if err != nil {
			return err
		}
		return guard.RunSessionStart(cfg, st, os.Stdout)
	case "pre-tool":
		home, _ := os.UserHomeDir()
		return guard.RunPreTool(cfg.DataDir, home, os.Stdin, os.Stdout)
	default:
		return fmt.Errorf("unknown hook %q (expected: session-start, pre-tool)", args[0])
	}
}

func cmdTriggers(configPath string, args []string) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	st, err := store.Open(cfg.DataDir)
	if err != nil {
		return err
	}
	sub := "list"
	if len(args) > 0 {
		sub = args[0]
		args = args[1:]
	}
	switch sub {
	case "list", "ls":
		triggers, err := st.ListTriggers(false)
		if err != nil {
			return err
		}
		if len(triggers) == 0 {
			fmt.Println("No active triggers.")
			return nil
		}
		for _, tr := range triggers {
			sched := tr.At
			if sched == "" {
				sched = "cron " + tr.Cron
			}
			fmt.Printf("%-10s [%-18s] %s\n", tr.ID, sched, tr.Name)
		}
		return nil
	case "delete", "rm":
		if len(args) < 1 {
			return errors.New("usage: pregravity triggers delete <trigger-id>")
		}
		if err := st.DeleteTrigger(args[0]); err != nil {
			return err
		}
		fmt.Printf("Deleted trigger %s\n", args[0])
		return nil
	default:
		return fmt.Errorf("unknown triggers subcommand %q (expected: list, delete)", sub)
	}
}

func cmdHandoffs(configPath string, args []string) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	st, err := store.Open(cfg.DataDir)
	if err != nil {
		return err
	}
	sub := "list"
	if len(args) > 0 {
		sub = args[0]
		args = args[1:]
	}
	switch sub {
	case "list", "ls":
		status := "open"
		if len(args) > 0 {
			status = args[0]
		}
		hs, err := st.ListHandoffs(status)
		if err != nil {
			return err
		}
		if len(hs) == 0 {
			fmt.Printf("No %s handoffs.\n", status)
			return nil
		}
		for _, h := range hs {
			fmt.Printf("%-34s [%-4s] %s\n", h.ID, h.Status, h.Title)
		}
		return nil
	case "show":
		if len(args) < 1 {
			return errors.New("usage: pregravity handoffs show <handoff-id>")
		}
		h, err := st.GetHandoff(args[0])
		if err != nil {
			return err
		}
		raw, err := os.ReadFile(h.MarkdownPath)
		if err != nil {
			return err
		}
		fmt.Print(string(raw))
		return nil
	case "done":
		if len(args) < 2 {
			return errors.New("usage: pregravity handoffs done <handoff-id> <summary>")
		}
		h, err := st.CompleteHandoff(args[0], strings.Join(args[1:], " "))
		if err != nil {
			return err
		}
		fmt.Printf("Marked handoff %s done (%s)\n", h.ID, h.DoneNotePath)
		return nil
	default:
		return fmt.Errorf("unknown handoffs subcommand %q (expected: list, show, done)", sub)
	}
}

func cmdDoctor(configPath string) error {
	if configPath == "" {
		configPath = config.DefaultConfigPath()
	}
	fmt.Println("Pregravity v2 Doctor")
	fmt.Println("--------------------")

	cfg, err := config.Load(configPath)
	if err != nil {
		fmt.Printf("[FAIL] Config (%s): %v\n", configPath, err)
		return err
	}
	fmt.Printf("[OK]   Config loaded (%s) | model=%s | tz=%s\n", configPath, cfg.Antigravity.Model, cfg.Timezone)

	envPath := filepath.Join(filepath.Dir(configPath), "env")
	if fi, err := os.Stat(envPath); err == nil {
		mode := fi.Mode().Perm()
		if mode&0o077 != 0 {
			fmt.Printf("[WARN] Env file %s has loose permissions %04o (recommend: chmod 0600 %s)\n", envPath, mode, envPath)
		} else {
			fmt.Printf("[OK]   Env file permissions (%s: %04o)\n", envPath, mode)
		}
	}

	if _, err := store.Open(cfg.DataDir); err != nil {
		fmt.Printf("[FAIL] Data dir %s: %v\n", cfg.DataDir, err)
	} else {
		fmt.Printf("[OK]   Data dir ready (%s)\n", cfg.DataDir)
	}

	if bin, err := acp.ResolveBinary(cfg.Antigravity.Binary); err != nil {
		fmt.Printf("[FAIL] Antigravity CLI: %v\n", err)
	} else {
		fmt.Printf("[OK]   Antigravity CLI (`agy acp`) ready (%s)\n", bin)
	}

	if cfg.Telegram.Enabled {
		if cfg.TelegramBotToken == "" {
			fmt.Println("[WAIT] Telegram enabled, but PREGRAVITY_TELEGRAM_BOT_TOKEN is empty")
		} else {
			fmt.Printf("[OK]   Telegram enabled (allowed_chat_ids=%v)\n", cfg.Telegram.AllowedChatIDs)
		}
	} else {
		fmt.Println("[INFO] Telegram disabled")
	}

	if cfg.Browser.Enabled {
		bp := acp.ResolveBrowser(cfg.Browser.ExecutablePath)
		if bp == "" {
			fmt.Println("[WAIT] Headless browser not found (install Chrome or Chromium)")
		} else if ver, err := acp.CheckBrowserReady(bp); err != nil {
			fmt.Printf("[WAIT] Headless browser found (%s) but missing runtime libs: %v\n", bp, err)
		} else {
			fmt.Printf("[OK]   Headless browser ready (%s: %s)\n", bp, ver)
		}
	}

	if gwsBin, err := exec.LookPath("gws"); err == nil {
		fmt.Printf("[OK]   gws CLI found (%s)\n", gwsBin)
	} else if home, err := os.UserHomeDir(); err == nil {
		cand := filepath.Join(home, ".local", "bin", "gws")
		if _, err := os.Stat(cand); err == nil {
			fmt.Printf("[OK]   gws CLI found (%s)\n", cand)
		} else {
			fmt.Println("[INFO] gws CLI not found (optional: needed for Google Calendar/Tasks/Docs skills)")
		}
	}

	if inst := detectAgyInstanceName(); inst != "" {
		fmt.Printf("[OK]   agy remote-control active (instance: %s)\n", inst)
	}

	return nil
}

func detectAgyInstanceName() string {
	agyBin, err := acp.ResolveBinary("")
	if err != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, agyBin, "remote-control", "status").CombinedOutput()
	if err != nil {
		return ""
	}
	re := regexp.MustCompile(`Instance name:\s*([a-zA-Z0-9._-]+)`)
	if m := re.FindSubmatch(out); len(m) == 2 {
		return string(m[1])
	}
	return ""
}
