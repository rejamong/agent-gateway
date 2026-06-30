package gateway

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"agent-gateway/internal/config"
)

// finalFileName is the fixed final-message artifact path inside each workspace.
const finalFileName = ".final.txt"

// Tool bundles everything needed to invoke one CLI: argv, child environment, and
// output parser. Args/Env/Parse close over config so the executor stays generic.
type Tool struct {
	Name  string
	Bin   string
	Args  func(prompt, model, workdir, finalPath string) []string
	Env   func(workdir, home, codexHome string) []string
	Parse func(stdout []byte, finalPath string) (string, *Usage, *RunError)
}

// RunRequest is a fully-resolved request: tool and model are already defaulted by
// the router and validated by the server.
type RunRequest struct {
	RunID   string
	Tool    string
	Model   string
	Prompt  string
	Context string // optional, piped to the child's stdin
	Retain  bool   // keep the workspace after the run (debug)
}

// Engine owns the per-tool configuration and the startup-generated Claude
// settings file, and runs requests against a short-lived workspace.
type Engine struct {
	cfg          *config.Config
	settingsPath string
	homesRoot    string
	tools        map[string]*Tool
	scrub        *scrubber
	credMu       sync.RWMutex
}

// NewEngine generates the gateway-owned Claude settings file and wires the tools.
func NewEngine(cfg *config.Config) (*Engine, error) {
	settingsPath, err := WriteClaudeSettings(cfg, cfg.WorkspaceRoot)
	if err != nil {
		return nil, err
	}
	e := &Engine{
		cfg:          cfg,
		settingsPath: settingsPath,
		homesRoot:    homesRoot(cfg),
		scrub:        newScrubber(cfg.Secrets()),
	}
	e.tools = buildTools(cfg, settingsPath)
	return e, nil
}

// Tool returns the configured tool by name, or nil.
func (e *Engine) Tool(name string) *Tool { return e.tools[name] }

// Run executes the request against ctx (which must already carry the deadline),
// managing the workspace lifecycle and returning a normalized result or a
// classified error.
func (e *Engine) Run(ctx context.Context, req RunRequest) (*RunResult, *RunError) {
	tool := e.tools[req.Tool]
	if tool == nil {
		return nil, NewRunError(ErrBadRequest, "unknown tool: "+req.Tool)
	}

	workdir, err := CreateWorkspace(e.cfg.WorkspaceRoot, req.RunID)
	if err != nil {
		return nil, NewRunError(ErrInternal, err.Error())
	}
	retain := req.Retain
	if !retain {
		defer func() { _ = RemoveWorkspace(workdir) }()
	}
	// Per-run isolated credential home: each run reads/writes its own copy of
	// the auth files so concurrent runs cannot corrupt the shared credential
	// store. It lives outside WorkspaceRoot because the Claude sandbox re-allows
	// reads under WorkspaceRoot.
	runHome := filepath.Join(e.homesRoot, req.RunID)
	runCodexHome := filepath.Join(runHome, ".codex")
	snap, err := e.seedRunHome(runHome, runCodexHome)
	if err != nil {
		return nil, NewRunError(ErrInternal, err.Error())
	}
	defer func() {
		e.writeBackCreds(runHome, runCodexHome, snap)
		_ = RemoveWorkspace(runHome) // always: holds copies of credentials
	}()

	finalPath := filepath.Join(workdir, finalFileName)

	cmd := exec.CommandContext(ctx, tool.Bin, tool.Args(req.Prompt, req.Model, workdir, finalPath)...)
	cmd.Dir = workdir
	cmd.Env = tool.Env(workdir, runHome, runCodexHome)
	if req.Context != "" {
		cmd.Stdin = strings.NewReader(req.Context)
	}

	// Kill the entire process group on cancellation, not just the parent CLI.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 10 * time.Second

	out := &cappedBuffer{max: e.cfg.MaxStdoutBytes}
	errb := &cappedBuffer{max: e.cfg.MaxStderrBytes}
	cmd.Stdout = out
	cmd.Stderr = errb

	start := time.Now()
	runErr := cmd.Run()
	durMS := time.Since(start).Milliseconds()

	stderrTail := e.scrub.Scrub(capTail(errb.String(), e.cfg.MaxStderrBytes))

	if out.hit {
		return nil, NewRunError(ErrOutputTooLarge, "stdout exceeded cap")
	}
	if runErr != nil {
		re := e.classify(ctx, runErr, stderrTail)
		re.ExitCode = exitCode(runErr)
		// A CLI may exit non-zero yet still write a structured error to stdout
		// (Claude does: is_error JSON with exit 1). Prefer that classification
		// over a generic tool_failed derived from an empty stderr.
		if re.Code == ErrToolFailed {
			if _, _, perr := tool.Parse(out.Bytes(), finalPath); perr != nil && isProviderError(perr.Code) {
				perr.ExitCode = re.ExitCode
				perr.Detail = e.scrub.Scrub(capTail(perr.Detail, e.cfg.MaxStderrBytes))
				return nil, perr
			}
		}
		return nil, re
	}

	answer, usage, perr := tool.Parse(out.Bytes(), finalPath)
	if perr != nil {
		// Attach a scrubbed stderr tail for diagnosis but keep the classified code.
		if perr.Detail == "" {
			perr.Detail = stderrTail
		} else {
			perr.Detail = e.scrub.Scrub(capTail(perr.Detail, e.cfg.MaxStderrBytes))
		}
		return nil, perr
	}

	return &RunResult{
		RunID:         req.RunID,
		Tool:          req.Tool,
		Model:         req.Model,
		Answer:        answer,
		Usage:         usage,
		DurationMS:    durMS,
		ExitCode:      0,
		StderrTail:    stderrTail,
		WorkspaceKept: retain,
	}, nil
}

