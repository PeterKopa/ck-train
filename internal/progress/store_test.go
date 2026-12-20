package progress

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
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

func TestStoreStartCreatesMissingParentDirectory(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	storePath := filepath.Join(root, "nested", "progress", "state.json")
	store, err := NewStore(storePath)
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}

	if err := store.Start("basic-workload"); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	if _, err := os.Stat(storePath); err != nil {
		t.Fatalf("expected store file to exist, stat failed: %v", err)
	}
}

func TestNewStoreFailsOnInvalidJSON(t *testing.T) {
	t.Parallel()

	storePath := filepath.Join(t.TempDir(), "progress.json")
	if err := os.WriteFile(storePath, []byte("{"), 0o600); err != nil {
		t.Fatalf("write invalid store failed: %v", err)
	}

	_, err := NewStore(storePath)
	if err == nil {
		t.Fatal("expected error loading invalid JSON, got nil")
	}
}

func TestStoreRecordResetPreservesProgressFlags(t *testing.T) {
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
	if err := store.RecordHint("basic-workload", 2); err != nil {
		t.Fatalf("RecordHint failed: %v", err)
	}
	if err := store.RecordSolution("basic-workload"); err != nil {
		t.Fatalf("RecordSolution failed: %v", err)
	}
	if err := store.RecordVerification("basic-workload", []CheckResult{{ID: "check", Passed: false}}, true); err != nil {
		t.Fatalf("RecordVerification failed: %v", err)
	}

	before := store.Get("basic-workload")
	if before.StartedAt == nil || before.SolvedAt == nil || before.LastCheckedAt == nil {
		t.Fatalf("expected progress fields before reset, got %#v", before)
	}
	startedBefore := *before.StartedAt
	solvedBefore := *before.SolvedAt

	time.Sleep(2 * time.Millisecond)
	if err := store.RecordReset("basic-workload"); err != nil {
		t.Fatalf("RecordReset failed: %v", err)
	}

	after := store.Get("basic-workload")
	if after.StartedAt == nil {
		t.Fatalf("expected StartedAt to be set after reset")
	}
	if !after.StartedAt.After(startedBefore) {
		t.Fatalf("expected StartedAt to be updated on reset")
	}
	if after.SolvedAt == nil || !after.SolvedAt.Equal(solvedBefore) {
		t.Fatalf("expected SolvedAt to be preserved, got %#v", after.SolvedAt)
	}
	if after.HintLevel != 2 {
		t.Fatalf("expected HintLevel to be preserved, got %d", after.HintLevel)
	}
	if !after.SolutionViewed {
		t.Fatalf("expected SolutionViewed to be preserved")
	}
	if after.LastCheckedAt != nil {
		t.Fatalf("expected LastCheckedAt to be cleared, got %#v", after.LastCheckedAt)
	}
	if len(after.LastResults) != 0 {
		t.Fatalf("expected LastResults to be cleared, got %#v", after.LastResults)
	}
}

func TestStoreGetReturnsCopyOfLastResults(t *testing.T) {
	t.Parallel()

	store, err := NewStore(filepath.Join(t.TempDir(), "progress.json"))
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}

	if err := store.RecordVerification("basic-workload", []CheckResult{{ID: "c1", Passed: false}}, false); err != nil {
		t.Fatalf("RecordVerification failed: %v", err)
	}

	entry := store.Get("basic-workload")
	if len(entry.LastResults) != 1 {
		t.Fatalf("expected one result, got %#v", entry.LastResults)
	}
	entry.LastResults[0].Passed = true

	fresh := store.Get("basic-workload")
	if len(fresh.LastResults) != 1 {
		t.Fatalf("expected one stored result, got %#v", fresh.LastResults)
	}
	if fresh.LastResults[0].Passed {
		t.Fatalf("expected stored result to remain unchanged, got %#v", fresh.LastResults)
	}
}

func TestStoreGetReturnsCopyOfTimePointers(t *testing.T) {
	t.Parallel()

	store, err := NewStore(filepath.Join(t.TempDir(), "progress.json"))
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}

	if err := store.Start("basic-workload"); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	entry := store.Get("basic-workload")
	if entry.StartedAt == nil {
		t.Fatalf("expected StartedAt to be set")
	}
	original := *entry.StartedAt
	*entry.StartedAt = time.Unix(0, 0).UTC()

	fresh := store.Get("basic-workload")
	if fresh.StartedAt == nil {
		t.Fatalf("expected StartedAt to be set")
	}
	if !fresh.StartedAt.Equal(original) {
		t.Fatalf("expected stored StartedAt to remain unchanged, got %v want %v", *fresh.StartedAt, original)
	}
}

func TestStoreRecordVerificationSnapshotsInputSlice(t *testing.T) {
	t.Parallel()

	store, err := NewStore(filepath.Join(t.TempDir(), "progress.json"))
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}

	results := []CheckResult{{ID: "c1", Passed: false}}
	if err := store.RecordVerification("basic-workload", results, false); err != nil {
		t.Fatalf("RecordVerification failed: %v", err)
	}

	results[0].Passed = true

	fresh := store.Get("basic-workload")
	if len(fresh.LastResults) != 1 {
		t.Fatalf("expected one stored result, got %#v", fresh.LastResults)
	}
	if fresh.LastResults[0].Passed {
		t.Fatalf("expected stored result to remain unchanged, got %#v", fresh.LastResults)
	}
}
