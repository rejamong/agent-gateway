// Package config loads and validates all gateway configuration from the
// environment at startup. Secrets prefer *_FILE mounts over raw env vars; when a
// *_FILE is set its trimmed contents win over the corresponding plain variable.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// Auth mode constants.
const (
	ClaudeOAuthVolume = "oauth_volume"
	ClaudeOAuthToken  = "oauth_token"
	ClaudeAPIKey      = "api_key"

	CodexChatGPTVolume = "chatgpt_volume"
	CodexAccessToken   = "access_token"
	CodexAPIKey        = "api_key"

	ToolClaude = "claude"
	ToolCodex  = "codex"
)

// Config is the single source of runtime configuration.
type Config struct {
	ListenAddr           string
	DefaultTool          string
	DefaultTimeoutS      int
	MaxTimeoutS          int
	MaxConcurrency       int
	QueueTimeoutS        int
	WorkspaceRoot        string
	DebugRetainWorkspace bool
	ClaudeMaxTurns       int
	DefaultClaudeModel   string
	DefaultCodexModel    string
	ClaudeBin            string
	CodexBin             string
	ClaudeAuthMode       string
	CodexAuthMode        string

	Home      string
	CodexHome string
	ChildPath string

	// ClaudeSettingsPath is the absolute path to the gateway-owned Claude
	// settings JSON, generated at startup.
	ClaudeSettingsPath string

	// Secrets, resolved from *_FILE or plain env. Never logged.
	APIToken        string // optional HTTP bearer token
	AnthropicAPIKey string
	ClaudeOAuthTok  string
	CodexAPIKey     string
	CodexAccessTok  string

	// Byte caps.
	MaxBodyBytes    int64
	MaxPromptBytes  int64
	MaxContextBytes int64
	MaxStdoutBytes  int64
	MaxStderrBytes  int64
	MaxFinalBytes   int64
}

