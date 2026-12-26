package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestSystemPromptAndEffortFlagsAcrossCLIs(t *testing.T) {
	sysFile := filepath.Join(t.TempDir(), "sys.txt")
	if err := os.WriteFile(sysFile, []byte("Always verify tests."), 0o644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		args []string
		want []string
	}{
		{
			name: "claude native system-prompt and effort",
			args: []string{"claude", "--prompt", "fix bug", "--system-prompt", "Be concise.", "--effort", "max", "--keys", "none", "--dry-run"},
			want: []string{"/bin/claude", "--dangerously-skip-permissions", "--permission-mode", "bypassPermissions", "--system-prompt", "Be concise.", "--effort", "max", "--print", "fix bug"},
		},
		{
			name: "grok native rules and reasoning-effort",
			args: []string{"grok", "--prompt", "fix bug", "--system-prompt-file", sysFile, "--effort", "high", "--keys", "none", "--dry-run"},
			want: []string{"/bin/grok", "--always-approve", "--permission-mode", "bypassPermissions", "--sandbox", "off", "--rules", "Always verify tests.", "--reasoning-effort", "high", "--single", "fix bug"},
		},
		{
			name: "codex reasoning effort and system prompt",
			args: []string{"codex", "--prompt", "fix bug", "--system-prompt", "No regressions.", "--effort", "medium", "--keys", "none", "--dry-run"},
			want: []string{"/bin/codex.cmd", "exec", "--dangerously-bypass-approvals-and-sandbox", "--skip-git-repo-check", "-c", "model_reasoning_effort=medium", "System instructions:\nNo regressions.\n\nTask:\nfix bug"},
		},
		{
			name: "agy custom effort and stream mode",
			args: []string{"agy", "--prompt", "fix bug", "--effort", "low", "--stream", "--keys", "none", "--dry-run"},
			want: []string{"/bin/agy", "--dangerously-skip-permissions", "--model", "gemini-4-neon-high", "--effort", "low", "--print", "--input-format", "stream-json", "--output-format", "stream-json"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := fakeDeps(t, defaultFakeBins(), nil)
			var out, errBuf bytes.Buffer
			if code := runWith(tc.args, &out, &errBuf, d); code != 0 {
				t.Fatalf("exit=%d stderr=%s", code, errBuf.String())
			}
			var got []string
			if err := json.Unmarshal(out.Bytes(), &got); err != nil {
				t.Fatalf("decode argv: %v (%s)", err, out.String())
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("argv mismatch:\ngot:  %#v\nwant: %#v", got, tc.want)
			}
		})
	}
}

