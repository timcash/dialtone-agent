package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func clearForbiddenSecretEnvs(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"DIALTONE_SECRET",
		"DIALTONE_SECRET_KEY",
		"DIALTONE_GATEWAY_TOKEN",
		"MESH_ORIGIN_TOKEN",
		"CLOUDFLARE_API_TOKEN",
		"GITHUB_TOKEN",
		"OPENAI_API_KEY",
		"ANTHROPIC_API_KEY",
	} {
		t.Setenv(k, "")
	}
}

func setupHermeticShellHome(t *testing.T) string {
	t.Helper()
	tmp := t.TempDir()
	manifestDir := filepath.Join(tmp, ".dialtone", "plugins", "shell")
	if err := os.MkdirAll(manifestDir, 0o755); err != nil {
		t.Fatalf("mkdir fake shell plugin: %v", err)
	}
	if err := os.WriteFile(filepath.Join(manifestDir, "manifest.json"), []byte(`{"name":"shell"}`), 0o644); err != nil {
		t.Fatalf("write fake shell manifest: %v", err)
	}
	t.Setenv("HOME", tmp)
	t.Setenv("USERPROFILE", tmp)
	return tmp
}

func TestCLIHelpVersionAndStatus(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := Run([]string{"help"}, &out, &errBuf); code != 0 {
		t.Fatalf("help exit=%d stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "dialtone agent") {
		t.Fatalf("unexpected help output: %s", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"version"}, &out, &errBuf); code != 0 {
		t.Fatalf("version exit=%d", code)
	}
	if strings.TrimSpace(out.String()) != "dialtone "+pluginName+" "+pluginVersion {
		t.Fatalf("unexpected version output: %q", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"status", "--json"}, &out, &errBuf); code != 0 {
		t.Fatalf("status exit=%d stderr=%s", code, errBuf.String())
	}
	var status map[string]any
	if err := json.Unmarshal(out.Bytes(), &status); err != nil {
		t.Fatalf("decode status json: %v\n%s", err, out.String())
	}
	if status["plugin"] != pluginName || status["version"] != pluginVersion || status["runtime"] != pluginRuntime {
		t.Fatalf("unexpected status report: %+v", status)
	}
}

func TestAuthContract(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := Run([]string{"auth", "help"}, &out, &errBuf); code != 0 {
		t.Fatalf("auth help expected exit 0, got %d", code)
	}

	out.Reset()
	errBuf.Reset()
	code := Run([]string{"auth", "status", "--json"}, &out, &errBuf)
	if code != 1 {
		t.Fatalf("stock auth status expected exit 1, got %d", code)
	}
	var rep authStatusReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("invalid auth json: %v", err)
	}
	if rep.Status != "not_configured" || rep.Configured || rep.Verified {
		t.Fatalf("unexpected stock auth report: %+v", rep)
	}

	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"auth", "bogus"}, &out, &errBuf); code != 2 {
		t.Fatalf("invalid auth subcommand expected exit 2, got %d", code)
	}
}

