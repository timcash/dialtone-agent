package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"
)

const (
	logFileTimeFormat = "20060102T150405Z"
	logDirPerm        = 0o700
	logFilePerm       = 0o600
	emptyFieldMarker  = "(none)"
	logSummaryMarker  = "--- summary ---"
)

func (d deps) nowTime() time.Time {
	if d.now != nil {
		return d.now()
	}
	return time.Now()
}

func (d deps) resolveLogDir() (string, error) {
	if d.logDir != nil {
		return d.logDir()
	}
	return defaultLogDir()
}

func (d deps) generateRunID() (string, error) {
	if d.newRunID != nil {
		return d.newRunID()
	}
	return randomRunID()
}

func defaultLogDir() (string, error) {
	home, homeErr := os.UserHomeDir()
	dir, err := defaultLogDirFor(runtime.GOOS, os.Getenv("LOCALAPPDATA"), home)
	if err != nil {
		if homeErr != nil {
			return "", homeErr
		}
		return "", err
	}
	return dir, nil
}

func defaultLogDirFor(goos, localAppData, home string) (string, error) {
	if goos == "windows" {
		if base := strings.TrimSpace(localAppData); base != "" {
			return filepath.Join(base, "dialtone-agent", "logs"), nil
		}
	}
	if base := strings.TrimSpace(home); base != "" {
		return filepath.Join(base, ".dialtone-agent", "logs"), nil
	}
	return "", errors.New("could not determine user home directory")
}

func randomRunID() (string, error) {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func formatLogField(v string) string {
	if strings.TrimSpace(v) == "" {
		return emptyFieldMarker
	}
	return v
}

type runLog struct {
	mu       sync.Mutex
	file     *os.File
	path     string
	runID    string
	wroteAny bool
	lastByte byte
}

func openRunLog(d deps, runID, cli, model, effort string, keys []string, workdir, systemPrompt, prompt string, startTime time.Time) (*runLog, error) {
	dir, err := d.resolveLogDir()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, logDirPerm); err != nil {
		return nil, err
	}
	if strings.TrimSpace(runID) == "" {
		runID, err = d.generateRunID()
		if err != nil {
			return nil, err
		}
	}
	name := fmt.Sprintf("%s-%s-%s.log", startTime.UTC().Format(logFileTimeFormat), cli, runID)
	path := filepath.Join(dir, name)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY|os.O_APPEND, logFilePerm)
	if err != nil {
		return nil, err
	}

	keysStr := emptyFieldMarker
	if len(keys) > 0 {
		keysStr = strings.Join(keys, ",")
	}

	var hdr strings.Builder
	fmt.Fprintf(&hdr, "run_id: %s\n", runID)
	fmt.Fprintf(&hdr, "start_time: %s\n", startTime.UTC().Format(time.RFC3339))
	fmt.Fprintf(&hdr, "provider: %s\n", providerForCLI(cli))
	fmt.Fprintf(&hdr, "cli: %s\n", cli)
	fmt.Fprintf(&hdr, "model: %s\n", formatLogField(model))
	fmt.Fprintf(&hdr, "effort: %s\n", formatLogField(effort))
	fmt.Fprintf(&hdr, "keys: %s\n", keysStr)
	fmt.Fprintf(&hdr, "workdir: %s\n", formatLogField(workdir))
	if strings.TrimSpace(systemPrompt) != "" {
		hdr.WriteString("--- system_prompt ---\n")
		hdr.WriteString(systemPrompt)
		if !strings.HasSuffix(systemPrompt, "\n") {
			hdr.WriteByte('\n')
		}
	}
	hdr.WriteString("--- prompt ---\n")
	hdr.WriteString(prompt)
	if !strings.HasSuffix(prompt, "\n") {
		hdr.WriteByte('\n')
	}
	hdr.WriteString("--- output ---\n")

	if _, err := io.WriteString(f, hdr.String()); err != nil {
		_ = f.Close()
		return nil, err
	}
	_ = f.Sync()
	return &runLog{file: f, path: path, runID: runID}, nil
}

func (l *runLog) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file != nil {
		_, _ = l.file.Write(p)
		_ = l.file.Sync()
		l.wroteAny = true
		l.lastByte = p[len(p)-1]
	}
	return len(p), nil
}

func (l *runLog) finish(endTime time.Time, exitCode int) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return nil
	}
	var footer strings.Builder
	if l.wroteAny && l.lastByte != '\n' {
		footer.WriteByte('\n')
	}
	fmt.Fprintf(&footer, "%s\n", logSummaryMarker)
	fmt.Fprintf(&footer, "end_time: %s\n", endTime.UTC().Format(time.RFC3339))
	fmt.Fprintf(&footer, "exit_code: %d\n", exitCode)
	_, writeErr := io.WriteString(l.file, footer.String())
	closeErr := l.file.Close()
	l.file = nil
	if writeErr != nil {
		return writeErr
	}
	return closeErr
}