func TestLiveTaskStatusQueryAndStreamInjection(t *testing.T) {
	baseDir := t.TempDir()
	logDir := filepath.Join(baseDir, "logs")
	fixedTime := time.Date(2026, 12, 9, 1, 0, 0, 0, time.UTC)

	startedCh := make(chan struct{})
	var receivedLines []string

	d := fakeDeps(t, defaultFakeBins(), func(cmd *exec.Cmd) int {
		close(startedCh)
		_, _ = io.WriteString(cmd.Stdout, "agent starting work\n")
		sc := bufio.NewScanner(cmd.Stdin)
		for sc.Scan() {
			line := sc.Text()
			receivedLines = append(receivedLines, line)
			if strings.Contains(line, "give me an update") {
				_, _ = io.WriteString(cmd.Stdout, "status update: 80% done\n")
				return 0
			}
		}
		return 0
	})
	d.logDir = func() (string, error) { return logDir, nil }
	d.now = func() time.Time { return fixedTime }
	d.newRunID = func() (string, error) { return "a1b2c3d4", nil }

	var runOut, runErr bytes.Buffer
	doneCh := make(chan int, 1)
	go func() {
		code := runWith([]string{
			"claude",
			"--prompt", "refactor module",
			"--system-prompt", "Keep it minimal.",
			"--model", "claude-opus-4-6",
			"--effort", "high",
			"--keys", "none",
			"--stream",
		}, &runOut, &runErr, d)
		doneCh <- code
	}()

	<-startedCh
	// Wait briefly for initial stdout and running state to be on disk.
	time.Sleep(50 * time.Millisecond)

	// 1. Query running agents via `dialtone agent ps --json`.
	var psOut, psErr bytes.Buffer
	if code := runWith([]string{"ps", "--json"}, &psOut, &psErr, d); code != 0 {
		t.Fatalf("ps --json failed code=%d stderr=%s", code, psErr.String())
	}
	var psRep struct {
		Count int          `json:"count"`
		Tasks []TaskRecord `json:"tasks"`
	}
	if err := json.Unmarshal(psOut.Bytes(), &psRep); err != nil {
		t.Fatalf("decode ps json: %v\n%s", err, psOut.String())
	}
	if psRep.Count != 1 || len(psRep.Tasks) != 1 {
		t.Fatalf("expected 1 running task, got %+v", psRep)
	}
	tk := psRep.Tasks[0]
	if tk.RunID != "a1b2c3d4" || tk.Status != "running" || tk.Provider != "anthropic" || tk.CLI != "claude" ||
		tk.Model != "claude-opus-4-6" || tk.Effort != "high" || tk.Prompt != "refactor module" ||
		tk.SystemPrompt != "Keep it minimal." || !tk.StreamMode {
		t.Fatalf("unexpected live task metadata: %+v", tk)
	}

	// 2. Query single task via `dialtone agent status a1b2c3d4 --json`.
	var stOut, stErr bytes.Buffer
	if code := runWith([]string{"status", "a1b2c3d4", "--json"}, &stOut, &stErr, d); code != 0 {
		t.Fatalf("status <run-id> failed code=%d stderr=%s", code, stErr.String())
	}
	var inspected TaskRecord
	if err := json.Unmarshal(stOut.Bytes(), &inspected); err != nil {
		t.Fatalf("decode inspect json: %v", err)
	}
	if inspected.Status != "running" || inspected.SystemPrompt != "Keep it minimal." || inspected.SessionLog == "" {
		t.Fatalf("unexpected inspected task: %+v", inspected)
	}

	// 3. Inject a live message asking for an update while the agent is still running!
	var injOut, injErr bytes.Buffer
	if code := runWith([]string{"inject", "a1b2c3d4", "give me an update", "--json"}, &injOut, &injErr, d); code != 0 {
		t.Fatalf("inject failed code=%d stderr=%s", code, injErr.String())
	}

	// Wait for the running agent to receive the injected message over stdin and exit 0.
	select {
	case code := <-doneCh:
		if code != 0 {
			t.Fatalf("agent run exited %d stderr=%s", code, runErr.String())
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for stream agent to receive injected message")
	}

	if len(receivedLines) < 2 {
		t.Fatalf("expected initial prompt + injected message on stdin, got %v", receivedLines)
	}
	if !strings.Contains(receivedLines[1], `"type":"user"`) || !strings.Contains(receivedLines[1], "give me an update") {
		t.Fatalf("unexpected injected stdin payload: %q", receivedLines[1])
	}

	// 4. Verify completed task record shows delivered=true via stdin and session log has all metadata + update.
	var finalOut, finalErr bytes.Buffer
	if code := runWith([]string{"inspect", "a1b2c3d4", "--json"}, &finalOut, &finalErr, d); code != 0 {
		t.Fatalf("final inspect failed code=%d stderr=%s", code, finalErr.String())
	}
	var doneTask TaskRecord
	if err := json.Unmarshal(finalOut.Bytes(), &doneTask); err != nil {
		t.Fatal(err)
	}
	if doneTask.Status != "completed" || doneTask.ExitCode == nil || *doneTask.ExitCode != 0 {
		t.Fatalf("unexpected final task state: %+v", doneTask)
	}
	if len(doneTask.InjectedMessages) != 1 || !doneTask.InjectedMessages[0].Delivered || doneTask.InjectedMessages[0].Delivery != "stdin" {
		t.Fatalf("expected delivered stdin injection, got %+v", doneTask.InjectedMessages)
	}

	logRaw, err := os.ReadFile(doneTask.SessionLog)
	if err != nil {
		t.Fatalf("read session log: %v", err)
	}
	logText := string(logRaw)
	for _, want := range []string{
		"provider: anthropic\n",
		"model: claude-opus-4-6\n",
		"effort: high\n",
		"--- system_prompt ---\nKeep it minimal.\n",
		"--- prompt ---\nrefactor module\n",
		"[inject id=1 status=running] give me an update",
		"status update: 80% done",
	} {
		if !strings.Contains(logText, want) {
			t.Fatalf("session log missing %q:\n%s", want, logText)
		}
	}
}

func TestOneShotMidRunInjectTriggersContinuationTurn(t *testing.T) {
	baseDir := t.TempDir()
	logDir := filepath.Join(baseDir, "logs")
	fixedTime := time.Date(2026, 12, 9, 1, 5, 0, 0, time.UTC)

	turn := 0
	var seenArgvs [][]string
	var d deps
	d = fakeDeps(t, defaultFakeBins(), func(cmd *exec.Cmd) int {
		turn++
		seenArgvs = append(seenArgvs, append([]string(nil), cmd.Args...))
		if turn == 1 {
			_, _ = io.WriteString(cmd.Stdout, "turn 1 working\n")
			// Simulate operator injecting a message mid-turn.
			var iOut, iErr bytes.Buffer
			if code := runWith([]string{"inject", "deadbeef", "--message", "share progress"}, &iOut, &iErr, d); code != 0 {
				t.Errorf("mid-turn inject failed: %d %s", code, iErr.String())
			}
			return 0
		}
		_, _ = io.WriteString(cmd.Stdout, "turn 2 progress report\n")
		return 0
	})
	d.logDir = func() (string, error) { return logDir, nil }
	d.now = func() time.Time { return fixedTime }
	d.newRunID = func() (string, error) { return "deadbeef", nil }

	var out, errBuf bytes.Buffer
	if code := runWith([]string{"grok", "--prompt", "build feature", "--effort", "high", "--keys", "none"}, &out, &errBuf, d); code != 0 {
		t.Fatalf("run failed code=%d stderr=%s", code, errBuf.String())
	}
	if turn != 2 {
		t.Fatalf("expected 2 turns (initial + continuation), got %d", turn)
	}
	if !strings.Contains(strings.Join(seenArgvs[1], " "), "--continue") || !strings.Contains(strings.Join(seenArgvs[1], " "), "share progress") {
		t.Fatalf("unexpected continuation argv: %v", seenArgvs[1])
	}

	var inspOut, inspErr bytes.Buffer
	if code := runWith([]string{"inspect", "deadbeef", "--json"}, &inspOut, &inspErr, d); code != 0 {
		t.Fatalf("inspect failed: %s", inspErr.String())
	}
	var rec TaskRecord
	if err := json.Unmarshal(inspOut.Bytes(), &rec); err != nil {
		t.Fatal(err)
	}
	if len(rec.InjectedMessages) != 1 || !rec.InjectedMessages[0].Delivered || rec.InjectedMessages[0].Delivery != "continue" {
		t.Fatalf("expected continue delivery, got %+v", rec.InjectedMessages)
	}
	rawLog, err := os.ReadFile(rec.SessionLog)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawLog), "turn 2 progress report") {
		t.Fatalf("session log missing continuation output:\n%s", string(rawLog))
	}
}

