package challenges

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadDirRejectsEscapingPaths(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	challengeDir := filepath.Join(root, "bad")
	if err := os.MkdirAll(challengeDir, 0o750); err != nil {
		t.Fatalf("mkdir challenge dir: %v", err)
	}

	outsidePath := filepath.Join(root, "outside.md")
	if err := os.WriteFile(outsidePath, []byte("secret"), 0o600); err != nil {
		t.Fatalf("write outside file: %v", err)
	}

	challengeYAML := strings.TrimSpace(`
apiVersion: cktrain.dev/v1alpha1
kind: Challenge
metadata:
  id: bad
  title: Bad Challenge
spec:
  cluster: kind
  summary: summary
  instructions:
    - step
  setup:
    apply: []
  reset:
    delete: []
  hints:
    - title: Hint
      file: ../outside.md
  solution:
    file: ../outside.md
  checks:
    - id: exists
      type: resource_exists
      message: msg
      resource:
        apiVersion: v1
        kind: Namespace
        name: default
`) + "\n"

	if err := os.WriteFile(filepath.Join(challengeDir, "challenge.yaml"), []byte(challengeYAML), 0o600); err != nil {
		t.Fatalf("write challenge yaml: %v", err)
	}

	_, err := LoadDir(root)
	if err == nil || !strings.Contains(err.Error(), "escapes the challenge directory") {
		t.Fatalf("expected path escape validation error, got %v", err)
	}
}

func TestLoadDirRejectsDuplicateChallengeIDs(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeChallengeFixture(t, filepath.Join(root, "group-a", "duplicate"), "duplicate", "check-a")
	writeChallengeFixture(t, filepath.Join(root, "group-b", "duplicate"), "duplicate", "check-b")

	_, err := LoadDir(root)
	if err == nil || !strings.Contains(err.Error(), "duplicate challenge id") {
		t.Fatalf("expected duplicate challenge id error, got %v", err)
	}
}

func TestLoadDirRejectsDuplicateCheckIDs(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	challengeDir := filepath.Join(root, "dup-check")
	if err := os.MkdirAll(filepath.Join(challengeDir, "solution"), 0o750); err != nil {
		t.Fatalf("mkdir challenge dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(challengeDir, "solution", "solution.yaml"), []byte("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: default\n"), 0o600); err != nil {
		t.Fatalf("write solution: %v", err)
	}

	challengeYAML := strings.TrimSpace(`
apiVersion: cktrain.dev/v1alpha1
kind: Challenge
metadata:
  id: dup-check
  title: Duplicate Check IDs
spec:
  cluster: kind
  summary: summary
  instructions:
    - step
  setup:
    apply: []
  reset:
    delete: []
  hints: []
  solution:
    file: solution/solution.yaml
  checks:
    - id: same
      type: resource_exists
      message: first
      resource:
        apiVersion: v1
        kind: Namespace
        name: default
    - id: same
      type: resource_exists
      message: second
      resource:
        apiVersion: v1
        kind: Namespace
        name: kube-system
`) + "\n"

	if err := os.WriteFile(filepath.Join(challengeDir, "challenge.yaml"), []byte(challengeYAML), 0o600); err != nil {
		t.Fatalf("write challenge yaml: %v", err)
	}

	_, err := LoadDir(root)
	if err == nil || !strings.Contains(err.Error(), "duplicate check id") {
		t.Fatalf("expected duplicate check id error, got %v", err)
	}
}

func writeChallengeFixture(t *testing.T, dir string, id string, checkID string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "solution"), 0o750); err != nil {
		t.Fatalf("mkdir fixture dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "solution", "solution.yaml"), []byte("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: default\n"), 0o600); err != nil {
		t.Fatalf("write solution fixture: %v", err)
	}

	challengeYAML := strings.TrimSpace(`
apiVersion: cktrain.dev/v1alpha1
kind: Challenge
metadata:
  id: `+id+`
  title: Fixture
spec:
  cluster: kind
  summary: summary
  instructions:
    - step
  setup:
    apply: []
  reset:
    delete: []
  hints: []
  solution:
    file: solution/solution.yaml
  checks:
    - id: `+checkID+`
      type: resource_exists
      message: msg
      resource:
        apiVersion: v1
        kind: Namespace
        name: default
`) + "\n"

	if err := os.WriteFile(filepath.Join(dir, "challenge.yaml"), []byte(challengeYAML), 0o600); err != nil {
		t.Fatalf("write challenge fixture: %v", err)
	}
}
