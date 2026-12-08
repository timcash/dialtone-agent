package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"strings"
	"time"
)

const pluginTestSchema = "dialtone.plugin.test.v1"

type pluginTestReport struct {
	Schema     string            `json:"schema"`
	Plugin     string            `json:"plugin"`
	Version    string            `json:"version"`
	Digest     string            `json:"digest,omitempty"`
	Node       string            `json:"node,omitempty"`
	OS         string            `json:"os"`
	Arch       string            `json:"arch"`
	OK         bool              `json:"ok"`
	DurationMS int64             `json:"duration_ms"`
	Summary    pluginTestSummary `json:"summary"`
	Checks     []pluginTestCheck `json:"checks"`
}

type pluginTestSummary struct {
	Pass int `json:"pass"`
	Fail int `json:"fail"`
	Skip int `json:"skip"`
}

type pluginTestCheck struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	DurationMS int64  `json:"duration_ms"`
	Detail     string `json:"detail"`
	Error      string `json:"error,omitempty"`
}

func leakedSecretEnvVars(environ []string) []string {
	forbiddenExact := map[string]bool{
		"DIALTONE_SECRET":        true,
		"DIALTONE_SECRET_KEY":    true,
		"DIALTONE_GATEWAY_TOKEN": true,
		"MESH_ORIGIN_TOKEN":      true,
		"CLOUDFLARE_API_TOKEN":   true,
		"GITHUB_TOKEN":           true,
		"OPENAI_API_KEY":         true,
		"ANTHROPIC_API_KEY":      true,
	}
	var leaked []string
	for _, entry := range environ {
		k, v, ok := strings.Cut(entry, "=")
		if !ok || strings.TrimSpace(v) == "" {
			continue
		}
		upper := strings.ToUpper(strings.TrimSpace(k))
		if forbiddenExact[upper] || strings.HasPrefix(upper, "DIALTONE_SECRET") {
			leaked = append(leaked, k)
		}
	}
	return leaked
}