func TestClaudeLargeAndWindowsBatchPromptUsesStdin(t *testing.T) {
	bigPrompt := strings.Repeat("Cell 001 live telemetry line with | & > % quotes \"ok\"\n", 250) // >13KB

	cases := []struct {
		name      string
		claudeBin string
		prompt    string
	}{
		{
			name:      "large 13KB prompt on linux claude",
			claudeBin: "/bin/claude",
			prompt:    bigPrompt,
		},
		{
			name:      "short prompt on windows claude.cmd",
			claudeBin: `C:\Users\corner\AppData\Roaming\npm\claude.cmd`,
			prompt:    "check cell001 status",
		},
		{
			name:      "large 13KB prompt on windows claude.cmd",
			claudeBin: `C:\Users\corner\AppData\Roaming\npm\claude.cmd`,
			prompt:    bigPrompt,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bins := defaultFakeBins()
			bins["claude"] = tc.claudeBin
			var gotArgs []string
			var gotStdin string
			d := fakeDeps(t, bins, func(cmd *exec.Cmd) int {
				gotArgs = append([]string(nil), cmd.Args...)
				if cmd.Stdin != nil {
					b, _ := io.ReadAll(cmd.Stdin)
					gotStdin = string(b)
				}
				_, _ = io.WriteString(cmd.Stdout, "claude-stdin-ok\n")
				return 0
			})
			d.logDir = func() (string, error) { return filepath.Join(t.TempDir(), "logs"), nil }
			d.newRunID = func() (string, error) { return "feed1234", nil }

			var out, errBuf bytes.Buffer
			code := runWith([]string{
				"claude",
				"--no-loop-prompt",
				"--keys", "none",
				"--channel", "metal",
				"--model", "claude-opus-5-6",
				"--effort", "medium",
				"--prompt", tc.prompt,
			}, &out, &errBuf, d)
			if code != 0 {
				t.Fatalf("exit=%d stderr=%s", code, errBuf.String())
			}
			if gotStdin != tc.prompt {
				t.Fatalf("stdin prompt mismatch: got %d bytes, want %d bytes", len(gotStdin), len(tc.prompt))
			}
			joined := strings.Join(gotArgs, " ")
			if len(joined) >= 512 {
				t.Fatalf("expected compact argv (<512 chars), got %d chars: %q", len(joined), joined[:200])
			}
			if gotArgs[len(gotArgs)-1] != "--print" {
				t.Fatalf("expected argv to end with --print (no prompt token on argv), got %#v", gotArgs)
			}
			if strings.TrimSpace(out.String()) != "claude-stdin-ok" {
				t.Fatalf("unexpected stdout: %q", out.String())
			}
		})
	}
}

