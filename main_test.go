package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func fakeDeps(t *testing.T, bins map[string]string, execFn func(*exec.Cmd) int) deps {
	t.Helper()
	if execFn == nil {
		execFn = func(cmd *exec.Cmd) int {
			t.Fatalf("unexpected exec of %v", cmd.Args)
			return 1
		}
	}
	logDir := t.TempDir()
	return deps{
		lookPath: func(name string) (string, error) {
			if p, ok := bins[name]; ok {
				return p, nil
			}
			return "", exec.ErrNotFound
		},
		execCmd:  execFn,
		hasShell: func() bool { return true },
		logDir:   func() (string, error) { return logDir, nil },
	}
}

func defaultFakeBins() map[string]string {
	return map[string]string{
		"auth":   "/bin/auth",
		"agy":    "/bin/agy",
		"claude": "/bin/claude",
		"codex":  "/bin/codex.cmd",
		"grok":   "/bin/grok",
	}
}

func TestArgv(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want []string
	}{
		{
			name: "agy default keys and model",
			args: []string{"agy", "--prompt", "hi", "--dry-run"},
			want: []string{"/bin/agy", "--dangerously-skip-permissions", "--model", "gemini-4-neon-high", "--effort", "high", "--print", "hi"},
		},
		{
			name: "agy keys override",
			args: []string{"agy", "--prompt", "hi", "--keys", "openai", "--dry-run"},
			want: []string{"/bin/auth", "exec", "openai", "--", "/bin/agy", "--dangerously-skip-permissions", "--model", "gemini-4-neon-high", "--effort", "high", "--print", "hi"},
		},
		{
			name: "agy keys none and model",
			args: []string{"agy", "--prompt", "hi", "--keys", "none", "--model", "custom-m", "--dry-run"},
			want: []string{"/bin/agy", "--dangerously-skip-permissions", "--model", "custom-m", "--effort", "high", "--print", "hi"},
		},
		{
			name: "claude default keys",
			args: []string{"claude", "--prompt", "hi", "--dry-run"},
			want: []string{"/bin/auth", "exec", "anthropic", "--", "/bin/claude", "--dangerously-skip-permissions", "--permission-mode", "bypassPermissions", "--print", "hi"},
		},
		{
			name: "claude keys override and model",
			args: []string{"claude", "--prompt", "hi", "--keys", "custom", "--model", "sonnet", "--dry-run"},
			want: []string{"/bin/auth", "exec", "custom", "--", "/bin/claude", "--dangerously-skip-permissions", "--permission-mode", "bypassPermissions", "--model", "sonnet", "--print", "hi"},
		},
		{
			name: "claude keys none",
			args: []string{"claude", "--prompt", "hi", "--keys", "none", "--dry-run"},
			want: []string{"/bin/claude", "--dangerously-skip-permissions", "--permission-mode", "bypassPermissions", "--print", "hi"},
		},
		{
			name: "claude keys empty",
			args: []string{"claude", "--prompt", "hi", "--keys", "", "--dry-run"},
			want: []string{"/bin/claude", "--dangerously-skip-permissions", "--permission-mode", "bypassPermissions", "--print", "hi"},
		},
		{
			name: "codex default keys",
			args: []string{"codex", "--prompt", "hi", "--dry-run"},
			want: []string{"/bin/auth", "exec", "openai", "--", "/bin/codex.cmd", "exec", "--dangerously-bypass-approvals-and-sandbox", "--skip-git-repo-check", "hi"},
		},
		{
			name: "codex keys override and model",
			args: []string{"codex", "--prompt", "hi", "--keys", "custom", "--model", "o3", "--dry-run"},
			want: []string{"/bin/auth", "exec", "custom", "--", "/bin/codex.cmd", "exec", "--dangerously-bypass-approvals-and-sandbox", "--skip-git-repo-check", "--model", "o3", "hi"},
		},
		{
			name: "codex keys none",
			args: []string{"codex", "--prompt", "hi", "--keys", "none", "--dry-run"},
			want: []string{"/bin/codex.cmd", "exec", "--dangerously-bypass-approvals-and-sandbox", "--skip-git-repo-check", "hi"},
		},
		{
			name: "grok default keys",
			args: []string{"grok", "--prompt", "hi", "--dry-run"},
			want: []string{"/bin/auth", "exec", "grok", "--", "/bin/grok", "--always-approve", "--permission-mode", "bypassPermissions", "--sandbox", "off", "--single", "hi"},
		},
		{
			name: "grok keys override and model",
			args: []string{"grok", "--prompt", "hi", "--keys", "xai", "--model", "grok-3", "--dry-run"},
			want: []string{"/bin/auth", "exec", "xai", "--", "/bin/grok", "--always-approve", "--permission-mode", "bypassPermissions", "--sandbox", "off", "--model", "grok-3", "--single", "hi"},
		},
		{
			name: "grok keys none",
			args: []string{"grok", "--prompt", "hi", "--keys", "none", "--dry-run"},
			want: []string{"/bin/grok", "--always-approve", "--permission-mode", "bypassPermissions", "--sandbox", "off", "--single", "hi"},
		},
		{
			name: "two keys nesting order",
			args: []string{"codex", "--prompt", "hi", "--keys", "openai,grok", "--dry-run"},
			want: []string{"/bin/auth", "exec", "openai", "--", "/bin/auth", "exec", "grok", "--", "/bin/codex.cmd", "exec", "--dangerously-bypass-approvals-and-sandbox", "--skip-git-repo-check", "hi"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := runWith(tc.args, &stdout, &stderr, fakeDeps(t, defaultFakeBins(), nil))
			if code != 0 {
				t.Fatalf("code = %d, stderr = %s", code, stderr.String())
			}
			var got []string
			if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
				t.Fatalf("invalid json %q: %v", stdout.String(), err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("argv = %#v\nwant   %#v", got, tc.want)
			}
		})
	}
}

