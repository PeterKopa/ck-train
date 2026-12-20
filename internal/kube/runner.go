package kube

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
)

type Runner struct {
	kubectlBin string
}

func NewRunner() *Runner {
	return &Runner{kubectlBin: "kubectl"}
}

func (r *Runner) Apply(ctx context.Context, files []string) error {
	for _, file := range files {
		if err := r.run(ctx, "apply", "-f", file); err != nil {
			return err
		}
	}

	return nil
}

func (r *Runner) Delete(ctx context.Context, files []string) error {
	for _, file := range files {
		if err := r.run(ctx, "delete", "--ignore-not-found", "-f", file); err != nil {
			return err
		}
	}

	return nil
}

func (r *Runner) run(ctx context.Context, args ...string) error {
	// #nosec G204 -- args are assembled by trusted code paths for kubectl operations.
	cmd := exec.CommandContext(ctx, r.kubectlBin, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("kubectl %v failed: %w: %s", args, err, stderr.String())
	}

	return nil
}
