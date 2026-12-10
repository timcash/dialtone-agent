package main

import (
	"fmt"
	"io"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// formatUnifiedLog formats one Dialtone log line:
// <timestamp RFC3339 with local offset> <LEVEL> <code file path>:<parent function name>:<line number> <message>
func formatUnifiedLog(level string, skip int, msg string) string {
	ts := time.Now().Format(time.RFC3339)
	lvl := normalizeLogLevel(level)
	filePath, fnName, lineNo := callerLocation(skip + 1)

	cleanMsg := strings.ReplaceAll(msg, "\r\n", " ")
	cleanMsg = strings.ReplaceAll(cleanMsg, "\n", " ")
	cleanMsg = strings.ReplaceAll(cleanMsg, "\r", " ")
	cleanMsg = strings.TrimSpace(cleanMsg)
	if cleanMsg == "" {
		cleanMsg = "-"
	}
	return fmt.Sprintf("%s %s %s:%s:%d %s", ts, lvl, filePath, fnName, lineNo, cleanMsg)
}

func logInfo(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintln(w, formatUnifiedLog("INFO", 2, fmt.Sprintf(format, args...)))
}

func logWarn(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintln(w, formatUnifiedLog("WARN", 2, fmt.Sprintf(format, args...)))
}

func logError(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintln(w, formatUnifiedLog("ERROR", 2, fmt.Sprintf(format, args...)))
}

func normalizeLogLevel(level string) string {
	switch strings.ToUpper(strings.TrimSpace(level)) {
	case "DEBUG":
		return "DEBUG"
	case "WARN", "WARNING":
		return "WARN"
	case "ERROR", "ERR":
		return "ERROR"
	default:
		return "INFO"
	}
}

func callerLocation(skip int) (string, string, int) {
	pc, file, line, ok := runtime.Caller(skip)
	if !ok {
		return "unknown.go", "unknown", 0
	}
	rel := normalizeGoLogPath(file)
	fnName := "unknown"
	if fn := runtime.FuncForPC(pc); fn != nil {
		fnName = extractGoFuncName(fn.Name())
	}
	return rel, fnName, line
}

func normalizeGoLogPath(file string) string {
	s := filepath.ToSlash(file)
	if idx := strings.LastIndex(s, "/dialtone-agent"); idx >= 0 {
		rest := s[idx+1:]
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			s = rest[slash+1:]
		}
	} else {
		s = filepath.Base(s)
	}
	s = strings.ReplaceAll(s, ":", "_")
	s = strings.ReplaceAll(s, " ", "_")
	if s == "" {
		return "unknown.go"
	}
	return s
}

func extractGoFuncName(raw string) string {
	s := raw
	if idx := strings.LastIndex(s, "/"); idx >= 0 {
		s = s[idx+1:]
	}
	if idx := strings.Index(s, "."); idx >= 0 {
		s = s[idx+1:]
	}
	// Strip anonymous closure suffixes like .func1, .func1.2
	for {
		idx := strings.LastIndex(s, ".func")
		if idx <= 0 {
			break
		}
		tail := s[idx+5:]
		allDigits := len(tail) > 0
		for _, r := range tail {
			if (r < '0' || r > '9') && r != '.' {
				allDigits = false
				break
			}
		}
		if !allDigits {
			break
		}
		s = s[:idx]
	}
	s = strings.NewReplacer("(*", "", ")", "", ":", "_", " ", "_").Replace(s)
	if s == "" {
		return "unknown"
	}
	return s
}