func TestErrors(t *testing.T) {
	tests := []struct {
		name string
		args []string
		bins map[string]string
	}{
		{name: "unknown cli", args: []string{"bogus", "--prompt", "hi"}, bins: defaultFakeBins()},
		{name: "missing prompt", args: []string{"codex", "--dry-run"}, bins: defaultFakeBins()},
		{name: "missing prompt agy", args: []string{"agy"}, bins: defaultFakeBins()},
		{name: "missing cli binary", args: []string{"codex", "--prompt", "hi", "--dry-run"}, bins: map[string]string{"auth": "/bin/auth"}},
		{name: "missing auth binary", args: []string{"codex", "--prompt", "hi", "--dry-run"}, bins: map[string]string{"codex": "/bin/codex.cmd"}},
		{name: "extra positional arg", args: []string{"agy", "--prompt", "hi", "extra", "--dry-run"}, bins: defaultFakeBins()},
		{name: "unknown flag", args: []string{"agy", "--bogus", "--prompt", "hi"}, bins: defaultFakeBins()},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := runWith(tc.args, &stdout, &stderr, fakeDeps(t, tc.bins, nil))
			if code != 2 {
				t.Fatalf("code = %d, want 2 (stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
			}
			if stderr.Len() == 0 {
				t.Fatal("expected error message on stderr")
			}
		})
	}
}

func TestHelpAndVersion(t *testing.T) {
	for _, args := range [][]string{{}, {"help"}, {"-h"}, {"--help"}, {"agy", "--help"}} {
		var stdout, stderr bytes.Buffer
		if code := runWith(args, &stdout, &stderr, fakeDeps(t, defaultFakeBins(), nil)); code != 0 {
			t.Fatalf("%v: code = %d, want 0", args, code)
		}
		if !strings.Contains(stdout.String(), "usage: dialtone agent") {
			t.Fatalf("%v: missing usage in %q", args, stdout.String())
		}
	}
	var stdout, stderr bytes.Buffer
	if code := runWith([]string{"version"}, &stdout, &stderr, fakeDeps(t, defaultFakeBins(), nil)); code != 0 {
		t.Fatalf("version code = %d, want 0", code)
	}
	if stdout.String() != "dialtone agent "+pluginVersion+"\n" {
		t.Fatalf("version = %q, want %q", stdout.String(), "dialtone agent "+pluginVersion+"\n")
	}
}