// Load reads configuration from the environment, applies defaults, resolves
// secrets, and validates the result.
func Load() (*Config, error) {
	home := envDefault("HOME", "/home/app")
	c := &Config{
		ListenAddr:           envDefault("LISTEN_ADDR", "127.0.0.1:8080"),
		DefaultTool:          envDefault("DEFAULT_TOOL", ToolClaude),
		DefaultTimeoutS:      envInt("DEFAULT_TIMEOUT_S", 300),
		MaxTimeoutS:          envInt("MAX_TIMEOUT_S", 1800),
		MaxConcurrency:       envInt("MAX_CONCURRENCY", 1),
		QueueTimeoutS:        envInt("QUEUE_TIMEOUT_S", 30),
		WorkspaceRoot:        envDefault("WORKSPACE_ROOT", "/tmp/agent"),
		DebugRetainWorkspace: envBool("DEBUG_RETAIN_WORKSPACE", false),
		ClaudeMaxTurns:       envInt("CLAUDE_MAX_TURNS", 12),
		DefaultClaudeModel:   os.Getenv("DEFAULT_CLAUDE_MODEL"),
		DefaultCodexModel:    os.Getenv("DEFAULT_CODEX_MODEL"),
		ClaudeBin:            envDefault("CLAUDE_BIN", "claude"),
		CodexBin:             envDefault("CODEX_BIN", "codex"),
		ClaudeAuthMode:       envDefault("CLAUDE_AUTH_MODE", ClaudeOAuthVolume),
		CodexAuthMode:        envDefault("CODEX_AUTH_MODE", CodexChatGPTVolume),
		Home:                 home,
		CodexHome:            envDefault("CODEX_HOME", home+"/.codex"),
		ChildPath:            envDefault("CHILD_PATH", "/usr/local/bin:/usr/bin:/bin"),
		ClaudeSettingsPath:   os.Getenv("CLAUDE_SETTINGS_PATH"),

		MaxBodyBytes:    envInt64("MAX_BODY_BYTES", 1<<20),
		MaxPromptBytes:  envInt64("MAX_PROMPT_BYTES", 262144),
		MaxContextBytes: envInt64("MAX_CONTEXT_BYTES", 1<<20),
		MaxStdoutBytes:  envInt64("MAX_STDOUT_BYTES", 2<<20),
		MaxStderrBytes:  envInt64("MAX_STDERR_BYTES", 262144),
		MaxFinalBytes:   envInt64("MAX_FINAL_BYTES", 2<<20),
	}

	var err error
	if c.APIToken, err = secret("API_TOKEN"); err != nil {
		return nil, err
	}
	if c.AnthropicAPIKey, err = secret("ANTHROPIC_API_KEY"); err != nil {
		return nil, err
	}
	if c.ClaudeOAuthTok, err = secret("CLAUDE_CODE_OAUTH_TOKEN"); err != nil {
		return nil, err
	}
	if c.CodexAPIKey, err = secret("CODEX_API_KEY"); err != nil {
		return nil, err
	}
	if c.CodexAccessTok, err = secret("CODEX_ACCESS_TOKEN"); err != nil {
		return nil, err
	}

	if err := c.validate(); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *Config) validate() error {
	switch c.DefaultTool {
	case ToolClaude, ToolCodex:
	default:
		return fmt.Errorf("DEFAULT_TOOL must be %q or %q, got %q", ToolClaude, ToolCodex, c.DefaultTool)
	}
	switch c.ClaudeAuthMode {
	case ClaudeOAuthVolume, ClaudeOAuthToken, ClaudeAPIKey:
	default:
		return fmt.Errorf("CLAUDE_AUTH_MODE invalid: %q", c.ClaudeAuthMode)
	}
	switch c.CodexAuthMode {
	case CodexChatGPTVolume, CodexAccessToken, CodexAPIKey:
	default:
		return fmt.Errorf("CODEX_AUTH_MODE invalid: %q", c.CodexAuthMode)
	}
	if c.ClaudeAuthMode == ClaudeAPIKey && c.AnthropicAPIKey == "" {
		return fmt.Errorf("CLAUDE_AUTH_MODE=api_key requires ANTHROPIC_API_KEY(_FILE)")
	}
	if c.ClaudeAuthMode == ClaudeOAuthToken && c.ClaudeOAuthTok == "" {
		return fmt.Errorf("CLAUDE_AUTH_MODE=oauth_token requires CLAUDE_CODE_OAUTH_TOKEN(_FILE)")
	}
	if c.CodexAuthMode == CodexAPIKey && c.CodexAPIKey == "" {
		return fmt.Errorf("CODEX_AUTH_MODE=api_key requires CODEX_API_KEY(_FILE)")
	}
	if c.CodexAuthMode == CodexAccessToken && c.CodexAccessTok == "" {
		return fmt.Errorf("CODEX_AUTH_MODE=access_token requires CODEX_ACCESS_TOKEN(_FILE)")
	}
	for _, f := range []struct {
		name string
		v    int
	}{
		{"DEFAULT_TIMEOUT_S", c.DefaultTimeoutS},
		{"MAX_TIMEOUT_S", c.MaxTimeoutS},
		{"MAX_CONCURRENCY", c.MaxConcurrency},
		{"QUEUE_TIMEOUT_S", c.QueueTimeoutS},
		{"CLAUDE_MAX_TURNS", c.ClaudeMaxTurns},
	} {
		if f.v <= 0 {
			return fmt.Errorf("%s must be > 0, got %d", f.name, f.v)
		}
	}
	if c.DefaultTimeoutS > c.MaxTimeoutS {
		return fmt.Errorf("DEFAULT_TIMEOUT_S (%d) exceeds MAX_TIMEOUT_S (%d)", c.DefaultTimeoutS, c.MaxTimeoutS)
	}
	for _, f := range []struct {
		name string
		v    int64
	}{
		{"MAX_BODY_BYTES", c.MaxBodyBytes},
		{"MAX_PROMPT_BYTES", c.MaxPromptBytes},
		{"MAX_STDOUT_BYTES", c.MaxStdoutBytes},
		{"MAX_STDERR_BYTES", c.MaxStderrBytes},
		{"MAX_FINAL_BYTES", c.MaxFinalBytes},
	} {
		if f.v <= 0 {
			return fmt.Errorf("%s must be > 0, got %d", f.name, f.v)
		}
	}
	return nil
}

// Secrets returns the secret values so the server can redact them from logs and
// error details without exposing the struct fields individually.
func (c *Config) Secrets() []string {
	var out []string
	for _, s := range []string{c.AnthropicAPIKey, c.ClaudeOAuthTok, c.CodexAPIKey, c.CodexAccessTok, c.APIToken} {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

// secret resolves name from name+"_FILE" (trimmed file contents) or the plain
// name env var. The file form wins when both are present.
func secret(name string) (string, error) {
	if path := os.Getenv(name + "_FILE"); path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("read %s_FILE (%s): %w", name, path, err)
		}
		return strings.TrimSpace(string(b)), nil
	}
	return os.Getenv(name), nil
}

func envDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func envInt64(key string, def int64) int64 {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
	}
	return def
}

func envBool(key string, def bool) bool {
	if v := os.Getenv(key); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return def
}