type logEntry struct {
	path      string
	name      string
	timestamp time.Time
	modTime   time.Time
	cli       string
	runID     string
}

func parseLogFilename(name string) (time.Time, string, string, bool) {
	if !strings.HasSuffix(name, ".log") {
		return time.Time{}, "", "", false
	}
	stem := strings.TrimSuffix(name, ".log")
	firstDash := strings.IndexByte(stem, '-')
	lastDash := strings.LastIndexByte(stem, '-')
	if firstDash <= 0 || lastDash <= firstDash+1 || lastDash >= len(stem)-1 {
		return time.Time{}, "", "", false
	}
	tsStr := stem[:firstDash]
	cli := stem[firstDash+1 : lastDash]
	runID := stem[lastDash+1:]
	ts, err := time.Parse(logFileTimeFormat, tsStr)
	if err != nil {
		return time.Time{}, "", "", false
	}
	return ts.UTC(), cli, runID, true
}

func readLogExitCode(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return "-"
	}
	defer f.Close()

	inSummary := false
	exitCode := "-"
	r := bufio.NewReader(f)
	for {
		line, err := r.ReadString('\n')
		if len(line) > 0 {
			trimmed := strings.TrimRight(line, "\r\n")
			if trimmed == logSummaryMarker {
				inSummary = true
			} else if inSummary {
				if val, ok := strings.CutPrefix(trimmed, "exit_code: "); ok {
					exitCode = strings.TrimSpace(val)
				}
			}
		}
		if err != nil {
			break
		}
	}
	return exitCode
}

func listLogEntries(dir string) ([]logEntry, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []logEntry
	for _, de := range entries {
		if de.IsDir() {
			continue
		}
		ts, cli, runID, ok := parseLogFilename(de.Name())
		if !ok {
			continue
		}
		var modTime time.Time
		if info, err := de.Info(); err == nil {
			modTime = info.ModTime()
		}
		out = append(out, logEntry{
			path:      filepath.Join(dir, de.Name()),
			name:      de.Name(),
			timestamp: ts,
			modTime:   modTime,
			cli:       cli,
			runID:     runID,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].timestamp.Equal(out[j].timestamp) {
			return out[i].timestamp.After(out[j].timestamp)
		}
		if !out[i].modTime.Equal(out[j].modTime) {
			return out[i].modTime.After(out[j].modTime)
		}
		return out[i].name > out[j].name
	})
	return out, nil
}

type agentLogJSONEntry struct {
	Timestamp string `json:"timestamp"`
	RunID     string `json:"run_id"`
	CLI       string `json:"cli"`
	ExitCode  string `json:"exit_code"`
	Path      string `json:"path"`
}

func parseAgentLogTimeout(raw string) (time.Duration, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, fmt.Errorf("--timeout requires a positive duration")
	}
	if secs, err := strconv.ParseFloat(s, 64); err == nil {
		if secs <= 0 {
			return 0, fmt.Errorf("--timeout must be > 0 (got %q)", raw)
		}
		return time.Duration(secs * float64(time.Second)), nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("invalid --timeout %q", raw)
	}
	return d, nil
}

