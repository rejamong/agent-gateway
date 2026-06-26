// Package gateway is the execution engine: it builds explicit argv and a minimal
// environment per tool, runs the selected CLI in a short-lived workspace with a
// context deadline and process-group cleanup, captures bounded output, and parses
// a normalized result. It deliberately knows nothing about HTTP.
package gateway

// Usage is normalized token/cost accounting. Fields are best-effort: a tool may
// not report all of them for a given CLI version, so values are omitempty.
type Usage struct {
	InputTokens  int     `json:"input_tokens,omitempty"`
	OutputTokens int     `json:"output_tokens,omitempty"`
	TotalCostUSD float64 `json:"total_cost_usd,omitempty"`
}

// RunResult is the internal, tool-agnostic result of a single CLI invocation.
type RunResult struct {
	RunID         string
	Tool          string
	Model         string
	Answer        string
	Usage         *Usage
	DurationMS    int64
	ExitCode      int
	StderrTail    string // capped + scrubbed; populated on error or debug
	WorkspaceKept bool
}
