package httpapi

import (
	"context"
	"testing"
	"time"

	"agent-gateway/internal/config"
	"agent-gateway/internal/gateway"
)

func TestResolveTool(t *testing.T) {
	cfg := &config.Config{DefaultTool: config.ToolClaude}
	if tool, err := resolveTool(cfg, ""); err != nil || tool != config.ToolClaude {
		t.Errorf("default: %q %v", tool, err)
	}
	if tool, err := resolveTool(cfg, "codex"); err != nil || tool != config.ToolCodex {
		t.Errorf("explicit: %q %v", tool, err)
	}
	if _, err := resolveTool(cfg, "gpt"); err == nil || err.Code != gateway.ErrBadRequest {
		t.Errorf("unknown tool should be bad_request, got %v", err)
	}
}

func TestResolveModel(t *testing.T) {
	cfg := &config.Config{DefaultClaudeModel: "claude-default", DefaultCodexModel: "codex-default"}
	if m := resolveModel(cfg, config.ToolClaude, "explicit"); m != "explicit" {
		t.Errorf("request model should win, got %q", m)
	}
	if m := resolveModel(cfg, config.ToolClaude, ""); m != "claude-default" {
		t.Errorf("claude default, got %q", m)
	}
	if m := resolveModel(cfg, config.ToolCodex, ""); m != "codex-default" {
		t.Errorf("codex default, got %q", m)
	}
}

func TestLimiterOverloaded(t *testing.T) {
	l := NewLimiter(1, 40*time.Millisecond)
	if err := l.Acquire(context.Background()); err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	// No free slot: should time out as overloaded.
	if err := l.Acquire(context.Background()); err == nil || err.Code != gateway.ErrOverloaded {
		t.Fatalf("want overloaded, got %v", err)
	}
	l.Release()
	if err := l.Acquire(context.Background()); err != nil {
		t.Fatalf("acquire after release: %v", err)
	}
	l.Release()
}

func TestLimiterClientCancelled(t *testing.T) {
	l := NewLimiter(1, time.Second)
	_ = l.Acquire(context.Background())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := l.Acquire(ctx); err == nil || err.Code != gateway.ErrClientCancelled {
		t.Fatalf("want client_cancelled, got %v", err)
	}
	l.Release()
}
