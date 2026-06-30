package gateway

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"agent-gateway/internal/config"
)

// homesRoot is the parent directory for per-run isolated credential homes. It is
// a SIBLING of the workspace root, never inside it: the Claude sandbox re-allows
// reads under WorkspaceRoot, so a per-run home placed there would expose its
// credential copy to the agent's own tools. Keeping it outside leaves it covered
// by the settings deny-list.
func homesRoot(cfg *config.Config) string {
	return filepath.Join(filepath.Dir(filepath.Clean(cfg.WorkspaceRoot)), "agent-homes")
}

// credCopy mirrors one credential file between the shared (mounted) store and a
// per-run home. writeBack files are persisted back when the CLI refreshes them.
type credCopy struct {
	canonical string
	perRun    string
	writeBack bool
	fresher   func(perRun, canonical []byte) bool // perRun strictly newer than canonical?
}

func (e *Engine) credCopies(runHome, runCodexHome string) []credCopy {
	cfg := e.cfg
	return []credCopy{
		{
			canonical: filepath.Join(cfg.Home, ".claude", ".credentials.json"),
			perRun:    filepath.Join(runHome, ".claude", ".credentials.json"),
			writeBack: true,
			fresher:   claudeCredFresher,
		},
		{
			canonical: filepath.Join(cfg.Home, ".claude.json"),
			perRun:    filepath.Join(runHome, ".claude.json"),
		},
		{
			canonical: filepath.Join(cfg.CodexHome, "auth.json"),
			perRun:    filepath.Join(runCodexHome, "auth.json"),
			writeBack: true,
			fresher:   codexCredFresher,
		},
		{
			canonical: filepath.Join(cfg.CodexHome, "config.toml"),
			perRun:    filepath.Join(runCodexHome, "config.toml"),
		},
	}
}

// seedRunHome creates the per-run home directories and copies the canonical
// credential files into them, returning the sha256 of each write-back file's
// seeded content for later change detection. Best-effort: absent canonical files
// (e.g. api-key / oauth-token auth modes) are simply skipped.
func (e *Engine) seedRunHome(runHome, runCodexHome string) (map[string][32]byte, error) {
	for _, d := range []string{filepath.Join(runHome, ".claude"), runCodexHome} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			_ = RemoveWorkspace(runHome)
			return nil, fmt.Errorf("create run home: %w", err)
		}
	}
	snap := make(map[string][32]byte)
	e.credMu.RLock()
	defer e.credMu.RUnlock()
	for _, c := range e.credCopies(runHome, runCodexHome) {
		data, err := os.ReadFile(c.canonical)
		if err != nil {
			continue // nothing to seed for this file
		}
		if err := atomicWrite(c.perRun, data, 0o600); err != nil {
			_ = RemoveWorkspace(runHome)
			return nil, fmt.Errorf("seed credential: %w", err)
		}
		if c.writeBack {
			snap[c.canonical] = sha256.Sum256(data)
		}
	}
	return snap, nil
}

// writeBackCreds persists credential files that the CLI refreshed during the run
// back to the shared store. It is newest-wins and never regresses a credential a
// concurrent run already refreshed, and is a no-op when nothing changed. All
// canonical writes are serialized and atomic, so the shared files are never torn.
func (e *Engine) writeBackCreds(runHome, runCodexHome string, snap map[string][32]byte) {
	for _, c := range e.credCopies(runHome, runCodexHome) {
		if !c.writeBack {
			continue
		}
		cur, err := os.ReadFile(c.perRun)
		if err != nil {
			continue
		}
		seeded, hadSeed := snap[c.canonical]
		if hadSeed && sha256.Sum256(cur) == seeded {
			continue // CLI did not modify it: no refresh happened
		}
		e.credMu.Lock()
		canon, cerr := os.ReadFile(c.canonical)
		switch {
		case cerr != nil:
			// canonical missing: restore our copy
			_ = atomicWrite(c.canonical, cur, 0o600)
		case hadSeed && sha256.Sum256(canon) == seeded:
			// canonical untouched since seed: safe to persist our refresh
			_ = atomicWrite(c.canonical, cur, 0o600)
		case c.fresher != nil && c.fresher(cur, canon):
			// a concurrent run already refreshed; keep whichever is newer
			_ = atomicWrite(c.canonical, cur, 0o600)
		}
		e.credMu.Unlock()
	}
}

// atomicWrite writes data to a temp file in the destination directory and renames
// it into place, so readers never observe a partially written credential file.
func atomicWrite(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".cred-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// claudeCredFresher reports whether a's OAuth expiry is later than b's.
func claudeCredFresher(a, b []byte) bool { return claudeExpiresAt(a) > claudeExpiresAt(b) }

func claudeExpiresAt(data []byte) int64 {
	var v struct {
		ClaudeAiOauth struct {
			ExpiresAt int64 `json:"expiresAt"`
		} `json:"claudeAiOauth"`
	}
	if json.Unmarshal(data, &v) != nil {
		return -1
	}
	return v.ClaudeAiOauth.ExpiresAt
}

// codexCredFresher reports whether a's last_refresh is later than b's. When a has
// no parseable timestamp it is treated as not-newer (avoid clobbering); when only
// b lacks one, a wins.
func codexCredFresher(a, b []byte) bool {
	at, aok := codexLastRefresh(a)
	if !aok {
		return false
	}
	bt, bok := codexLastRefresh(b)
	if !bok {
		return true
	}
	return at.After(bt)
}

func codexLastRefresh(data []byte) (time.Time, bool) {
	var v struct {
		LastRefresh string `json:"last_refresh"`
	}
	if json.Unmarshal(data, &v) != nil || v.LastRefresh == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, v.LastRefresh)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}
