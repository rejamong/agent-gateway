package httpapi

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"agent-gateway/internal/config"
	"agent-gateway/internal/gateway"
)

func newTestServer(t *testing.T, apiToken string) (*httptest.Server, *config.Config) {
	t.Helper()
	root := t.TempDir()
	binDir := t.TempDir()
	claude := filepath.Join(binDir, "claude")
	script := "#!/bin/sh\n" +
		`printf '%s' '{"type":"result","is_error":false,"result":"stub answer","total_cost_usd":0.01,"usage":{"input_tokens":1,"output_tokens":2}}'` + "\n"
	if err := os.WriteFile(claude, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		DefaultTool:        config.ToolClaude,
		DefaultTimeoutS:    30,
		MaxTimeoutS:        60,
		MaxConcurrency:     2,
		QueueTimeoutS:      2,
		WorkspaceRoot:      root,
		Home:               t.TempDir(),
		CodexHome:          t.TempDir(),
		ChildPath:          "/usr/bin:/bin",
		ClaudeAuthMode:     config.ClaudeOAuthVolume,
		CodexAuthMode:      config.CodexChatGPTVolume,
		ClaudeMaxTurns:     1,
		ClaudeBin:          claude,
		CodexBin:           filepath.Join(binDir, "codex-absent"),
		APIToken:           apiToken,
		ClaudeSettingsPath: filepath.Join(root, "settings.json"),
		MaxBodyBytes:       1 << 20,
		MaxPromptBytes:     1 << 18,
		MaxContextBytes:    1 << 20,
		MaxStdoutBytes:     1 << 20,
		MaxStderrBytes:     1 << 16,
		MaxFinalBytes:      1 << 20,
	}
	engine, err := gateway.NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ts := httptest.NewServer(New(cfg, engine, log).Handler())
	t.Cleanup(ts.Close)
	return ts, cfg
}

func post(t *testing.T, ts *httptest.Server, body, token string) (*http.Response, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/runs", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	var m map[string]any
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	_ = json.Unmarshal(b, &m)
	return resp, m
}

func TestServerHappyPath(t *testing.T) {
	ts, _ := newTestServer(t, "")
	resp, m := post(t, ts, `{"tool":"claude","prompt":"hello"}`, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, body = %v", resp.StatusCode, m)
	}
	if m["answer"] != "stub answer" {
		t.Errorf("answer = %v", m["answer"])
	}
	if m["run_id"] == nil || m["run_id"] == "" {
		t.Errorf("missing run_id: %v", m)
	}
}

func TestServerMissingPrompt(t *testing.T) {
	ts, _ := newTestServer(t, "")
	resp, m := post(t, ts, `{"tool":"claude"}`, "")
	if resp.StatusCode != http.StatusBadRequest || m["error"] != "bad_request" {
		t.Fatalf("status=%d body=%v", resp.StatusCode, m)
	}
}

func TestServerUnknownTool(t *testing.T) {
	ts, _ := newTestServer(t, "")
	resp, m := post(t, ts, `{"tool":"gpt","prompt":"x"}`, "")
	if resp.StatusCode != http.StatusBadRequest || m["error"] != "bad_request" {
		t.Fatalf("status=%d body=%v", resp.StatusCode, m)
	}
}

func TestServerUnknownFieldRejected(t *testing.T) {
	ts, _ := newTestServer(t, "")
	resp, m := post(t, ts, `{"prompt":"x","promt":"typo"}`, "")
	if resp.StatusCode != http.StatusBadRequest || m["error"] != "bad_request" {
		t.Fatalf("status=%d body=%v", resp.StatusCode, m)
	}
}

func TestServerBearerAuth(t *testing.T) {
	ts, _ := newTestServer(t, "s3cret")
	// Missing token.
	if resp, m := post(t, ts, `{"prompt":"x"}`, ""); resp.StatusCode != http.StatusUnauthorized || m["error"] != "unauthorized" {
		t.Fatalf("missing token: status=%d body=%v", resp.StatusCode, m)
	}
	// Wrong token.
	if resp, _ := post(t, ts, `{"prompt":"x"}`, "nope"); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong token status=%d", resp.StatusCode)
	}
	// Correct token.
	if resp, m := post(t, ts, `{"prompt":"x"}`, "s3cret"); resp.StatusCode != http.StatusOK {
		t.Fatalf("correct token: status=%d body=%v", resp.StatusCode, m)
	}
}

func TestHealthz(t *testing.T) {
	ts, _ := newTestServer(t, "")
	resp, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("healthz status = %d", resp.StatusCode)
	}
}

func TestInfoEndpoint(t *testing.T) {
	ts, _ := newTestServer(t, "secret")
	for _, path := range []string{"/", "/v1"} {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		var info map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s status = %d", path, resp.StatusCode)
		}
		if info["name"] != "agent-gateway" {
			t.Errorf("%s name = %v", path, info["name"])
		}
		tools, _ := info["tools"].([]any)
		if len(tools) != 2 {
			t.Errorf("%s tools = %v", path, info["tools"])
		}
		codes, _ := info["error_codes"].(map[string]any)
		if codes["auth_expired"] != float64(401) || codes["tool_failed"] != float64(502) {
			t.Errorf("%s error_codes mapping wrong: %v", path, codes)
		}
		auth, _ := info["auth"].(map[string]any)
		if auth["required"] != true {
			t.Errorf("%s auth.required should be true when token set: %v", path, auth)
		}
	}
	// Info must not require auth even when a token is configured.
	resp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("info should be unauthenticated, got %d", resp.StatusCode)
	}
}
