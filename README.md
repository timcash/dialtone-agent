# dialtone-agent

`dialtone-agent` is a Dialtone plugin (`github.com/timcash/dialtone-agent`) that launches `agy`, `codex`, `claude`, or `grok` on a node for one non-interactive full-access turn.

The plugin never reads API keys or credential values. Instead, it passes key service names to the `timcash/auth` CLI via `auth exec <service> --`, nesting invocations in order when multiple services are listed. The Go module targets Go 1.24, uses the Go standard library only, and does not depend on `timcash/agent`.

## Usage

```text
usage: dialtone agent <agy|codex|claude|grok> --prompt <text> [--keys svc1,svc2] [--model <id>] [--workdir <dir>] [--dry-run]
       dialtone agent logs
       dialtone agent logs last
       dialtone agent logs <run-id>
       dialtone agent test [--json] [--offline]
       dialtone agent doctor [--json]
       dialtone agent help
       dialtone agent version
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

## Key Handling

For each requested service name, `dialtone agent` wraps the target command with `auth exec <service> --` in order (for example, `auth exec openai -- auth exec grok -- <cli ...>`).

Keys on a command line can appear in process lists and shell history, which is why this plugin only passes service names and lets `auth exec` inject values through the child env.

## Install and Prerequisites

### Build

Requires Go 1.24+ (`GOTOOLCHAIN=local` is fine):

Windows:

```powershell
go build -trimpath -ldflags "-s -w" -o bin/dialtone-agent.exe .
```

macOS/Linux:

```bash
go build -trimpath -ldflags "-s -w" -o bin/dialtone-agent .
```

### Allow and Install on Dialtone

1. Allow the plugin on the channel from an admin node (signs the next sequence):

```bash
dialtone channel manifest allow agent
```

Until `agent` is allowed on the channel manifest, install is refused.

2. Install the plugin from the local binary:

```bash
dialtone plugin install agent --file <path-to-binary>
```

3. Ensure the Dialtone `shell` plugin is installed. `dialtone.plugin.v1` has no dependency field, so `dialtone plugin install` does not pull `shell` automatically. On a real launch, if `shell` is missing, the binary exits `2` with:

```text
dialtone agent requires the shell plugin. Install it with: dialtone plugin install shell
```

4. Verify locally with `dialtone agent test --json` and `dialtone agent doctor --json`.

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

```bash
GOTOOLCHAIN=local gofmt -l .
GOTOOLCHAIN=local go vet ./...
GOTOOLCHAIN=local go test ./... -count=1
```
