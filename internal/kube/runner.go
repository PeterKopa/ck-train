package kube

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

type Runner struct {
	kubectlBin     string
	kubeconfigPath string
}

func NewRunner(kubeconfigPath string) *Runner {
	return &Runner{kubectlBin: "kubectl", kubeconfigPath: kubeconfigPath}
}

func (r *Runner) Apply(ctx context.Context, files []string) error {
	for _, file := range files {
		if err := r.run(ctx, "apply", file, "apply", "-f", file); err != nil {
			return err
		}
	}

	return nil
}

func (r *Runner) Delete(ctx context.Context, files []string) error {
	for _, file := range files {
		if err := r.run(ctx, "delete --ignore-not-found", file, "delete", "--ignore-not-found", "-f", file); err != nil {
			return err
		}
	}

	return nil
}

func (r *Runner) run(ctx context.Context, action string, file string, args ...string) error {
	fileName := filepath.Base(file)
	if strings.TrimSpace(r.kubeconfigPath) == "" {
		return fmt.Errorf("kubectl %s failed for %s: kubeconfig path is required", action, fileName)
	}

	cmdArgs := append([]string{"--kubeconfig", r.kubeconfigPath}, args...)
	// #nosec G204 -- args are assembled by trusted code paths for kubectl operations.
	cmd := exec.CommandContext(ctx, r.kubectlBin, cmdArgs...)
	cmd.Env = kubectlEnv(r.kubeconfigPath)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		slog.Debug("kubectl command failed",
			"action", action,
			"file", fileName,
			"stderrPresent", stderr.Len() > 0,
		)
		return fmt.Errorf("kubectl %s failed for %s", action, fileName)
	}

	return nil
}

func kubectlEnv(kubeconfigPath string) []string {
	return KubectlEnv(kubeconfigPath)
}

// KubectlEnv returns a sanitized kubectl environment pinned to kubeconfigPath
// with ambient cluster configuration and kuberc preferences disabled.
func KubectlEnv(kubeconfigPath string) []string {
	env := make([]string, 0, len(os.Environ())+3)
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "KUBECONFIG", "KUBERNETES_MASTER", "KUBERC", "KUBECTL_KUBERC":
			continue
		}
		env = append(env, entry)
	}
	return append(env,
		"KUBECONFIG="+kubeconfigPath,
		"KUBERC=off",
		"KUBECTL_KUBERC=false",
	)
}
