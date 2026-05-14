package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const version = "0.1.0"

// ─── Queue file schema ────────────────────────────────────────────────────────

type QueueFile struct {
	Schema           string        `json:"schema"`
	Extractor        string        `json:"extractor"`
	QueuedAt         string        `json:"queued_at"`
	ID               string        `json:"id"`
	Title            string        `json:"title"`
	PageURL          string        `json:"page_url"`
	Series           SeriesMeta    `json:"series"`
	SelectedFormatID string        `json:"selected_format_id"`
	SelectedEpisodes []EpisodeMeta `json:"selected_episodes"`
	Files            QueueFiles    `json:"files"`
}

type SeriesMeta struct {
	ID           string `json:"id"`
	Title        string `json:"title"`
	EpisodeCount int    `json:"episode_count"`
}

type EpisodeMeta struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Number int    `json:"number"`
}

type QueueFiles struct {
	InfoJSON string `json:"info_json"`
	Cookies  string `json:"cookies"`
}

// ─── Config ───────────────────────────────────────────────────────────────────

type appConfig struct {
	Ytdlp    string
	SleepMin int
	SleepMax int
	Output   string
	Dir      string
	Interval int
}

func defaultAppConfig() appConfig {
	return appConfig{
		Ytdlp:    "yt-dlp",
		SleepMin: 3,
		SleepMax: 8,
		Interval: 30,
	}
}

func configPath() string {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "ytdlp-queue", "config")
}

// loadConfig reads the config file; missing file is silently ignored.
func loadConfig() appConfig {
	cfg := defaultAppConfig()
	data, err := os.ReadFile(configPath())
	if err != nil {
		return cfg
	}
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		idx := strings.IndexByte(line, '=')
		if idx < 0 {
			continue
		}
		key := strings.TrimSpace(line[:idx])
		val := strings.TrimSpace(line[idx+1:])
		switch key {
		case "ytdlp":
			cfg.Ytdlp = val
		case "sleep_min":
			if n, err := strconv.Atoi(val); err == nil {
				cfg.SleepMin = n
			}
		case "sleep_max":
			if n, err := strconv.Atoi(val); err == nil {
				cfg.SleepMax = n
			}
		case "output":
			cfg.Output = val
		case "dir":
			cfg.Dir = val
		case "interval":
			if n, err := strconv.Atoi(val); err == nil {
				cfg.Interval = n
			}
		}
	}
	return cfg
}

const defaultConfigText = `# ytdlp-queue configuration
# https://github.com/paradeon/ytdlp-queue
#
# Keys and their built-in defaults are shown below.
# Uncomment and edit any line to override.

# Path to the yt-dlp binary
ytdlp = yt-dlp

# Sleep injected between episode downloads (passed as --sleep-interval /
# --max-sleep-interval to yt-dlp, in seconds)
sleep_min = 3
sleep_max = 8

# Default download directory (yt-dlp -P). ~ is expanded.
# dir = ~/Videos

# yt-dlp output template (-o). Uncomment and set to override yt-dlp's default.
# output = %(series)s/%(episode_number)02d - %(title)s.%(ext)s

# Watch mode: how often to scan for new *.queue.json files (seconds)
interval = 30
`

// ensureDefaultConfig writes the skeleton config on first run.
func ensureDefaultConfig() {
	p := configPath()
	if _, err := os.Stat(p); err == nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return
	}
	_ = os.WriteFile(p, []byte(defaultConfigText), 0o644)
}

// ─── Helpers ──────────────────────────────────────────────────────────────────

