# dialtone-agent

`dialtone-agent` is a Dialtone plugin (`github.com/timcash/dialtone-agent`) that launches `agy`, `codex`, `claude`, or `grok` on a node for one non-interactive full-access turn.

The plugin never reads API keys or credential values. Instead, it passes key service names to the `timcash/auth` CLI via `auth exec <service> --`, nesting invocations in order when multiple services are listed. The Go module targets Go 1.24, uses the Go standard library only, and follows the `dialtone-template` Go CLI contract (`cli.go` + `cli_test.go`).

## Usage

```text
usage: dialtone agent <agy|codex|claude|grok> --prompt <text> [--system-prompt <text>] [--system-prompt-file <path>] [--effort <level>] [--keys svc1,svc2] [--model <id>] [--workdir <dir>] [--stream] [--detach] [--dry-run]
       dialtone agent ps [--all] [--full] [--node <peer|all>] [--json]
       dialtone agent inspect <run-id|last> [--node <peer>] [--lines 20] [--json]
       dialtone agent status [<run-id|last> | --all] [--node <peer|all>] [--json]
       dialtone agent inject <run-id|last> [--message <text> | <text...>] [--node <peer>] [--deliver-now] [--json]
       dialtone agent logs
       dialtone agent logs last
       dialtone agent logs <run-id>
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
```

After installation as plugin `agent`, invoke commands as `dialtone agent ...`.

### Per-CLI Defaults

| CLI | Default `--keys` | Default `--model` | Flags passed to CLI |
| --- | --- | --- | --- |
| `agy` | `none` (uses its Google sign-in) | `gemini-4-neon-high` | `--dangerously-skip-permissions --model <model> --effort high --print <prompt>` |
| `claude` | `anthropic` | none | `--dangerously-skip-permissions --permission-mode bypassPermissions [--model <model>] --print <prompt>` |
| `codex` | `openai` | none | `exec --dangerously-bypass-approvals-and-sandbox --skip-git-repo-check [--model <model>] <prompt>` |
| `grok` | `grok` | none | `--always-approve --permission-mode bypassPermissions --sandbox off [--model <model>] --single <prompt>` |

- When `--keys` is omitted, defaults are `codex=openai`, `claude=anthropic`, `grok=grok`, and `agy=none`.
- Pass `--keys none` to turn keys off, or a comma-separated list such as `--keys openai,grok` to nest multiple services in order.
- Pass `--dry-run` to print the final argv as a single JSON array without running the CLI or writing a log.

## Live Task Status, Metadata, Injection, and Session Logs

