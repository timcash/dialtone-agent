package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestDefaultLogDirFor(t *testing.T) {
	tests := []struct {
		name         string
		goos         string
		localAppData string
		home         string
		want         string
		wantErr      bool
	}{
		{
			name:         "windows uses LOCALAPPDATA",
			goos:         "windows",
			localAppData: filepath.Join("X:", "Users", "u", "AppData", "Local"),
			home:         filepath.Join("X:", "Users", "u"),
			want:         filepath.Join("X:", "Users", "u", "AppData", "Local", "dialtone-agent", "logs"),
		},
		{
			name:         "windows falls back to home when LOCALAPPDATA empty",
			goos:         "windows",
			localAppData: "",
			home:         filepath.Join("X:", "Users", "u"),
			want:         filepath.Join("X:", "Users", "u", ".dialtone-agent", "logs"),
		},
		{
			name:         "linux ignores LOCALAPPDATA and uses home",
			goos:         "linux",
			localAppData: "/ignored/local",
			home:         "/home/u",
			want:         filepath.Join("/home/u", ".dialtone-agent", "logs"),
		},
		{
			name:         "darwin uses home",
			goos:         "darwin",
			localAppData: "",
			home:         "/Users/u",
			want:         filepath.Join("/Users/u", ".dialtone-agent", "logs"),
		},
		{
			name:    "empty home errors",
			goos:    "linux",
			home:    "",
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := defaultLogDirFor(tc.goos, tc.localAppData, tc.home)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRunWritesLogAndStreamsOutput(t *testing.T) {
	runNamePattern := regexp.MustCompile(`^\d{8}T\d{6}Z-[a-z]+-[0-9a-f]{8}\.log$`)

	tests := []struct {
		name        string
		args        []string
		childStdout string
		childStderr string
		exitCode    int
		wantCLI     string
		wantModel   string
		wantKeys    string
		wantWorkdir string
		wantPrompt  string
	}{
		{
			name:        "codex with multiple keys, model, explicit workdir, exit 0",
			args:        []string{"codex", "--prompt", "summarize changes", "--keys", "openai,grok", "--model", "o3", "--workdir", "/tmp/project"},
			childStdout: "line one\nline two\n",
			childStderr: "warn: something\n",
			exitCode:    0,
			wantCLI:     "codex",
			wantModel:   "o3",
			wantKeys:    "openai,grok",
			wantWorkdir: "/tmp/project",
			wantPrompt:  "summarize changes",
		},
		{
			name:        "claude with empty model, no keys, non-zero exit, no trailing newline",
			args:        []string{"claude", "--prompt", "check tests", "--keys", "none"},
			childStdout: "stdout without newline",
			childStderr: "stderr without newline",
			exitCode:    5,
			wantCLI:     "claude",
			wantModel:   "(none)",
			wantKeys:    "(none)",
			wantPrompt:  "check tests",
		},
		{
			name:        "agy default model and no keys",
			args:        []string{"agy", "--prompt", "hello\nworld"},
			childStdout: "ok\n",
			childStderr: "",
			exitCode:    0,
			wantCLI:     "agy",
			wantModel:   "gemini-4-neon-high",
			wantKeys:    "(none)",
			wantPrompt:  "hello\nworld",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			logDir := filepath.Join(t.TempDir(), "nested-logs")
			times := []time.Time{
				time.Date(2026, 5, 10, 14, 30, 0, 0, time.UTC),
				time.Date(2026, 5, 10, 14, 30, 4, 0, time.UTC),
			}
			timeIdx := 0

			d := fakeDeps(t, defaultFakeBins(), func(cmd *exec.Cmd) int {
				if tc.childStdout != "" {
					_, _ = io.WriteString(cmd.Stdout, tc.childStdout)
				}
				if tc.childStderr != "" {
					_, _ = io.WriteString(cmd.Stderr, tc.childStderr)
				}
				return tc.exitCode
			})
			d.logDir = func() (string, error) { return logDir, nil }
			d.now = func() time.Time {
				if timeIdx >= len(times) {
					return times[len(times)-1]
				}
				tm := times[timeIdx]
				timeIdx++
				return tm
			}

			var stdout, stderr bytes.Buffer
			code := runWith(tc.args, &stdout, &stderr, d)
			if code != tc.exitCode {
				t.Fatalf("code = %d, want %d (stderr=%q)", code, tc.exitCode, stderr.String())
			}
			if stdout.String() != tc.childStdout {
				t.Fatalf("caller stdout = %q, want %q", stdout.String(), tc.childStdout)
			}
			if stderr.String() != tc.childStderr {
				t.Fatalf("caller stderr = %q, want %q", stderr.String(), tc.childStderr)
			}

			entries, err := os.ReadDir(logDir)
			if err != nil {
				t.Fatalf("ReadDir: %v", err)
			}
			if len(entries) != 1 {
				t.Fatalf("log file count = %d, want 1", len(entries))
			}
			fname := entries[0].Name()
			if !runNamePattern.MatchString(fname) {
				t.Fatalf("filename %q does not match expected UTC pattern", fname)
			}
			if !strings.HasPrefix(fname, "20260510T143000Z-"+tc.wantCLI+"-") {
				t.Fatalf("filename %q has unexpected timestamp or cli prefix", fname)
			}

			raw, err := os.ReadFile(filepath.Join(logDir, fname))
			if err != nil {
				t.Fatalf("ReadFile: %v", err)
			}
			content := string(raw)

			for _, wantSub := range []string{
				"start_time: 2026-05-10T14:30:00Z\n",
				"cli: " + tc.wantCLI + "\n",
				"model: " + tc.wantModel + "\n",
				"keys: " + tc.wantKeys + "\n",
				"--- prompt ---\n" + tc.wantPrompt + "\n",
				"--- output ---\n",
				tc.childStdout,
				tc.childStderr,
				"--- summary ---\n",
				"end_time: 2026-05-10T14:30:04Z\n",
				"exit_code: ",
			} {
				if !strings.Contains(content, wantSub) {
					t.Errorf("log missing %q\nfull log:\n%s", wantSub, content)
				}
			}
			if tc.wantWorkdir != "" {
				if !strings.Contains(content, "workdir: "+tc.wantWorkdir+"\n") {
					t.Errorf("log missing workdir %q\nfull log:\n%s", tc.wantWorkdir, content)
				}
			} else if !strings.Contains(content, "workdir: ") {
				t.Errorf("log missing workdir field\nfull log:\n%s", content)
			}
			if !strings.Contains(content, fmt.Sprintf("\nexit_code: %d\n", tc.exitCode)) {
				t.Errorf("log missing exit_code %d\nfull log:\n%s", tc.exitCode, content)
			}
		})
	}
}

func TestRunLogNeverLeaksEnvSecrets(t *testing.T) {
	const placeholder = "FAKE-PLACEHOLDER"
	t.Setenv("OPENAI_API_KEY", placeholder)
	t.Setenv("ANTHROPIC_API_KEY", placeholder)
	t.Setenv("XAI_API_KEY", placeholder)
	t.Setenv("DIALTONE_SECRET_TOKEN", placeholder)

	logDir := t.TempDir()
	d := fakeDeps(t, defaultFakeBins(), func(cmd *exec.Cmd) int {
		_, _ = io.WriteString(cmd.Stdout, "ok\n")
		return 0
	})
	d.logDir = func() (string, error) { return logDir, nil }

	var stdout, stderr bytes.Buffer
	code := runWith([]string{"codex", "--prompt", "ping", "--keys", "openai,grok"}, &stdout, &stderr, d)
	if code != 0 {
		t.Fatalf("code = %d, stderr = %q", code, stderr.String())
	}

	entries, err := os.ReadDir(logDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected 1 log file, got %d (err=%v)", len(entries), err)
	}
	raw, err := os.ReadFile(filepath.Join(logDir, entries[0].Name()))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	logText := string(raw)
	if !strings.Contains(logText, "keys: openai,grok\n") {
		t.Fatalf("expected key service names in log:\n%s", logText)
	}
	if strings.Contains(logText, placeholder) {
		t.Fatalf("secret placeholder leaked into log:\n%s", logText)
	}
	if strings.Contains(stdout.String()+stderr.String(), placeholder) {
		t.Fatalf("secret placeholder leaked into output")
	}
}

func TestNoLogWrittenForNonLaunchCommands(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		wantCode int
	}{
		{name: "no args help", args: nil, wantCode: 0},
		{name: "help", args: []string{"help"}, wantCode: 0},
		{name: "short help flag", args: []string{"-h"}, wantCode: 0},
		{name: "long help flag", args: []string{"--help"}, wantCode: 0},
		{name: "cli help", args: []string{"codex", "--help"}, wantCode: 0},
		{name: "logs help", args: []string{"logs", "--help"}, wantCode: 0},
		{name: "version", args: []string{"version"}, wantCode: 0},
		{name: "dry-run agy", args: []string{"agy", "--prompt", "hi", "--dry-run"}, wantCode: 0},
		{name: "dry-run codex", args: []string{"codex", "--prompt", "hi", "--dry-run"}, wantCode: 0},
		{name: "logs empty", args: []string{"logs"}, wantCode: 2},
		{name: "logs last empty", args: []string{"logs", "last"}, wantCode: 2},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			logDir := filepath.Join(t.TempDir(), "should-not-exist")
			d := fakeDeps(t, defaultFakeBins(), nil)
			d.logDir = func() (string, error) { return logDir, nil }

			var stdout, stderr bytes.Buffer
			code := runWith(tc.args, &stdout, &stderr, d)
			if code != tc.wantCode {
				t.Fatalf("code = %d, want %d (stdout=%q stderr=%q)", code, tc.wantCode, stdout.String(), stderr.String())
			}
			if _, err := os.Stat(logDir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected logDir not to be created, stat err = %v", err)
			}
		})
	}
}

