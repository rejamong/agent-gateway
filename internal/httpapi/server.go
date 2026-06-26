// Package httpapi is the thin HTTP front door. It validates and authenticates
// requests, applies size/time/concurrency limits, resolves tool+model, delegates
// to the gateway engine, and maps results to stable JSON. It knows nothing about
// provider-specific CLI flags.
package httpapi

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"agent-gateway/internal/config"
	"agent-gateway/internal/gateway"
)

// Server wires configuration, the execution engine, the concurrency limiter, and
// a cached readiness probe.
type Server struct {
	cfg     *config.Config
	engine  *gateway.Engine
	limiter *Limiter
	log     *slog.Logger

	readyMu     sync.Mutex
	readyAt     time.Time
	readyResult readyResult
	readyTTL    time.Duration
}

// New constructs a Server.
func New(cfg *config.Config, engine *gateway.Engine, log *slog.Logger) *Server {
	return &Server{
		cfg:      cfg,
		engine:   engine,
		limiter:  NewLimiter(cfg.MaxConcurrency, time.Duration(cfg.QueueTimeoutS)*time.Second),
		log:      log,
		readyTTL: 15 * time.Second,
	}
}

// Handler returns the configured router.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.handleInfo) // exact "/" only, not a catch-all
	mux.HandleFunc("GET /v1", s.handleInfo)
	mux.HandleFunc("POST /v1/runs", s.handleRun)
	mux.HandleFunc("POST /v1/ask", s.handleRun) // compatibility alias
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("GET /readyz", s.handleReadyz)
	return mux
}

type runRequestBody struct {
	Tool                 string `json:"tool"`
	Model                string `json:"model"`
	Prompt               string `json:"prompt"`
	Context              string `json:"context"`
	TimeoutSeconds       int    `json:"timeout_seconds"`
	DebugRetainWorkspace bool   `json:"debug_retain_workspace"`
}

type runResponse struct {
	RunID             string         `json:"run_id"`
	Tool              string         `json:"tool"`
	Model             string         `json:"model,omitempty"`
	Answer            string         `json:"answer"`
	Usage             *gateway.Usage `json:"usage,omitempty"`
	DurationMS        int64          `json:"duration_ms"`
	WorkspaceRetained bool           `json:"workspace_retained"`
}

type errorResponse struct {
	Error  string `json:"error"`
	Detail string `json:"detail,omitempty"`
	Tool   string `json:"tool,omitempty"`
	RunID  string `json:"run_id,omitempty"`
}