func expandHome(p string) string {
	if strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

// ─── Core download logic ──────────────────────────────────────────────────────

type runConfig struct {
	ytdlp    string
	sleepMin int
	sleepMax int
	output   string
	dir      string
	markDone bool
}

func processQueue(path string, cfg runConfig) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read: %w", err)
	}

	var q QueueFile
	if err := json.Unmarshal(data, &q); err != nil {
		return fmt.Errorf("parse: %w", err)
	}
	if q.Schema != "ytdlp-queue/1" {
		return fmt.Errorf("unsupported schema: %q", q.Schema)
	}

	infoPath := expandHome(q.Files.InfoJSON)
	cookPath := expandHome(q.Files.Cookies)

	if _, err := os.Stat(infoPath); err != nil {
		return fmt.Errorf("info.json not found: %s", infoPath)
	}
	if _, err := os.Stat(cookPath); err != nil {
		return fmt.Errorf("cookies.txt not found: %s", cookPath)
	}

	fmt.Printf("┌─ %s\n", q.Title)
	fmt.Printf("│  episodes : %d selected\n", len(q.SelectedEpisodes))
	fmt.Printf("│  format   : %s\n", q.SelectedFormatID)
	fmt.Printf("│  info.json: %s\n", infoPath)
	fmt.Printf("└  cookies  : %s\n\n", cookPath)

	args := []string{
		"--load-info-json", infoPath,
		"--cookies", cookPath,
	}
	if q.SelectedFormatID != "" {
		args = append(args, "-f", q.SelectedFormatID)
	}
	if cfg.sleepMin > 0 {
		args = append(args, "--sleep-interval", fmt.Sprint(cfg.sleepMin))
	}
	if cfg.sleepMax > 0 {
		args = append(args, "--max-sleep-interval", fmt.Sprint(cfg.sleepMax))
	}
	if cfg.output != "" {
		args = append(args, "-o", cfg.output)
	}
	if cfg.dir != "" {
		args = append(args, "-P", expandHome(cfg.dir))
	}

	fmt.Printf("$ %s %s\n\n", cfg.ytdlp, strings.Join(args, " "))

	cmd := exec.Command(cfg.ytdlp, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("yt-dlp: %w", err)
	}

	if cfg.markDone {
		donePath := path + ".done"
		if err := os.Rename(path, donePath); err != nil {
			fmt.Fprintf(os.Stderr, "warning: could not mark done: %v\n", err)
		} else {
			fmt.Printf("\nDone → %s\n", donePath)
		}
	}

	return nil
}

// ─── Subcommands ──────────────────────────────────────────────────────────────

func cmdRun(args []string) int {
	ac := loadConfig()

	fs := flag.NewFlagSet("run", flag.ExitOnError)
	ytdlp    := fs.String("ytdlp",    ac.Ytdlp,    "path to yt-dlp binary")
	sleepMin := fs.Int("sleep-min",   ac.SleepMin,  "min sleep between episodes (seconds)")
	sleepMax := fs.Int("sleep-max",   ac.SleepMax,  "max sleep between episodes (seconds)")
	output   := fs.String("output",   ac.Output,    "yt-dlp output template (-o)")
	dir      := fs.String("dir",      ac.Dir,       "download directory (yt-dlp -P)")
	markDone := fs.Bool("mark-done",  true,         "rename .queue.json to .queue.json.done on success")
	_ = fs.Parse(args)

	files := fs.Args()
	if len(files) == 0 {
		fmt.Fprintln(os.Stderr, "error: no queue files specified")
		fmt.Fprintln(os.Stderr, "usage: ytdlp-queue run [flags] <file.queue.json>...")
		return 1
	}

	cfg := runConfig{
		ytdlp:    *ytdlp,
		sleepMin: *sleepMin,
		sleepMax: *sleepMax,
		output:   *output,
		dir:      *dir,
		markDone: *markDone,
	}

	failed := 0
	for _, f := range files {
		if err := processQueue(f, cfg); err != nil {
			fmt.Fprintf(os.Stderr, "FAILED [%s]: %v\n", f, err)
			failed++
		}
	}
	return failed
}