func checkDaemonPluginVerified(apiURL, pluginName string) (bool, string, string, error) {
	base := strings.TrimSpace(apiURL)
	if base == "" {
		base = "http://127.0.0.1:8788"
	}
	base = strings.TrimRight(base, "/")
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(base + "/api/plugins")
	if err != nil {
		return false, "", "", fmt.Errorf("GET %s/api/plugins: %w", base, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, "", "", fmt.Errorf("GET %s/api/plugins returned HTTP %d", base, resp.StatusCode)
	}
	var payload struct {
		Plugins []struct {
			Verified bool `json:"verified"`
			Manifest struct {
				Name       string `json:"name"`
				BlobDigest string `json:"blob_digest"`
			} `json:"manifest"`
		} `json:"plugins"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&payload); err != nil {
		return false, "", "", fmt.Errorf("decode /api/plugins: %w", err)
	}
	for _, p := range payload.Plugins {
		if p.Manifest.Name == pluginName {
			if p.Verified {
				return true, p.Manifest.BlobDigest, fmt.Sprintf("verified=true digest=%s", p.Manifest.BlobDigest), nil
			}
			return false, p.Manifest.BlobDigest, "", fmt.Errorf("plugin %q is installed but verified=false", pluginName)
		}
	}
	return false, "", "", fmt.Errorf("plugin %q not listed in %s/api/plugins", pluginName, base)
}

func runSelfTest(args []string, stdout, stderr io.Writer, d deps) int {
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {}
	asJSON := fs.Bool("json", false, "")
	offline := fs.Bool("offline", false, "")
	apiURL := fs.String("api", strings.TrimSpace(os.Getenv("DIALTONE_API")), "")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, usage)
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "dialtone agent test: unexpected arguments")
		return 2
	}

	started := time.Now()
	node := strings.TrimSpace(os.Getenv("DIALTONE_NODE"))
	if node == "" {
		node, _ = os.Hostname()
	}
	report := pluginTestReport{
		Schema:  pluginTestSchema,
		Plugin:  "agent",
		Version: version,
		Node:    node,
		OS:      runtime.GOOS,
		Arch:    runtime.GOARCH,
	}
	preconditionFails := 0

	// 01: Env isolation & zero leaked secrets
	t0 := time.Now()
	leaked := leakedSecretEnvVars(os.Environ())
	if len(leaked) > 0 {
		report.Checks = append(report.Checks, pluginTestCheck{
			ID:         "01-env-isolation",
			Name:       "Plugin env and zero leaked secrets",
			Status:     "fail",
			DurationMS: time.Since(t0).Milliseconds(),
			Detail:     fmt.Sprintf("%d forbidden secret env var(s) present", len(leaked)),
			Error:      "leaked env vars: " + strings.Join(leaked, ", "),
		})
	} else {
		pName := os.Getenv("DIALTONE_PLUGIN_NAME")
		if pName == "" {
			pName = "standalone"
		}
		report.Checks = append(report.Checks, pluginTestCheck{
			ID:         "01-env-isolation",
			Name:       "Plugin env and zero leaked secrets",
			Status:     "pass",
			DurationMS: time.Since(t0).Milliseconds(),
			Detail:     fmt.Sprintf("plugin=%s, 0 secret env vars leaked", pName),
		})
	}

	// 02: Loopback /api/plugins verification
	t1 := time.Now()
	if *offline {
		report.Checks = append(report.Checks, pluginTestCheck{
			ID:         "02-daemon-verified",
			Name:       "Loopback /api/plugins verified=true",
			Status:     "skip",
			DurationMS: time.Since(t1).Milliseconds(),
			Detail:     "skipped (--offline)",
		})
	} else {
		ok, dig, detail, err := checkDaemonPluginVerified(*apiURL, "agent")
		if err != nil || !ok {
			preconditionFails++
			errMsg := ""
			if err != nil {
				errMsg = err.Error()
			}
			report.Checks = append(report.Checks, pluginTestCheck{
				ID:         "02-daemon-verified",
				Name:       "Loopback /api/plugins verified=true",
				Status:     "fail",
				DurationMS: time.Since(t1).Milliseconds(),
				Detail:     "daemon verification check failed",
				Error:      errMsg,
			})
		} else {
			report.Digest = dig
			report.Checks = append(report.Checks, pluginTestCheck{
				ID:         "02-daemon-verified",
				Name:       "Loopback /api/plugins verified=true",
				Status:     "pass",
				DurationMS: time.Since(t1).Milliseconds(),
				Detail:     detail,
			})
		}
	}

	// 03: Shell plugin prerequisite
	t2 := time.Now()
	if d.hasShell != nil && d.hasShell() {
		report.Checks = append(report.Checks, pluginTestCheck{
			ID:         "03-shell-plugin",
			Name:       "Shell plugin manifest installed",
			Status:     "pass",
			DurationMS: time.Since(t2).Milliseconds(),
			Detail:     "~/.dialtone/plugins/shell/manifest.json present",
		})
	} else {
		preconditionFails++
		report.Checks = append(report.Checks, pluginTestCheck{
			ID:         "03-shell-plugin",
			Name:       "Shell plugin manifest installed",
			Status:     "fail",
			DurationMS: time.Since(t2).Milliseconds(),
			Detail:     "shell plugin missing",
			Error:      missingShellErr,
		})
	}

	// 04: Hermetic dry-run argv & key-wrapping fixture
	t3 := time.Now()
	if err := runHermeticDryRunFixture(); err != nil {
		report.Checks = append(report.Checks, pluginTestCheck{
			ID:         "04-domain-dry-run",
			Name:       "Dry-run argv and key wrapping",
			Status:     "fail",
			DurationMS: time.Since(t3).Milliseconds(),
			Detail:     "dry-run argv fixture failed",
			Error:      err.Error(),
		})
	} else {
		report.Checks = append(report.Checks, pluginTestCheck{
			ID:         "04-domain-dry-run",
			Name:       "Dry-run argv and key wrapping",
			Status:     "pass",
			DurationMS: time.Since(t3).Milliseconds(),
			Detail:     "agy/claude/codex/grok dry-run argv and --keys nesting verified",
		})
	}

	for _, c := range report.Checks {
		switch c.Status {
		case "pass":
			report.Summary.Pass++
		case "fail":
			report.Summary.Fail++
		case "skip":
			report.Summary.Skip++
		}
	}
	report.OK = report.Summary.Fail == 0
	report.DurationMS = time.Since(started).Milliseconds()

	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(report)
	} else {
		for _, c := range report.Checks {
			_, _ = fmt.Fprintf(stdout, "[%s] %s: %s (%s)\n", strings.ToUpper(c.Status), c.ID, c.Name, c.Detail)
			if c.Error != "" {
				_, _ = fmt.Fprintf(stderr, "  error: %s\n", c.Error)
			}
		}
		_, _ = fmt.Fprintf(stdout, "summary: pass=%d fail=%d skip=%d (%dms)\n", report.Summary.Pass, report.Summary.Fail, report.Summary.Skip, report.DurationMS)
	}

	if report.OK {
		return 0
	}
	if preconditionFails > 0 && preconditionFails == report.Summary.Fail {
		return 3
	}
	return 1
}

func runHermeticDryRunFixture() error {
	fakeBins := map[string]string{
		"auth":   "/fake/auth",
		"agy":    "/fake/agy",
		"claude": "/fake/claude",
		"codex":  "/fake/codex",
		"grok":   "/fake/grok",
	}
	fd := deps{
		lookPath: func(name string) (string, error) {
			if p, ok := fakeBins[name]; ok {
				return p, nil
			}
			return "", exec.ErrNotFound
		},
		execCmd:  func(*exec.Cmd) int { return 1 },
		hasShell: func() bool { return true },
	}
	cases := []struct {
		args []string
		want []string
	}{
		{
			args: []string{"agy", "--prompt", "ping", "--dry-run"},
			want: []string{"/fake/agy", "--dangerously-skip-permissions", "--model", "gemini-4-neon-high", "--effort", "high", "--print", "ping"},
		},
		{
			args: []string{"claude", "--prompt", "ping", "--dry-run"},
			want: []string{"/fake/auth", "exec", "anthropic", "--", "/fake/claude", "--dangerously-skip-permissions", "--permission-mode", "bypassPermissions", "--print", "ping"},
		},
		{
			args: []string{"codex", "--prompt", "ping", "--keys", "openai,grok", "--dry-run"},
			want: []string{"/fake/auth", "exec", "openai", "--", "/fake/auth", "exec", "grok", "--", "/fake/codex", "exec", "--dangerously-bypass-approvals-and-sandbox", "--skip-git-repo-check", "ping"},
		},
		{
			args: []string{"grok", "--prompt", "ping", "--keys", "none", "--dry-run"},
			want: []string{"/fake/grok", "--always-approve", "--permission-mode", "bypassPermissions", "--sandbox", "off", "--single", "ping"},
		},
	}
	for _, tc := range cases {
		var out, errBuf bytes.Buffer
		if code := runWith(tc.args, &out, &errBuf, fd); code != 0 {
			return fmt.Errorf("%v exited %d: %s", tc.args, code, errBuf.String())
		}
		var got []string
		if err := json.Unmarshal(out.Bytes(), &got); err != nil {
			return fmt.Errorf("%v bad json: %w", tc.args, err)
		}
		if !reflect.DeepEqual(got, tc.want) {
			return fmt.Errorf("%v argv=%v want=%v", tc.args, got, tc.want)
		}
	}
	return nil
}

func runDoctor(args []string, stdout, stderr io.Writer, d deps) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {}
	asJSON := fs.Bool("json", false, "")
	apiURL := fs.String("api", strings.TrimSpace(os.Getenv("DIALTONE_API")), "")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, usage)
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "dialtone agent doctor: unexpected arguments")
		return 2
	}
	base := *apiURL
	if base == "" {
		base = "http://127.0.0.1:8788"
	}
	verified, digest, _, daemonErr := checkDaemonPluginVerified(base, "agent")
	shellOK := d.hasShell != nil && d.hasShell()
	leaked := leakedSecretEnvVars(os.Environ())

	tools := map[string]string{}
	for _, bin := range []string{"agy", "claude", "codex", "grok", "auth"} {
		if p, err := d.lookPath(bin); err == nil {
			tools[bin] = p
		}
	}

	report := map[string]any{
		"plugin":             "agent",
		"version":            version,
		"os":                 runtime.GOOS,
		"arch":               runtime.GOARCH,
		"api_url":            base,
		"plugin_verified":    verified,
		"plugin_digest":      digest,
		"shell_installed":    shellOK,
		"leaked_secret_vars": leaked,
		"available_clis":     tools,
		"ok":                 verified && shellOK && len(leaked) == 0,
	}
	if daemonErr != nil {
		report["daemon_error"] = daemonErr.Error()
	}

	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(report)
	} else {
		_, _ = fmt.Fprintf(stdout, "plugin:         agent %s (%s/%s)\n", version, runtime.GOOS, runtime.GOARCH)
		_, _ = fmt.Fprintf(stdout, "daemon:         %s (verified=%v)\n", base, verified)
		if digest != "" {
			_, _ = fmt.Fprintf(stdout, "digest:         %s\n", digest)
		}
		if daemonErr != nil {
			_, _ = fmt.Fprintf(stderr, "daemon_error:   %v\n", daemonErr)
		}
		_, _ = fmt.Fprintf(stdout, "shell_plugin:   %v\n", shellOK)
		_, _ = fmt.Fprintf(stdout, "secret_leaks:   %d\n", len(leaked))
		foundNames := make([]string, 0, len(tools))
		for _, k := range []string{"agy", "claude", "codex", "grok", "auth"} {
			if _, ok := tools[k]; ok {
				foundNames = append(foundNames, k)
			}
		}
		_, _ = fmt.Fprintf(stdout, "available_clis: %s\n", strings.Join(foundNames, ", "))
	}
	if len(leaked) > 0 {
		return 1
	}
	if !verified || !shellOK {
		return 3
	}
	return 0
}
