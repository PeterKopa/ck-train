package app

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/PeterKopa/ck-train/internal/challenges"
)

func TestResetChallengeUsesResetApplyWhenPresent(t *testing.T) {
	t.Parallel()

	baseDir := t.TempDir()
	writeServerFixtureFile(t, filepath.Join(baseDir, "setup.yaml"))
	writeServerFixtureFile(t, filepath.Join(baseDir, "reset-delete.yaml"))
	writeServerFixtureFile(t, filepath.Join(baseDir, "reset-apply.yaml"))

	runner := &fakeRunner{}
	server := &Server{runner: runner}
	challenge := challenges.Challenge{
		BaseDir: baseDir,
		Spec: challenges.Spec{
			Setup: challenges.ManifestAction{Apply: []string{"setup.yaml"}},
			Reset: challenges.ManifestAction{Delete: []string{"reset-delete.yaml"}, Apply: []string{"reset-apply.yaml"}},
		},
	}

	if err := server.resetChallenge(context.Background(), challenge); err != nil {
		t.Fatalf("resetChallenge failed: %v", err)
	}

	if len(runner.deletes) != 1 || !reflect.DeepEqual(runner.deletes[0], []string{filepath.Join(baseDir, "reset-delete.yaml")}) {
		t.Fatalf("unexpected delete calls: %#v", runner.deletes)
	}
	if len(runner.applies) != 1 || !reflect.DeepEqual(runner.applies[0], []string{filepath.Join(baseDir, "reset-apply.yaml")}) {
		t.Fatalf("unexpected apply calls: %#v", runner.applies)
	}
}

func TestResetChallengeFallsBackToSetupApply(t *testing.T) {
	t.Parallel()

	baseDir := t.TempDir()
	writeServerFixtureFile(t, filepath.Join(baseDir, "setup.yaml"))
	writeServerFixtureFile(t, filepath.Join(baseDir, "reset-delete.yaml"))

	runner := &fakeRunner{}
	server := &Server{runner: runner}
	challenge := challenges.Challenge{
		BaseDir: baseDir,
		Spec: challenges.Spec{
			Setup: challenges.ManifestAction{Apply: []string{"setup.yaml"}},
			Reset: challenges.ManifestAction{Delete: []string{"reset-delete.yaml"}},
		},
	}

	if err := server.resetChallenge(context.Background(), challenge); err != nil {
		t.Fatalf("resetChallenge failed: %v", err)
	}

	if len(runner.applies) != 1 || !reflect.DeepEqual(runner.applies[0], []string{filepath.Join(baseDir, "setup.yaml")}) {
		t.Fatalf("unexpected apply calls: %#v", runner.applies)
	}
}

type fakeRunner struct {
	applies [][]string
	deletes [][]string
}

func (f *fakeRunner) Apply(_ context.Context, files []string) error {
	f.applies = append(f.applies, append([]string(nil), files...))
	return nil
}

func (f *fakeRunner) Delete(_ context.Context, files []string) error {
	f.deletes = append(f.deletes, append([]string(nil), files...))
	return nil
}

func writeServerFixtureFile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir fixture dir: %v", err)
	}
	if err := os.WriteFile(path, []byte("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: test\n"), 0o600); err != nil {
		t.Fatalf("write fixture file: %v", err)
	}
}