func TestDryRunDoesNotLeakEnv(t *testing.T) {
	const placeholder = "FAKE-PLACEHOLDER"
	t.Setenv("OPENAI_API_KEY", placeholder)
	t.Setenv("ANTHROPIC_API_KEY", placeholder)
	t.Setenv("XAI_API_KEY", placeholder)

	for _, args := range [][]string{
		{"agy", "--prompt", "hi", "--dry-run"},
		{"claude", "--prompt", "hi", "--dry-run"},
		{"codex", "--prompt", "hi", "--dry-run"},
		{"grok", "--prompt", "hi", "--dry-run"},
		{"codex", "--prompt", "hi", "--keys", "openai,grok", "--dry-run"},
	} {
		var stdout, stderr bytes.Buffer
		if code := runWith(args, &stdout, &stderr, fakeDeps(t, defaultFakeBins(), nil)); code != 0 {
			t.Fatalf("%v: code = %d, stderr = %s", args, code, stderr.String())
		}
		if strings.Contains(stdout.String()+stderr.String(), placeholder) {
			t.Fatalf("%v: leaked env placeholder in output", args)
		}
	}
}

func TestRunInjectedRunner(t *testing.T) {
	tests := []struct {
		name     string
		workdir  string
		exitCode int
	}{
		{name: "zero exit", workdir: "/tmp/work", exitCode: 0},
		{name: "nonzero exit passthrough", workdir: "", exitCode: 7},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var gotArgs []string
			var gotDir string
			var stdinData []byte
			var stdinIsOS bool

			d := fakeDeps(t, defaultFakeBins(), func(cmd *exec.Cmd) int {
				gotArgs = append([]string{}, cmd.Args...)
				gotDir = cmd.Dir
				stdinIsOS = cmd.Stdin == os.Stdin
				if cmd.Stdin != nil {
					var err error
					stdinData, err = io.ReadAll(cmd.Stdin)
					if err != nil {
						t.Errorf("reading stdin: %v", err)
					}
				}
				_, _ = io.WriteString(cmd.Stdout, "child-out\n")
				_, _ = io.WriteString(cmd.Stderr, "child-err\n")
				return tc.exitCode
			})

			args := []string{"codex", "--prompt", "hello"}
			if tc.workdir != "" {
				args = append(args, "--workdir", tc.workdir)
			}
			var stdout, stderr bytes.Buffer
			code := runWith(args, &stdout, &stderr, d)
			if code != tc.exitCode {
				t.Fatalf("code = %d, want %d", code, tc.exitCode)
			}
			wantArgs := []string{"/bin/auth", "exec", "openai", "--", "/bin/codex.cmd", "exec", "--dangerously-bypass-approvals-and-sandbox", "--skip-git-repo-check", "hello"}
			if !reflect.DeepEqual(gotArgs, wantArgs) {
				t.Fatalf("args = %#v, want %#v", gotArgs, wantArgs)
			}
			if gotDir != tc.workdir {
				t.Fatalf("dir = %q, want %q", gotDir, tc.workdir)
			}
			if stdinIsOS || len(stdinData) != 0 {
				t.Fatalf("expected empty non-inherited stdin, isOS=%v len=%d", stdinIsOS, len(stdinData))
			}
			if stdout.String() != "child-out\n" || stderr.String() != "child-err\n" {
				t.Fatalf("streams = (%q, %q)", stdout.String(), stderr.String())
			}
		})
	}
}

