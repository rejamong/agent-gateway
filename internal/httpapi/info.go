package httpapi

import (
	"net/http"

	"agent-gateway/internal/config"
	"agent-gateway/internal/gateway"
)

// apiInfo is the self-documenting payload returned by GET / and GET /v1. It
// exposes usage, current (non-secret) configuration, and the request/response
// contract so a client can discover everything it needs without external docs.
type apiInfo struct {
	Name           string            `json:"name"`
	Description    string            `json:"description"`
	APIVersion     string            `json:"api_version"`
	Tools          []string          `json:"tools"`
	DefaultTool    string            `json:"default_tool"`
	DefaultModels  map[string]string `json:"default_models"`
	Auth           apiAuthInfo       `json:"auth"`
	Limits         apiLimits         `json:"limits"`
	Endpoints      []apiEndpoint     `json:"endpoints"`
	RequestSchema  map[string]string `json:"request_schema"`
	ResponseSchema map[string]string `json:"response_schema"`
	ErrorCodes     map[string]int    `json:"error_codes"`
	Example        apiExample        `json:"example"`
}

type apiAuthInfo struct {
	Required bool   `json:"required"`
	Scheme   string `json:"scheme"`
	Header   string `json:"header"`
}

type apiLimits struct {
	MaxConcurrency  int   `json:"max_concurrency"`
	DefaultTimeoutS int   `json:"default_timeout_s"`
	MaxTimeoutS     int   `json:"max_timeout_s"`
	QueueTimeoutS   int   `json:"queue_timeout_s"`
	MaxBodyBytes    int64 `json:"max_body_bytes"`
	MaxPromptBytes  int64 `json:"max_prompt_bytes"`
	MaxContextBytes int64 `json:"max_context_bytes"`
}

type apiEndpoint struct {
	Method  string `json:"method"`
	Path    string `json:"path"`
	Auth    bool   `json:"auth"`
	Summary string `json:"summary"`
}

type apiExample struct {
	Curl string `json:"curl"`
}

// allErrorCodes lists every classification the gateway can return, so the info
// payload's error_codes map is derived from the live httpStatus mapping and can
// never drift from it.
var allErrorCodes = []gateway.ErrorCode{
	gateway.ErrBadRequest,
	gateway.ErrUnauthorized,
	gateway.ErrAuthExpired,
	gateway.ErrRateLimited,
	gateway.ErrQuotaExceeded,
	gateway.ErrTimeout,
	gateway.ErrOverloaded,
	gateway.ErrOutputTooLarge,
	gateway.ErrClientCancelled,
	gateway.ErrToolFailed,
	gateway.ErrInternal,
}

// buildAPIInfo assembles the discovery payload from current configuration. host
// is the request's Host header so the example URL matches how the client
// reached the service. It exposes no secrets.
func buildAPIInfo(cfg *config.Config, host string) apiInfo {
	if host == "" {
		host = cfg.ListenAddr
	}
	codes := make(map[string]int, len(allErrorCodes))
	for _, c := range allErrorCodes {
		codes[string(c)] = httpStatus(c)
	}
	return apiInfo{
		Name:        "agent-gateway",
		Description: "Single-user HTTP gateway over the Claude Code and Codex CLIs.",
		APIVersion:  "v1",
		Tools:       []string{config.ToolClaude, config.ToolCodex},
		DefaultTool: cfg.DefaultTool,
		DefaultModels: map[string]string{
			config.ToolClaude: cfg.DefaultClaudeModel,
			config.ToolCodex:  cfg.DefaultCodexModel,
		},
		Auth: apiAuthInfo{
			Required: cfg.APIToken != "",
			Scheme:   "Bearer",
			Header:   "Authorization: Bearer <token>",
		},
		Limits: apiLimits{
			MaxConcurrency:  cfg.MaxConcurrency,
			DefaultTimeoutS: cfg.DefaultTimeoutS,
			MaxTimeoutS:     cfg.MaxTimeoutS,
			QueueTimeoutS:   cfg.QueueTimeoutS,
			MaxBodyBytes:    cfg.MaxBodyBytes,
			MaxPromptBytes:  cfg.MaxPromptBytes,
			MaxContextBytes: cfg.MaxContextBytes,
		},
		Endpoints: []apiEndpoint{
			{Method: http.MethodGet, Path: "/", Auth: false, Summary: "This API info"},
			{Method: http.MethodGet, Path: "/v1", Auth: false, Summary: "This API info"},
			{Method: http.MethodGet, Path: "/healthz", Auth: false, Summary: "Liveness probe"},
			{Method: http.MethodGet, Path: "/readyz", Auth: false, Summary: "Readiness probe (CLI versions + workspace)"},
			{Method: http.MethodPost, Path: "/v1/runs", Auth: cfg.APIToken != "", Summary: "Run a prompt through a tool"},
			{Method: http.MethodPost, Path: "/v1/ask", Auth: cfg.APIToken != "", Summary: "Compatibility alias for /v1/runs"},
		},
		RequestSchema: map[string]string{
			"tool":                   "string, optional: \"claude\"|\"codex\" (defaults to default_tool)",
			"model":                  "string, optional (defaults to default_models[tool], else CLI default)",
			"prompt":                 "string, required, non-empty",
			"context":                "string, optional: piped to the CLI as stdin context",
			"timeout_seconds":        "int, optional: clamped to [1, max_timeout_s]",
			"debug_retain_workspace": "bool, optional: keep the scratch workspace",
		},
		ResponseSchema: map[string]string{
			"run_id":             "string",
			"tool":               "string",
			"model":              "string (omitted when empty)",
			"answer":             "string",
			"usage":              "object (omitted when unavailable; Claude only in v1)",
			"duration_ms":        "int",
			"workspace_retained": "bool",
		},
		ErrorCodes: codes,
		Example: apiExample{
			Curl: "curl -X POST http://" + host + "/v1/runs " +
				"-H 'Authorization: Bearer <token>' " +
				"-H 'content-type: application/json' " +
				"-d '{\"tool\":\"claude\",\"prompt\":\"Reply with exactly: PONG\"}'",
		},
	}
}
