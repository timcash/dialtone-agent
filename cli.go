package main

import (
	"crypto/sha256"
	"encoding/hex"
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
	pluginName    = "agent"
	pluginVersion = "0.2.0"
	pluginRuntime = "go"

	missingShellErr = "dialtone agent requires the shell plugin. Install it with: dialtone plugin install shell"
	usage           = `usage: dialtone agent <agy|codex|claude|grok> --prompt <text> [--keys svc1,svc2] [--model <id>] [--workdir <dir>] [--dry-run]
       dialtone agent logs
       dialtone agent logs last
       dialtone agent logs <run-id>
       dialtone agent test [--json] [--offline] [--runs N] [--api <url>]
       dialtone agent doctor [--json] [--api <url>]
       dialtone agent status [--json]
       dialtone agent auth <status|help> [--json]
       dialtone agent version
       dialtone agent help

Repo dev and packaging commands (run inside repo via ./agent.sh):
  install                  Download Go module dependencies
  lint                     Run gofmt check and go vet
  format                   Format Go sources in place
  build [--all] [--out <dir>]
                           Compile CGO_ENABLED=0 binaries + .sha256 checksums into dist/
  deploy --local           Build host binary and run dialtone plugin install agent --file
  share                    Run dialtone plugin share agent
  test [--repo] [--list] [--filter <re>]
                           Run Mode A Go tests (records logs/<id>.{json,log})
  clean                    Remove dist/ build artifacts (retains logs/)
`
)

var (
	buildTargets = []string{
		"darwin/arm64",
		"linux/amd64",
		"linux/arm64",
		"windows/amd64",
	}
	verifierFiles = []string{
		"cli_test.go",
		"selftest.go",
		"main_test.go",
		"logs_test.go",
		"selftest_test.go",
	}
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

func defaultDeps() deps {
	return deps{
		lookPath: resolveBinary,
		execCmd:  defaultExec,
		hasShell: shellPluginInstalled,
		logDir:   defaultLogDir,
		now:      time.Now,
		newRunID: randomRunID,
	}
}

func Run(args []string, stdout, stderr io.Writer) int {
	return runWith(args, stdout, stderr, defaultDeps())
}

func run(args []string, stdout, stderr io.Writer) int {
	return Run(args, stdout, stderr)
}

func runWith(args []string, stdout, stderr io.Writer, d deps) int {
	if len(args) == 0 || isHelpArg(args[0]) {
		fmt.Fprint(stdout, usage)
		return 0
	}
	switch args[0] {
	case "version", "--version", "-V":
		fmt.Fprintf(stdout, "dialtone %s %s\n", pluginName, pluginVersion)
		return 0
	case "auth":
		return runAuth(args[1:], stdout, stderr)
	case "logs":
		return runLogs(args[1:], stdout, stderr, d)
	case "test":
		return dispatchTest(args[1:], stdout, stderr, d)
	case "doctor":
		return runDoctor(args[1:], stdout, stderr, d)
	case "status":
		return runStatus(args[1:], stdout, stderr)
	case "install":
		return runRepoInstall(stdout, stderr)
	case "lint":
		return runRepoLint(stdout, stderr)
	case "format":
		return runRepoFormat(stdout, stderr)
	case "build":
		return runRepoBuild(args[1:], stdout, stderr)
	case "deploy":
		return runRepoDeploy(args[1:], stdout, stderr)
	case "share":
		return runRepoShare(stdout, stderr)
	case "clean":
		return runRepoClean(stdout, stderr)
	case "agy", "claude", "codex", "grok":
		return runAgent(args[0], args[1:], stdout, stderr, d)
	default:
		fmt.Fprintf(stderr, "dialtone agent: unknown cli %q\n", args[0])
		return 2
	}
}

func dispatchTest(args []string, stdout, stderr io.Writer, d deps) int {
	if len(args) > 0 && isHelpArg(args[0]) {
		_, _ = fmt.Fprint(stdout, usage)
		return 0
	}
	if os.Getenv("DIALTONE_PLUGIN_NAME") != "" {
		return runSelfTest(args, stdout, stderr, d)
	}
	wantRepo, wantSelf := false, false
	for _, a := range args {
		switch a {
		case "--repo", "--list", "--filter":
			wantRepo = true
		case "--self", "--offline", "--api", "--runs", "--json":
			wantSelf = true
		}
		if strings.HasPrefix(a, "--filter=") {
			wantRepo = true
		}
		if strings.HasPrefix(a, "--api=") || strings.HasPrefix(a, "--runs=") {
			wantSelf = true
		}
	}
	if wantSelf && !wantRepo {
		return runSelfTest(args, stdout, stderr, d)
	}
	if wantRepo {
		return runRepoTests(args, stdout, stderr)
	}
	if _, err := findRepoRoot(); err == nil {
		return runRepoTests(args, stdout, stderr)
	}
	return runSelfTest(args, stdout, stderr, d)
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

func findRepoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			if _, err := os.Stat(filepath.Join(dir, "cli.go")); err == nil {
				return dir, nil
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("not inside a dialtone plugin repository (missing go.mod and cli.go)")
		}
		dir = parent
	}
}

func runRepoInstall(stdout, stderr io.Writer) int {
	root, err := findRepoRoot()
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	cmd := exec.Command("go", "mod", "download")
	cmd.Dir = root
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		_, _ = fmt.Fprintf(stderr, "install failed: %v\n", err)
		return 1
	}
	_, _ = fmt.Fprintln(stdout, "dependencies ready")
	return 0
}

