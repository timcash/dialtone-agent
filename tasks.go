package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"
)

const taskSchema = "dialtone.agent.task.v1"

// InjectedMessage tracks one operator/peer message injected into an agent task.
type InjectedMessage struct {
	ID          string `json:"id"`
	At          string `json:"at"`
	Message     string `json:"message"`
	Delivered   bool   `json:"delivered"`
	DeliveredAt string `json:"delivered_at,omitempty"`
	Delivery    string `json:"delivery,omitempty"` // "stdin", "continue", "queued"
}

// TaskRecord persists the live, queryable state of an agent run.
type TaskRecord struct {
	Schema           string            `json:"schema"`
	RunID            string            `json:"run_id"`
	Node             string            `json:"node"`
	Status           string            `json:"status"` // "running", "completed", "failed", "exited"
	PID              int               `json:"pid,omitempty"`
	SupervisorPID    int               `json:"supervisor_pid,omitempty"`
	Provider         string            `json:"provider"`
	CLI              string            `json:"cli"`
	Model            string            `json:"model"`
	Effort           string            `json:"effort"`
	Role             string            `json:"role,omitempty"`
	Repos            []string          `json:"repos,omitempty"`
	Channel          string            `json:"channel,omitempty"`
	Keys             []string          `json:"keys,omitempty"`
	Workdir          string            `json:"workdir"`
	Prompt           string            `json:"prompt"`
	SystemPrompt     string            `json:"system_prompt"`
	StreamMode       bool              `json:"stream_mode,omitempty"`
	SessionID        string            `json:"session_id,omitempty"`
	StartedAt        string            `json:"started_at"`
	UpdatedAt        string            `json:"updated_at"`
	EndedAt          string            `json:"ended_at,omitempty"`
	ExitCode         *int              `json:"exit_code,omitempty"`
	SessionLog       string            `json:"session_log"`
	InboxPath        string            `json:"inbox_path"`
	InjectedMessages []InjectedMessage `json:"injected_messages,omitempty"`
	RecentOutput     []string          `json:"recent_output,omitempty"`
}

func providerForCLI(cli string) string {
	switch strings.ToLower(strings.TrimSpace(cli)) {
	case "agy":
		return "google"
	case "claude":
		return "anthropic"
	case "codex":
		return "openai"
	case "grok":
		return "x"
	default:
		return "unknown"
	}
}

func defaultEffortForCLI(cli string) string {
	if strings.EqualFold(cli, "agy") {
		return "high"
	}
	return "default"
}

func resolveTasksDir(d deps) (string, error) {
	logDir, err := d.resolveLogDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(logDir), "tasks"), nil
}

func taskRecordPath(tasksDir, runID string) string {
	return filepath.Join(tasksDir, runID+".json")
}

func taskInboxPath(tasksDir, runID string) string {
	return filepath.Join(tasksDir, runID+".inbox.jsonl")
}

func defaultAPIURL() string {
	for _, k := range []string{"DIALTONE_API", "DIALTONE_API_URL", "DIALTONE_LISTEN"} {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			if strings.HasPrefix(v, "http://") || strings.HasPrefix(v, "https://") {
				return v
			}
			return "http://" + v
		}
	}
	return "http://127.0.0.1:8788"
}

func localNodeName() string {
	if n := strings.TrimSpace(os.Getenv("DIALTONE_NODE")); n != "" {
		return n
	}
	if h, err := os.Hostname(); err == nil && strings.TrimSpace(h) != "" {
		return strings.TrimSpace(h)
	}
	return "local"
}

