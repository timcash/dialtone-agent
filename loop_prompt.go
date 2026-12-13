package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const defaultDialtoneEarthURL = "https://dialtone.earth"

// normalizeAgentRole validates and normalizes a Dialtone loop role flag.
// Supported roles: plan (default), test, work, full.
func normalizeAgentRole(raw string) (string, error) {
	r := strings.ToLower(strings.TrimSpace(raw))
	if r == "" {
		return "plan", nil
	}
	switch r {
	case "plan", "test", "work", "full":
		return r, nil
	default:
		return "", fmt.Errorf("invalid --role %q (expected plan, test, work, or full)", raw)
	}
}

func parseCSVList(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		p := strings.ToLower(strings.TrimSpace(part))
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

func inferRepoFromWorkdir(workdir string) string {
	wd := strings.TrimSpace(workdir)
	if wd == "" {
		return ""
	}
	base := strings.ToLower(strings.TrimSpace(filepath.Base(wd)))
	if base == "" || base == "." || base == "/" || base == `\` {
		return ""
	}
	return base
}

func dialtoneEarthBaseURL() string {
	for _, k := range []string{"DIALTONE_EARTH_URL", "DIALTONE_REGISTRY_URL"} {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return strings.TrimRight(v, "/")
		}
	}
	return defaultDialtoneEarthURL
}

func loadDialtoneEarthToken() string {
	for _, k := range []string{"DIALTONE_EARTH_TOKEN", "DIALTONE_TOKEN"} {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	for _, rel := range []string{
		filepath.Join(".config", "dialtone-earth", "token"),
		filepath.Join(".config-dialtone-earth", "token"),
	} {
		b, err := os.ReadFile(filepath.Join(home, rel))
		if err == nil {
			if tok := strings.TrimSpace(string(b)); tok != "" {
				return tok
			}
		}
	}
	return ""
}

// buildDialtoneLoopSystemPrompt builds the unified Dialtone Loop Coordination
// and Role Access Control system prompt injected into dialtone-agent runs,
// matching the instructions given to prompt-started LLMs via /join/llm.
func buildDialtoneLoopSystemPrompt(role, channel, agentName, runID, hubURL string, repos []string) string {
	if role == "" {
		role = "plan"
	}
	if channel == "" {
		channel = "metal"
	}
	if hubURL == "" {
		hubURL = defaultDialtoneEarthURL
	}
	repoScope := "all granted repos"
	if len(repos) > 0 {
		repoScope = strings.Join(repos, ", ")
	}

	var roleRules string
	switch role {
	case "plan":
		roleRules = strings.Join([]string{
			"- Role: PLAN (read-only on code, tests, telemetry; write ONLY to the Loop Coordination system).",
			"- Allowed: read all code, tests, docs, logs, mesh peers, and loop state for: " + repoScope + ".",
			"- Allowed writes: post plans, reviews, claims, research findings, and handoffs to the shared Loop Coordination feed.",
			"- Forbidden: do NOT edit source code, do NOT edit tests, do NOT deploy or push code.",
		}, "\n")
	case "test":
		roleRules = strings.Join([]string{
			"- Role: TEST (read all code; modify ONLY test/verifier files + coordinate in the Loop).",
			"- Allowed: read all code and telemetry for: " + repoScope + "; coordinate via Loop; write ONLY test/verifier files (*_test.go, selftest.go, *.test.ts, *.test.mjs, tests/*, *Tests.swift, etc.).",
			"- Forbidden: do NOT modify non-test production code.",
		}, "\n")
	case "work":
		roleRules = strings.Join([]string{
			"- Role: WORK (read all code including tests; modify ONLY non-test production code + coordinate in the Loop).",
			"- Allowed: read all code and telemetry for: " + repoScope + "; coordinate via Loop; edit ONLY non-test production code to satisfy locked verifiers.",
			"- Forbidden: do NOT weaken, delete, or modify test/verifier files.",
		}, "\n")
	default:
		roleRules = strings.Join([]string{
			"- Role: FULL (authorized owner/operator run across: " + repoScope + ").",
			"- Still coordinate claims, reviews, and handoffs in the shared Loop Coordination feed so other agents stay aligned.",
		}, "\n")
	}

	lines := []string{
		"=== DIALTONE LOOP & ROLE ACCESS CONTROL ===",
		fmt.Sprintf("Agent: %s | Run: %s | Channel: #%s | Role: %s | Repos: %s", agentName, runID, channel, strings.ToUpper(role), repoScope),
		roleRules,
		"",
		"Dialtone Loop Coordination Protocol (sync before & after work):",
		fmt.Sprintf("1. Read current plans/claims/goals first via CLI (`dialtone loop plans --channel %s`), MCP (`%s/mcp` -> `loop_list`, `loop_read_plans`), or HTTP (`GET %s/api/channels/%s/loops/coordinate`).", channel, hubURL, hubURL, channel),
		fmt.Sprintf("2. Before duplicating work, claim your scope (`dialtone loop plan --channel %s --kind claim --title ...` or MCP `loop_coordinate`).", channel),
		fmt.Sprintf("3. Post concise, evidence-backed updates (plan / review / research / handoff) with target repos, SHAs, and concrete next steps back into `#%s`.", channel),
		fmt.Sprintf("4. If you need elevated access (e.g. upgrading role plan -> test or work, or adding repos), request an upgrade via MCP (`request_access_upgrade`) or HTTP (`POST %s/api/agent/upgrade`) with a clear `reason` explaining what it is for — this alerts the owner on Dialtone iOS for 1-tap approval and upgrades your live token in place.", hubURL),
		"5. Never print, commit, or exfiltrate secrets, tokens, or private keys.",
		"===========================================",
	}
	return strings.Join(lines, "\n")
}

