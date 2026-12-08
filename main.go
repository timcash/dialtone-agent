package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	version         = "0.2.0"
	missingShellErr = "dialtone agent requires the shell plugin. Install it with: dialtone plugin install shell"
	usage           = `usage: dialtone agent <agy|codex|claude|grok> --prompt <text> [--keys svc1,svc2] [--model <id>] [--workdir <dir>] [--dry-run]
       dialtone agent logs
       dialtone agent logs last
       dialtone agent logs <run-id>
       dialtone agent test [--json] [--offline]
       dialtone agent doctor [--json]
       dialtone agent help
       dialtone agent version
`
)

var specs = map[string]struct {
	defKey, defModel string
	pre, post        []string
}{
	"agy":    {"", "gemini-4-neon-high", []string{"--dangerously-skip-permissions"}, []string{"--effort", "high", "--print"}},
	"claude": {"anthropic", "", []string{"--dangerously-skip-permissions", "--permission-mode", "bypassPermissions"}, []string{"--print"}},
	"codex":  {"openai", "", []string{"exec", "--dangerously-bypass-approvals-and-sandbox", "--skip-git-repo-check"}, nil},
	"grok":   {"grok", "", []string{"--always-approve", "--permission-mode", "bypassPermissions", "--sandbox", "off"}, []string{"--single"}},
}

type deps struct {
	lookPath func(string) (string, error)
	execCmd  func(*exec.Cmd) int
	hasShell func() bool
	logDir   func() (string, error)
	now      func() time.Time
	newRunID func() (string, error)
}

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, stdout, stderr io.Writer) int {
	return runWith(args, stdout, stderr, deps{
		lookPath: resolveBinary,
		execCmd:  defaultExec,
		hasShell: shellPluginInstalled,
		logDir:   defaultLogDir,
		now:      time.Now,
		newRunID: randomRunID,
	})
}

func runWith(args []string, stdout, stderr io.Writer, d deps) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprint(stdout, usage)
		return 0
	}
	switch args[0] {
	case "version":
		fmt.Fprintln(stdout, "dialtone agent "+version)
		return 0
	case "logs":
		return runLogs(args[1:], stdout, stderr, d)
	case "test":
		return runSelfTest(args[1:], stdout, stderr, d)
	case "doctor":
		return runDoctor(args[1:], stdout, stderr, d)
	case "agy", "claude", "codex", "grok":
		return runAgent(args[0], args[1:], stdout, stderr, d)
	default:
		fmt.Fprintf(stderr, "dialtone agent: unknown cli %q\n", args[0])
		return 2
	}
}

func runAgent(cli string, args []string, stdout, stderr io.Writer, d deps) int {
	spec := specs[cli]
	fs := flag.NewFlagSet(cli, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {}
	prompt, keysFlag := fs.String("prompt", "", ""), fs.String("keys", spec.defKey, "")
	model, workdir := fs.String("model", spec.defModel, ""), fs.String("workdir", "", "")
	dryRun := fs.Bool("dry-run", false, "")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, usage)
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "dialtone-agent: unexpected arguments for %s\n", cli)
		return 2
	}
	if *prompt == "" {
		fmt.Fprintln(stderr, "dialtone-agent: --prompt is required")
		return 2
	}
	if !*dryRun && (d.hasShell == nil || !d.hasShell()) {
		fmt.Fprintln(stderr, missingShellErr)
		return 2
	}
	cliPath, err := d.lookPath(cli)
	if err != nil {
		fmt.Fprintf(stderr, "dialtone-agent: %s not found: %v\n", cli, err)
		return 2
	}
	argv := append([]string{cliPath}, spec.pre...)
	if *model != "" {
		argv = append(argv, "--model", *model)
	}
	argv = append(append(argv, spec.post...), *prompt)
	keys := parseKeys(*keysFlag)
	if len(keys) > 0 {
		authPath, err := d.lookPath("auth")
		if err != nil {
			fmt.Fprintf(stderr, "dialtone-agent: auth not found: %v\n", err)
			return 2
		}
		wrapped := make([]string, 0, len(keys)*4+len(argv))
		for _, svc := range keys {
			wrapped = append(wrapped, authPath, "exec", svc, "--")
		}
		argv = append(wrapped, argv...)
	}
	if *dryRun {
		enc := json.NewEncoder(stdout)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(argv)
		return 0
	}

	loggedWorkdir := *workdir
	if loggedWorkdir == "" {
		if wd, err := os.Getwd(); err == nil && wd != "" {
			loggedWorkdir = wd
		}
	}
	rl, logErr := openRunLog(d, cli, *model, keys, loggedWorkdir, *prompt, d.nowTime().UTC())
	if logErr != nil {
		fmt.Fprintf(stderr, "dialtone-agent: log error: %v\n", logErr)
	}

	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir, cmd.Stdin = *workdir, strings.NewReader("")
	if rl != nil {
		cmd.Stdout = io.MultiWriter(stdout, rl)
		cmd.Stderr = io.MultiWriter(stderr, rl)
	} else {
		cmd.Stdout, cmd.Stderr = stdout, stderr
	}
	code := d.execCmd(cmd)
	if rl != nil {
		_ = rl.finish(d.nowTime().UTC(), code)
	}
	return code
}

