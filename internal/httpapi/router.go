package httpapi

import (
	"agent-gateway/internal/config"
	"agent-gateway/internal/gateway"
)

// resolveTool returns the effective tool, defaulting from config and validating
// membership. An unknown tool is a client error.
func resolveTool(cfg *config.Config, reqTool string) (string, *gateway.RunError) {
	t := reqTool
	if t == "" {
		t = cfg.DefaultTool
	}
	switch t {
	case config.ToolClaude, config.ToolCodex:
		return t, nil
	default:
		return "", gateway.NewRunError(gateway.ErrBadRequest, "unknown tool: "+reqTool)
	}
}

// resolveModel returns the effective model: the request value when present, else
// the per-tool default, else "" so the CLI picks its own default. Model names
// pass through unvalidated by design (no allowlist).
func resolveModel(cfg *config.Config, tool, reqModel string) string {
	if reqModel != "" {
		return reqModel
	}
	switch tool {
	case config.ToolClaude:
		return cfg.DefaultClaudeModel
	case config.ToolCodex:
		return cfg.DefaultCodexModel
	default:
		return ""
	}
}