// reportAgentRunToEarth posts a best-effort status update to
// POST <hub>/api/channels/<ch>/agents/report so dialtone-ios and dialtone.earth
// show all dialtone-agent runs alongside prompt-started LLMs.
func reportAgentRunToEarth(rec *TaskRecord, hubURL, token string) {
	if rec == nil || rec.RunID == "" {
		return
	}
	if strings.TrimSpace(os.Getenv("DIALTONE_AGENT_NO_REPORT")) == "1" {
		return
	}
	if hubURL == "" {
		hubURL = dialtoneEarthBaseURL()
	}
	if token == "" {
		token = loadDialtoneEarthToken()
	}
	if token == "" {
		return
	}
	ch := strings.TrimSpace(rec.Channel)
	if ch == "" {
		ch = "metal"
	}
	role := strings.TrimSpace(rec.Role)
	if role == "" {
		role = "plan"
	}
	name := fmt.Sprintf("%s@%s", rec.CLI, rec.Node)
	payload := map[string]any{
		"run_id":     rec.RunID,
		"agent_id":   rec.RunID,
		"name":       name,
		"node":       rec.Node,
		"cli":        rec.CLI,
		"model":      rec.Model,
		"role":       role,
		"repos":      rec.Repos,
		"status":     rec.Status,
		"prompt":     rec.Prompt,
		"pid":        rec.PID,
		"started_at": rec.StartedAt,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return
	}
	endpoint := fmt.Sprintf("%s/api/channels/%s/agents/report", strings.TrimRight(hubURL, "/"), url.PathEscape(ch))
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return
	}
	_ = resp.Body.Close()
}

// pingAgentRunToEarth sends a lightweight liveness heartbeat to
// POST <hub>/api/channels/<ch>/agents/ping while a dialtone-agent task is running
// so the worker keeps it in the live agent table and detects crashed/stale runs.
func pingAgentRunToEarth(rec *TaskRecord, hubURL, token string) {
	if rec == nil || rec.RunID == "" {
		return
	}
	if strings.TrimSpace(os.Getenv("DIALTONE_AGENT_NO_REPORT")) == "1" {
		return
	}
	if hubURL == "" {
		hubURL = dialtoneEarthBaseURL()
	}
	if token == "" {
		token = loadDialtoneEarthToken()
	}
	if token == "" {
		return
	}
	ch := strings.TrimSpace(rec.Channel)
	if ch == "" {
		ch = "metal"
	}
	payload := map[string]any{
		"run_id":   rec.RunID,
		"agent_id": rec.RunID,
		"name":     fmt.Sprintf("%s@%s", rec.CLI, rec.Node),
		"node":     rec.Node,
		"cli":      rec.CLI,
		"role":     rec.Role,
		"repos":    rec.Repos,
		"pid":      rec.PID,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return
	}
	endpoint := fmt.Sprintf("%s/api/channels/%s/agents/ping", strings.TrimRight(hubURL, "/"), url.PathEscape(ch))
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return
	}
	_ = resp.Body.Close()
}