Every launched agent writes live task state to `~/.dialtone-agent/tasks/<run-id>.json` (`%LOCALAPPDATA%\dialtone-agent\tasks\` on Windows) and streams flushed session logs to `~/.dialtone-agent/logs/<UTC>-<cli>-<run-id>.log` (discovered automatically by `dialtone logs`).

```sh
# Launch an agent with explicit system prompt, model, effort, and live stream stdin
dialtone agent claude \
  --prompt "refactor auth middleware" \
  --system-prompt "Keep changes minimal and run go test." \
  --model claude-opus-4-6 \
  --effort high \
  --stream --detach

# Query all running agents across the mesh (prompt, system_prompt, provider, model, effort, session_log)
dialtone agent ps --node all --full
dialtone agent ps --node all --json

# Query status and full metadata of a specific task at any time
dialtone agent status <run-id> --json
dialtone agent inspect <run-id> --node legion

# Inject a message into any running agent (delivered live via stdin in --stream mode or continuation turn)
dialtone agent inject <run-id> "give me a quick status update"
dialtone agent inject <run-id> --node legion --message "prioritize fixing the failing test"

# Pull or tail the agent's session logs through dialtone logs
dialtone logs dialtone-agent --file <run-id> --follow
dialtone logs query --run <run-id> --json
```

## Key Handling

For each requested service name, `dialtone agent` wraps the target command with `auth exec <service> --` in order (for example, `auth exec openai -- auth exec grok -- <cli ...>`).

Keys on a command line can appear in process lists and shell history, which is why this plugin only passes service names and lets `auth exec` inject values through the child env.

## Install and Prerequisites

### Release Installers (`install.sh` / `install.ps1`)

Linux / macOS (`install.sh`):

```sh
sh -c 's=$(curl -fsSL https://raw.githubusercontent.com/timcash/dialtone-agent/main/install.sh) && eval "$s"'
```

Windows PowerShell (`install.ps1`):

```powershell
$s = curl.exe -fsSL https://raw.githubusercontent.com/timcash/dialtone-agent/main/install.ps1 | Out-String; if ($LASTEXITCODE) { throw 'install.ps1 download failed' }; iex $s
```

### Build and Hot-Install on Dialtone

Requires Go 1.24+ (`GOTOOLCHAIN=local` is fine):

1. Build binaries (or `./agent.sh build --all` for all 4 platforms) into `dist/`:

```sh
./agent.sh build
```

2. Allow the plugin on the channel from an admin node (signs the next sequence):

```sh
dialtone channel manifest allow agent
```

Until `agent` is allowed on the channel manifest, install is refused.

3. Install the plugin locally:

```sh
./agent.sh deploy --local
```

Or install directly from a built binary:

```sh
dialtone plugin install agent --file <path-to-binary>
```

4. Ensure the Dialtone `shell` plugin is installed. `dialtone.plugin.v1` has no dependency field, so `dialtone plugin install` does not pull `shell` automatically. On a real launch, if `shell` is missing, the binary exits `2` with:

```text
dialtone agent requires the shell plugin. Install it with: dialtone plugin install shell
```

5. Verify locally with Mode B self-test and doctor:

```sh
dialtone agent test --json
dialtone agent test --json --runs 5
dialtone agent doctor --json
```

## Remote Use

Run a single turn on a remote node using `dialtone exec`.

PowerShell:

```powershell
dialtone exec --node <node> --shell powershell --timeout 240s -- "dialtone agent agy --prompt ""reply with the word ok"" --workdir <folder>"
```

Bash:

```bash
dialtone exec --node <node> --timeout 240s -- 'dialtone agent agy --prompt "reply with the word ok" --workdir <folder>'
```

## Logging

Each real launch streams stdout and stderr live and writes a plain-text log file to a per-user directory:

- Windows: `%LOCALAPPDATA%\dialtone-agent\logs` (falls back to `%USERPROFILE%\.dialtone-agent\logs` if `LOCALAPPDATA` is empty)
- macOS/Linux: `$HOME/.dialtone-agent/logs` (`~/.dialtone-agent/logs`)

File naming format (UTC):

```text
YYYYMMDDTHHMMSSZ-<cli>-<runid>.log
```

`<runid>` is an 8-character lowercase hex id. When supported by the OS, the log directory is created with mode `0700` and each log file with mode `0600`.

Each log records: run id, start time, end time, cli, model or `(none)`, key service names only or `(none)`, workdir, prompt, combined stdout/stderr, and exit code. Key values, tokens, and env dumps are never logged.

`help`, `version`, `--dry-run`, and `logs` do not write a log. If the log file cannot be created, a short error is written to stderr and the CLI still runs.

### Reading Logs

```text
dialtone agent logs
dialtone agent logs last
dialtone agent logs <run-id>
```

- `dialtone agent logs` lists saved runs, newest first.
- `dialtone agent logs last` prints the most recent run log.
- `dialtone agent logs <run-id>` prints the log for a specific run id.

An unknown `<run-id>` or an empty log directory exits `2`.

Sample `dialtone agent logs` output:

```text
2026-01-02T03:04:05Z  abcdef12  agy  exit=0  $HOME/.dialtone-agent/logs/20260102T030405Z-agy-abcdef12.log
```

Sample `dialtone agent logs last` output:

```text
run_id: abcdef12
start_time: 2026-01-02T03:04:05Z
cli: agy
model: gemini-4-neon-high
keys: (none)
workdir: <folder>
--- prompt ---
reply with the word ok
--- output ---
ok
--- summary ---
end_time: 2026-01-02T03:04:09Z
exit_code: 0
```

## Build and Test

`GOTOOLCHAIN=local` is recommended when running local checks:

```sh
./agent.sh lint
./agent.sh test
dialtone agent test --json --offline
GOTOOLCHAIN=local gofmt -l .
GOTOOLCHAIN=local go vet ./...
GOTOOLCHAIN=local go test ./... -count=1
```
