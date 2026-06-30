package gateway

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agent-gateway/internal/config"
)

// writeStub creates an executable shell stub and returns its path.
func writeStub(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
		t.Fatalf("write stub: %v", err)
	}
	return p
}

func testConfig(t *testing.T) *config.Config {
	t.Helper()
	root := t.TempDir()
	return &config.Config{
		WorkspaceRoot:      root,
		Home:               t.TempDir(),
		CodexHome:          t.TempDir(),
		ChildPath:          "/usr/bin:/bin",
		ClaudeAuthMode:     config.ClaudeOAuthVolume,
		CodexAuthMode:      config.CodexChatGPTVolume,
		ClaudeMaxTurns:     1,
		MaxStdoutBytes:     1 << 20,
		MaxStderrBytes:     1 << 16,
		MaxFinalBytes:      1 << 20,
		ClaudeSettingsPath: filepath.Join(root, "settings.json"),
	}
}

func newEngine(t *testing.T, cfg *config.Config) *Engine {
	t.Helper()
	e, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	return e
}

func TestClaudeHappyPathAndCleanup(t *testing.T) {
	cfg := testConfig(t)
	cfg.ClaudeBin = writeStub(t, t.TempDir(), "claude", "#!/bin/sh\n"+
		`printf '%s' '{"type":"result","is_error":false,"result":"hello world","total_cost_usd":0.0123,"usage":{"input_tokens":3,"output_tokens":5}}'`+"\n")
	e := newEngine(t, cfg)

	runID := NewRunID()
	res, rerr := e.Run(context.Background(), RunRequest{RunID: runID, Tool: config.ToolClaude, Prompt: "hi"})
	if rerr != nil {
		t.Fatalf("unexpected error: %v", rerr)
	}
	if res.Answer != "hello world" {
		t.Errorf("answer = %q", res.Answer)
	}
	if res.Usage == nil || res.Usage.InputTokens != 3 || res.Usage.OutputTokens != 5 || res.Usage.TotalCostUSD != 0.0123 {
		t.Errorf("usage = %+v", res.Usage)
	}
	if _, err := os.Stat(filepath.Join(cfg.WorkspaceRoot, runID)); !os.IsNotExist(err) {
		t.Errorf("workspace not cleaned up: stat err = %v", err)
	}
}

func TestClaudeInbandAuthError(t *testing.T) {
	cfg := testConfig(t)
	cfg.ClaudeBin = writeStub(t, t.TempDir(), "claude", "#!/bin/sh\n"+
		`printf '%s' '{"is_error":true,"api_error_status":401,"result":"please run claude auth login"}'`+"\n")
	e := newEngine(t, cfg)

	_, rerr := e.Run(context.Background(), RunRequest{RunID: NewRunID(), Tool: config.ToolClaude, Prompt: "hi"})
	if rerr == nil {
		t.Fatal("expected error")
	}
	if rerr.Code != ErrAuthExpired {
		t.Errorf("code = %s, want auth_expired", rerr.Code)
	}
}

func TestOutputTooLarge(t *testing.T) {
	cfg := testConfig(t)
	cfg.MaxStdoutBytes = 1024
	cfg.ClaudeBin = writeStub(t, t.TempDir(), "claude", "#!/bin/sh\nhead -c 5000 /dev/zero | tr '\\0' 'x'\n")
	e := newEngine(t, cfg)

	_, rerr := e.Run(context.Background(), RunRequest{RunID: NewRunID(), Tool: config.ToolClaude, Prompt: "hi"})
	if rerr == nil || rerr.Code != ErrOutputTooLarge {
		t.Fatalf("want output_too_large, got %v", rerr)
	}
}

// TestProcessGroupKillOnTimeout proves the whole process group is killed: the
// stub backgrounds a child that would create a marker after 2s, while the parent
// sleeps 30s. With an 800ms deadline, a correct group-kill stops the child before
// it can write the marker.
func TestProcessGroupKillOnTimeout(t *testing.T) {
	cfg := testConfig(t)
	cfg.ClaudeBin = writeStub(t, t.TempDir(), "claude", "#!/bin/sh\n"+
		`( sleep 2; : > "$TMPDIR/child.marker" ) &`+"\n"+
		"sleep 30\n")
	e := newEngine(t, cfg)

	runID := NewRunID()
	ctx, cancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, rerr := e.Run(ctx, RunRequest{RunID: runID, Tool: config.ToolClaude, Prompt: "hi", Retain: true})
	if rerr == nil || rerr.Code != ErrTimeout {
		t.Fatalf("want timeout, got %v", rerr)
	}
	if elapsed := time.Since(start); elapsed > 15*time.Second {
		t.Errorf("run took too long: %v", elapsed)
	}

	marker := filepath.Join(cfg.WorkspaceRoot, runID, "child.marker")
	time.Sleep(2500 * time.Millisecond) // longer than the child's 2s sleep
	if _, err := os.Stat(marker); err == nil {
		t.Errorf("child survived the kill: marker %s exists", marker)
	}
}