func writeTaskRecord(tasksDir string, rec *TaskRecord) error {
	if err := os.MkdirAll(tasksDir, logDirPerm); err != nil {
		return err
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	p := taskRecordPath(tasksDir, rec.RunID)
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, data, logFilePerm); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

func readTaskRecord(tasksDir, runID string) (*TaskRecord, error) {
	data, err := os.ReadFile(taskRecordPath(tasksDir, runID))
	if err != nil {
		return nil, err
	}
	var rec TaskRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

func isProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	if runtime.GOOS == "windows" {
		out, err := exec.Command("tasklist", "/FI", fmt.Sprintf("PID eq %d", pid), "/NH").CombinedOutput()
		if err != nil {
			return false
		}
		return strings.Contains(string(out), strconv.Itoa(pid))
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	err = proc.Signal(syscall.Signal(0))
	return err == nil || errors.Is(err, syscall.EPERM)
}

func reconcileTaskRecord(tasksDir string, rec *TaskRecord, now time.Time) *TaskRecord {
	if rec == nil || rec.Status != "running" {
		return rec
	}
	checkPID := rec.SupervisorPID
	if checkPID <= 0 {
		checkPID = rec.PID
	}
	if checkPID > 0 && !isProcessAlive(checkPID) {
		rec.Status = "exited"
		rec.UpdatedAt = now.UTC().Format(time.RFC3339)
		if rec.EndedAt == "" {
			rec.EndedAt = rec.UpdatedAt
		}
		_ = writeTaskRecord(tasksDir, rec)
	}
	return rec
}

func listTaskRecords(d deps, includeAll bool) ([]TaskRecord, error) {
	tasksDir, err := resolveTasksDir(d)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(tasksDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []TaskRecord{}, nil
		}
		return nil, err
	}
	now := d.nowTime().UTC()
	var out []TaskRecord
	for _, de := range entries {
		if de.IsDir() || !strings.HasSuffix(de.Name(), ".json") || strings.HasSuffix(de.Name(), ".tmp") {
			continue
		}
		runID := strings.TrimSuffix(de.Name(), ".json")
		rec, err := readTaskRecord(tasksDir, runID)
		if err != nil {
			continue
		}
		rec = reconcileTaskRecord(tasksDir, rec, now)
		if !includeAll && rec.Status != "running" {
			continue
		}
		out = append(out, *rec)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Status == "running" && out[j].Status != "running" {
			return true
		}
		if out[i].Status != "running" && out[j].Status == "running" {
			return false
		}
		return out[i].StartedAt > out[j].StartedAt
	})
	return out, nil
}

func appendInboxMessage(inboxPath string, msg InjectedMessage) error {
	if err := os.MkdirAll(filepath.Dir(inboxPath), logDirPerm); err != nil {
		return err
	}
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	f, err := os.OpenFile(inboxPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, logFilePerm)
	if err != nil {
		return err
	}
	_, wErr := f.Write(b)
	_ = f.Sync()
	cErr := f.Close()
	if wErr != nil {
		return wErr
	}
	return cErr
}

func readInboxMessages(inboxPath string) ([]InjectedMessage, error) {
	f, err := os.Open(inboxPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	var out []InjectedMessage
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var m InjectedMessage
		if err := json.Unmarshal([]byte(line), &m); err == nil && m.ID != "" {
			out = append(out, m)
		}
	}
	return out, sc.Err()
}