// classify maps a process-level failure to a stable error code using context
// state and heuristic stderr matching.
func (e *Engine) classify(ctx context.Context, err error, stderrTail string) *RunError {
	switch ctx.Err() {
	case context.DeadlineExceeded:
		return NewRunError(ErrTimeout, "deadline exceeded")
	case context.Canceled:
		return NewRunError(ErrClientCancelled, "client cancelled")
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if code := classifyStderr(stderrTail); code != "" {
			return NewRunError(code, stderrTail)
		}
		return NewRunError(ErrToolFailed, stderrTail)
	}
	// Spawn/setup failure (e.g. binary not found, fork error).
	return NewRunError(ErrInternal, e.scrub.Scrub(err.Error()))
}

// classifyStderr returns a provider-error code when the tail matches a known
// pattern, else "". Order matters: rate/quota before generic auth.
func classifyStderr(tail string) ErrorCode {
	t := strings.ToLower(tail)
	switch {
	case strings.Contains(t, "rate limit") || strings.Contains(t, "429") || strings.Contains(t, "too many requests"):
		return ErrRateLimited
	case strings.Contains(t, "quota") || strings.Contains(t, "billing") || strings.Contains(t, "insufficient") || strings.Contains(t, "credit balance"):
		return ErrQuotaExceeded
	case strings.Contains(t, "401") || strings.Contains(t, "403") ||
		strings.Contains(t, "authentication") || strings.Contains(t, "unauthorized") ||
		strings.Contains(t, "not logged in") || strings.Contains(t, "please run") ||
		strings.Contains(t, "auth login") || strings.Contains(t, "login status"):
		return ErrAuthExpired
	default:
		return ""
	}
}

// isProviderError reports whether code is a provider-specific classification
// worth preferring over a generic tool_failed when reparsing stdout.
func isProviderError(code ErrorCode) bool {
	switch code {
	case ErrAuthExpired, ErrRateLimited, ErrQuotaExceeded:
		return true
	default:
		return false
	}
}

