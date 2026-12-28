// Package testutil provides fixtures for isolated connector tests.
package testutil

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// HookWorkspace models the executor's per-request confirmations for a direct
// invocation of the embedded file script in a fresh test directory.
func HookWorkspace(t *testing.T) string {
	t.Helper()
	home, operation := t.TempDir(), uuid.NewString()
	dir := filepath.Join(home, ".orpheus", "hooks", operation)
	workspace := filepath.Join(home, "workspace")
	for _, path := range []string{dir, workspace} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("ORPHEUS_HOOK_OPERATION_ID", operation)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		previous := ""
		for {
			select {
			case <-t.Context().Done():
				return
			case <-ticker.C:
				raw, err := os.ReadFile(filepath.Join(dir, "mm-read"))
				if os.IsNotExist(err) || string(raw) == previous {
					continue
				}
				prefix := os.Getenv("ORPHEUS_RUN_ID") + ":" + operation + ":"
				nonce, ok := strings.CutPrefix(string(raw), prefix)
				if err != nil || !ok || uuid.Validate(nonce) != nil {
					t.Error("invalid input read challenge")
					return
				}
				previous = string(raw)
				tmp := filepath.Join(dir, "test-reply")
				if os.WriteFile(tmp, raw, 0600) != nil || os.Rename(tmp, filepath.Join(dir, "mm-ok-"+nonce)) != nil {
					t.Error("cannot confirm test read")
					return
				}
			}
		}
	}()
	t.Cleanup(func() { <-done })
	return workspace
}
