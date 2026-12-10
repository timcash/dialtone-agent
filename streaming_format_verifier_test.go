package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

var agentUnifiedLogRE = regexp.MustCompile(`^\S+ (DEBUG|INFO|WARN|ERROR) [^\s:]+:[^\s:]+:\d+ .+$`)

type agentSyncWriter struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	once    sync.Once
	firstCh chan time.Time
}

func newAgentSyncWriter() *agentSyncWriter {
	return &agentSyncWriter{firstCh: make(chan time.Time, 1)}
}

func (w *agentSyncWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	n, err := w.buf.Write(p)
	w.mu.Unlock()
	if n > 0 {
		now := time.Now()
		w.once.Do(func() { w.firstCh <- now })
	}
	return n, err
}

func (w *agentSyncWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func TestVerifier_AgentLogsDefaultFollowNoFollowAndFormat(t *testing.T) {
	logDir := t.TempDir()
	runFile := filepath.Join(logDir, "20261210T120000Z-agy-abcd1234.log")
	initial := "run_id: abcd1234\n--- output ---\nagent-initial-line\n"
	if err := os.WriteFile(runFile, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}

	mkDeps := func() deps {
		d := fakeDeps(t, defaultFakeBins(), nil)
		d.hasShell = func() bool { return false }
		d.logDir = func() (string, error) { return logDir, nil }
		return d
	}

	// 1. `dialtone agent logs --follow --timeout 1200ms` MUST NOT fail with unknown log run id "--follow",
	//    and MUST stream first byte < 1s plus newly appended lines.
	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "default follow", args: []string{"logs", "--timeout", "1200ms"}},
		{name: "explicit --follow", args: []string{"logs", "--follow", "--timeout", "1200ms"}},
		{name: "logs last default follow", args: []string{"logs", "last", "--timeout", "1200ms"}},
		{name: "logs run-id default follow", args: []string{"logs", "abcd1234", "--timeout", "1200ms"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := newAgentSyncWriter()
			errBuf := newAgentSyncWriter()
			started := time.Now()
			done := make(chan int, 1)
			go func() {
				done <- runWith(tc.args, out, errBuf, mkDeps())
			}()

			select {
			case ts := <-out.firstCh:
				ttfb := ts.Sub(started)
				if ttfb >= time.Second {
					t.Fatalf("%s first byte took %v (>= 1s)", tc.name, ttfb)
				}
				t.Logf("METRIC agent_%s_ttfb_ms=%d", strings.ReplaceAll(tc.name, " ", "_"), ttfb.Milliseconds())
			case <-time.After(time.Second):
				t.Fatalf("%s timed out waiting for first byte; stderr=%q", tc.name, errBuf.String())
			}

			marker := "live-line-" + strings.ReplaceAll(tc.name, " ", "-")
			time.Sleep(120 * time.Millisecond)
			f, err := os.OpenFile(runFile, os.O_APPEND|os.O_WRONLY, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = f.WriteString(marker + "\n")
			_ = f.Close()

			deadline := time.Now().Add(time.Second)
			for time.Now().Before(deadline) && !strings.Contains(out.String(), marker) {
				time.Sleep(20 * time.Millisecond)
			}
			if !strings.Contains(out.String(), marker) {
				t.Fatalf("%s did not stream live appended line %q; got %q stderr=%q", tc.name, marker, out.String(), errBuf.String())
			}

			select {
			case code := <-done:
				if code != 0 {
					t.Fatalf("%s exited %d stderr=%q", tc.name, code, errBuf.String())
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("%s did not exit cleanly on --timeout", tc.name)
			}
		})
	}

	// 2. --no-follow returns immediately.
	var nfOut, nfErr bytes.Buffer
	nfStart := time.Now()
	if code := runWith([]string{"logs", "last", "--no-follow"}, &nfOut, &nfErr, mkDeps()); code != 0 {
		t.Fatalf("logs last --no-follow exited %d stderr=%q", code, nfErr.String())
	}
	if time.Since(nfStart) >= time.Second {
		t.Fatalf("logs last --no-follow took %v", time.Since(nfStart))
	}
	if !strings.Contains(nfOut.String(), "agent-initial-line") {
		t.Fatalf("logs last --no-follow missing content: %q", nfOut.String())
	}

	// 3. --json returns finite JSON snapshot.
	var jOut, jErr bytes.Buffer
	if code := runWith([]string{"logs", "--json"}, &jOut, &jErr, mkDeps()); code != 0 {
		t.Fatalf("logs --json exited %d stderr=%q", code, jErr.String())
	}
	var parsed any
	if err := json.Unmarshal(jOut.Bytes(), &parsed); err != nil {
		t.Fatalf("logs --json invalid JSON: %v\nraw=%s", err, jOut.String())
	}

	// 4. Dialtone-agent's own error logs match unified log format.
	var badOut, badErr bytes.Buffer
	code := runWith([]string{"logs", "deadbeef", "--no-follow"}, &badOut, &badErr, mkDeps())
	if code == 0 {
		t.Fatalf("expected non-zero exit for unknown run id")
	}
	for i, line := range strings.Split(strings.TrimSpace(badErr.String()), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if !agentUnifiedLogRE.MatchString(line) {
			t.Errorf("agent stderr line %d failed unified format: %q", i+1, line)
		}
		fields := strings.SplitN(line, " ", 4)
		if _, err := time.Parse(time.RFC3339, fields[0]); err != nil {
			t.Errorf("agent stderr line %d invalid RFC3339 timestamp: %v", i+1, err)
		}
	}
}