func TestSessionAndOutputFormatFlagsAcrossClaudeAndAgy(t *testing.T) {
	dryCases := []struct {
		name string
		args []string
		want []string
	}{
		{
			name: "claude --session and --output-format json",
			args: []string{
				"claude",
				"--prompt", "continue cube fix",
				"--session", "sess-loop-42",
				"--output-format", "json",
				"--model", "claude-opus-5-6",
				"--effort", "high",
				"--no-loop-prompt",
				"--keys", "none",
				"--dry-run",
			},
			want: []string{
				"/bin/claude",
				"--dangerously-skip-permissions",
				"--permission-mode", "bypassPermissions",
				"--model", "claude-opus-5-6",
				"--effort", "high",
				"--resume", "sess-loop-42",
				"--output-format", "json",
				"--print", "continue cube fix",
			},
		},
		{
			name: "claude --session and --output-format stream-json adds --verbose",
			args: []string{
				"claude",
				"--prompt", "continue cube fix",
				"--session", "sess-loop-42",
				"--output-format", "stream-json",
				"--no-loop-prompt",
				"--keys", "none",
				"--dry-run",
			},
			want: []string{
				"/bin/claude",
				"--dangerously-skip-permissions",
				"--permission-mode", "bypassPermissions",
				"--resume", "sess-loop-42",
				"--output-format", "stream-json",
				"--verbose",
				"--print", "continue cube fix",
			},
		},
		{
			name: "agy --session and --output-format json",
			args: []string{
				"agy",
				"--prompt", "continue cube fix",
				"--session", "conv-loop-99",
				"--output-format", "json",
				"--model", "gemini-4-neon-medium",
				"--effort", "medium",
				"--no-loop-prompt",
				"--keys", "none",
				"--dry-run",
			},
			want: []string{
				"/bin/agy",
				"--dangerously-skip-permissions",
				"--model", "gemini-4-neon-medium",
				"--effort", "medium",
				"--conversation", "conv-loop-99",
				"--output-format", "json",
				"--print", "continue cube fix",
			},
		},
	}

	for _, tc := range dryCases {
		t.Run(tc.name, func(t *testing.T) {
			d := fakeDeps(t, defaultFakeBins(), nil)
			var out, errBuf bytes.Buffer
			if code := runWith(tc.args, &out, &errBuf, d); code != 0 {
				t.Fatalf("exit=%d stderr=%s", code, errBuf.String())
			}
			var got []string
			if err := json.Unmarshal(out.Bytes(), &got); err != nil {
				t.Fatalf("decode argv: %v (%s)", err, out.String())
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("argv mismatch:\ngot:  %#v\nwant: %#v", got, tc.want)
			}
		})
	}

	// Verify Windows claude.cmd keeps stdin prompt delivery intact alongside --resume + --output-format json
	// and persists SessionID on TaskRecord.
	bins := defaultFakeBins()
	bins["claude"] = `C:\Users\corner\AppData\Roaming\npm\claude.cmd`
	bigPrompt := strings.Repeat("Loopclimber test t54 telemetry snapshot\n", 300) // ~12KB
	var gotArgs []string
	var gotStdin string
	logDir := filepath.Join(t.TempDir(), "logs")
	d := fakeDeps(t, bins, func(cmd *exec.Cmd) int {
		gotArgs = append([]string(nil), cmd.Args...)
		if cmd.Stdin != nil {
			b, _ := io.ReadAll(cmd.Stdin)
			gotStdin = string(b)
		}
		_, _ = io.WriteString(cmd.Stdout, `{"result":"resumed-ok","session_id":"sess-win-54","num_turns":2}`+"\n")
		return 0
	})
	d.logDir = func() (string, error) { return logDir, nil }
	d.newRunID = func() (string, error) { return "5454aaaa", nil }

	var out, errBuf bytes.Buffer
	code := runWith([]string{
		"claude",
		"--no-loop-prompt",
		"--keys", "none",
		"--channel", "metal",
		"--model", "claude-opus-5-6",
		"--effort", "medium",
		"--session", "sess-win-54",
		"--output-format", "json",
		"--prompt", bigPrompt,
	}, &out, &errBuf, d)
	if code != 0 {
		t.Fatalf("windows claude.cmd session run failed exit=%d stderr=%s", code, errBuf.String())
	}
	if gotStdin != bigPrompt {
		t.Fatalf("stdin mismatch: got %d bytes, want %d bytes", len(gotStdin), len(bigPrompt))
	}
	wantWinArgs := []string{
		`C:\Users\corner\AppData\Roaming\npm\claude.cmd`,
		"--dangerously-skip-permissions",
		"--permission-mode", "bypassPermissions",
		"--model", "claude-opus-5-6",
		"--effort", "medium",
		"--resume", "sess-win-54",
		"--output-format", "json",
		"--print",
	}
	if !reflect.DeepEqual(gotArgs, wantWinArgs) {
		t.Fatalf("windows claude.cmd argv mismatch:\ngot:  %#v\nwant: %#v", gotArgs, wantWinArgs)
	}
	tasksDir, err := resolveTasksDir(d)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := readTaskRecord(tasksDir, "5454aaaa")
	if err != nil {
		t.Fatal(err)
	}
	if rec.SessionID != "sess-win-54" {
		t.Fatalf("expected TaskRecord.SessionID=sess-win-54, got %q", rec.SessionID)
	}
}


