package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestLoopSystemPromptInjectedByRoleAndNoLoopOptOut(t *testing.T) {
	// 1. Explicit --role plan injects the Dialtone Loop & Role Access Control system prompt
	var stdout, stderr bytes.Buffer
	d := fakeDeps(t, defaultFakeBins(), nil)
	code := runWith([]string{
		"claude",
		"--prompt", "Review the repo layout",
		"--role", "plan",
		"--repos", "dialtone-earth,dialtone-agent",
		"--channel", "metal",
		"--dry-run",
	}, &stdout, &stderr, d)
	if code != 0 {
		t.Fatalf("code=%d stderr=%s", code, stderr.String())
	}
	var argv []string
	if err := json.Unmarshal(stdout.Bytes(), &argv); err != nil {
		t.Fatalf("unmarshal dry-run argv: %v", err)
	}
	sysIdx := -1
	for i, a := range argv {
		if a == "--system-prompt" && i+1 < len(argv) {
			sysIdx = i + 1
			break
		}
	}
	if sysIdx == -1 {
		t.Fatalf("expected --system-prompt in claude argv, got %#v", argv)
	}
	sysText := argv[sysIdx]
	for _, want := range []string{
		"=== DIALTONE LOOP & ROLE ACCESS CONTROL ===",
		"Role: PLAN",
		"dialtone-earth, dialtone-agent",
		"dialtone loop plans --channel metal",
		"do NOT edit source code",
	} {
		if !strings.Contains(sysText, want) {
			t.Errorf("system prompt missing %q:\n%s", want, sysText)
		}
	}

	// 2. --role test enforces test-only edits; --role work enforces non-test code edits
	for _, tc := range []struct {
		role string
		want string
	}{
		{"test", "modify ONLY test/verifier files"},
		{"work", "modify ONLY non-test production code"},
	} {
		p := buildDialtoneLoopSystemPrompt(tc.role, "metal", "codex@rosie", "run-123", "https://dialtone.earth", []string{"dialtone-shell"})
		if !strings.Contains(p, tc.want) {
			t.Errorf("role=%s prompt missing %q:\n%s", tc.role, tc.want, p)
		}
	}

	// 3. Invalid --role returns exit 2
	stdout.Reset()
	stderr.Reset()
	if code := runWith([]string{"codex", "--prompt", "hi", "--role", "bogus", "--dry-run"}, &stdout, &stderr, d); code != 2 {
		t.Fatalf("expected exit 2 for invalid role, got %d", code)
	}

	// 4. Production defaultDeps (injectLoopPrompt=true) injects loop prompt by default, and --no-loop-prompt disables it
	prodLike := fakeDeps(t, defaultFakeBins(), nil)
	prodLike.injectLoopPrompt = true
	stdout.Reset()
	stderr.Reset()
	if code := runWith([]string{"claude", "--prompt", "hi", "--dry-run"}, &stdout, &stderr, prodLike); code != 0 {
		t.Fatalf("prodLike default failed: %d %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "DIALTONE LOOP & ROLE ACCESS CONTROL") {
		t.Fatalf("expected default production launch to include loop system prompt, got %s", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := runWith([]string{"claude", "--prompt", "hi", "--no-loop-prompt", "--dry-run"}, &stdout, &stderr, prodLike); code != 0 {
		t.Fatalf("prodLike --no-loop-prompt failed: %d %s", code, stderr.String())
	}
	if strings.Contains(stdout.String(), "DIALTONE LOOP & ROLE ACCESS CONTROL") {
		t.Fatalf("expected --no-loop-prompt to omit loop system prompt, got %s", stdout.String())
	}
}

func TestAgentRunExportsLoopEnvAndReportsToEarth(t *testing.T) {
	var reports []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/channels/metal/agents/report" {
			t.Errorf("unexpected report request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get("Authorization") != "Bearer dtcli_test_tok" {
			t.Errorf("unexpected auth header: %q", r.Header.Get("Authorization"))
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode report body: %v", err)
		}
		reports = append(reports, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	t.Setenv("DIALTONE_EARTH_URL", srv.URL)
	t.Setenv("DIALTONE_EARTH_TOKEN", "dtcli_test_tok")

	var gotEnv []string
	d := fakeDeps(t, defaultFakeBins(), func(cmd *exec.Cmd) int {
		gotEnv = append([]string{}, cmd.Env...)
		return 0
	})
	d.injectLoopPrompt = true
	d.reportRun = func(rec *TaskRecord) {
		reportAgentRunToEarth(rec, srv.URL, "dtcli_test_tok")
	}

	var stdout, stderr bytes.Buffer
	code := runWith([]string{
		"codex",
		"--prompt", "Fix parser",
		"--role", "work",
		"--repos", "dialtone-earth,dialtone-agent",
		"--channel", "metal",
		"--run-id", "run-test-42",
	}, &stdout, &stderr, d)
	if code != 0 {
		t.Fatalf("run exit=%d stderr=%s", code, stderr.String())
	}

	// Verify child environment contains role/repos/channel/run_id/hub URL
	envMap := map[string]string{}
	for _, kv := range gotEnv {
		if k, v, ok := strings.Cut(kv, "="); ok {
			envMap[k] = v
		}
	}
	if envMap["DIALTONE_AGENT_ROLE"] != "work" {
		t.Errorf("DIALTONE_AGENT_ROLE = %q, want work", envMap["DIALTONE_AGENT_ROLE"])
	}
	if envMap["DIALTONE_AGENT_REPOS"] != "dialtone-earth,dialtone-agent" {
		t.Errorf("DIALTONE_AGENT_REPOS = %q", envMap["DIALTONE_AGENT_REPOS"])
	}
	if envMap["DIALTONE_CHANNEL"] != "metal" {
		t.Errorf("DIALTONE_CHANNEL = %q", envMap["DIALTONE_CHANNEL"])
	}
	if envMap["DIALTONE_AGENT_RUN_ID"] != "run-test-42" {
		t.Errorf("DIALTONE_AGENT_RUN_ID = %q", envMap["DIALTONE_AGENT_RUN_ID"])
	}

	// Verify start (running) and end (completed) reports were sent to dialtone.earth
	if len(reports) != 2 {
		t.Fatalf("expected 2 reports (start + end), got %d: %+v", len(reports), reports)
	}
	if reports[0]["status"] != "running" || reports[0]["role"] != "work" || reports[0]["run_id"] != "run-test-42" {
		t.Errorf("unexpected start report: %+v", reports[0])
	}
	if reports[1]["status"] != "completed" || reports[1]["role"] != "work" {
		t.Errorf("unexpected end report: %+v", reports[1])
	}
}

func TestAgentRunSendsHeartbeatPingsWhileRunning(t *testing.T) {
	var mu sync.Mutex
	var pingCount int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/channels/metal/agents/ping" {
			mu.Lock()
			pingCount++
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	d := fakeDeps(t, defaultFakeBins(), func(cmd *exec.Cmd) int {
		time.Sleep(85 * time.Millisecond)
		return 0
	})
	d.heartbeatInterval = 25 * time.Millisecond
	d.pingRun = func(rec *TaskRecord) {
		pingAgentRunToEarth(rec, srv.URL, "dtcli_hb_tok")
	}

	var stdout, stderr bytes.Buffer
	code := runWith([]string{
		"codex",
		"--prompt", "Long task",
		"--role", "plan",
		"--channel", "metal",
		"--run-id", "run-hb-1",
	}, &stdout, &stderr, d)
	if code != 0 {
		t.Fatalf("run exit=%d stderr=%s", code, stderr.String())
	}
	mu.Lock()
	got := pingCount
	mu.Unlock()
	if got < 1 {
		t.Fatalf("expected at least 1 heartbeat ping during active run, got %d", got)
	}
}