func cmdWatch(args []string) int {
	ac := loadConfig()

	fs := flag.NewFlagSet("watch", flag.ExitOnError)
	ytdlp    := fs.String("ytdlp",    ac.Ytdlp,    "path to yt-dlp binary")
	sleepMin := fs.Int("sleep-min",   ac.SleepMin,  "min sleep between episodes (seconds)")
	sleepMax := fs.Int("sleep-max",   ac.SleepMax,  "max sleep between episodes (seconds)")
	output   := fs.String("output",   ac.Output,    "yt-dlp output template (-o)")
	dir      := fs.String("dir",      ac.Dir,       "download directory (yt-dlp -P)")
	interval := fs.Int("interval",    ac.Interval,  "directory polling interval (seconds)")
	_ = fs.Parse(args)

	positional := fs.Args()
	if len(positional) == 0 {
		fmt.Fprintln(os.Stderr, "error: no directory specified")
		fmt.Fprintln(os.Stderr, "usage: ytdlp-queue watch [flags] <dir>")
		return 1
	}
	watchDir := positional[0]

	cfg := runConfig{
		ytdlp:    *ytdlp,
		sleepMin: *sleepMin,
		sleepMax: *sleepMax,
		output:   *output,
		dir:      *dir,
		markDone: true,
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)

	fmt.Printf("Watching %s for *.queue.json (polling every %ds)\n", watchDir, *interval)
	fmt.Println("Press Ctrl+C to stop.\n")

	scan := func() {
		matches, err := filepath.Glob(filepath.Join(expandHome(watchDir), "*.queue.json"))
		if err != nil {
			fmt.Fprintf(os.Stderr, "glob error: %v\n", err)
			return
		}
		for _, m := range matches {
			fmt.Printf("[watch] %s\n", filepath.Base(m))
			if err := processQueue(m, cfg); err != nil {
				fmt.Fprintf(os.Stderr, "[watch] FAILED: %v\n", err)
			}
		}
	}

	scan()

	tick := time.NewTicker(time.Duration(*interval) * time.Second)
	defer tick.Stop()

	for {
		select {
		case <-tick.C:
			scan()
		case <-sig:
			fmt.Println("\nStopped.")
			return 0
		}
	}
}

func cmdConfig(args []string) int {
	fs := flag.NewFlagSet("config", flag.ExitOnError)
	_ = fs.Parse(args)

	p := configPath()
	ac := loadConfig()

	orBlank := func(s, placeholder string) string {
		if s == "" {
			return placeholder
		}
		return s
	}

	fmt.Printf("Config file: %s\n\n", p)
	fmt.Printf("  ytdlp     = %s\n", ac.Ytdlp)
	fmt.Printf("  sleep_min = %d\n", ac.SleepMin)
	fmt.Printf("  sleep_max = %d\n", ac.SleepMax)
	fmt.Printf("  dir       = %s\n", orBlank(ac.Dir, "(not set)"))
	fmt.Printf("  output    = %s\n", orBlank(ac.Output, "(not set)"))
	fmt.Printf("  interval  = %d\n", ac.Interval)
	return 0
}

// ─── Entry point ──────────────────────────────────────────────────────────────

func printUsage() {
	fmt.Printf(`ytdlp-queue %s — run downloads from queue files written by the browser extension

Usage:
  ytdlp-queue run    [flags] <file.queue.json>...
  ytdlp-queue watch  [flags] <dir>
  ytdlp-queue config
  ytdlp-queue <file.queue.json>...    (shorthand for run)

Defaults are read from %s.
CLI flags always override the config file.

run flags:
  --ytdlp <path>      yt-dlp binary
  --sleep-min <n>     min sleep between episodes (seconds)
  --sleep-max <n>     max sleep between episodes (seconds)
  --output <tmpl>     yt-dlp -o output template
  --dir <path>        download directory (yt-dlp -P), ~ is expanded
  --mark-done         rename .queue.json to .queue.json.done on success (default: true)

watch flags:
  --ytdlp <path>      yt-dlp binary
  --sleep-min <n>     min sleep (seconds)
  --sleep-max <n>     max sleep (seconds)
  --output <tmpl>     yt-dlp -o output template
  --dir <path>        download directory (yt-dlp -P)
  --interval <n>      directory poll interval (seconds)

Examples:
  ytdlp-queue run iyf_bkV6eZZM1KD.queue.json
  ytdlp-queue run --dir ~/Videos iyf_*.queue.json
  ytdlp-queue watch ~/.local/share/ytdlp-queue-ext/queue
  ytdlp-queue watch --dir ~/Videos ~/.local/share/ytdlp-queue-ext/queue
`, version, configPath())
}

func main() {
	ensureDefaultConfig()

	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	var code int
	switch os.Args[1] {
	case "run":
		code = cmdRun(os.Args[2:])
	case "watch":
		code = cmdWatch(os.Args[2:])
	case "config":
		code = cmdConfig(os.Args[2:])
	case "version", "--version":
		fmt.Println(version)
	case "help", "-h", "--help":
		printUsage()
	default:
		code = cmdRun(os.Args[1:])
	}
	os.Exit(code)
}