func tailFileLines(path string, n int) []string {
	if path == "" || n <= 0 {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	rawLines := strings.Split(strings.TrimRight(string(data), "\r\n"), "\n")
	if len(rawLines) == 1 && rawLines[0] == "" {
		return nil
	}
	if len(rawLines) > n {
		rawLines = rawLines[len(rawLines)-n:]
	}
	return rawLines
}

func formatStreamJSONUserMessage(text string) []byte {
	env := map[string]any{
		"type": "user",
		"message": map[string]any{
			"role":    "user",
			"content": text,
		},
	}
	b, _ := json.Marshal(env)
	return append(b, '\n')
}

// buildContinueArgv constructs a continuation turn argv for delivering injected messages
// to one-shot agent CLIs (--continue / resume --last) while keeping keys/model/effort intact.
func buildContinueArgv(cli, cliPath, model, effort, message string, keys []string, d deps) ([]string, error) {
	spec := specs[cli]
	var argv []string
	switch cli {
	case "claude":
		argv = append([]string{cliPath}, spec.pre...)
		argv = append(argv, "--continue")
		if model != "" {
			argv = append(argv, "--model", model)
		}
		if effort != "" && effort != "default" {
			argv = append(argv, "--effort", effort)
		}
		argv = append(argv, "--print", message)
	case "agy":
		argv = append([]string{cliPath}, spec.pre...)
		argv = append(argv, "--continue")
		if model != "" {
			argv = append(argv, "--model", model)
		}
		eff := effort
		if eff == "" || eff == "default" {
			eff = "high"
		}
		argv = append(argv, "--effort", eff, "--print", message)
	case "codex":
		argv = []string{cliPath, "exec", "resume", "--last", "--dangerously-bypass-approvals-and-sandbox", "--skip-git-repo-check"}
		if model != "" {
			argv = append(argv, "--model", model)
		}
		if effort != "" && effort != "default" {
			argv = append(argv, "-c", "model_reasoning_effort="+effort)
		}
		argv = append(argv, message)
	case "grok":
		argv = append([]string{cliPath}, spec.pre...)
		argv = append(argv, "--continue")
		if model != "" {
			argv = append(argv, "--model", model)
		}
		if effort != "" && effort != "default" {
			argv = append(argv, "--reasoning-effort", effort)
		}
		argv = append(argv, "--single", message)
	default:
		return nil, fmt.Errorf("unsupported cli %q for continuation", cli)
	}

	if len(keys) > 0 {
		authPath, err := d.lookPath("dialtone-auth")
		if err != nil {
			authPath, err = d.lookPath("auth")
		}
		if err != nil {
			return nil, fmt.Errorf("dialtone-auth not found: %w", err)
		}
		wrapped := make([]string, 0, len(keys)*4+len(argv))
		for _, svc := range keys {
			wrapped = append(wrapped, authPath, "exec", svc, "--")
		}
		argv = append(wrapped, argv...)
	}
	return argv, nil
}

func runPS(args []string, stdout, stderr io.Writer, d deps) int {
	fs := flag.NewFlagSet("ps", flag.ContinueOnError)
	fs.SetOutput(stderr)
	showAll := fs.Bool("all", false, "include completed/exited tasks")
	full := fs.Bool("full", false, "show full prompt and system prompt")
	node := fs.String("node", "", "target remote mesh node or 'all'")
	wantJSON := fs.Bool("json", false, "emit JSON output")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, usage)
			return 0
		}
		return 2
	}

	if target := strings.TrimSpace(*node); target != "" {
		if strings.EqualFold(target, "all") {
			return runFleetPS(*showAll, *full, *wantJSON, stdout, stderr, d)
		}
		sub := []string{"agent", "ps"}
		if *showAll {
			sub = append(sub, "--all")
		}
		if *full {
			sub = append(sub, "--full")
		}
		if *wantJSON {
			sub = append(sub, "--json")
		}
		return runRemoteDialtoneAgent(target, sub, stdout, stderr)
	}

	tasks, err := listTaskRecords(d, *showAll)
	if err != nil {
		fmt.Fprintf(stderr, "dialtone agent ps: %v\n", err)
		return 1
	}

	if *wantJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(map[string]any{
			"schema": "dialtone.agent.ps.v1",
			"node":   localNodeName(),
			"count":  len(tasks),
			"tasks":  tasks,
		})
		return 0
	}

	renderTaskTable(stdout, tasks, *full, d.nowTime().UTC())
	return 0
}

