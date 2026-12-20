package kube

import (
	"context"
	"strings"
	"testing"
)

func TestNewRunnerUsesKubectlBinary(t *testing.T) {
	t.Parallel()

	runner := NewRunner()
	if runner.kubectlBin != "kubectl" {
		t.Fatalf("unexpected kubectl binary: got %q want %q", runner.kubectlBin, "kubectl")
	}
}

func TestApplyWithNoFilesDoesNothing(t *testing.T) {
	t.Parallel()

	runner := &Runner{kubectlBin: "/bin/false"}
	if err := runner.Apply(context.Background(), nil); err != nil {
		t.Fatalf("expected nil error for empty apply list, got %v", err)
	}
}

func TestDeleteWithNoFilesDoesNothing(t *testing.T) {
	t.Parallel()

	runner := &Runner{kubectlBin: "/bin/false"}
	if err := runner.Delete(context.Background(), nil); err != nil {
		t.Fatalf("expected nil error for empty delete list, got %v", err)
	}
}

func TestApplyErrorContainsActionAndFile(t *testing.T) {
	t.Parallel()

	runner := &Runner{kubectlBin: "/bin/false"}
	err := runner.Apply(context.Background(), []string{"setup.yaml"})
	if err == nil {
		t.Fatalf("expected apply to fail when kubectl command fails")
	}
	if !strings.Contains(err.Error(), "apply") || !strings.Contains(err.Error(), "setup.yaml") {
		t.Fatalf("expected error to contain action and file, got %v", err)
	}
}

func TestDeleteErrorContainsIgnoreNotFoundFlag(t *testing.T) {
	t.Parallel()

	runner := &Runner{kubectlBin: "/bin/false"}
	err := runner.Delete(context.Background(), []string{"reset.yaml"})
	if err == nil {
		t.Fatalf("expected delete to fail when kubectl command fails")
	}
	if !strings.Contains(err.Error(), "--ignore-not-found") || !strings.Contains(err.Error(), "reset.yaml") {
		t.Fatalf("expected error to contain ignore-not-found flag and file, got %v", err)
	}
}
