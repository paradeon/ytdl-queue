package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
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
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	ytdlp    := fs.String("ytdlp",    "yt-dlp", "path to yt-dlp binary")
	sleepMin := fs.Int("sleep-min",   3,         "min sleep between episodes (seconds)")
	sleepMax := fs.Int("sleep-max",   8,         "max sleep between episodes (seconds)")
	output   := fs.String("output",  "",         "yt-dlp output template (-o)")
	dir      := fs.String("dir",     "",         "download directory (yt-dlp -P)")
	markDone := fs.Bool("mark-done", true,       "rename .queue.json to .queue.json.done on success")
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
	fs := flag.NewFlagSet("watch", flag.ExitOnError)
	ytdlp    := fs.String("ytdlp",    "yt-dlp", "path to yt-dlp binary")
	sleepMin := fs.Int("sleep-min",   3,         "min sleep between episodes (seconds)")
	sleepMax := fs.Int("sleep-max",   8,         "max sleep between episodes (seconds)")
	output   := fs.String("output",  "",         "yt-dlp output template (-o)")
	dir      := fs.String("dir",     "",         "download directory (yt-dlp -P)")
	interval := fs.Int("interval",   30,         "directory polling interval (seconds)")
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
		markDone: true, // always mark done in watch mode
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

// ─── Entry point ──────────────────────────────────────────────────────────────

func printUsage() {
	fmt.Print(`ytdlp-queue — run downloads from queue files written by the browser extension

Usage:
  ytdlp-queue run   [flags] <file.queue.json>...
  ytdlp-queue watch [flags] <dir>
  ytdlp-queue <file.queue.json>...         (shorthand for run)

run flags:
  --ytdlp <path>      yt-dlp binary (default: yt-dlp)
  --sleep-min <n>     min sleep between episodes in seconds (default: 3)
  --sleep-max <n>     max sleep between episodes in seconds (default: 8)
  --output <tmpl>     yt-dlp -o output template
  --dir <path>        download directory (yt-dlp -P), ~ is expanded
  --mark-done         rename .queue.json to .queue.json.done on success (default: true)

watch flags:
  --ytdlp <path>      yt-dlp binary (default: yt-dlp)
  --sleep-min <n>     min sleep in seconds (default: 3)
  --sleep-max <n>     max sleep in seconds (default: 8)
  --output <tmpl>     yt-dlp -o output template
  --dir <path>        download directory (yt-dlp -P)
  --interval <n>      directory poll interval in seconds (default: 30)

Examples:
  ytdlp-queue run iyf_bkV6eZZM1KD.queue.json
  ytdlp-queue run --dir ~/Videos iyf_*.queue.json
  ytdlp-queue watch ~/.local/share/ytdlp-queue-ext/queue
  ytdlp-queue watch --dir ~/Videos ~/.local/share/ytdlp-queue-ext/queue
`)
}

func main() {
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
	case "version", "--version":
		fmt.Println(version)
	case "help", "-h", "--help":
		printUsage()
	default:
		code = cmdRun(os.Args[1:]) // implicit run
	}
	os.Exit(code)
}