func renderTaskTable(w io.Writer, tasks []TaskRecord, full bool, now time.Time) {
	if len(tasks) == 0 {
		fmt.Fprintln(w, "no agent tasks found (use --all to include completed runs)")
		return
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "RUN_ID\tNODE\tSTATUS\tPROVIDER\tCLI\tMODEL\tEFFORT\tELAPSED\tINJECTED\tSESSION_LOG")
	for _, t := range tasks {
		elapsed := "-"
		if st, err := time.Parse(time.RFC3339, t.StartedAt); err == nil {
			end := now
			if t.EndedAt != "" {
				if et, err := time.Parse(time.RFC3339, t.EndedAt); err == nil {
					end = et
				}
			}
			elapsed = end.Sub(st).Round(time.Second).String()
		}
		model := t.Model
		if model == "" {
			model = "(default)"
		}
		effort := t.Effort
		if effort == "" {
			effort = "default"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%d\t%s\n",
			t.RunID, t.Node, t.Status, t.Provider, t.CLI, model, effort, elapsed, len(t.InjectedMessages), t.SessionLog)
	}
	_ = tw.Flush()
	if full {
		for _, t := range tasks {
			fmt.Fprintf(w, "\n--- task %s (%s/%s model=%s effort=%s status=%s) ---\n",
				t.RunID, t.Provider, t.CLI, formatLogField(t.Model), formatLogField(t.Effort), t.Status)
			fmt.Fprintf(w, "system_prompt: %s\n", formatLogField(t.SystemPrompt))
			fmt.Fprintf(w, "prompt:        %s\n", formatLogField(t.Prompt))
		}
	}
}

func runInspect(args []string, stdout, stderr io.Writer, d deps) int {
	fs := flag.NewFlagSet("inspect", flag.ContinueOnError)
	fs.SetOutput(stderr)
	node := fs.String("node", "", "target remote mesh node")
	lines := fs.Int("lines", 20, "number of recent session log lines to include")
	wantJSON := fs.Bool("json", false, "emit JSON output")
	var positional []string
	var flagArgs []string
	for i := 0; i < len(args); i++ {
		if strings.HasPrefix(args[i], "-") {
			flagArgs = append(flagArgs, args[i])
			if (args[i] == "--node" || args[i] == "--lines") && i+1 < len(args) {
				i++
				flagArgs = append(flagArgs, args[i])
			}
		} else {
			positional = append(positional, args[i])
		}
	}
	if err := fs.Parse(flagArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, usage)
			return 0
		}
		return 2
	}
	if len(positional) == 0 {
		fmt.Fprintln(stderr, "dialtone agent inspect: <run-id> is required (or pass 'last')")
		return 2
	}
	runID := strings.TrimSpace(positional[0])

	if target := strings.TrimSpace(*node); target != "" {
		sub := []string{"agent", "inspect", runID, "--lines", strconv.Itoa(*lines)}
		if *wantJSON {
			sub = append(sub, "--json")
		}
		return runRemoteDialtoneAgent(target, sub, stdout, stderr)
	}

	tasksDir, err := resolveTasksDir(d)
	if err != nil {
		fmt.Fprintf(stderr, "dialtone agent inspect: %v\n", err)
		return 1
	}

	var rec *TaskRecord
	if strings.EqualFold(runID, "last") {
		all, err := listTaskRecords(d, true)
		if err != nil || len(all) == 0 {
			fmt.Fprintln(stderr, "dialtone agent inspect: no tasks found")
			return 2
		}
		rec = &all[0]
	} else {
		rec, err = readTaskRecord(tasksDir, runID)
		if err != nil {
			fmt.Fprintf(stderr, "dialtone agent inspect: unknown run id %q\n", runID)
			return 2
		}
		rec = reconcileTaskRecord(tasksDir, rec, d.nowTime().UTC())
	}

	rec.RecentOutput = tailFileLines(rec.SessionLog, *lines)
	if *wantJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rec)
		return 0
	}

	fmt.Fprintf(stdout, "run_id:        %s\n", rec.RunID)
	fmt.Fprintf(stdout, "node:          %s\n", rec.Node)
	fmt.Fprintf(stdout, "status:        %s\n", rec.Status)
	fmt.Fprintf(stdout, "pid:           %d (supervisor=%d)\n", rec.PID, rec.SupervisorPID)
	fmt.Fprintf(stdout, "provider:      %s\n", rec.Provider)
	fmt.Fprintf(stdout, "cli:           %s\n", rec.CLI)
	fmt.Fprintf(stdout, "model:         %s\n", formatLogField(rec.Model))
	fmt.Fprintf(stdout, "effort:        %s\n", formatLogField(rec.Effort))
	fmt.Fprintf(stdout, "workdir:       %s\n", formatLogField(rec.Workdir))
	fmt.Fprintf(stdout, "started_at:    %s\n", rec.StartedAt)
	if rec.EndedAt != "" {
		fmt.Fprintf(stdout, "ended_at:      %s\n", rec.EndedAt)
	}
	if rec.ExitCode != nil {
		fmt.Fprintf(stdout, "exit_code:     %d\n", *rec.ExitCode)
	}
	fmt.Fprintf(stdout, "session_log:   %s\n", rec.SessionLog)
	fmt.Fprintf(stdout, "system_prompt:\n  %s\n", formatLogField(rec.SystemPrompt))
	fmt.Fprintf(stdout, "prompt:\n  %s\n", formatLogField(rec.Prompt))
	if len(rec.InjectedMessages) > 0 {
		fmt.Fprintf(stdout, "injected_messages (%d):\n", len(rec.InjectedMessages))
		for _, m := range rec.InjectedMessages {
			fmt.Fprintf(stdout, "  [%s] id=%s delivered=%v (%s): %s\n", m.At, m.ID, m.Delivered, m.Delivery, m.Message)
		}
	}
	if len(rec.RecentOutput) > 0 {
		fmt.Fprintf(stdout, "recent_output (last %d lines):\n", len(rec.RecentOutput))
		for _, line := range rec.RecentOutput {
			fmt.Fprintf(stdout, "  %s\n", line)
		}
	}
	return 0
}

