package progress

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStoreStartWritesValidJSONAtomically(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	storePath := filepath.Join(root, "progress.json")
	store, err := NewStore(storePath)
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}

	if err := store.Start("basic-workload"); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	content, err := os.ReadFile(storePath) //nolint:gosec // test-controlled path
	if err != nil {
		t.Fatalf("read store file failed: %v", err)
	}

	var state State
	if err := json.Unmarshal(content, &state); err != nil {
		t.Fatalf("expected valid JSON, got error: %v", err)
	}
	if _, ok := state.Entries["basic-workload"]; !ok {
		t.Fatalf("expected progress entry to be persisted")
	}

	matches, err := filepath.Glob(filepath.Join(root, "progress.json.*.tmp"))
	if err != nil {
		t.Fatalf("glob temp files failed: %v", err)
	}
	if len(matches) != 0 {
		t.Fatalf("expected no leftover temp files, found %v", matches)
	}
}

func TestNewStoreFailsOnInvalidJSON(t *testing.T) {
	t.Parallel()

	storePath := filepath.Join(t.TempDir(), "progress.json")
	if err := os.WriteFile(storePath, []byte("{"), 0o600); err != nil {
		t.Fatalf("write invalid store failed: %v", err)
	}

	_, err := NewStore(storePath)
	if err == nil || !strings.Contains(err.Error(), "unexpected end of JSON input") {
		t.Fatalf("expected invalid JSON error, got %v", err)
	}
}