func TestCLISelfTestRunsMetricsAndDoctor(t *testing.T) {
	clearForbiddenSecretEnvs(t)
	setupHermeticShellHome(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"plugins": []map[string]any{
				{
					"name":        pluginName,
					"verified":    true,
					"blob_digest": "sha256:1111111111111111111111111111111111111111111111111111111111111111",
				},
			},
		})
	}))
	defer srv.Close()

	var out, errBuf bytes.Buffer
	code := Run([]string{"test", "--self", "--json", "--api", srv.URL, "--runs", "3"}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("self test exit=%d stdout=%s stderr=%s", code, out.String(), errBuf.String())
	}
	var rep pluginTestReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("decode self-test json: %v", err)
	}
	if !rep.OK || rep.Schema != pluginTestSchema || rep.Plugin != pluginName || rep.Summary.Pass != 4 || rep.Summary.Fail != 0 {
		t.Fatalf("unexpected self-test report: %+v", rep)
	}
	if rep.Metrics == nil || rep.Metrics.Runs != 3 {
		t.Fatalf("expected timing metrics with runs=3, got: %+v", rep.Metrics)
	}

	// Offline skips daemon check and exits 0.
	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"test", "--self", "--offline", "--json"}, &out, &errBuf); code != 0 {
		t.Fatalf("offline self-test exit=%d stdout=%s", code, out.String())
	}

	// Unreachable daemon precondition returns exit 3.
	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"test", "--self", "--json", "--api", "http://127.0.0.1:1"}, &out, &errBuf); code != 3 {
		t.Fatalf("unreachable daemon expected exit 3, got %d", code)
	}

	// Doctor succeeds against mock daemon and preserves available_clis in JSON output.
	out.Reset()
	errBuf.Reset()
	if code := Run([]string{"doctor", "--json", "--api", srv.URL}, &out, &errBuf); code != 0 {
		t.Fatalf("doctor exit=%d stdout=%s stderr=%s", code, out.String(), errBuf.String())
	}
	var doc map[string]any
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatalf("decode doctor json: %v", err)
	}
	if _, ok := doc["available_clis"]; !ok {
		t.Fatalf("doctor json missing available_clis: %+v", doc)
	}
	if doc["plugin"] != pluginName || doc["runtime"] != pluginRuntime || doc["ok"] != true {
		t.Fatalf("unexpected doctor report: %+v", doc)
	}
}

func TestCompiledBinaryModeBSmoke(t *testing.T) {
	root, err := findRepoRoot()
	if err != nil {
		t.Fatalf("findRepoRoot: %v", err)
	}
	fakeHome := setupHermeticShellHome(t)

	binName := "dialtone-agent"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	binPath := filepath.Join(t.TempDir(), binName)
	build := exec.Command("go", "build", "-o", binPath, ".")
	build.Dir = root
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v\n%s", err, string(out))
	}

	smoke := exec.Command(binPath, "test", "--offline", "--json", "--runs", "2")
	cleanEnv := make([]string, 0, len(os.Environ())+3)
	for _, entry := range os.Environ() {
		k, _, _ := strings.Cut(entry, "=")
		up := strings.ToUpper(strings.TrimSpace(k))
		if up == "DIALTONE_SECRET" || up == "DIALTONE_SECRET_KEY" ||
			up == "DIALTONE_GATEWAY_TOKEN" || up == "MESH_ORIGIN_TOKEN" ||
			up == "CLOUDFLARE_API_TOKEN" || up == "GITHUB_TOKEN" ||
			up == "OPENAI_API_KEY" || up == "ANTHROPIC_API_KEY" ||
			strings.HasPrefix(up, "DIALTONE_SECRET") ||
			up == "HOME" || up == "USERPROFILE" {
			continue
		}
		cleanEnv = append(cleanEnv, entry)
	}
	cleanEnv = append(cleanEnv,
		"HOME="+fakeHome,
		"USERPROFILE="+fakeHome,
		"DIALTONE_PLUGIN_NAME=agent",
	)
	smoke.Env = cleanEnv

	smokeOut, err := smoke.CombinedOutput()
	if err != nil {
		t.Fatalf("compiled binary Mode B test failed: %v\n%s", err, string(smokeOut))
	}
	var smokeRep pluginTestReport
	if err := json.Unmarshal(smokeOut, &smokeRep); err != nil {
		t.Fatalf("decode smoke json: %v\n%s", err, string(smokeOut))
	}
	if !smokeRep.OK || smokeRep.Plugin != "agent" || smokeRep.Schema != pluginTestSchema {
		t.Fatalf("unexpected smoke report: %+v", smokeRep)
	}
	if smokeRep.Metrics == nil || smokeRep.Metrics.Runs != 2 {
		t.Fatalf("expected smoke metrics runs=2, got %+v", smokeRep.Metrics)
	}
}