func (s *Server) handleRun(w http.ResponseWriter, r *http.Request) {
	runID := gateway.NewRunID()

	if !s.authOK(r) {
		s.writeErr(w, runID, "", gateway.NewRunError(gateway.ErrUnauthorized, "missing or invalid bearer token"))
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var body runRequestBody
	if err := dec.Decode(&body); err != nil {
		detail := "malformed JSON body"
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			detail = "request body exceeds MAX_BODY_BYTES"
		}
		s.writeErr(w, runID, "", gateway.NewRunError(gateway.ErrBadRequest, detail))
		return
	}

	if strings.TrimSpace(body.Prompt) == "" {
		s.writeErr(w, runID, "", gateway.NewRunError(gateway.ErrBadRequest, "prompt is required"))
		return
	}
	if int64(len(body.Prompt)) > s.cfg.MaxPromptBytes {
		s.writeErr(w, runID, "", gateway.NewRunError(gateway.ErrBadRequest, "prompt exceeds MAX_PROMPT_BYTES"))
		return
	}
	if int64(len(body.Context)) > s.cfg.MaxContextBytes {
		s.writeErr(w, runID, "", gateway.NewRunError(gateway.ErrBadRequest, "context exceeds MAX_CONTEXT_BYTES"))
		return
	}

	tool, rerr := resolveTool(s.cfg, body.Tool)
	if rerr != nil {
		s.writeErr(w, runID, "", rerr)
		return
	}
	model := resolveModel(s.cfg, tool, body.Model)

	timeoutS := body.TimeoutSeconds
	if timeoutS <= 0 {
		timeoutS = s.cfg.DefaultTimeoutS
	}
	if timeoutS > s.cfg.MaxTimeoutS {
		timeoutS = s.cfg.MaxTimeoutS
	}

	if rerr := s.limiter.Acquire(r.Context()); rerr != nil {
		s.writeErr(w, runID, tool, rerr)
		return
	}
	defer s.limiter.Release()

	ctx, cancel := context.WithTimeout(r.Context(), time.Duration(timeoutS)*time.Second)
	defer cancel()

	res, rerr := s.engine.Run(ctx, gateway.RunRequest{
		RunID:   runID,
		Tool:    tool,
		Model:   model,
		Prompt:  body.Prompt,
		Context: body.Context,
		Retain:  s.cfg.DebugRetainWorkspace || body.DebugRetainWorkspace,
	})
	if rerr != nil {
		s.writeErr(w, runID, tool, rerr)
		return
	}

	s.log.Info("run_ok",
		"run_id", res.RunID, "tool", res.Tool, "model", res.Model,
		"duration_ms", res.DurationMS, "answer_bytes", len(res.Answer),
		"workspace_retained", res.WorkspaceKept)

	s.writeJSON(w, http.StatusOK, runResponse{
		RunID:             res.RunID,
		Tool:              res.Tool,
		Model:             res.Model,
		Answer:            res.Answer,
		Usage:             res.Usage,
		DurationMS:        res.DurationMS,
		WorkspaceRetained: res.WorkspaceKept,
	})
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"status":"ok"}`))
}

// handleInfo serves the self-documenting API payload. It is unauthenticated and
// exposes only non-secret configuration.
func (s *Server) handleInfo(w http.ResponseWriter, r *http.Request) {
	s.writeJSON(w, http.StatusOK, buildAPIInfo(s.cfg, r.Host))
}

func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	res := s.checkReady(r.Context())
	status := http.StatusOK
	if !res.Ready {
		status = http.StatusServiceUnavailable
	}
	s.writeJSON(w, status, res)
}

// authOK enforces the optional bearer token using a constant-time comparison.
func (s *Server) authOK(r *http.Request) bool {
	if s.cfg.APIToken == "" {
		return true
	}
	const prefix = "Bearer "
	h := r.Header.Get("Authorization")
	if !strings.HasPrefix(h, prefix) {
		return false
	}
	got := strings.TrimSpace(h[len(prefix):])
	return subtle.ConstantTimeCompare([]byte(got), []byte(s.cfg.APIToken)) == 1
}

func (s *Server) writeErr(w http.ResponseWriter, runID, tool string, rerr *gateway.RunError) {
	status := httpStatus(rerr.Code)
	s.log.Info("run_err",
		"run_id", runID, "tool", tool, "error", string(rerr.Code),
		"status", status, "exit", rerr.ExitCode)
	s.writeJSON(w, status, errorResponse{
		Error:  string(rerr.Code),
		Detail: rerr.Detail,
		Tool:   tool,
		RunID:  runID,
	})
}

func (s *Server) writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

type readyResult struct {
	Ready            bool   `json:"ready"`
	WorkspaceWriteOK bool   `json:"workspace_writable"`
	ClaudeOK         bool   `json:"claude_version_ok"`
	CodexOK          bool   `json:"codex_version_ok"`
	CheckedAt        string `json:"checked_at"`
}

// checkReady returns a cached readiness result, refreshing it at most once per
// TTL. It spawns short `--version` commands and a workspace write probe, but
// never takes a run slot and never exposes secrets.
func (s *Server) checkReady(ctx context.Context) readyResult {
	s.readyMu.Lock()
	defer s.readyMu.Unlock()
	if time.Since(s.readyAt) < s.readyTTL && !s.readyAt.IsZero() {
		return s.readyResult
	}

	res := readyResult{CheckedAt: time.Now().UTC().Format(time.RFC3339)}
	res.WorkspaceWriteOK = workspaceWritable(s.cfg.WorkspaceRoot)
	res.ClaudeOK = versionOK(ctx, s.cfg.ClaudeBin)
	res.CodexOK = versionOK(ctx, s.cfg.CodexBin)
	res.Ready = res.WorkspaceWriteOK && res.ClaudeOK && res.CodexOK

	s.readyResult = res
	s.readyAt = time.Now()
	return res
}

func workspaceWritable(root string) bool {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return false
	}
	f, err := os.CreateTemp(root, ".readyz-*")
	if err != nil {
		return false
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return true
}

func versionOK(ctx context.Context, bin string) bool {
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return gateway.CheckVersion(cctx, bin) == nil
}
