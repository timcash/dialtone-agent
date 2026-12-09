package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
)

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
	verified, digest, _, daemonErr := checkDaemonPluginVerified(base, pluginName)
	shellOK := d.hasShell != nil && d.hasShell()
	leaked := leakedSecretEnvVars(os.Environ())

	tools := map[string]string{}
	for _, bin := range []string{"agy", "claude", "codex", "grok", "auth"} {
		if d.lookPath != nil {
			if p, err := d.lookPath(bin); err == nil {
				tools[bin] = p
			}
		}
	}

	report := map[string]any{
		"plugin":             pluginName,
		"version":            pluginVersion,
		"runtime":            pluginRuntime,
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
		_, _ = fmt.Fprintf(stdout, "plugin:         %s %s (%s/%s)\n", pluginName, pluginVersion, runtime.GOOS, runtime.GOARCH)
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

func runStatus(args []string, stdout, stderr io.Writer, d deps) int {
	wantJSON := false
	for _, a := range args {
		if a == "-h" || a == "--help" || a == "help" {
			_, _ = fmt.Fprint(stdout, usage)
			return 0
		}
		if a == "--all" || a == "--node" || strings.HasPrefix(a, "--node=") || a == "--full" {
			return runPS(args, stdout, stderr, d)
		}
		if !strings.HasPrefix(a, "-") {
			return runInspect(args, stdout, stderr, d)
		}
		switch a {
		case "--json":
			wantJSON = true
		default:
			_, _ = fmt.Fprintf(stderr, "unknown status flag %q\n", a)
			return 2
		}
	}
	node := localNodeName()
	running, _ := listTaskRecords(d, false)
	if running == nil {
		running = []TaskRecord{}
	}
	info := map[string]any{
		"plugin":        pluginName,
		"version":       pluginVersion,
		"runtime":       pluginRuntime,
		"node":          node,
		"os":            runtime.GOOS,
		"arch":          runtime.GOARCH,
		"channel_id":    os.Getenv("DIALTONE_CHANNEL_ID"),
		"plugin_dir":    os.Getenv("DIALTONE_PLUGIN_DIR"),
		"data_dir":      os.Getenv("DIALTONE_CHANNEL_DATA_DIR"),
		"running_count": len(running),
		"running_tasks": running,
	}
	if wantJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(info)
	} else {
		_, _ = fmt.Fprintf(stdout, "plugin:  %s %s (%s)\nnode:    %s (%s/%s)\nrunning: %d task(s)\n",
			pluginName, pluginVersion, pluginRuntime, node, runtime.GOOS, runtime.GOARCH, len(running))
		if cid := os.Getenv("DIALTONE_CHANNEL_ID"); cid != "" {
			_, _ = fmt.Fprintf(stdout, "channel: %s\n", cid)
		}
		if len(running) > 0 {
			renderTaskTable(stdout, running, false, d.nowTime().UTC())
		}
	}
	return 0
}