func TestLogCreationFailureStillRunsCLI(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name   string
		logDir func() (string, error)
	}{
		{
			name:   "logDir callback returns error",
			logDir: func() (string, error) { return "", errors.New("boom") },
		},
		{
			name:   "logDir blocked by file",
			logDir: func() (string, error) { return filepath.Join(blocker, "logs"), nil },
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ran := false
			d := fakeDeps(t, defaultFakeBins(), func(cmd *exec.Cmd) int {
				ran = true
				_, _ = io.WriteString(cmd.Stdout, "still-ran\n")
				return 3
			})
			d.logDir = tc.logDir

			var stdout, stderr bytes.Buffer
			code := runWith([]string{"agy", "--prompt", "hi"}, &stdout, &stderr, d)
			if !ran {
				t.Fatal("expected CLI to still run when log creation fails")
			}
			if code != 3 {
				t.Fatalf("code = %d, want 3", code)
			}
			if stdout.String() != "still-ran\n" {
				t.Fatalf("stdout = %q, want %q", stdout.String(), "still-ran\n")
			}
			if !strings.Contains(stderr.String(), "log error") {
				t.Fatalf("expected short log error on stderr, got %q", stderr.String())
			}
		})
	}
}

func TestLogsSubcommand(t *testing.T) {
	logDir := t.TempDir()

	// Seed three runs with controlled timestamps and run IDs via real injected launches.
	runs := []struct {
		cli      string
		runID    string
		start    time.Time
		end      time.Time
		prompt   string
		output   string
		exitCode int
	}{
		{
			cli:      "claude",
			runID:    "1111aaaa",
			start:    time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC),
			end:      time.Date(2026, 6, 1, 10, 0, 2, 0, time.UTC),
			prompt:   "first run",
			output:   "first output\nexit_code: 999\n", // fake exit_code inside output should not confuse summary parser
			exitCode: 0,
		},
		{
			cli:      "codex",
			runID:    "2222bbbb",
			start:    time.Date(2026, 6, 1, 11, 0, 0, 0, time.UTC),
			end:      time.Date(2026, 6, 1, 11, 0, 5, 0, time.UTC),
			prompt:   "second run",
			output:   "second output\n",
			exitCode: 7,
		},
		{
			cli:      "grok",
			runID:    "3333cccc",
			start:    time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC),
			end:      time.Date(2026, 6, 1, 12, 0, 1, 0, time.UTC),
			prompt:   "third run",
			output:   "third output\n",
			exitCode: 0,
		},
	}

	for _, r := range runs {
		times := []time.Time{r.start, r.end}
		idx := 0
		d := fakeDeps(t, defaultFakeBins(), func(cmd *exec.Cmd) int {
			_, _ = io.WriteString(cmd.Stdout, r.output)
			return r.exitCode
		})
		d.logDir = func() (string, error) { return logDir, nil }
		d.now = func() time.Time {
			tm := times[idx]
			if idx+1 < len(times) {
				idx++
			}
			return tm
		}
		d.newRunID = func() (string, error) { return r.runID, nil }

		var out, errBuf bytes.Buffer
		if code := runWith([]string{r.cli, "--prompt", r.prompt}, &out, &errBuf, d); code != r.exitCode {
			t.Fatalf("seed %s: code = %d, want %d (stderr=%q)", r.runID, code, r.exitCode, errBuf.String())
		}
	}

	// Add an unrelated file and directory to ensure logs ignores them.
	if err := os.WriteFile(filepath.Join(logDir, "notes.txt"), []byte("ignore"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(logDir, "subdir"), 0o700); err != nil {
		t.Fatal(err)
	}

	logsDeps := func(t *testing.T, dir string) deps {
		d := fakeDeps(t, defaultFakeBins(), nil)
		// Verify logs works even without shell plugin installed.
		d.hasShell = func() bool { return false }
		d.logDir = func() (string, error) { return dir, nil }
		return d
	}

	t.Run("list newest first", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := runWith([]string{"logs", "--no-follow"}, &stdout, &stderr, logsDeps(t, logDir))
		if code != 0 {
			t.Fatalf("code = %d, want 0 (stderr=%q)", code, stderr.String())
		}
		lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
		if len(lines) != 3 {
			t.Fatalf("got %d lines, want 3:\n%s", len(lines), stdout.String())
		}
		wantOrder := []struct {
			ts, id, cli, exit string
		}{
			{"2026-06-01T12:00:00Z", "3333cccc", "grok", "exit=0"},
			{"2026-06-01T11:00:00Z", "2222bbbb", "codex", "exit=7"},
			{"2026-06-01T10:00:00Z", "1111aaaa", "claude", "exit=0"},
		}
		for i, w := range wantOrder {
			line := lines[i]
			for _, part := range []string{w.ts, w.id, w.cli, w.exit, logDir, ".log"} {
				if !strings.Contains(line, part) {
					t.Errorf("line %d (%q) missing %q", i, line, part)
				}
			}
		}
	})

	t.Run("logs last prints newest run", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := runWith([]string{"logs", "last", "--no-follow"}, &stdout, &stderr, logsDeps(t, logDir))
		if code != 0 {
			t.Fatalf("code = %d, want 0 (stderr=%q)", code, stderr.String())
		}
		got := stdout.String()
		for _, want := range []string{"run_id: 3333cccc", "cli: grok", "third run", "third output"} {
			if !strings.Contains(got, want) {
				t.Errorf("logs last missing %q:\n%s", want, got)
			}
		}
	})

	t.Run("logs by run id prints matching file", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := runWith([]string{"logs", "2222bbbb", "--no-follow"}, &stdout, &stderr, logsDeps(t, logDir))
		if code != 0 {
			t.Fatalf("code = %d, want 0 (stderr=%q)", code, stderr.String())
		}
		got := stdout.String()
		for _, want := range []string{"run_id: 2222bbbb", "cli: codex", "second run", "second output", "exit_code: 7"} {
			if !strings.Contains(got, want) {
				t.Errorf("logs <id> missing %q:\n%s", want, got)
			}
		}
	})

	errorCases := []struct {
		name string
		dir  string
		args []string
	}{
		{name: "unknown id", dir: logDir, args: []string{"logs", "deadbeef"}},
		{name: "empty dir list", dir: t.TempDir(), args: []string{"logs"}},
		{name: "empty dir last", dir: t.TempDir(), args: []string{"logs", "last"}},
		{name: "empty dir id", dir: t.TempDir(), args: []string{"logs", "1111aaaa"}},
		{name: "nonexistent dir list", dir: filepath.Join(t.TempDir(), "missing"), args: []string{"logs"}},
		{name: "extra args", dir: logDir, args: []string{"logs", "last", "extra"}},
	}
	for _, tc := range errorCases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := runWith(tc.args, &stdout, &stderr, logsDeps(t, tc.dir))
			if code != 2 {
				t.Fatalf("code = %d, want 2 (stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
			}
			if stderr.Len() == 0 {
				t.Fatal("expected short error message on stderr")
			}
		})
	}
}

func TestHelpIncludesLogsCommands(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := runWith([]string{"help"}, &stdout, &stderr, fakeDeps(t, defaultFakeBins(), nil))
	if code != 0 {
		t.Fatalf("code = %d, want 0", code)
	}
	for _, want := range []string{"dialtone agent logs", "dialtone agent logs last", "dialtone agent logs <run-id>"} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("help missing %q:\n%s", want, stdout.String())
		}
	}
}
