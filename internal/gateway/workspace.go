package gateway

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// NewRunID returns a time-sortable, collision-resistant run identifier of the
// form run_<unixmillis_hex><random_hex>.
func NewRunID() string {
	var b [10]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("run_%011x%s", time.Now().UnixMilli(), hex.EncodeToString(b[:]))
}

// CreateWorkspace makes a fresh 0700 directory named runID under root and returns
// its absolute path. The parent root is created if missing.
func CreateWorkspace(root, runID string) (string, error) {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", fmt.Errorf("create workspace root: %w", err)
	}
	dir := filepath.Join(root, runID)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return "", fmt.Errorf("create workspace dir: %w", err)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return dir, nil
	}
	return abs, nil
}

// RemoveWorkspace deletes dir, first clearing any read-only bits the agent may
// have set so RemoveAll cannot be blocked by agent-created files.
func RemoveWorkspace(dir string) error {
	if dir == "" {
		return nil
	}
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		_ = os.Chmod(path, 0o700)
		return nil
	})
	return os.RemoveAll(dir)
}
