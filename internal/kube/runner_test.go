package kube

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNewRunnerUsesKubectlBinary(t *testing.T) {
	t.Parallel()

	runner := NewRunner("/tmp/approved-kubeconfig")
	if runner.kubectlBin != "kubectl" {
		t.Fatalf("unexpected kubectl binary: got %q want %q", runner.kubectlBin, "kubectl")
	}
	if runner.kubeconfigPath != "/tmp/approved-kubeconfig" {
		t.Fatalf("unexpected kubeconfig path: got %q", runner.kubeconfigPath)
	}
}

func TestRunnerRequiresKubeconfigPath(t *testing.T) {
	t.Parallel()

	for _, path := range []string{"", "   "} {
		runner := &Runner{kubectlBin: "/bin/false", kubeconfigPath: path}
		if err := runner.Apply(context.Background(), []string{"setup.yaml"}); err == nil || !strings.Contains(err.Error(), "kubeconfig path is required") {
			t.Fatalf("expected missing kubeconfig error for apply, got %v", err)
		}
		if err := runner.Delete(context.Background(), []string{"reset.yaml"}); err == nil || !strings.Contains(err.Error(), "kubeconfig path is required") {
			t.Fatalf("expected missing kubeconfig error for delete, got %v", err)
		}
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

func TestApplyPassesApprovedKubeconfigAndSanitizedEnv(t *testing.T) {
	argsFile, envFile := setupFakeKubectlRecorder(t)

	runner := &Runner{kubectlBin: fakeKubectlPath(t), kubeconfigPath: "/tmp/training-kubeconfig"}
	if err := runner.Apply(context.Background(), []string{"/tmp/challenge/setup.yaml"}); err != nil {
		t.Fatalf("apply failed: %v", err)
	}

	args := readRecordedLines(t, argsFile)
	wantArgs := []string{"--kubeconfig", "/tmp/training-kubeconfig", "apply", "-f", "/tmp/challenge/setup.yaml"}
	if strings.Join(args, "\n") != strings.Join(wantArgs, "\n") {
		t.Fatalf("unexpected kubectl args: got %v want %v", args, wantArgs)
	}

	env := readRecordedLines(t, envFile)
	joined := strings.Join(env, "\n")
	for _, want := range []string{"KUBECONFIG=/tmp/training-kubeconfig", "KUBERNETES_MASTER=UNSET", "KUBERC=off", "KUBECTL_KUBERC=false"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in env: %s", want, joined)
		}
	}
	if strings.Contains(joined, "/ambient/") {
		t.Fatalf("ambient cluster configuration leaked into env: %s", joined)
	}
}

func TestDeletePassesApprovedKubeconfigAndSanitizedEnv(t *testing.T) {
	argsFile, envFile := setupFakeKubectlRecorder(t)

	runner := &Runner{kubectlBin: fakeKubectlPath(t), kubeconfigPath: "/tmp/training-kubeconfig"}
	if err := runner.Delete(context.Background(), []string{"/tmp/challenge/reset.yaml"}); err != nil {
		t.Fatalf("delete failed: %v", err)
	}

	args := readRecordedLines(t, argsFile)
	wantArgs := []string{"--kubeconfig", "/tmp/training-kubeconfig", "delete", "--ignore-not-found", "-f", "/tmp/challenge/reset.yaml"}
	if strings.Join(args, "\n") != strings.Join(wantArgs, "\n") {
		t.Fatalf("unexpected kubectl args: got %v want %v", args, wantArgs)
	}

	env := readRecordedLines(t, envFile)
	joined := strings.Join(env, "\n")
	for _, want := range []string{"KUBECONFIG=/tmp/training-kubeconfig", "KUBERNETES_MASTER=UNSET", "KUBERC=off", "KUBECTL_KUBERC=false"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in env: %s", want, joined)
		}
	}
	if strings.Contains(joined, "/ambient/") {
		t.Fatalf("ambient cluster configuration leaked into env: %s", joined)
	}
}