func exitCode(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

// buildTools constructs the claude and codex Tool definitions bound to cfg.
func buildTools(cfg *config.Config, settingsPath string) map[string]*Tool {
	return map[string]*Tool{
		config.ToolClaude: {
			Name: config.ToolClaude,
			Bin:  cfg.ClaudeBin,
			Args: func(prompt, model, workdir, finalPath string) []string {
				return claudeArgs(cfg, settingsPath, prompt, model)
			},
			Env:   func(workdir, home, codexHome string) []string { return claudeEnv(cfg, workdir, home, codexHome) },
			Parse: parseClaude,
		},
		config.ToolCodex: {
			Name: config.ToolCodex,
			Bin:  cfg.CodexBin,
			Args: func(prompt, model, workdir, finalPath string) []string {
				return codexArgs(cfg, prompt, model, workdir, finalPath)
			},
			Env:   func(workdir, home, codexHome string) []string { return codexEnv(cfg, workdir, home, codexHome) },
			Parse: newCodexParser(cfg.MaxFinalBytes),
		},
	}
}

func claudeArgs(cfg *config.Config, settingsPath, prompt, model string) []string {
	var args []string
	// Bare mode skips OAuth/keychain reads; use only with API-key/helper auth.
	if cfg.ClaudeAuthMode == config.ClaudeAPIKey {
		args = append(args, "--bare")
	}
	args = append(args,
		"-p", prompt,
		"--output-format", "json",
		"--no-session-persistence",
		"--permission-mode", "bypassPermissions",
		"--max-turns", strconv.Itoa(cfg.ClaudeMaxTurns),
	)
	if settingsPath != "" {
		args = append(args, "--settings", settingsPath)
	}
	if model != "" {
		args = append(args, "--model", model)
	}
	return args
}

// codexArgs builds the non-interactive `codex exec` invocation. It deliberately
// omits --ask-for-approval: exec is non-interactive and defaults to no approval
// prompts, and that flag is not part of the documented exec surface.
func codexArgs(cfg *config.Config, prompt, model, workdir, finalPath string) []string {
	args := []string{
		"exec",
		"--cd", workdir,
		"--sandbox", "workspace-write",
		"--skip-git-repo-check",
		"--ephemeral",
		"--color", "never",
		"--output-last-message", finalPath,
	}
	if model != "" {
		args = append(args, "--model", model)
	}
	args = append(args, prompt)
	return args
}

func baseEnv(cfg *config.Config, workdir, home, codexHome string) []string {
	env := []string{
		"HOME=" + home,
		"CODEX_HOME=" + codexHome,
		"PATH=" + cfg.ChildPath,
		"LANG=C.UTF-8",
		"LC_ALL=C.UTF-8",
		"TMPDIR=" + workdir,
		"NO_COLOR=1",
	}
	// Pass through identity vars when present. They carry no secrets but are
	// required for the macOS login Keychain lookup (securityd keys off USER) so
	// subscription/oauth_volume auth works during local dev. On Linux they are
	// typically unset or benign and the CLIs read credentials from $HOME.
	for _, k := range []string{"USER", "LOGNAME"} {
		if v := os.Getenv(k); v != "" {
			env = append(env, k+"="+v)
		}
	}
	return env
}

func claudeEnv(cfg *config.Config, workdir, home, codexHome string) []string {
	env := baseEnv(cfg, workdir, home, codexHome)
	switch cfg.ClaudeAuthMode {
	case config.ClaudeAPIKey:
		env = append(env, "ANTHROPIC_API_KEY="+cfg.AnthropicAPIKey)
	case config.ClaudeOAuthToken:
		env = append(env, "CLAUDE_CODE_OAUTH_TOKEN="+cfg.ClaudeOAuthTok)
	}
	return env
}

func codexEnv(cfg *config.Config, workdir, home, codexHome string) []string {
	env := baseEnv(cfg, workdir, home, codexHome)
	switch cfg.CodexAuthMode {
	case config.CodexAPIKey:
		env = append(env, "CODEX_API_KEY="+cfg.CodexAPIKey)
	case config.CodexAccessToken:
		env = append(env, "CODEX_ACCESS_TOKEN="+cfg.CodexAccessTok)
	}
	return env
}

// cappedBuffer accumulates up to max bytes, then records that the cap was hit.
// stdout and stderr each get their own buffer written by a single os/exec
// goroutine, so no internal locking is required.
type cappedBuffer struct {
	buf bytes.Buffer
	max int64
	hit bool
}

func (w *cappedBuffer) Write(p []byte) (int, error) {
	if w.max > 0 && int64(w.buf.Len()+len(p)) > w.max {
		if remain := int(w.max) - w.buf.Len(); remain > 0 {
			_, _ = w.buf.Write(p[:remain])
		}
		w.hit = true
		return len(p), nil // absorb the rest so the child is not blocked
	}
	return w.buf.Write(p)
}

func (w *cappedBuffer) Bytes() []byte  { return w.buf.Bytes() }
func (w *cappedBuffer) String() string { return w.buf.String() }
