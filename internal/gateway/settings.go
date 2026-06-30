package gateway

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"agent-gateway/internal/config"
)

// Gateway-owned Claude settings. permissions.deny is the load-bearing control:
// it is honored in every permission mode including bypassPermissions, and unlike
// the sandbox it also governs the built-in Read/Edit tools. The sandbox block is
// defense-in-depth for shelled-out Bash commands and requires Claude Code
// >= 2.1.187 for the credentials sub-block.
type claudeSettings struct {
	Permissions claudePermissions `json:"permissions"`
	Sandbox     claudeSandbox     `json:"sandbox"`
}

type claudePermissions struct {
	Deny []string `json:"deny"`
}

type claudeSandbox struct {
	Enabled                  bool                    `json:"enabled"`
	FailIfUnavailable        bool                    `json:"failIfUnavailable"`
	AllowUnsandboxedCommands bool                    `json:"allowUnsandboxedCommands"`
	Filesystem               claudeSandboxFilesystem `json:"filesystem"`
	Credentials              claudeSandboxCreds      `json:"credentials"`
}

type claudeSandboxFilesystem struct {
	DenyRead  []string `json:"denyRead"`
	AllowRead []string `json:"allowRead"`
}

type claudeSandboxCreds struct {
	Files   []claudeCredFile   `json:"files"`
	EnvVars []claudeCredEnvVar `json:"envVars"`
}

type claudeCredFile struct {
	Path string `json:"path"`
	Mode string `json:"mode"`
}

type claudeCredEnvVar struct {
	Name string `json:"name"`
	Mode string `json:"mode"`
}

// buildClaudeSettings produces the settings document. Home is denied for reads at
// the sandbox level; the workspace root is re-allowed so sandboxed Bash can work
// inside the per-run scratch dir.
func buildClaudeSettings(cfg *config.Config) claudeSettings {
	home := cfg.Home
	hr := homesRoot(cfg)
	return claudeSettings{
		Permissions: claudePermissions{
			Deny: []string{
				"Read(" + home + "/.claude/**)",
				"Read(" + hr + "/**)",
				"Read(" + home + "/.claude.json)",
				"Read(" + home + "/.codex/**)",
				"Read(" + home + "/.ssh/**)",
				"Read(" + home + "/.aws/**)",
				"Read(/run/secrets/**)",
				"Read(/proc/**)",
			},
		},
		Sandbox: claudeSandbox{
			Enabled:                  true,
			FailIfUnavailable:        true,
			AllowUnsandboxedCommands: false,
			Filesystem: claudeSandboxFilesystem{
				DenyRead:  []string{home + "/", hr + "/"},
				AllowRead: []string{cfg.WorkspaceRoot},
			},
			Credentials: claudeSandboxCreds{
				Files: []claudeCredFile{
					{Path: home + "/.claude/.credentials.json", Mode: "deny"},
					{Path: home + "/.claude.json", Mode: "deny"},
					{Path: cfg.CodexHome + "/auth.json", Mode: "deny"},
					{Path: home + "/.ssh", Mode: "deny"},
					{Path: home + "/.aws", Mode: "deny"},
				},
				EnvVars: []claudeCredEnvVar{
					{Name: "ANTHROPIC_API_KEY", Mode: "deny"},
					{Name: "ANTHROPIC_AUTH_TOKEN", Mode: "deny"},
					{Name: "CLAUDE_CODE_OAUTH_TOKEN", Mode: "deny"},
					{Name: "CODEX_API_KEY", Mode: "deny"},
					{Name: "OPENAI_API_KEY", Mode: "deny"},
					{Name: "API_TOKEN", Mode: "deny"},
				},
			},
		},
	}
}

// WriteClaudeSettings marshals the gateway settings to an absolute file and
// returns its path. When cfg.ClaudeSettingsPath is empty it writes under dir.
func WriteClaudeSettings(cfg *config.Config, dir string) (string, error) {
	path := cfg.ClaudeSettingsPath
	if path == "" {
		path = filepath.Join(dir, "claude-settings.json")
	}
	if !filepath.IsAbs(path) {
		abs, err := filepath.Abs(path)
		if err == nil {
			path = abs
		}
	}
	b, err := json.MarshalIndent(buildClaudeSettings(cfg), "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal claude settings: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", fmt.Errorf("mkdir for claude settings: %w", err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		return "", fmt.Errorf("write claude settings: %w", err)
	}
	return path, nil
}