func runInject(args []string, stdout, stderr io.Writer, d deps) int {
	fs := flag.NewFlagSet("inject", flag.ContinueOnError)
	fs.SetOutput(stderr)
	msgFlag := fs.String("message", "", "message to inject into the agent task")
	node := fs.String("node", "", "target remote mesh node")
	deliverNow := fs.Bool("deliver-now", false, "if task already completed, immediately run a continuation turn and append to its session log")
	wantJSON := fs.Bool("json", false, "emit JSON output")

	var positional []string
	var flagArgs []string
	for i := 0; i < len(args); i++ {
		if strings.HasPrefix(args[i], "-") {
			flagArgs = append(flagArgs, args[i])
			if (args[i] == "--message" || args[i] == "-m" || args[i] == "--node") && i+1 < len(args) {
				i++
				flagArgs = append(flagArgs, args[i])
			}
		} else {
			positional = append(positional, args[i])
		}
	}
	// Support -m alias cleanly.
	for i := range flagArgs {
		if flagArgs[i] == "-m" {
			flagArgs[i] = "--message"
		}
	}
	if err := fs.Parse(flagArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, usage)
			return 0
		}
		return 2
	}
	if len(positional) == 0 {
		fmt.Fprintln(stderr, "dialtone agent inject: <run-id> and message are required")
		return 2
	}
	runID := strings.TrimSpace(positional[0])
	message := strings.TrimSpace(*msgFlag)
	if message == "" && len(positional) > 1 {
		message = strings.TrimSpace(strings.Join(positional[1:], " "))
	}
	if message == "" {
		fmt.Fprintln(stderr, "dialtone agent inject: message is required (--message <text> or positional text)")
		return 2
	}

	if target := strings.TrimSpace(*node); target != "" {
		sub := []string{"agent", "inject", runID, "--message", message}
		if *deliverNow {
			sub = append(sub, "--deliver-now")
		}
		if *wantJSON {
			sub = append(sub, "--json")
		}
		return runRemoteDialtoneAgent(target, sub, stdout, stderr)
	}

	tasksDir, err := resolveTasksDir(d)
	if err != nil {
		fmt.Fprintf(stderr, "dialtone agent inject: %v\n", err)
		return 1
	}
	var rec *TaskRecord
	if strings.EqualFold(runID, "last") {
		all, err := listTaskRecords(d, true)
		if err != nil || len(all) == 0 {
			fmt.Fprintln(stderr, "dialtone agent inject: no tasks found")
			return 2
		}
		rec = &all[0]
	} else {
		rec, err = readTaskRecord(tasksDir, runID)
		if err != nil {
			fmt.Fprintf(stderr, "dialtone agent inject: unknown run id %q\n", runID)
			return 2
		}
	}

	now := d.nowTime().UTC()
	rec = reconcileTaskRecord(tasksDir, rec, now)
	msgID := strconv.Itoa(len(rec.InjectedMessages) + 1)
	entry := InjectedMessage{
		ID:        msgID,
		At:        now.Format(time.RFC3339),
		Message:   message,
		Delivered: false,
		Delivery:  "queued",
	}

	if rec.InboxPath == "" {
		rec.InboxPath = taskInboxPath(tasksDir, rec.RunID)
	}
	if err := appendInboxMessage(rec.InboxPath, entry); err != nil {
		fmt.Fprintf(stderr, "dialtone agent inject: write inbox: %v\n", err)
		return 1
	}

	// Also append an immediate timestamped marker into the session log so `dialtone logs` sees it live.
	if rec.SessionLog != "" {
		appendSessionLogLine(rec.SessionLog, fmt.Sprintf("%s [inject id=%s status=%s] %s\n", entry.At, entry.ID, rec.Status, entry.Message))
	}

	// If the task is already finished and --deliver-now is requested, run a continuation turn now.
	if rec.Status != "running" && *deliverNow {
		cliPath, err := d.lookPath(rec.CLI)
		if err != nil {
			fmt.Fprintf(stderr, "dialtone agent inject: %s not found for continuation: %v\n", rec.CLI, err)
			return 1
		}
		contArgv, err := buildContinueArgv(rec.CLI, cliPath, rec.Model, rec.Effort, message, rec.Keys, d)
		if err != nil {
			fmt.Fprintf(stderr, "dialtone agent inject: %v\n", err)
			return 1
		}
		var outBuf bytes.Buffer
		cmd := exec.Command(contArgv[0], contArgv[1:]...)
		cmd.Dir = rec.Workdir
		cmd.Stdin = strings.NewReader("")
		cmd.Stdout = &outBuf
		cmd.Stderr = &outBuf
		code := d.execCmd(cmd)
		deliveredAt := d.nowTime().UTC().Format(time.RFC3339)
		entry.Delivered = code == 0
		entry.DeliveredAt = deliveredAt
		entry.Delivery = "continue"
		if rec.SessionLog != "" {
			appendSessionLogLine(rec.SessionLog, fmt.Sprintf("%s [inject-response id=%s exit=%d]\n%s\n", deliveredAt, entry.ID, code, strings.TrimRight(outBuf.String(), "\r\n")))
		}
	}

	rec.InjectedMessages = append(rec.InjectedMessages, entry)
	rec.UpdatedAt = d.nowTime().UTC().Format(time.RFC3339)
	if err := writeTaskRecord(tasksDir, rec); err != nil {
		fmt.Fprintf(stderr, "dialtone agent inject: update task state: %v\n", err)
		return 1
	}

	if *wantJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(map[string]any{
			"ok":          true,
			"run_id":      rec.RunID,
			"node":        rec.Node,
			"task_status": rec.Status,
			"injected":    entry,
			"session_log": rec.SessionLog,
		})
		return 0
	}
	fmt.Fprintf(stdout, "injected message id=%s into run %s (task_status=%s delivery=%s)\n",
		entry.ID, rec.RunID, rec.Status, entry.Delivery)
	return 0
}

