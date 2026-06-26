package config

import (
	"os"
	"path/filepath"
	"testing"
)

// clearEnv unsets every variable Load reads so tests start from a known state.
func clearEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"LISTEN_ADDR", "DEFAULT_TOOL", "DEFAULT_TIMEOUT_S", "MAX_TIMEOUT_S",
		"MAX_CONCURRENCY", "QUEUE_TIMEOUT_S", "WORKSPACE_ROOT", "DEBUG_RETAIN_WORKSPACE",
		"CLAUDE_MAX_TURNS", "DEFAULT_CLAUDE_MODEL", "DEFAULT_CODEX_MODEL", "CLAUDE_BIN",
		"CODEX_BIN", "CLAUDE_AUTH_MODE", "CODEX_AUTH_MODE", "HOME", "CODEX_HOME", "CHILD_PATH",
		"CLAUDE_SETTINGS_PATH", "API_TOKEN", "API_TOKEN_FILE", "ANTHROPIC_API_KEY",
		"ANTHROPIC_API_KEY_FILE", "CLAUDE_CODE_OAUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN_FILE",
		"CODEX_API_KEY", "CODEX_API_KEY_FILE", "CODEX_ACCESS_TOKEN", "CODEX_ACCESS_TOKEN_FILE",
		"MAX_BODY_BYTES", "MAX_PROMPT_BYTES", "MAX_CONTEXT_BYTES", "MAX_STDOUT_BYTES",
		"MAX_STDERR_BYTES", "MAX_FINAL_BYTES",
	} {
		t.Setenv(k, "") // ensure key exists then blank; Setenv restores on cleanup
		os.Unsetenv(k)
	}
}

func TestLoadDefaults(t *testing.T) {
	clearEnv(t)
	c, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.DefaultTool != ToolClaude {
		t.Errorf("DefaultTool = %q", c.DefaultTool)
	}
	if c.MaxConcurrency != 1 || c.DefaultTimeoutS != 300 || c.MaxTimeoutS != 1800 {
		t.Errorf("unexpected defaults: %+v", c)
	}
	if c.ClaudeAuthMode != ClaudeOAuthVolume || c.CodexAuthMode != CodexChatGPTVolume {
		t.Errorf("auth mode defaults wrong: %q %q", c.ClaudeAuthMode, c.CodexAuthMode)
	}
}

func TestSecretFilePrecedence(t *testing.T) {
	clearEnv(t)
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	if err := os.WriteFile(tokenFile, []byte("  file-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("API_TOKEN", "env-token")
	t.Setenv("API_TOKEN_FILE", tokenFile)

	c, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.APIToken != "file-token" {
		t.Errorf("APIToken = %q, want trimmed file contents to win", c.APIToken)
	}
}

func TestValidateRejectsBadTool(t *testing.T) {
	clearEnv(t)
	t.Setenv("DEFAULT_TOOL", "gpt")
	if _, err := Load(); err == nil {
		t.Fatal("expected error for invalid DEFAULT_TOOL")
	}
}

func TestValidateAPIKeyModeRequiresKey(t *testing.T) {
	clearEnv(t)
	t.Setenv("CLAUDE_AUTH_MODE", "api_key")
	if _, err := Load(); err == nil {
		t.Fatal("expected error: api_key mode without ANTHROPIC_API_KEY")
	}
	t.Setenv("ANTHROPIC_API_KEY", "sk-test")
	if _, err := Load(); err != nil {
		t.Fatalf("unexpected error once key set: %v", err)
	}
}

func TestSecretsRedactionList(t *testing.T) {
	clearEnv(t)
	t.Setenv("CODEX_AUTH_MODE", "api_key")
	t.Setenv("CODEX_API_KEY", "codex-secret")
	c, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	found := false
	for _, s := range c.Secrets() {
		if s == "codex-secret" {
			found = true
		}
	}
	if !found {
		t.Error("Secrets() should include the codex key for log scrubbing")
	}
}
