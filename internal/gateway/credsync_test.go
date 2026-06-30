package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"agent-gateway/internal/config"
)

func claudeCred(exp int64) []byte {
	return []byte(fmt.Sprintf(`{"claudeAiOauth":{"expiresAt":%d,"accessToken":"t"}}`, exp))
}

func writeFileT(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func readExpiresAt(t *testing.T, path string) int64 {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var v struct {
		ClaudeAiOauth struct {
			ExpiresAt int64 `json:"expiresAt"`
		} `json:"claudeAiOauth"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("canonical credential is not valid JSON (corruption!): %v\n%s", err, b)
	}
	return v.ClaudeAiOauth.ExpiresAt
}

// TestConcurrentRunsIsolateCredentials proves N concurrent runs each read their
// own seeded credential (isolation), that a simulated token refresh is persisted
// back to the shared store, and that the shared file is never corrupted.
func TestConcurrentRunsIsolateCredentials(t *testing.T) {
	cfg := testConfig(t)
	canonical := filepath.Join(cfg.Home, ".claude", ".credentials.json")
	writeFileT(t, canonical, claudeCred(1000))

	// Stub asserts it sees the seeded value, then "refreshes" to a newer one.
	cfg.ClaudeBin = writeStub(t, t.TempDir(), "claude", "#!/bin/sh\n"+
		`cred="$HOME/.claude/.credentials.json"`+"\n"+
		`grep -q '"expiresAt":1000' "$cred" || { echo "bad seed: $(cat "$cred" 2>&1)" >&2; exit 9; }`+"\n"+
		`printf '%s' '{"claudeAiOauth":{"expiresAt":2000,"accessToken":"refreshed"}}' > "$cred"`+"\n"+
		`printf '%s' '{"type":"result","is_error":false,"result":"ok","usage":{"input_tokens":1,"output_tokens":1}}'`+"\n")
	e := newEngine(t, cfg)

	const n = 8
	var wg sync.WaitGroup
	errs := make([]*RunError, n)
	answers := make([]string, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			res, rerr := e.Run(context.Background(), RunRequest{RunID: NewRunID(), Tool: config.ToolClaude, Prompt: "hi"})
			errs[i] = rerr
			if rerr == nil {
				answers[i] = res.Answer
			}
		}(i)
	}
	wg.Wait()

	for i := 0; i < n; i++ {
		if errs[i] != nil {
			t.Fatalf("run %d failed (isolation/seed broken): %v", i, errs[i])
		}
		if answers[i] != "ok" {
			t.Errorf("run %d answer = %q", i, answers[i])
		}
	}
	// Refresh persisted, newest value wins, and the file is valid JSON.
	if got := readExpiresAt(t, canonical); got != 2000 {
		t.Errorf("canonical expiresAt = %d, want 2000 (refresh not persisted)", got)
	}
	// No per-run home leaked.
	if entries, err := os.ReadDir(e.homesRoot); err == nil && len(entries) != 0 {
		t.Errorf("per-run homes leaked: %d left in %s", len(entries), e.homesRoot)
	}
}

// TestWriteBackCredsFreshnessGuard checks change detection, newest-wins, and
// non-regression of the credential write-back.
func TestWriteBackCredsFreshnessGuard(t *testing.T) {
	cases := []struct {
		name             string
		seeded           int64 // value seeded into the per-run home (= canonical at seed)
		perRunNow        int64 // value the per-run file holds after the run
		canonicalNow     int64 // value the shared file holds now (maybe changed by a peer)
		wantCanonicalEnd int64
	}{
		{"unchanged-skip", 1000, 1000, 1000, 1000},
		{"changed-canonical-stale-write", 1000, 2000, 1000, 2000},
		{"changed-canonical-newer-no-regress", 1000, 2000, 3000, 3000},
		{"changed-canonical-older-write", 1000, 2000, 1500, 2000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig(t)
			e := newEngine(t, cfg)
			runHome := t.TempDir()
			runCodexHome := filepath.Join(runHome, ".codex")

			canonical := filepath.Join(cfg.Home, ".claude", ".credentials.json")
			perRun := filepath.Join(runHome, ".claude", ".credentials.json")
			writeFileT(t, canonical, claudeCred(tc.canonicalNow))
			writeFileT(t, perRun, claudeCred(tc.perRunNow))
			snap := map[string][32]byte{canonical: sha256.Sum256(claudeCred(tc.seeded))}

			e.writeBackCreds(runHome, runCodexHome, snap)

			if got := readExpiresAt(t, canonical); got != tc.wantCanonicalEnd {
				t.Errorf("canonical expiresAt = %d, want %d", got, tc.wantCanonicalEnd)
			}
		})
	}
}

func TestCodexCredFresher(t *testing.T) {
	older := []byte(`{"last_refresh":"2026-06-01T00:00:00Z"}`)
	newer := []byte(`{"last_refresh":"2026-06-02T00:00:00Z"}`)
	if !codexCredFresher(newer, older) {
		t.Error("newer should be fresher than older")
	}
	if codexCredFresher(older, newer) {
		t.Error("older must not be fresher than newer")
	}
	if codexCredFresher([]byte(`{}`), newer) {
		t.Error("missing timestamp must not be treated as fresher")
	}
}