func appendSessionLogLine(path, line string) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, logFilePerm)
	if err != nil {
		return
	}
	_, _ = io.WriteString(f, line)
	_ = f.Sync()
	_ = f.Close()
}

// runFleetPS fans out `dialtone agent ps --json` across all mesh nodes via local /api/mesh + dialtone exec.
func runFleetPS(showAll, full, wantJSON bool, stdout, stderr io.Writer, d deps) int {
	apiURL := defaultAPIURL()
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(strings.TrimRight(apiURL, "/") + "/api/mesh")
	if err != nil {
		fmt.Fprintf(stderr, "dialtone agent ps --node all: query /api/mesh failed: %v\n", err)
		return 1
	}
	defer resp.Body.Close()
	var mesh struct {
		SelfNode string `json:"self_node"`
		Nodes    []struct {
			Node string `json:"node"`
			OS   string `json:"os"`
		} `json:"nodes"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&mesh); err != nil {
		fmt.Fprintf(stderr, "dialtone agent ps --node all: decode /api/mesh: %v\n", err)
		return 1
	}

	type nodeRes struct {
		tasks []TaskRecord
	}
	results := make([]nodeRes, len(mesh.Nodes))
	var wg sync.WaitGroup
	for idx, n := range mesh.Nodes {
		wg.Add(1)
		go func(i int, nodeName, nodeOS string) {
			defer wg.Done()
			if strings.EqualFold(nodeName, mesh.SelfNode) {
				if local, err := listTaskRecords(d, showAll); err == nil {
					results[i].tasks = local
				}
				return
			}
			sub := []string{"agent", "ps", "--json"}
			if showAll {
				sub = append(sub, "--all")
			}
			var ob, eb bytes.Buffer
			if runRemoteDialtoneAgentWithOS(nodeName, nodeOS, sub, &ob, &eb) != 0 {
				return
			}
			raw := ob.String()
			s, e := strings.IndexByte(raw, '{'), strings.LastIndexByte(raw, '}')
			if s < 0 || e <= s {
				return
			}
			var parsed struct {
				Tasks []TaskRecord `json:"tasks"`
			}
			if err := json.Unmarshal([]byte(raw[s:e+1]), &parsed); err == nil {
				results[i].tasks = parsed.Tasks
			}
		}(idx, n.Node, n.OS)
	}
	wg.Wait()

	var allTasks []TaskRecord
	for _, r := range results {
		allTasks = append(allTasks, r.tasks...)
	}
	sort.Slice(allTasks, func(i, j int) bool {
		if allTasks[i].Status == "running" && allTasks[j].Status != "running" {
			return true
		}
		if allTasks[i].Status != "running" && allTasks[j].Status == "running" {
			return false
		}
		return allTasks[i].StartedAt > allTasks[j].StartedAt
	})

	if wantJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(map[string]any{
			"schema": "dialtone.agent.ps.fleet.v1",
			"count":  len(allTasks),
			"tasks":  allTasks,
		})
		return 0
	}
	renderTaskTable(stdout, allTasks, full, d.nowTime().UTC())
	return 0
}

func runRemoteDialtoneAgent(node string, subArgs []string, stdout, stderr io.Writer) int {
	nodeOS := ""
	apiURL := defaultAPIURL()
	client := &http.Client{Timeout: 2 * time.Second}
	if resp, err := client.Get(strings.TrimRight(apiURL, "/") + "/api/mesh"); err == nil {
		defer resp.Body.Close()
		var mesh struct {
			Nodes []struct {
				Node string `json:"node"`
				OS   string `json:"os"`
			} `json:"nodes"`
		}
		if json.NewDecoder(resp.Body).Decode(&mesh) == nil {
			for _, n := range mesh.Nodes {
				if strings.EqualFold(n.Node, node) {
					nodeOS = n.OS
					break
				}
			}
		}
	}
	return runRemoteDialtoneAgentWithOS(node, nodeOS, subArgs, stdout, stderr)
}

func runRemoteDialtoneAgentWithOS(node, nodeOS string, subArgs []string, stdout, stderr io.Writer) int {
	var cmdStr string
	if strings.Contains(strings.ToLower(nodeOS), "win") {
		quoted := make([]string, len(subArgs))
		for i, a := range subArgs {
			quoted[i] = "'" + strings.ReplaceAll(a, "'", "''") + "'"
		}
		cmdStr = fmt.Sprintf(`& "$env:USERPROFILE\.dialtone\bin\dialtone.exe" %s`, strings.Join(quoted, " "))
	} else {
		quoted := make([]string, len(subArgs))
		for i, a := range subArgs {
			quoted[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
		cmdStr = fmt.Sprintf(`"$HOME/.dialtone/bin/dialtone" %s`, strings.Join(quoted, " "))
	}
	cmd := exec.Command(dialtoneBinPath(), "exec", "--node", node, "--", cmdStr)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		return 1
	}
	return 0
}