func TestApplyErrorIsSanitized(t *testing.T) {
	t.Parallel()

	runner := &Runner{kubectlBin: "/bin/false", kubeconfigPath: "/tmp/training-kubeconfig"}
	err := runner.Apply(context.Background(), []string{"/tmp/challenge/setup.yaml"})
	if err == nil {
		t.Fatalf("expected apply to fail when kubectl command fails")
	}
	if !strings.Contains(err.Error(), "apply") || !strings.Contains(err.Error(), "setup.yaml") {
		t.Fatalf("expected error to contain action and file name, got %v", err)
	}
	if strings.Contains(err.Error(), "/tmp/challenge/setup.yaml") || strings.Contains(err.Error(), "/tmp/training-kubeconfig") {
		t.Fatalf("error must not leak paths: %v", err)
	}
}

func TestDeleteErrorIsSanitized(t *testing.T) {
	t.Parallel()

	runner := &Runner{kubectlBin: "/bin/false", kubeconfigPath: "/tmp/training-kubeconfig"}
	err := runner.Delete(context.Background(), []string{"/tmp/challenge/reset.yaml"})
	if err == nil {
		t.Fatalf("expected delete to fail when kubectl command fails")
	}
	if !strings.Contains(err.Error(), "delete --ignore-not-found") || !strings.Contains(err.Error(), "reset.yaml") {
		t.Fatalf("expected error to contain delete flags and file name, got %v", err)
	}
	if strings.Contains(err.Error(), "/tmp/challenge/reset.yaml") || strings.Contains(err.Error(), "/tmp/training-kubeconfig") {
		t.Fatalf("error must not leak paths: %v", err)
	}
}

func TestRunnerFailureDoesNotLeakStderr(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/bash\necho 'SECRET_STDERR_MARKER_TOKEN=topsecret' >&2\nexit 1\n"
	bin := filepath.Join(dir, "kubectl-stderr")
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { //nolint:gosec // test stub must be executable.
		t.Fatalf("write fake kubectl: %v", err)
	}

	runner := &Runner{kubectlBin: bin, kubeconfigPath: "/tmp/approved-kubeconfig"}
	err := runner.Apply(context.Background(), []string{"/tmp/challenge/setup.yaml"})
	if err == nil {
		t.Fatalf("expected apply to fail")
	}
	if strings.Contains(err.Error(), "SECRET_STDERR_MARKER_TOKEN") || strings.Contains(err.Error(), "topsecret") {
		t.Fatalf("stderr leaked into client-facing error: %v", err)
	}
}

func fakeKubectlPath(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "kubectl")
	script := "#!/bin/bash\nprintf '%s\\n' \"$@\" > \"$FAKE_KUBECTL_ARGS\"\nprintf '%s\\n' \"KUBECONFIG=${KUBECONFIG-UNSET}\" \"KUBERNETES_MASTER=${KUBERNETES_MASTER-UNSET}\" \"KUBERC=${KUBERC-UNSET}\" \"KUBECTL_KUBERC=${KUBECTL_KUBERC-UNSET}\" > \"$FAKE_KUBECTL_ENV\"\n"
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil { //nolint:gosec // test stub must be executable.
		t.Fatalf("write fake kubectl: %v", err)
	}
	return path
}

func setupFakeKubectlRecorder(t *testing.T) (string, string) {
	t.Helper()
	argsFile := filepath.Join(t.TempDir(), "args")
	envFile := filepath.Join(t.TempDir(), "env")
	t.Setenv("FAKE_KUBECTL_ARGS", argsFile)
	t.Setenv("FAKE_KUBECTL_ENV", envFile)
	t.Setenv("KUBECONFIG", "/ambient/config")
	t.Setenv("KUBERNETES_MASTER", "https://ambient.invalid")
	t.Setenv("KUBERC", "/ambient/kuberc.yaml")
	t.Setenv("KUBECTL_KUBERC", "true")
	return argsFile, envFile
}

func readRecordedLines(t *testing.T, path string) []string {
	t.Helper()
	content, err := os.ReadFile(path) //nolint:gosec // path is a test-controlled temp recording.
	if err != nil {
		t.Fatalf("read kubectl recording %s: %v", path, err)
	}
	return strings.Split(strings.TrimSuffix(string(content), "\n"), "\n")
}