func runLogs(args []string, stdout, stderr io.Writer, d deps) int {
	var (
		target         string
		followExplicit bool
		noFollow       bool
		asJSON         bool
		listOnly       bool
		timeout        time.Duration
	)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "-h" || arg == "--help" || arg == "help":
			fmt.Fprint(stdout, usage)
			return 0
		case arg == "-f" || arg == "--follow":
			followExplicit = true
			noFollow = false
		case arg == "--no-follow":
			noFollow = true
			followExplicit = false
		case arg == "--json":
			asJSON = true
		case arg == "--list" || arg == "-l":
			listOnly = true
		case arg == "--timeout":
			if i+1 >= len(args) {
				logError(stderr, "dialtone-agent: --timeout requires a value")
				return 2
			}
			i++
			dur, err := parseAgentLogTimeout(args[i])
			if err != nil {
				logError(stderr, "dialtone-agent: %v", err)
				return 2
			}
			timeout = dur
		case strings.HasPrefix(arg, "--timeout="):
			dur, err := parseAgentLogTimeout(strings.TrimPrefix(arg, "--timeout="))
			if err != nil {
				logError(stderr, "dialtone-agent: %v", err)
				return 2
			}
			timeout = dur
		case strings.HasPrefix(arg, "-"):
			logError(stderr, "dialtone-agent: unknown logs flag %q", arg)
			return 2
		default:
			if target != "" {
				logError(stderr, "dialtone-agent: unexpected arguments for logs")
				return 2
			}
			target = arg
		}
	}

	dir, err := d.resolveLogDir()
	if err != nil {
		logError(stderr, "dialtone-agent: could not resolve log directory: %v", err)
		return 2
	}
	entries, err := listLogEntries(dir)
	if err != nil {
		logError(stderr, "dialtone-agent: could not read log directory: %v", err)
		return 2
	}

	effectiveFollow := !noFollow && !listOnly && (!asJSON || followExplicit)

	// Finite list mode: `dialtone agent logs --no-follow` / `--list` / `--json` (without target & without --follow).
	if target == "" && !effectiveFollow {
		if len(entries) == 0 {
			logError(stderr, "dialtone-agent: no logs found")
			return 2
		}
		if asJSON {
			out := make([]agentLogJSONEntry, 0, len(entries))
			for _, e := range entries {
				out = append(out, agentLogJSONEntry{
					Timestamp: e.timestamp.UTC().Format(time.RFC3339),
					RunID:     e.runID,
					CLI:       e.cli,
					ExitCode:  readLogExitCode(e.path),
					Path:      e.path,
				})
			}
			enc := json.NewEncoder(stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(out)
			return 0
		}
		tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
		for _, e := range entries {
			exitCode := readLogExitCode(e.path)
			fmt.Fprintf(tw, "%s\t%s\t%s\texit=%s\t%s\n",
				e.timestamp.UTC().Format(time.RFC3339),
				e.runID,
				e.cli,
				exitCode,
				e.path,
			)
		}
		_ = tw.Flush()
		return 0
	}

	var chosen *logEntry
	if target == "" || target == "last" {
		if len(entries) == 0 {
			logError(stderr, "dialtone-agent: no logs found")
			return 2
		}
		chosen = &entries[0]
	} else {
		for i := range entries {
			if strings.EqualFold(entries[i].runID, target) {
				chosen = &entries[i]
				break
			}
		}
		if chosen == nil {
			logError(stderr, "dialtone-agent: unknown log run id %q", target)
			return 2
		}
	}

	if asJSON && !effectiveFollow {
		raw, err := os.ReadFile(chosen.path)
		if err != nil {
			logError(stderr, "dialtone-agent: could not read log file: %v", err)
			return 2
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(map[string]any{
			"run_id":    chosen.runID,
			"cli":       chosen.cli,
			"timestamp": chosen.timestamp.UTC().Format(time.RFC3339),
			"exit_code": readLogExitCode(chosen.path),
			"path":      chosen.path,
			"content":   string(raw),
		})
		return 0
	}

	if !effectiveFollow {
		return printLogFile(chosen.path, stdout, stderr)
	}

	ctx := context.Background()
	var cancel context.CancelFunc
	if timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	return followLogFile(ctx, chosen.path, asJSON, stdout, stderr)
}

func printLogFile(path string, stdout, stderr io.Writer) int {
	f, err := os.Open(path)
	if err != nil {
		logError(stderr, "dialtone-agent: could not read log file: %v", err)
		return 2
	}
	defer f.Close()
	if _, err := io.Copy(stdout, f); err != nil {
		logError(stderr, "dialtone-agent: could not write log output: %v", err)
		return 2
	}
	return 0
}

func followLogFile(ctx context.Context, path string, asJSON bool, stdout, stderr io.Writer) int {
	f, err := os.Open(path)
	if err != nil {
		logError(stderr, "dialtone-agent: could not read log file: %v", err)
		return 2
	}
	defer f.Close()

	emitChunk := func(data []byte) error {
		if len(data) == 0 {
			return nil
		}
		if !asJSON {
			_, err := stdout.Write(data)
			return err
		}
		for _, line := range strings.Split(strings.TrimRight(string(data), "\r\n"), "\n") {
			b, err := json.Marshal(map[string]string{"line": strings.TrimSuffix(line, "\r")})
			if err == nil {
				if _, werr := stdout.Write(append(b, '\n')); werr != nil {
					return werr
				}
			}
		}
		return nil
	}

	// Emit existing content immediately (first byte < 10ms).
	initial, err := io.ReadAll(f)
	if err != nil {
		logError(stderr, "dialtone-agent: could not read log file: %v", err)
		return 2
	}
	offset := int64(len(initial))
	if err := emitChunk(initial); err != nil {
		logError(stderr, "dialtone-agent: could not write log output: %v", err)
		return 2
	}

	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	buf := make([]byte, 32*1024)
	for {
		select {
		case <-ctx.Done():
			return 0
		case <-ticker.C:
			st, err := os.Stat(path)
			if err != nil {
				continue
			}
			if st.Size() < offset {
				if _, err := f.Seek(0, io.SeekStart); err == nil {
					offset = 0
				}
			}
			if st.Size() == offset {
				continue
			}
			for {
				n, readErr := f.Read(buf)
				if n > 0 {
					offset += int64(n)
					if err := emitChunk(buf[:n]); err != nil {
						return 0
					}
				}
				if readErr == io.EOF || n == 0 {
					break
				}
				if readErr != nil {
					return 0
				}
			}
		}
	}
}