func runRepoFormat(stdout, stderr io.Writer) int {
	root, err := findRepoRoot()
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	cmd := exec.Command("gofmt", "-w", ".")
	cmd.Dir = root
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		_, _ = fmt.Fprintf(stderr, "format failed: %v\n", err)
		return 1
	}
	_, _ = fmt.Fprintln(stdout, "formatted sources")
	return 0
}

func runRepoLint(stdout, stderr io.Writer) int {
	root, err := findRepoRoot()
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	fmtCmd := exec.Command("gofmt", "-l", ".")
	fmtCmd.Dir = root
	out, err := fmtCmd.CombinedOutput()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "gofmt check failed: %v\n%s\n", err, string(out))
		return 1
	}
	if unformatted := strings.TrimSpace(string(out)); unformatted != "" {
		_, _ = fmt.Fprintf(stderr, "unformatted Go files:\n%s\n", unformatted)
		return 1
	}
	vet := exec.Command("go", "vet", "./...")
	vet.Dir = root
	vet.Stdout = stdout
	vet.Stderr = stderr
	if err := vet.Run(); err != nil {
		_, _ = fmt.Fprintf(stderr, "go vet failed: %v\n", err)
		return 1
	}
	_, _ = fmt.Fprintln(stdout, "lint passed")
	return 0
}

func runRepoBuild(args []string, stdout, stderr io.Writer) int {
	root, err := findRepoRoot()
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	buildAll := false
	outDir := filepath.Join(root, "dist")
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--all":
			buildAll = true
		case "--out":
			if i+1 >= len(args) {
				_, _ = fmt.Fprintln(stderr, "--out requires a directory")
				return 2
			}
			i++
			outDir = args[i]
		default:
			if strings.HasPrefix(args[i], "--out=") {
				outDir = strings.TrimPrefix(args[i], "--out=")
				continue
			}
			_, _ = fmt.Fprintf(stderr, "unknown build flag %q\n", args[i])
			return 2
		}
	}

	targets := []string{runtime.GOOS + "/" + runtime.GOARCH}
	if buildAll {
		targets = buildTargets
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		_, _ = fmt.Fprintf(stderr, "mkdir %s: %v\n", outDir, err)
		return 1
	}

	for _, t := range targets {
		parts := strings.Split(t, "/")
		if len(parts) != 2 {
			_, _ = fmt.Fprintf(stderr, "invalid target %q\n", t)
			return 1
		}
		goos, goarch := parts[0], parts[1]
		ext := ""
		if goos == "windows" {
			ext = ".exe"
		}
		binName := fmt.Sprintf("dialtone-%s-%s-%s%s", pluginName, goos, goarch, ext)
		binPath := filepath.Join(outDir, binName)
		cmd := exec.Command("go", "build", "-trimpath", "-ldflags=-s -w", "-o", binPath, ".")
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS="+goos, "GOARCH="+goarch)
		cmd.Stdout = stdout
		cmd.Stderr = stderr
		if err := cmd.Run(); err != nil {
			_, _ = fmt.Fprintf(stderr, "build %s failed: %v\n", t, err)
			return 1
		}
		sum, err := sha256File(binPath)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "checksum %s: %v\n", binName, err)
			return 1
		}
		if err := os.WriteFile(binPath+".sha256", []byte(fmt.Sprintf("%s  %s\n", sum, binName)), 0o644); err != nil {
			_, _ = fmt.Fprintf(stderr, "write sha256: %v\n", err)
			return 1
		}
		_, _ = fmt.Fprintf(stdout, "built %s (sha256:%s)\n", binName, sum)
	}
	return 0
}

func runRepoDeploy(args []string, stdout, stderr io.Writer) int {
	if len(args) != 1 || args[0] != "--local" {
		_, _ = fmt.Fprintln(stderr, "usage: deploy --local")
		return 2
	}
	if code := runRepoBuild(nil, stdout, stderr); code != 0 {
		return code
	}
	root, err := findRepoRoot()
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}
	binPath := filepath.Join(root, "dist", fmt.Sprintf("dialtone-%s-%s-%s%s", pluginName, runtime.GOOS, runtime.GOARCH, ext))
	cmd := exec.Command(dialtoneBinPath(), "plugin", "install", pluginName, "--file", binPath)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		_, _ = fmt.Fprintf(stderr, "dialtone plugin install %s failed: %v\n", pluginName, err)
		return 1
	}
	return 0
}

func runRepoShare(stdout, stderr io.Writer) int {
	cmd := exec.Command(dialtoneBinPath(), "plugin", "share", pluginName)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		_, _ = fmt.Fprintf(stderr, "dialtone plugin share %s failed: %v\n", pluginName, err)
		return 1
	}
	return 0
}

func runRepoClean(stdout, stderr io.Writer) int {
	root, err := findRepoRoot()
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	if err := os.RemoveAll(filepath.Join(root, "dist")); err != nil {
		_, _ = fmt.Fprintf(stderr, "clean dist: %v\n", err)
		return 1
	}
	_, _ = fmt.Fprintln(stdout, "removed dist/ (logs/ retained)")
	return 0
}

func dialtoneBinPath() string {
	home, _ := os.UserHomeDir()
	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}
	if home != "" {
		cand := filepath.Join(home, ".dialtone", "bin", "dialtone"+ext)
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
	}
	return "dialtone"
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
