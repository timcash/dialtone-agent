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
	"sort"
	"strings"
	"time"
)

const pluginTestSchema = "dialtone.plugin.test.v1"

type pluginTestReport struct {
	Schema     string             `json:"schema"`
	Plugin     string             `json:"plugin"`
	Version    string             `json:"version"`
	Digest     string             `json:"digest,omitempty"`
	Node       string             `json:"node,omitempty"`
	OS         string             `json:"os"`
	Arch       string             `json:"arch"`
	OK         bool               `json:"ok"`
	DurationMS int64              `json:"duration_ms"`
	Summary    pluginTestSummary  `json:"summary"`
	Metrics    *pluginTestMetrics `json:"metrics,omitempty"`
	Checks     []pluginTestCheck  `json:"checks"`
}

type pluginTestSummary struct {
	Pass int `json:"pass"`
	Fail int `json:"fail"`
	Skip int `json:"skip"`
}

type pluginTestMetrics struct {
	P50MS float64 `json:"p50_ms,omitempty"`
	P95MS float64 `json:"p95_ms,omitempty"`
	Runs  int     `json:"runs,omitempty"`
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
	sort.Strings(leaked)
	return leaked
}

func checkDaemonPluginVerified(apiURL, name string) (bool, string, string, error) {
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
			Name       string `json:"name"`
			Verified   bool   `json:"verified"`
			BlobDigest string `json:"blob_digest"`
			Digest     string `json:"digest"`
			Manifest   struct {
				Name       string `json:"name"`
				BlobDigest string `json:"blob_digest"`
			} `json:"manifest"`
		} `json:"plugins"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&payload); err != nil {
		return false, "", "", fmt.Errorf("decode /api/plugins: %w", err)
	}
	for _, p := range payload.Plugins {
		pName := p.Name
		if pName == "" {
			pName = p.Manifest.Name
		}
		if pName == name {
			dig := p.BlobDigest
			if dig == "" {
				dig = p.Manifest.BlobDigest
			}
			if dig == "" {
				dig = p.Digest
			}
			if p.Verified {
				return true, dig, fmt.Sprintf("verified=true digest=%s", dig), nil
			}
			return false, dig, "", fmt.Errorf("plugin %q is installed but verified=false", name)
		}
	}
	return false, "", "", fmt.Errorf("plugin %q not listed in %s/api/plugins", name, base)
}

func runSelfTest(args []string, stdout, stderr io.Writer, d deps) int {
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {}
	asJSON := fs.Bool("json", false, "")
	offline := fs.Bool("offline", false, "")
	_ = fs.Bool("self", false, "")
	runs := fs.Int("runs", 1, "")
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
	if *runs < 1 || *runs > 100 {
		fmt.Fprintf(stderr, "dialtone agent test: invalid --runs value %d (must be 1..100)\n", *runs)
		return 2
	}

	started := time.Now()
	node := strings.TrimSpace(os.Getenv("DIALTONE_NODE"))
	if node == "" {
		node, _ = os.Hostname()
	}
	report := pluginTestReport{
		Schema:  pluginTestSchema,
		Plugin:  pluginName,
		Version: pluginVersion,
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
		ok, dig, detail, err := checkDaemonPluginVerified(*apiURL, pluginName)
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

	// 04: Hermetic dry-run argv & key-wrapping fixture (run N times for timing metrics)
	t3 := time.Now()
	samplesMS := make([]float64, 0, *runs)
	var fixtureErr error
	for i := 0; i < *runs; i++ {
		iterStart := time.Now()
		err := runHermeticDryRunFixture()
		samplesMS = append(samplesMS, float64(time.Since(iterStart).Microseconds())/1000.0)
		if err != nil {
			fixtureErr = err
			break
		}
	}
	if fixtureErr != nil {
		report.Checks = append(report.Checks, pluginTestCheck{
			ID:         "04-domain-dry-run",
			Name:       "Dry-run argv and key wrapping",
			Status:     "fail",
			DurationMS: time.Since(t3).Milliseconds(),
			Detail:     "dry-run argv fixture failed",
			Error:      fixtureErr.Error(),
		})
	} else {
		p50, p95 := percentiles(samplesMS)
		report.Metrics = &pluginTestMetrics{
			P50MS: p50,
			P95MS: p95,
			Runs:  len(samplesMS),
		}
		report.Checks = append(report.Checks, pluginTestCheck{
			ID:         "04-domain-dry-run",
			Name:       "Dry-run argv and key wrapping",
			Status:     "pass",
			DurationMS: time.Since(t3).Milliseconds(),
			Detail:     fmt.Sprintf("agy/claude/codex/grok dry-run argv and --keys nesting verified (%d run(s))", len(samplesMS)),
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

func percentiles(samples []float64) (float64, float64) {
	if len(samples) == 0 {
		return 0, 0
	}
	cp := append([]float64(nil), samples...)
	sort.Float64s(cp)
	p50 := cp[(len(cp)-1)*50/100]
	p95 := cp[(len(cp)-1)*95/100]
	return round3(p50), round3(p95)
}

func round3(v float64) float64 {
	return float64(int64(v*1000+0.5)) / 1000.0
}
