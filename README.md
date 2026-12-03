# dialtone-agent

Standalone Dialtone plugin (`github.com/timcash/dialtone-agent`) to run `agy`, `claude`, `codex`, or `grok` for one non-interactive turn in full-access mode.

## Usage

Installed as a Dialtone plugin (`dialtone dialtone-agent ...`) or invoked directly as the standalone `dialtone-agent` binary:

```
dialtone dialtone-agent <agy|codex|claude|grok> --prompt <text> [--keys svc1,svc2] [--model <id>] [--workdir <dir>] [--dry-run]
dialtone dialtone-agent logs
dialtone dialtone-agent logs last
dialtone dialtone-agent logs <run-id>
dialtone dialtone-agent help
dialtone dialtone-agent version
```

Default `--keys` per CLI: `codex=openai`, `claude=anthropic`, `grok=grok`, `agy=none`. Pass `--keys none` or `--keys ''` for no keys, or a comma list (e.g. `--keys openai,grok`) to inject multiple services.

## Run logs

Each real launch (excluding `help`, `version`, `--dry-run`, and `logs`) streams stdout/stderr live to the caller and simultaneously writes one plain-text log file to a per-user log directory (created with `0700` permissions when supported):

- **Windows:** `%LOCALAPPDATA%\dialtone-agent\logs` (falls back to `<UserHomeDir>\.dialtone-agent\logs` if `LOCALAPPDATA` is empty)
- **Other OS:** `~/.dialtone-agent/logs` (`<UserHomeDir>/.dialtone-agent/logs`)

File name pattern (UTC):

```
YYYYMMDDTHHMMSSZ-<cli>-<runid>.log
```

where `<runid>` is an 8-character lowercase hex identifier.

Each log records: run id, UTC start time, UTC end time, CLI name, model (or `(none)`), key service names only (or `(none)`), working directory, prompt, combined stdout/stderr output, and exit code. **Only key service names are ever recorded — never API key values, tokens, credentials, or environment variable dumps.** If creating the log file fails, a short error is printed to stderr and the CLI still runs.

Inspect saved runs with:

```
dialtone-agent logs            # list recent runs, newest first
dialtone-agent logs last       # print the most recent run log
dialtone-agent logs <run-id>   # print a specific run log by id
```

`logs` exits `2` with a short error if there are no logs or the `<run-id>` is unknown.

## Shell plugin requirement

This plugin requires the Dialtone `shell` plugin. Because `dialtone.plugin.v1` currently has no dependency field, `dialtone install` cannot yet pull `shell` automatically. When launching a CLI (outside `help`, `version`, `logs`, and `--dry-run`), this binary checks for a local `shell` plugin install and exits `2` with a clear message (`dialtone-agent requires the shell plugin. Install it with: dialtone install shell`) if it is missing.

## Key hand-off & dependencies

This plugin never reads or handles credential values. For each service name, it wraps the command with `auth exec <svc> --` in order (for example, `auth exec openai -- auth exec grok -- <cli ...>`), resolving `auth` and the CLI from an augmented `PATH`.

Keys on a command line can appear in process lists and shell history, which is why this plugin only passes service names and lets `auth exec` inject values through the child env.

The only outside code dependency is still the `timcash/auth` CLI via `auth exec`. This Go module uses the standard library only and does not depend on `timcash/agent`.