func parseKeys(raw string) (out []string) {
	if s := strings.TrimSpace(raw); s == "" || strings.EqualFold(s, "none") {
		return nil
	}
	for _, p := range strings.Split(raw, ",") {
		if svc := strings.TrimSpace(p); svc != "" {
			out = append(out, svc)
		}
	}
	return out
}

func prepareEnv() {
	home := os.Getenv("USERPROFILE")
	if runtime.GOOS != "windows" || home == "" {
		home, _ = os.UserHomeDir()
	}
	_ = os.Setenv("PATH", prependPath(os.Getenv("PATH"), extraBins(runtime.GOOS, home)))
	if runtime.GOOS == "windows" {
		_ = os.Setenv("PATHEXT", ensurePathExt(os.Getenv("PATHEXT")))
	}
}

func extraBins(goos, home string) (dirs []string) {
	if home != "" {
		dirs = append(dirs, filepath.Join(home, ".local", "bin"))
	}
	if goos == "windows" {
		if home != "" {
			dirs = append(dirs, filepath.Join(home, ".grok", "bin"))
		}
		dirs = append(dirs, `C:\nvm4w\nodejs`)
	}
	return dirs
}

func prependPath(cur string, extras []string) string {
	seen, out := map[string]bool{}, []string{}
	for _, d := range append(append([]string{}, extras...), filepath.SplitList(cur)...) {
		k := d
		if runtime.GOOS == "windows" {
			k = strings.ToLower(d)
		}
		if d != "" && !seen[k] {
			seen[k], out = true, append(out, d)
		}
	}
	return strings.Join(out, string(os.PathListSeparator))
}

func ensurePathExt(cur string) string {
	if strings.TrimSpace(cur) == "" {
		return ".COM;.EXE;.BAT;.CMD"
	}
	if strings.Contains(";"+strings.ToUpper(cur)+";", ";.CMD;") {
		return cur
	}
	return cur + ";.CMD"
}

func resolveBinary(name string) (string, error) {
	prepareEnv()
	p, err := exec.LookPath(name)
	if abs, aerr := filepath.Abs(p); err == nil && aerr == nil {
		return abs, nil
	}
	return p, err
}

func defaultExec(cmd *exec.Cmd) int {
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return ee.ExitCode()
		}
		fmt.Fprintln(cmd.Stderr, err)
		return 1
	}
	return 0
}

func shellPluginInstalled() bool {
	var homes []string
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		homes = append(homes, home)
	}
	if runtime.GOOS == "windows" {
		if up := os.Getenv("USERPROFILE"); up != "" && (len(homes) == 0 || !strings.EqualFold(homes[0], up)) {
			homes = append(homes, up)
		}
	}
	for _, home := range homes {
		info, err := os.Stat(filepath.Join(home, ".dialtone", "plugins", "shell", "manifest.json"))
		if err == nil && !info.IsDir() {
			return true
		}
	}
	return false
}
