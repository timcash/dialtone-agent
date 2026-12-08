package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAgentSelfTestAndDoctor(t *testing.T) {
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

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/plugins" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"plugins":[{"verified":true,"manifest":{"name":"agent","blob_digest":"sha256:2222222222222222222222222222222222222222222222222222222222222222"}}]}`))
	}))
	defer srv.Close()

	// 1. Clean env + verified daemon + shell installed -> exit 0
	var out, errBuf bytes.Buffer
	d := fakeDeps(t, defaultFakeBins(), nil)
	if code := runWith([]string{"test", "--json", "--api", srv.URL}, &out, &errBuf, d); code != 0 {
		t.Fatalf("agent test --json exit=%d stdout=%s stderr=%s", code, out.String(), errBuf.String())
	}
	var rep pluginTestReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal report: %v\n%s", err, out.String())
	}
	if rep.Schema != pluginTestSchema || !rep.OK || rep.Plugin != "agent" || rep.Summary.Pass != 4 || rep.Summary.Fail != 0 {
		t.Fatalf("unexpected report: %+v", rep)
	}

	// 2. --offline skips daemon check -> exit 0
	out.Reset()
	errBuf.Reset()
	if code := runWith([]string{"test", "--json", "--offline"}, &out, &errBuf, d); code != 0 {
		t.Fatalf("agent test --offline exit=%d stdout=%s", code, out.String())
	}
	var offRep pluginTestReport
	if err := json.Unmarshal(out.Bytes(), &offRep); err != nil {
		t.Fatal(err)
	}
	if !offRep.OK || offRep.Summary.Skip != 1 {
		t.Fatalf("expected 1 skipped check in offline mode: %+v", offRep)
	}

	// 3. Missing shell plugin -> exit 3
	out.Reset()
	errBuf.Reset()
	dNoShell := fakeDeps(t, defaultFakeBins(), nil)
	dNoShell.hasShell = func() bool { return false }
	if code := runWith([]string{"test", "--json", "--api", srv.URL}, &out, &errBuf, dNoShell); code != 3 {
		t.Fatalf("expected exit 3 when shell missing, got %d stdout=%s", code, out.String())
	}

	// 4. Doctor --json -> exit 0
	out.Reset()
	errBuf.Reset()
	if code := runWith([]string{"doctor", "--json", "--api", srv.URL}, &out, &errBuf, d); code != 0 {
		t.Fatalf("agent doctor --json exit=%d stdout=%s stderr=%s", code, out.String(), errBuf.String())
	}

	// 5. Leaked DIALTONE_SECRET -> exit 1
	t.Setenv("DIALTONE_SECRET", "dt-ShouldNeverLeakToAgentPlugin2026!")
	out.Reset()
	errBuf.Reset()
	if code := runWith([]string{"test", "--json", "--api", srv.URL}, &out, &errBuf, d); code != 1 {
		t.Fatalf("expected exit 1 on leaked secret, got %d stdout=%s", code, out.String())
	}
}
