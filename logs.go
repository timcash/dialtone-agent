package main

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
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

func runLogs(args []string, stdout, stderr io.Writer, d deps) int {
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help" || args[0] == "help") {
		fmt.Fprint(stdout, usage)
		return 0
	}
	if len(args) > 1 {
		fmt.Fprintln(stderr, "dialtone-agent: unexpected arguments for logs")
		return 2
	}
	dir, err := d.resolveLogDir()
	if err != nil {
		fmt.Fprintf(stderr, "dialtone-agent: could not resolve log directory: %v\n", err)
		return 2
	}
	entries, err := listLogEntries(dir)
	if err != nil {
		fmt.Fprintf(stderr, "dialtone-agent: could not read log directory: %v\n", err)
		return 2
	}

	if len(args) == 0 {
		if len(entries) == 0 {
			fmt.Fprintln(stderr, "dialtone-agent: no logs found")
			return 2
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

	target := args[0]
	if target == "last" {
		if len(entries) == 0 {
			fmt.Fprintln(stderr, "dialtone-agent: no logs found")
			return 2
		}
		return printLogFile(entries[0].path, stdout, stderr)
	}

	for _, e := range entries {
		if strings.EqualFold(e.runID, target) {
			return printLogFile(e.path, stdout, stderr)
		}
	}
	fmt.Fprintf(stderr, "dialtone-agent: unknown log run id %q\n", target)
	return 2
}

func printLogFile(path string, stdout, stderr io.Writer) int {
	f, err := os.Open(path)
	if err != nil {
		fmt.Fprintf(stderr, "dialtone-agent: could not read log file: %v\n", err)
		return 2
	}
	defer f.Close()
	if _, err := io.Copy(stdout, f); err != nil {
		fmt.Fprintf(stderr, "dialtone-agent: could not write log output: %v\n", err)
		return 2
	}
	return 0
}
