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
	pluginVersion = "0.3.0"
	pluginRuntime = "go"

	missingShellErr = "dialtone agent requires the shell plugin. Install it with: dialtone plugin install shell"
	usage           = `usage: dialtone agent <agy|codex|claude|grok> --prompt <text> [--role <plan|test|work|full>] [--repos <r1,r2>] [--channel <name>] [--no-loop-prompt] [--system-prompt <text>] [--system-prompt-file <path>] [--effort <level>] [--keys svc1,svc2] [--model <id>] [--workdir <dir>] [--session <id>] [--output-format <json|stream-json>] [--stream] [--detach] [--dry-run]
       dialtone agent ps [--all] [--full] [--node <peer|all>] [--json]
       dialtone agent inspect <run-id|last> [--node <peer>] [--lines 20] [--json]
       dialtone agent status [<run-id|last> | --all] [--node <peer|all>] [--json]
       dialtone agent inject <run-id|last> [--message <text> | <text...>] [--node <peer>] [--deliver-now] [--json]
       dialtone agent logs [--follow|--no-follow] [--timeout <dur>] [--json]
       dialtone agent logs last [--follow|--no-follow] [--timeout <dur>] [--json]
       dialtone agent logs <run-id> [--follow|--no-follow] [--timeout <dur>] [--json]
       dialtone agent test [--json] [--offline] [--runs N] [--api <url>]
       dialtone agent doctor [--json] [--api <url>]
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
	lookPath          func(string) (string, error)
	execCmd           func(*exec.Cmd) int
	hasShell          func() bool
	logDir            func() (string, error)
	now               func() time.Time
	newRunID          func() (string, error)
	injectLoopPrompt  bool
	reportRun         func(*TaskRecord)
	pingRun           func(*TaskRecord)
	heartbeatInterval time.Duration
}

func defaultDeps() deps {
	return deps{
		lookPath:          resolveBinary,
		hasShell:          shellPluginInstalled,
		logDir:            defaultLogDir,
		now:               time.Now,
		newRunID:          randomRunID,
		injectLoopPrompt:  true,
		heartbeatInterval: 60 * time.Second,
		reportRun: func(rec *TaskRecord) {
			reportAgentRunToEarth(rec, "", "")
		},
		pingRun: func(rec *TaskRecord) {
			pingAgentRunToEarth(rec, "", "")
		},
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
	case "ps", "list":
		return runPS(args[1:], stdout, stderr, d)
	case "inspect", "task":
		return runInspect(args[1:], stdout, stderr, d)
	case "inject", "send":
		return runInject(args[1:], stdout, stderr, d)
	case "test":
		return dispatchTest(args[1:], stdout, stderr, d)
	case "doctor":
		return runDoctor(args[1:], stdout, stderr, d)
	case "status":
		return runStatus(args[1:], stdout, stderr, d)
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
	prompt := fs.String("prompt", "", "")
	systemPrompt := fs.String("system-prompt", "", "")
	systemPromptFile := fs.String("system-prompt-file", "", "")
	roleFlag := fs.String("role", "", "")
	reposFlag := fs.String("repos", "", "")
	channelFlag := fs.String("channel", "metal", "")
	noLoopPrompt := fs.Bool("no-loop-prompt", false, "")
	effort := fs.String("effort", "", "")
	keysFlag := fs.String("keys", spec.defKey, "")
	model := fs.String("model", spec.defModel, "")
	workdir := fs.String("workdir", "", "")
	sessionFlag := fs.String("session", "", "")
	outputFormatFlag := fs.String("output-format", "", "")
	streamMode := fs.Bool("stream", false, "")
	detach := fs.Bool("detach", false, "")
	explicitRunID := fs.String("run-id", "", "")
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
	role, err := normalizeAgentRole(*roleFlag)
	if err != nil {
		fmt.Fprintf(stderr, "dialtone-agent: %v\n", err)
		return 2
	}
	repos := parseCSVList(*reposFlag)
	channel := strings.ToLower(strings.TrimSpace(*channelFlag))
	if channel == "" {
		channel = "metal"
	}
	sysPrompt := strings.TrimSpace(*systemPrompt)
	if *systemPromptFile != "" {
		b, err := os.ReadFile(*systemPromptFile)
		if err != nil {
			fmt.Fprintf(stderr, "dialtone-agent: read --system-prompt-file: %v\n", err)
			return 2
		}
		if sysPrompt != "" {
			sysPrompt += "\n\n" + strings.TrimSpace(string(b))
		} else {
			sysPrompt = strings.TrimSpace(string(b))
		}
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

	loggedWorkdir := *workdir
	if loggedWorkdir == "" {
		if wd, err := os.Getwd(); err == nil && wd != "" {
			loggedWorkdir = wd
		}
	}
	if len(repos) == 0 && strings.TrimSpace(*workdir) != "" {
		if inferred := inferRepoFromWorkdir(*workdir); inferred != "" {
			repos = []string{inferred}
		}
	}

	runID := strings.TrimSpace(*explicitRunID)
	if runID == "" && !*dryRun {
		if id, err := d.generateRunID(); err == nil {
			runID = id
		}
	}

	shouldInjectLoop := !*noLoopPrompt && (d.injectLoopPrompt || strings.TrimSpace(*roleFlag) != "" || strings.TrimSpace(*reposFlag) != "")
	if shouldInjectLoop && !strings.Contains(sysPrompt, "=== DIALTONE LOOP & ROLE ACCESS CONTROL ===") {
		loopRunID := runID
		if loopRunID == "" {
			loopRunID = "dry-run"
		}
		loopHeader := buildDialtoneLoopSystemPrompt(
			role,
			channel,
			fmt.Sprintf("%s@%s", cli, localNodeName()),
			loopRunID,
			dialtoneEarthBaseURL(),
			repos,
		)
		if sysPrompt != "" {
			sysPrompt = loopHeader + "\n\n" + sysPrompt
		} else {
			sysPrompt = loopHeader
		}
	}

	effFlag := strings.TrimSpace(*effort)
	effRecorded := effFlag
	if effRecorded == "" {
		effRecorded = defaultEffortForCLI(cli)
	}

	effectivePrompt := *prompt
	var stdinPrompt string
	argv := append([]string{cliPath}, spec.pre...)
	if *model != "" {
		argv = append(argv, "--model", *model)
	}

	sessionID := strings.TrimSpace(*sessionFlag)
	outputFormat := strings.ToLower(strings.TrimSpace(*outputFormatFlag))

	switch cli {
	case "agy":
		eff := effFlag
		if eff == "" {
			eff = "high"
		}
		if sysPrompt != "" {
			effectivePrompt = "System instructions:\n" + sysPrompt + "\n\nTask:\n" + *prompt
		}
		argv = append(argv, "--effort", eff)
		if sessionID != "" {
			argv = append(argv, "--conversation", sessionID)
		}
		if *streamMode {
			argv = append(argv, "--print", "--input-format", "stream-json", "--output-format", "stream-json")
		} else {
			if outputFormat != "" {
				argv = append(argv, "--output-format", outputFormat)
			}
			argv = append(argv, "--print", effectivePrompt)
		}
	case "claude":
		feedViaStdin := !*streamMode && shouldFeedClaudePromptViaStdin(cliPath, effectivePrompt)
		if sysPrompt != "" {
			if feedViaStdin && (isWindowsBatchCLI(cliPath) || runtime.GOOS == "windows") && (len(sysPrompt) > 1024 || strings.ContainsAny(sysPrompt, "\r\n")) {
				effectivePrompt = "System instructions:\n" + sysPrompt + "\n\nTask:\n" + effectivePrompt
			} else {
				argv = append(argv, "--system-prompt", sysPrompt)
			}
		}
		if effFlag != "" {
			argv = append(argv, "--effort", effFlag)
		}
		if sessionID != "" {
			argv = append(argv, "--resume", sessionID)
		}
		if *streamMode {
			argv = append(argv, "--print", "--verbose", "--input-format", "stream-json", "--output-format", "stream-json")
		} else {
			if outputFormat != "" {
				argv = append(argv, "--output-format", outputFormat)
				if outputFormat == "stream-json" {
					argv = append(argv, "--verbose")
				}
			}
			if feedViaStdin {
				argv = append(argv, "--print")
				stdinPrompt = effectivePrompt
			} else {
				argv = append(argv, "--print", effectivePrompt)
			}
		}
	case "codex":
		if effFlag != "" {
			argv = append(argv, "-c", "model_reasoning_effort="+effFlag)
		}
		if sysPrompt != "" {
			effectivePrompt = "System instructions:\n" + sysPrompt + "\n\nTask:\n" + *prompt
		}
		argv = append(argv, effectivePrompt)
	case "grok":
		if sysPrompt != "" {
			argv = append(argv, "--rules", sysPrompt)
		}
		if effFlag != "" {
			argv = append(argv, "--reasoning-effort", effFlag)
		}
		argv = append(argv, "--single", effectivePrompt)
	default:
		argv = append(append(argv, spec.post...), effectivePrompt)
	}

	keys := parseKeys(*keysFlag)
	if len(keys) > 0 {
		authPath, err := d.lookPath("dialtone-auth")
		if err != nil {
			authPath, err = d.lookPath("auth")
		}
		if err != nil {
			fmt.Fprintf(stderr, "dialtone-agent: dialtone-auth not found: %v\n", err)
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

	// Detached background launch: re-exec ourselves without --detach and return task metadata immediately.
	if *detach {
		selfExe, err := os.Executable()
		if err != nil {
			fmt.Fprintf(stderr, "dialtone-agent: detach resolve executable: %v\n", err)
			return 1
		}
		childArgs := []string{cli, "--run-id", runID, "--prompt", *prompt, "--keys", *keysFlag, "--role", role, "--channel", channel}
		if len(repos) > 0 {
			childArgs = append(childArgs, "--repos", strings.Join(repos, ","))
		}
		if *noLoopPrompt {
			childArgs = append(childArgs, "--no-loop-prompt")
		}
		if *model != "" {
			childArgs = append(childArgs, "--model", *model)
		}
		if effFlag != "" {
			childArgs = append(childArgs, "--effort", effFlag)
		}
		if sysPrompt != "" {
			childArgs = append(childArgs, "--system-prompt", sysPrompt)
		}
		if *workdir != "" {
			childArgs = append(childArgs, "--workdir", *workdir)
		}
		if sessionID != "" {
			childArgs = append(childArgs, "--session", sessionID)
		}
		if outputFormat != "" {
			childArgs = append(childArgs, "--output-format", outputFormat)
		}
		if *streamMode {
			childArgs = append(childArgs, "--stream")
		}
		bg := exec.Command(selfExe, childArgs...)
		bg.Dir = loggedWorkdir
		bg.Stdin = nil
		bg.Stdout = nil
		bg.Stderr = nil
		if err := bg.Start(); err != nil {
			fmt.Fprintf(stderr, "dialtone-agent: detach start failed: %v\n", err)
			return 1
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(map[string]any{
			"status":         "running",
			"run_id":         runID,
			"supervisor_pid": bg.Process.Pid,
			"node":           localNodeName(),
			"provider":       providerForCLI(cli),
			"cli":            cli,
			"model":          *model,
			"effort":         effRecorded,
			"role":           role,
			"repos":          repos,
			"channel":        channel,
			"session_id":     sessionID,
			"stream_mode":    *streamMode,
		})
		return 0
	}

	startTime := d.nowTime().UTC()
	rl, logErr := openRunLog(d, runID, cli, *model, effRecorded, keys, loggedWorkdir, sysPrompt, *prompt, startTime)
	if logErr != nil {
		fmt.Fprintf(stderr, "dialtone-agent: log error: %v\n", logErr)
	}
	if rl != nil && rl.runID != "" {
		runID = rl.runID
	}

	tasksDir, tasksErr := resolveTasksDir(d)
	var taskRec *TaskRecord
	if tasksErr == nil && runID != "" {
		logPath := ""
		if rl != nil {
			logPath = rl.path
		}
		taskRec = &TaskRecord{
			Schema:        taskSchema,
			RunID:         runID,
			Node:          localNodeName(),
			Status:        "running",
			SupervisorPID: os.Getpid(),
			Provider:      providerForCLI(cli),
			CLI:           cli,
			Model:         *model,
			Effort:        effRecorded,
			Role:          role,
			Repos:         repos,
			Channel:       channel,
			Keys:          keys,
			Workdir:       loggedWorkdir,
			Prompt:        *prompt,
			SystemPrompt:  sysPrompt,
			StreamMode:    *streamMode,
			SessionID:     sessionID,
			StartedAt:     startTime.Format(time.RFC3339),
			UpdatedAt:     startTime.Format(time.RFC3339),
			SessionLog:    logPath,
			InboxPath:     taskInboxPath(tasksDir, runID),
		}
		_ = writeTaskRecord(tasksDir, taskRec)
		if d.reportRun != nil {
			d.reportRun(taskRec)
		}
	}

	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = *workdir
	cmd.Env = append(os.Environ(),
		"DIALTONE_AGENT_ROLE="+role,
		"DIALTONE_AGENT_REPOS="+strings.Join(repos, ","),
		"DIALTONE_CHANNEL="+channel,
		"DIALTONE_AGENT_RUN_ID="+runID,
		"DIALTONE_EARTH_URL="+dialtoneEarthBaseURL(),
	)
	var stdinPipeW *io.PipeWriter
	if *streamMode {
		pr, pw := io.Pipe()
		cmd.Stdin = pr
		stdinPipeW = pw
		go func() {
			if cli == "agy" || cli == "claude" {
				_, _ = pw.Write(formatStreamJSONUserMessage(effectivePrompt))
			} else {
				_, _ = io.WriteString(pw, effectivePrompt+"\n")
			}
		}()
	} else if stdinPrompt != "" {
		cmd.Stdin = strings.NewReader(stdinPrompt)
	} else {
		cmd.Stdin = strings.NewReader("")
	}
	if rl != nil {
		cmd.Stdout = io.MultiWriter(stdout, rl)
		cmd.Stderr = io.MultiWriter(stderr, rl)
	} else {
		cmd.Stdout, cmd.Stderr = stdout, stderr
	}

	// Start live inbox delivery goroutine when stream stdin pipe is open.
	stopInbox := make(chan struct{})
	deliveredIDs := map[string]bool{}
	var inboxDone chan struct{}
	if taskRec != nil && stdinPipeW != nil {
		inboxDone = make(chan struct{})
		go func() {
			defer close(inboxDone)
			ticker := time.NewTicker(100 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-stopInbox:
					return
				case <-ticker.C:
					msgs, err := readInboxMessages(taskRec.InboxPath)
					if err != nil {
						continue
					}
					for _, m := range msgs {
						if m.Delivered || deliveredIDs[m.ID] {
							continue
						}
						var payload []byte
						if cli == "agy" || cli == "claude" {
							payload = formatStreamJSONUserMessage(m.Message)
						} else {
							payload = []byte(m.Message + "\n")
						}
						if _, wErr := stdinPipeW.Write(payload); wErr == nil {
							deliveredIDs[m.ID] = true
							nowStr := d.nowTime().UTC().Format(time.RFC3339)
							if rl != nil {
								_, _ = rl.Write([]byte(fmt.Sprintf("%s [inject-delivered id=%s delivery=stdin]\n", nowStr, m.ID)))
							}
							if cur, rErr := readTaskRecord(tasksDir, taskRec.RunID); rErr == nil {
								for i := range cur.InjectedMessages {
									if cur.InjectedMessages[i].ID == m.ID {
										cur.InjectedMessages[i].Delivered = true
										cur.InjectedMessages[i].DeliveredAt = nowStr
										cur.InjectedMessages[i].Delivery = "stdin"
									}
								}
								cur.UpdatedAt = nowStr
								_ = writeTaskRecord(tasksDir, cur)
							}
						}
					}
				}
			}
		}()
	}

	// Start background liveness heartbeat ticker so dialtone.earth keeps this run in the live Agents table.
	stopHeartbeat := make(chan struct{})
	var heartbeatDone chan struct{}
	if taskRec != nil && d.pingRun != nil && d.heartbeatInterval > 0 {
		heartbeatDone = make(chan struct{})
		hbInterval := d.heartbeatInterval
		hbRec := *taskRec
		go func() {
			defer close(heartbeatDone)
			ticker := time.NewTicker(hbInterval)
			defer ticker.Stop()
			for {
				select {
				case <-stopHeartbeat:
					return
				case <-ticker.C:
					d.pingRun(&hbRec)
				}
			}
		}()
	}

	var code int
	if d.execCmd != nil {
		code = d.execCmd(cmd)
	} else {
		code = runSupervisedExec(cmd, tasksDir, taskRec, d)
	}

	close(stopHeartbeat)
	if heartbeatDone != nil {
		<-heartbeatDone
	}
	close(stopInbox)
	if stdinPipeW != nil {
		_ = stdinPipeW.Close()
	}
	if inboxDone != nil {
		<-inboxDone
	}

	// For one-shot runs, deliver any messages injected while the turn was running via continuation turn(s).
	if taskRec != nil && !*streamMode {
		if msgs, err := readInboxMessages(taskRec.InboxPath); err == nil {
			for _, m := range msgs {
				if m.Delivered || deliveredIDs[m.ID] {
					continue
				}
				contArgv, cErr := buildContinueArgv(cli, cliPath, *model, effRecorded, m.Message, keys, d)
				if cErr != nil {
					continue
				}
				nowStr := d.nowTime().UTC().Format(time.RFC3339)
				if rl != nil {
					_, _ = rl.Write([]byte(fmt.Sprintf("\n%s [inject-turn id=%s delivery=continue] %s\n", nowStr, m.ID, m.Message)))
				}
				contCmd := exec.Command(contArgv[0], contArgv[1:]...)
				contCmd.Dir = *workdir
				contCmd.Env = cmd.Env
				contCmd.Stdin = strings.NewReader("")
				if rl != nil {
					contCmd.Stdout = io.MultiWriter(stdout, rl)
					contCmd.Stderr = io.MultiWriter(stderr, rl)
				} else {
					contCmd.Stdout, contCmd.Stderr = stdout, stderr
				}
				var cCode int
				if d.execCmd != nil {
					cCode = d.execCmd(contCmd)
				} else {
					cCode = runSupervisedExec(contCmd, tasksDir, taskRec, d)
				}
				deliveredIDs[m.ID] = true
				doneAt := d.nowTime().UTC().Format(time.RFC3339)
				if cur, rErr := readTaskRecord(tasksDir, taskRec.RunID); rErr == nil {
					for i := range cur.InjectedMessages {
						if cur.InjectedMessages[i].ID == m.ID {
							cur.InjectedMessages[i].Delivered = cCode == 0
							cur.InjectedMessages[i].DeliveredAt = doneAt
							cur.InjectedMessages[i].Delivery = "continue"
						}
					}
					cur.UpdatedAt = doneAt
					_ = writeTaskRecord(tasksDir, cur)
				}
			}
		}
	}

	endTime := d.nowTime().UTC()
	if rl != nil {
		_ = rl.finish(endTime, code)
	}
	if taskRec != nil {
		if cur, rErr := readTaskRecord(tasksDir, taskRec.RunID); rErr == nil {
			taskRec = cur
		}
		if code == 0 {
			taskRec.Status = "completed"
		} else {
			taskRec.Status = "failed"
		}
		exitCopy := code
		taskRec.ExitCode = &exitCopy
		taskRec.EndedAt = endTime.Format(time.RFC3339)
		taskRec.UpdatedAt = taskRec.EndedAt
		_ = writeTaskRecord(tasksDir, taskRec)
		if d.reportRun != nil {
			d.reportRun(taskRec)
		}
	}
	return code
}

func runSupervisedExec(cmd *exec.Cmd, tasksDir string, taskRec *TaskRecord, d deps) int {
	if err := cmd.Start(); err != nil {
		return 1
	}
	if taskRec != nil && cmd.Process != nil {
		taskRec.PID = cmd.Process.Pid
		taskRec.UpdatedAt = d.nowTime().UTC().Format(time.RFC3339)
		_ = writeTaskRecord(tasksDir, taskRec)
	}
	if err := cmd.Wait(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode()
		}
		return 1
	}
	return 0
}

func isWindowsBatchCLI(cliPath string) bool {
	lower := strings.ToLower(strings.TrimSpace(cliPath))
	return strings.HasSuffix(lower, ".cmd") || strings.HasSuffix(lower, ".bat")
}

// shouldFeedClaudePromptViaStdin delivers non-stream claude prompts on stdin
// whenever invoking a Windows/.cmd wrapper (avoiding cmd.exe's 8,191-char limit
// and batch metacharacter mangling) or when prompts are large/multi-line.
func shouldFeedClaudePromptViaStdin(cliPath, prompt string) bool {
	if isWindowsBatchCLI(cliPath) || runtime.GOOS == "windows" {
		return true
	}
	return len(prompt) > 2048 || strings.ContainsAny(prompt, "\r\n")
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
