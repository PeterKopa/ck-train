package challenges

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolvePathAcceptsSymlinkedBaseDir(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	realBaseDir := filepath.Join(root, "challenges", "demo")
	if err := os.MkdirAll(filepath.Join(realBaseDir, "manifests"), 0o750); err != nil {
		t.Fatalf("mkdir manifests: %v", err)
	}
	manifestPath := filepath.Join(realBaseDir, "manifests", "setup.yaml")
	if err := os.WriteFile(manifestPath, []byte("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: default\n"), 0o600); err != nil {
		t.Fatalf("write manifest: %v", err)
	}

	baseDirLink := filepath.Join(root, "demo-link")
	if err := os.Symlink(realBaseDir, baseDirLink); err != nil {
		t.Fatalf("symlink base dir: %v", err)
	}

	challenge := Challenge{BaseDir: baseDirLink}
	got, err := challenge.ResolvePath("manifests/setup.yaml")
	if err != nil {
		t.Fatalf("ResolvePath returned error: %v", err)
	}

	want, err := filepath.EvalSymlinks(manifestPath)
	if err != nil {
		t.Fatalf("resolve manifest path: %v", err)
	}
	if got != want {
		t.Fatalf("ResolvePath() = %q, want %q", got, want)
	}
}

func TestResolvePathRejectsSymlinkEscape(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	baseDir := filepath.Join(root, "demo")
	if err := os.MkdirAll(baseDir, 0o750); err != nil {
		t.Fatalf("mkdir base dir: %v", err)
	}

	outsidePath := filepath.Join(root, "outside.yaml")
	if err := os.WriteFile(outsidePath, []byte("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: default\n"), 0o600); err != nil {
		t.Fatalf("write outside file: %v", err)
	}
	if err := os.Symlink(outsidePath, filepath.Join(baseDir, "escape.yaml")); err != nil {
		t.Fatalf("symlink escape file: %v", err)
	}

	challenge := Challenge{BaseDir: baseDir}
	_, err := challenge.ResolvePath("escape.yaml")
	if err == nil {
		t.Fatal("expected path escape error, got nil")
	}
	want := `path "escape.yaml" escapes the challenge directory`
	if err.Error() != want {
		t.Fatalf("error = %q, want %q", err.Error(), want)
	}
}
