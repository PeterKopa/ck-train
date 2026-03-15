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

func TestLoadDirRejectsUnsupportedCheckType(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	challengeDir := filepath.Join(root, "bad-type")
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
  id: bad-type
  title: Bad Type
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
    - id: unknown
      type: totally_unknown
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
	if err == nil || !strings.Contains(err.Error(), "unsupported type") {
		t.Fatalf("expected unsupported type error, got %v", err)
	}
}

func TestLoadDirRejectsMissingTypeSpecificFields(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		checkBlock string
		want       string
	}{
		{
			name: "resource exists missing message",
			checkBlock: `
    - id: missing-message
      type: resource_exists
      resource:
        apiVersion: v1
        kind: Namespace
        name: default
`,
			want: "message is required",
		},
    {
      name: "resource exists whitespace message",
      checkBlock: `
    - id: whitespace-message
      type: resource_exists
      message: "   "
      resource:
        apiVersion: v1
        kind: Namespace
        name: default
`,
      want: "message is required",
    },
		{
			name: "field equals missing field",
			checkBlock: `
    - id: missing-field
      type: field_equals
      message: msg
      resource:
        apiVersion: v1
        kind: Namespace
        name: default
      value: default
`,
			want: "field is required",
		},
		{
			name: "container image missing container",
			checkBlock: `
    - id: missing-container
      type: container_image
      message: msg
      resource:
        apiVersion: apps/v1
        kind: Deployment
        namespace: default
        name: web
      value: nginx:1.27
`,
			want: "container is required",
		},
		{
			name: "deployment available missing minAvailable",
			checkBlock: `
    - id: missing-min
      type: deployment_available
      message: msg
      resource:
        apiVersion: apps/v1
        kind: Deployment
        namespace: default
        name: web
`,
			want: "minAvailable must be > 0",
		},
		{
			name: "service port missing port",
			checkBlock: `
    - id: missing-port
      type: service_port
      message: msg
      resource:
        apiVersion: v1
        kind: Service
        namespace: default
        name: web
`,
			want: "port must be > 0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			challengeDir := filepath.Join(root, "invalid-check")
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
  id: invalid-check
  title: Invalid Check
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
`+tt.checkBlock) + "\n"

			if err := os.WriteFile(filepath.Join(challengeDir, "challenge.yaml"), []byte(challengeYAML), 0o600); err != nil {
				t.Fatalf("write challenge yaml: %v", err)
			}

			_, err := LoadDir(root)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("expected error containing %q, got %v", tt.want, err)
			}
		})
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