func TestEnvHelpers(t *testing.T) {
	winBins := extraBins("windows", `C:\Users\u`)
	if len(winBins) != 3 || winBins[2] != `C:\nvm4w\nodejs` {
		t.Fatalf("winBins = %#v", winBins)
	}
	unixBins := extraBins("darwin", "/Users/u")
	if !reflect.DeepEqual(unixBins, []string{filepath.Join("/Users/u", ".local", "bin")}) {
		t.Fatalf("unixBins = %#v", unixBins)
	}

	gotPath := prependPath(strings.Join([]string{"/usr/bin", "/a"}, string(os.PathListSeparator)), []string{"/a", "/b"})
	wantPath := strings.Join([]string{"/a", "/b", "/usr/bin"}, string(os.PathListSeparator))
	if gotPath != wantPath {
		t.Fatalf("prependPath = %q, want %q", gotPath, wantPath)
	}

	for _, tc := range []struct{ in, want string }{
		{"", ".COM;.EXE;.BAT;.CMD"},
		{".EXE;.BAT", ".EXE;.BAT;.CMD"},
		{".EXE;.cmd", ".EXE;.cmd"},
	} {
		if got := ensurePathExt(tc.in); got != tc.want {
			t.Errorf("ensurePathExt(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestMissingShellBlocksRealLaunch(t *testing.T) {
	const wantErr = "dialtone agent requires the shell plugin. Install it with: dialtone plugin install shell\n"
	for _, cli := range []string{"agy", "claude", "codex", "grok"} {
		t.Run(cli, func(t *testing.T) {
			d := fakeDeps(t, defaultFakeBins(), nil)
			d.hasShell = func() bool { return false }

			var stdout, stderr bytes.Buffer
			code := runWith([]string{cli, "--prompt", "hi"}, &stdout, &stderr, d)
			if code != 2 {
				t.Fatalf("code = %d, want 2 (stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
			}
			if stdout.Len() != 0 {
				t.Fatalf("expected empty stdout, got %q", stdout.String())
			}
			if stderr.String() != wantErr {
				t.Fatalf("stderr = %q, want %q", stderr.String(), wantErr)
			}
		})
	}
}

func TestMissingShellAllowsHelpVersionDryRun(t *testing.T) {
	newDeps := func(t *testing.T) deps {
		d := fakeDeps(t, defaultFakeBins(), nil)
		d.hasShell = func() bool { return false }
		return d
	}

	for _, args := range [][]string{{}, {"help"}, {"-h"}, {"--help"}, {"agy", "--help"}} {
		var stdout, stderr bytes.Buffer
		if code := runWith(args, &stdout, &stderr, newDeps(t)); code != 0 {
			t.Fatalf("%v: code = %d, want 0 (stderr=%q)", args, code, stderr.String())
		}
		if !strings.Contains(stdout.String(), "usage: dialtone agent") {
			t.Fatalf("%v: missing usage in %q", args, stdout.String())
		}
		if stderr.Len() != 0 {
			t.Fatalf("%v: unexpected stderr %q", args, stderr.String())
		}
	}

	var stdout, stderr bytes.Buffer
	if code := runWith([]string{"version"}, &stdout, &stderr, newDeps(t)); code != 0 {
		t.Fatalf("version: code = %d, want 0 (stderr=%q)", code, stderr.String())
	}
	if stdout.String() != "dialtone agent "+pluginVersion+"\n" || stderr.Len() != 0 {
		t.Fatalf("version: stdout=%q stderr=%q", stdout.String(), stderr.String())
	}

	for _, cli := range []string{"agy", "claude", "codex", "grok"} {
		t.Run("dry-run "+cli, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			code := runWith([]string{cli, "--prompt", "hi", "--dry-run"}, &out, &errBuf, newDeps(t))
			if code != 0 {
				t.Fatalf("code = %d, want 0 (stderr=%q)", code, errBuf.String())
			}
			if errBuf.Len() != 0 {
				t.Fatalf("unexpected stderr %q", errBuf.String())
			}
			var got []string
			if err := json.Unmarshal(out.Bytes(), &got); err != nil {
				t.Fatalf("invalid json %q: %v", out.String(), err)
			}
			if len(got) == 0 {
				t.Fatal("expected non-empty argv")
			}
		})
	}
}

func TestShellPluginInstalled(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("USERPROFILE", tmp)

	if shellPluginInstalled() {
		t.Fatal("expected shellPluginInstalled() = false when manifest is missing")
	}

	manifestPath := filepath.Join(tmp, ".dialtone", "plugins", "shell", "manifest.json")
	if err := os.MkdirAll(manifestPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if shellPluginInstalled() {
		t.Fatal("expected shellPluginInstalled() = false when manifest.json is a directory")
	}
	if err := os.Remove(manifestPath); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifestPath, []byte(`{"name":"shell"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if !shellPluginInstalled() {
		t.Fatal("expected shellPluginInstalled() = true when manifest.json exists")
	}
}