func TestChildEnvAllowlist(t *testing.T) {
	cfg := testConfig(t)
	t.Setenv("GW_LEAK_CANARY", "leaked-secret")
	cfg.ClaudeBin = writeStub(t, t.TempDir(), "claude", "#!/bin/sh\n"+
		`env > "$TMPDIR/env.dump"`+"\n"+
		`printf '%s' '{"is_error":false,"result":"ok"}'`+"\n")
	e := newEngine(t, cfg)

	runID := NewRunID()
	_, rerr := e.Run(context.Background(), RunRequest{RunID: runID, Tool: config.ToolClaude, Prompt: "hi", Retain: true})
	if rerr != nil {
		t.Fatalf("unexpected error: %v", rerr)
	}
	dump, err := os.ReadFile(filepath.Join(cfg.WorkspaceRoot, runID, "env.dump"))
	if err != nil {
		t.Fatalf("read env dump: %v", err)
	}
	env := string(dump)
	if strings.Contains(env, "GW_LEAK_CANARY") {
		t.Errorf("ambient env leaked to child:\n%s", env)
	}
	for _, want := range []string{"HOME=", "CODEX_HOME=", "TMPDIR=", "NO_COLOR=1"} {
		if !strings.Contains(env, want) {
			t.Errorf("missing %q in child env:\n%s", want, env)
		}
	}
}

func TestCodexFinalMessage(t *testing.T) {
	cfg := testConfig(t)
	cfg.CodexBin = writeStub(t, t.TempDir(), "codex", "#!/bin/sh\n"+
		"final=\"\"\n"+
		"while [ $# -gt 0 ]; do\n"+
		"  if [ \"$1\" = \"--output-last-message\" ]; then final=\"$2\"; fi\n"+
		"  shift\n"+
		"done\n"+
		"[ -n \"$final\" ] && printf '%s' 'codex final answer' > \"$final\"\n"+
		"printf '%s\\n' 'noisy stdout'\n")
	e := newEngine(t, cfg)

	res, rerr := e.Run(context.Background(), RunRequest{RunID: NewRunID(), Tool: config.ToolCodex, Prompt: "hi"})
	if rerr != nil {
		t.Fatalf("unexpected error: %v", rerr)
	}
	if res.Answer != "codex final answer" {
		t.Errorf("answer = %q, want final-message content", res.Answer)
	}
}

func TestToolFailedClassification(t *testing.T) {
	cfg := testConfig(t)
	cfg.CodexBin = writeStub(t, t.TempDir(), "codex", "#!/bin/sh\necho 'boom: something broke' >&2\nexit 3\n")
	e := newEngine(t, cfg)

	_, rerr := e.Run(context.Background(), RunRequest{RunID: NewRunID(), Tool: config.ToolCodex, Prompt: "hi"})
	if rerr == nil || rerr.Code != ErrToolFailed {
		t.Fatalf("want tool_failed, got %v", rerr)
	}
	if rerr.ExitCode != 3 {
		t.Errorf("exit code = %d, want 3", rerr.ExitCode)
	}
}

// TestClaudeNonZeroExitInbandAuth covers the real CLI behavior where claude exits
// 1 but writes a structured error to stdout with a null api_error_status.
func TestClaudeNonZeroExitInbandAuth(t *testing.T) {
	cfg := testConfig(t)
	cfg.ClaudeBin = writeStub(t, t.TempDir(), "claude", "#!/bin/sh\n"+
		`printf '%s' '{"is_error":true,"api_error_status":null,"result":"Not logged in · Please run /login"}'`+"\n"+
		"exit 1\n")
	e := newEngine(t, cfg)
	_, rerr := e.Run(context.Background(), RunRequest{RunID: NewRunID(), Tool: config.ToolClaude, Prompt: "hi"})
	if rerr == nil || rerr.Code != ErrAuthExpired {
		t.Fatalf("want auth_expired from exit-1 stdout JSON, got %v", rerr)
	}
	if rerr.ExitCode != 1 {
		t.Errorf("exit code = %d, want 1", rerr.ExitCode)
	}
}

// TestBaseEnvIdentityPassthrough guards the macOS Keychain fix: USER/LOGNAME must
// reach the child when set, and absent vars must not be injected.
func TestBaseEnvIdentityPassthrough(t *testing.T) {
	t.Setenv("USER", "tester")
	t.Setenv("LOGNAME", "")
	env := baseEnv(testConfig(t), t.TempDir(), "/h", "/h/.codex")
	var hasUser, hasEmptyLogname bool
	for _, kv := range env {
		if kv == "USER=tester" {
			hasUser = true
		}
		if kv == "LOGNAME=" {
			hasEmptyLogname = true
		}
	}
	if !hasUser {
		t.Errorf("USER not passed through: %v", env)
	}
	if hasEmptyLogname {
		t.Errorf("empty LOGNAME should not be injected: %v", env)
	}
}
