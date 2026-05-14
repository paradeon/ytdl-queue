package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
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
	QueueDir   string
	Ytdlp      string
	SleepMin   int
	SleepMax   int
	Output     string
	Dir        string
	Interval   int
	MaxRetries int
	RetryDelay int // seconds; doubles on each retry
}

func defaultAppConfig() appConfig {
	return appConfig{
		QueueDir:   "~/.local/share/ytdlp-queue-ext/queue",
		Ytdlp:      "yt-dlp",
		SleepMin:   3,
		SleepMax:   8,
		Interval:   30,
		MaxRetries: 3,
		RetryDelay: 30,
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
		case "queue_dir":
			cfg.QueueDir = val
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
		case "max_retries":
			if n, err := strconv.Atoi(val); err == nil {
				cfg.MaxRetries = n
			}
		case "retry_delay":
			if n, err := strconv.Atoi(val); err == nil {
				cfg.RetryDelay = n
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

# Directory scanned by 'list' and 'watch'. Must match the browser extension's
# queue directory setting. ~ is expanded.
queue_dir = ~/.local/share/ytdlp-queue-ext/queue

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

# Retry on connection errors. max_retries is the number of additional attempts
# after the first failure. retry_delay is the initial wait in seconds; it
# doubles on each subsequent retry (30s → 60s → 120s).
max_retries = 3
retry_delay = 30
`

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

func resolveQueueDir(ac appConfig, positional []string) (string, bool) {
	if len(positional) > 0 {
		return positional[0], true
	}
	if ac.QueueDir != "" {
		return ac.QueueDir, true
	}
	return "", false
}

// resolveQueueArgs converts each arg to a file path.
// A positive integer is looked up by position in the pending queue (same
// order as 'list'); anything else is used as a literal file path.
func resolveQueueArgs(args []string, queueDir string) ([]string, error) {
	// Only glob the directory if at least one numeric arg is present.
	var matches []string
	for _, a := range args {
		if n, err := strconv.Atoi(a); err == nil && n >= 1 {
			if matches == nil {
				var err error
				matches, err = filepath.Glob(filepath.Join(expandHome(queueDir), "*.queue.json"))
				if err != nil {
					return nil, fmt.Errorf("scan queue dir: %w", err)
				}
			}
			if n > len(matches) {
				return nil, fmt.Errorf("item %d not found (queue has %d pending items)", n, len(matches))
			}
		}
	}

	paths := make([]string, 0, len(args))
	for _, a := range args {
		n, err := strconv.Atoi(a)
		if err != nil || n < 1 {
			paths = append(paths, a)
		} else {
			paths = append(paths, matches[n-1])
		}
	}
	return paths, nil
}

// ─── Core download logic ──────────────────────────────────────────────────────

type stderrResult struct {
	sawConnError     bool
	sawUserInterrupt bool
}

// isConnectionError returns true for transient network errors worth retrying.
func isConnectionError(line string) bool {
	for _, p := range []string{
		"Connection reset by peer",
		"Connection timed out",
		"Connection refused",
		"EOF occurred in violation of protocol",
		"Remote end closed connection",
		"Network is unreachable",
		"ConnectionResetError",
		"BrokenPipeError",
		"SSLEOFError",
		"IncompleteRead",
		"socket.timeout",
		"timed out",
		"HTTP Error 429",
		"HTTP Error 500",
		"HTTP Error 502",
		"HTTP Error 503",
		"HTTP Error 504",
	} {
		if strings.Contains(line, p) {
			return true
		}
	}
	return false
}

// pipeFilteredStderr reads r line by line, drops noisy Python ResourceWarning
// lines, and returns flags indicating what kind of failure was observed.
func pipeFilteredStderr(r io.Reader, w io.Writer) stderrResult {
	var res stderrResult
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.Contains(line, "Exception ignored while finalizing") ||
			strings.Contains(line, "ResourceWarning: unclosed") {
			continue
		}
		if strings.Contains(line, "Interrupted by user") {
			res.sawUserInterrupt = true
		}
		if isConnectionError(line) {
			res.sawConnError = true
		}
		fmt.Fprintln(w, line)
	}
	return res
}

type runConfig struct {
	ytdlp      string
	sleepMin   int
	sleepMax   int
	output     string
	dir        string
	markDone   bool
	maxRetries int
	retryDelay time.Duration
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

	delay := cfg.retryDelay
	for attempt := 0; ; attempt++ {
		cmd := exec.Command(cfg.ytdlp, args...)
		cmd.Stdout = os.Stdout
		stderrPipe, err := cmd.StderrPipe()
		if err != nil {
			return fmt.Errorf("stderr pipe: %w", err)
		}
		if err := cmd.Start(); err != nil {
			return fmt.Errorf("yt-dlp start: %w", err)
		}
		res := pipeFilteredStderr(stderrPipe, os.Stderr)
		runErr := cmd.Wait()

		if runErr == nil {
			break // success
		}
		if res.sawUserInterrupt {
			return fmt.Errorf("interrupted by user")
		}
		if res.sawConnError && attempt < cfg.maxRetries {
			fmt.Fprintf(os.Stderr, "\nConnection error — retrying in %v (attempt %d/%d)...\n\n",
				delay, attempt+1, cfg.maxRetries)
			time.Sleep(delay)
			delay *= 2
			continue
		}
		return fmt.Errorf("yt-dlp: %w", runErr)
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

func cmdList(args []string) int {
	ac := loadConfig()

	fs := flag.NewFlagSet("list", flag.ExitOnError)
	showDone := fs.Bool("done", false, "also show completed (.queue.json.done) items")
	_ = fs.Parse(args)

	queueDir, ok := resolveQueueDir(ac, fs.Args())
	if !ok {
		fmt.Fprintln(os.Stderr, "error: no queue directory (set queue_dir in config or pass as argument)")
		return 1
	}
	dir := expandHome(queueDir)

	pending, err := filepath.Glob(filepath.Join(dir, "*.queue.json"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	var done []string
	if *showDone {
		done, _ = filepath.Glob(filepath.Join(dir, "*.queue.json.done"))
	}

	total := len(pending) + len(done)
	if total == 0 {
		fmt.Printf("Queue: %s\n\nNo items.\n", dir)
		return 0
	}

	fmt.Printf("Queue: %s\n\n", dir)

	printItem := func(i int, path string, isDone bool) {
		data, err := os.ReadFile(path)
		if err != nil {
			fmt.Printf("  %d  %s\n     (unreadable: %v)\n\n", i, filepath.Base(path), err)
			return
		}
		var q QueueFile
		if err := json.Unmarshal(data, &q); err != nil {
			fmt.Printf("  %d  %s\n     (invalid JSON: %v)\n\n", i, filepath.Base(path), err)
			return
		}

		epCount := len(q.SelectedEpisodes)
		epStr := fmt.Sprintf("%d ep", epCount)
		if epCount == 1 {
			ep := q.SelectedEpisodes[0]
			if ep.Number > 0 {
				epStr = fmt.Sprintf("Ep.%d", ep.Number)
			}
		} else if epCount > 1 && epCount <= 4 {
			nums := make([]string, 0, epCount)
			allHaveNum := true
			for _, ep := range q.SelectedEpisodes {
				if ep.Number == 0 {
					allHaveNum = false
					break
				}
				nums = append(nums, fmt.Sprintf("Ep.%d", ep.Number))
			}
			if allHaveNum {
				epStr = strings.Join(nums, ", ")
			}
		} else if epCount > 4 {
			first := q.SelectedEpisodes[0]
			last := q.SelectedEpisodes[epCount-1]
			if first.Number > 0 && last.Number > 0 {
				epStr = fmt.Sprintf("%d ep (Ep.%d–Ep.%d)", epCount, first.Number, last.Number)
			}
		}

		date := q.QueuedAt
		if len(date) >= 10 {
			date = date[:10]
		}

		tag := ""
		if isDone {
			tag = " [done]"
		}

		// Check whether the supporting files are present
		infoOK := "✓"
		if _, err := os.Stat(expandHome(q.Files.InfoJSON)); err != nil {
			infoOK = "✗"
		}
		cookOK := "✓"
		if _, err := os.Stat(expandHome(q.Files.Cookies)); err != nil {
			cookOK = "✗"
		}

		fmt.Printf("  %d  %s%s\n", i, filepath.Base(path), tag)
		fmt.Printf("     %s · %s · %s · %s  [info %s  cookies %s]\n\n",
			q.Title, epStr, q.SelectedFormatID, date, infoOK, cookOK)
	}

	idx := 1
	for _, p := range pending {
		printItem(idx, p, false)
		idx++
	}
	for _, p := range done {
		printItem(idx, p, true)
		idx++
	}

	switch {
	case *showDone && len(done) > 0:
		fmt.Printf("%d pending, %d done\n", len(pending), len(done))
	default:
		fmt.Printf("%d pending\n", len(pending))
	}
	return 0
}

func cmdRun(args []string) int {
	ac := loadConfig()

	fs := flag.NewFlagSet("run", flag.ExitOnError)
	ytdlp      := fs.String("ytdlp",       ac.Ytdlp,       "path to yt-dlp binary")
	sleepMin   := fs.Int("sleep-min",      ac.SleepMin,    "min sleep between episodes (seconds)")
	sleepMax   := fs.Int("sleep-max",      ac.SleepMax,    "max sleep between episodes (seconds)")
	output     := fs.String("output",      ac.Output,      "yt-dlp output template (-o)")
	dir        := fs.String("dir",         ac.Dir,         "download directory (yt-dlp -P)")
	queueDir   := fs.String("queue-dir",   ac.QueueDir,    "queue directory (used when resolving item numbers)")
	markDone   := fs.Bool("mark-done",     true,           "rename .queue.json to .queue.json.done on success")
	maxRetries := fs.Int("max-retries",    ac.MaxRetries,  "retries on connection error (0 = no retry)")
	retryDelay := fs.Int("retry-delay",    ac.RetryDelay,  "initial retry wait in seconds (doubles each retry)")
	_ = fs.Parse(args)

	if len(fs.Args()) == 0 {
		fmt.Fprintln(os.Stderr, "error: no items specified")
		fmt.Fprintln(os.Stderr, "usage: ytdlp-queue run [flags] <num|file>...")
		return 1
	}

	files, err := resolveQueueArgs(fs.Args(), *queueDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}

	cfg := runConfig{
		ytdlp:      *ytdlp,
		sleepMin:   *sleepMin,
		sleepMax:   *sleepMax,
		output:     *output,
		dir:        *dir,
		markDone:   *markDone,
		maxRetries: *maxRetries,
		retryDelay: time.Duration(*retryDelay) * time.Second,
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
	ytdlp      := fs.String("ytdlp",      ac.Ytdlp,      "path to yt-dlp binary")
	sleepMin   := fs.Int("sleep-min",     ac.SleepMin,   "min sleep between episodes (seconds)")
	sleepMax   := fs.Int("sleep-max",     ac.SleepMax,   "max sleep between episodes (seconds)")
	output     := fs.String("output",     ac.Output,     "yt-dlp output template (-o)")
	dir        := fs.String("dir",        ac.Dir,        "download directory (yt-dlp -P)")
	interval   := fs.Int("interval",      ac.Interval,   "directory polling interval (seconds)")
	maxRetries := fs.Int("max-retries",   ac.MaxRetries, "retries on connection error (0 = no retry)")
	retryDelay := fs.Int("retry-delay",   ac.RetryDelay, "initial retry wait in seconds (doubles each retry)")
	_ = fs.Parse(args)

	queueDir, ok := resolveQueueDir(ac, fs.Args())
	if !ok {
		fmt.Fprintln(os.Stderr, "error: no queue directory (set queue_dir in config or pass as argument)")
		return 1
	}

	cfg := runConfig{
		ytdlp:      *ytdlp,
		sleepMin:   *sleepMin,
		sleepMax:   *sleepMax,
		output:     *output,
		dir:        *dir,
		markDone:   true,
		maxRetries: *maxRetries,
		retryDelay: time.Duration(*retryDelay) * time.Second,
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)

	fmt.Printf("Watching %s for *.queue.json (polling every %ds)\n", queueDir, *interval)
	fmt.Println("Press Ctrl+C to stop.\n")

	scan := func() {
		matches, err := filepath.Glob(filepath.Join(expandHome(queueDir), "*.queue.json"))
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
	fmt.Printf("  queue_dir   = %s\n", ac.QueueDir)
	fmt.Printf("  ytdlp       = %s\n", ac.Ytdlp)
	fmt.Printf("  sleep_min   = %d\n", ac.SleepMin)
	fmt.Printf("  sleep_max   = %d\n", ac.SleepMax)
	fmt.Printf("  dir         = %s\n", orBlank(ac.Dir, "(not set)"))
	fmt.Printf("  output      = %s\n", orBlank(ac.Output, "(not set)"))
	fmt.Printf("  interval    = %d\n", ac.Interval)
	fmt.Printf("  max_retries = %d\n", ac.MaxRetries)
	fmt.Printf("  retry_delay = %d\n", ac.RetryDelay)
	return 0
}

// ─── Entry point ──────────────────────────────────────────────────────────────

func printUsage() {
	fmt.Printf(`ytdlp-queue %s — run downloads from queue files written by the browser extension

Usage:
  ytdlp-queue list   [--done] [<dir>]
  ytdlp-queue run    [flags]  <file.queue.json>...
  ytdlp-queue watch  [flags]  [<dir>]
  ytdlp-queue config
  ytdlp-queue <file.queue.json>...    (shorthand for run)

Defaults are read from %s.
CLI flags always override the config file.

list flags:
  --done              also show completed (.queue.json.done) items

run flags:
  --ytdlp <path>      yt-dlp binary
  --sleep-min <n>     min sleep between episodes (seconds)
  --sleep-max <n>     max sleep between episodes (seconds)
  --output <tmpl>     yt-dlp -o output template
  --dir <path>        download directory (yt-dlp -P), ~ is expanded
  --queue-dir <path>  queue directory used when resolving item numbers
  --mark-done         rename .queue.json to .queue.json.done on success (default: true)
  --max-retries <n>   retries on connection error, 0 to disable (default: 3)
  --retry-delay <n>   initial retry wait in seconds, doubles each time (default: 30)

watch flags:
  --ytdlp <path>      yt-dlp binary
  --sleep-min <n>     min sleep (seconds)
  --sleep-max <n>     max sleep (seconds)
  --output <tmpl>     yt-dlp -o output template
  --dir <path>        download directory (yt-dlp -P)
  --interval <n>      directory poll interval (seconds)
  --max-retries <n>   retries on connection error (default: 3)
  --retry-delay <n>   initial retry wait in seconds (default: 30)

Examples:
  ytdlp-queue list
  ytdlp-queue list --done
  ytdlp-queue run 1
  ytdlp-queue run 1 3
  ytdlp-queue run --dir ~/Videos 1 2
  ytdlp-queue run iyf_bkV6eZZM1KD.queue.json
  ytdlp-queue watch
  ytdlp-queue watch --dir ~/Videos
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
	case "list", "ls":
		code = cmdList(os.Args[2:])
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
