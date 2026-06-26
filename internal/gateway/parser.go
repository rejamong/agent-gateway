package gateway

import (
	"encoding/json"
	"os"
	"strings"
)

// claudeResult mirrors the relevant fields of `claude --output-format json`.
// Parsed defensively: unknown fields are ignored and missing fields are tolerated
// because field names can shift across CLI versions.
type claudeResult struct {
	Type           string  `json:"type"`
	Subtype        string  `json:"subtype"`
	IsError        bool    `json:"is_error"`
	APIErrorStatus int     `json:"api_error_status"`
	Result         string  `json:"result"`
	TotalCostUSD   float64 `json:"total_cost_usd"`
	Usage          *struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	} `json:"usage"`
}

// parseClaude extracts the final answer and usage from Claude's JSON print
// output. An in-band error (is_error) is classified and returned as a *RunError
// even though the process may have exited 0.
func parseClaude(stdout []byte, _ string) (string, *Usage, *RunError) {
	trimmed := strings.TrimSpace(string(stdout))
	if trimmed == "" {
		return "", nil, NewRunError(ErrInternal, "empty claude output")
	}
	var r claudeResult
	if err := json.Unmarshal([]byte(trimmed), &r); err != nil {
		// Field/format drift: surface raw output rather than failing hard.
		return trimmed, nil, nil
	}
	if r.IsError {
		detail := r.Result
		if r.Subtype != "" && r.Subtype != "success" {
			detail = r.Subtype + ": " + r.Result
		}
		detail = strings.TrimSpace(detail)
		switch r.APIErrorStatus {
		case 401, 403:
			return "", nil, NewRunError(ErrAuthExpired, detail)
		case 429:
			return "", nil, NewRunError(ErrRateLimited, detail)
		case 402:
			return "", nil, NewRunError(ErrQuotaExceeded, detail)
		default:
			// api_error_status may be null/absent (e.g. "Not logged in · Please
			// run /login"). Fall back to matching the message text.
			if code := classifyStderr(detail); code != "" {
				return "", nil, NewRunError(code, detail)
			}
			return "", nil, NewRunError(ErrToolFailed, detail)
		}
	}
	answer := r.Result
	if answer == "" {
		answer = trimmed // keep something useful if result is absent
	}
	var u *Usage
	if r.Usage != nil || r.TotalCostUSD != 0 {
		u = &Usage{TotalCostUSD: r.TotalCostUSD}
		if r.Usage != nil {
			u.InputTokens = r.Usage.InputTokens
			u.OutputTokens = r.Usage.OutputTokens
		}
	}
	return answer, u, nil
}

// newCodexParser returns a parser that reads Codex's --output-last-message file
// (preferred) and falls back to stdout. maxFinal caps the file read.
func newCodexParser(maxFinal int64) func([]byte, string) (string, *Usage, *RunError) {
	return func(stdout []byte, finalPath string) (string, *Usage, *RunError) {
		if finalPath != "" {
			content, runErr, ok := readFinalFile(finalPath, maxFinal)
			if runErr != nil {
				return "", nil, runErr
			}
			if ok {
				if s := strings.TrimSpace(content); s != "" {
					return s, nil, nil
				}
			}
		}
		if s := strings.TrimSpace(string(stdout)); s != "" {
			return s, nil, nil
		}
		return "", nil, NewRunError(ErrInternal, "empty codex output")
	}
}

// readFinalFile reads path if it is a regular (non-symlink) file within the cap.
// ok is false when the file is absent or a symlink; a too-large file is a
// classified error.
func readFinalFile(path string, maxFinal int64) (content string, runErr *RunError, ok bool) {
	fi, err := os.Lstat(path)
	if err != nil {
		return "", nil, false
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return "", nil, false // never follow symlinks for final artifacts
	}
	if maxFinal > 0 && fi.Size() > maxFinal {
		return "", NewRunError(ErrOutputTooLarge, "final message file exceeds cap"), false
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", nil, false
	}
	return string(b), nil, true
}
