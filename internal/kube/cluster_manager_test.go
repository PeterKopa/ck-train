package kube

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func TestNewClusterManagerUsesDefaultKindClusterName(t *testing.T) {
	temp := t.TempDir()
	t.Setenv("CKTRAIN_KIND_CLUSTER", "")
	t.Chdir(temp)

	manager := NewClusterManager()
	want := filepath.Base(temp) + "-kind"
	if manager.kindClusterName != want {
		t.Fatalf("unexpected default cluster name: got %q want %q", manager.kindClusterName, want)
	}
}

func TestNewClusterManagerUsesEnvClusterName(t *testing.T) {
	t.Setenv("CKTRAIN_KIND_CLUSTER", "custom-kind")
	manager := NewClusterManager()
	if manager.kindClusterName != "custom-kind" {
		t.Fatalf("unexpected cluster name from env: got %q want %q", manager.kindClusterName, "custom-kind")
	}
}

func TestDefaultKindClusterNameEmptyForInvalidDir(t *testing.T) {
	t.Parallel()

	if got := defaultKindClusterName(""); got != "" {
		t.Fatalf("expected empty default cluster name for empty cwd, got %q", got)
	}
}

func TestDeleteKindClusterReturnsErrorWhenBinaryMissing(t *testing.T) {
	t.Parallel()

	manager := &ClusterManager{kindBin: filepath.Join(t.TempDir(), "missing-kind"), kindClusterName: "test"}

	_, err := manager.DeleteKindCluster(context.Background())
	if err == nil {
		t.Fatalf("expected error for missing kind binary")
	}
	if isKindClusterAlreadyRemoved(err) {
		t.Fatalf("missing binary error must not be treated as already removed: %v", err)
	}
}

func TestIsKindClusterAlreadyRemovedMatchesKindMessage(t *testing.T) {
	t.Parallel()

	err := errors.New("kind [delete cluster --name test] fehlgeschlagen: ERROR: no kind clusters found for deletion.")
	if !isKindClusterAlreadyRemoved(err) {
		t.Fatalf("expected kind 'no clusters found' message to be treated as already removed")
	}
}