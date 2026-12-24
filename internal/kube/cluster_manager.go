package kube

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const fallbackKindClusterName = "ck-train-kind"

type ClusterStatus struct {
	KindClusterName   string `json:"kindClusterName"`
	KubectlAvailable  bool   `json:"kubectlAvailable"`
	KindAvailable     bool   `json:"kindAvailable"`
	CurrentContext    string `json:"currentContext,omitempty"`
	ClusterReachable  bool   `json:"clusterReachable"`
	KindClusterExists bool   `json:"kindClusterExists"`
	Message           string `json:"message,omitempty"`
}

type ClusterManager struct {
	kubectlBin      string
	kindBin         string
	kindClusterName string
	kindConfigPath  string
}

func resolveKindClusterName() string {
	clusterName := os.Getenv("CKTRAIN_KIND_CLUSTER")
	if clusterName == "" {
		cwd, err := os.Getwd()
		if err == nil {
			clusterName = defaultKindClusterName(cwd)
		}
	}
	if clusterName == "" {
		clusterName = fallbackKindClusterName
	}
	return clusterName
}

func NewClusterManager() *ClusterManager {
	clusterName := resolveKindClusterName()

	kindConfigPath := os.Getenv("CKTRAIN_KIND_CONFIG")
	if kindConfigPath == "" {
		defaultConfig := filepath.Join(".devcontainer", "kindconfig.yaml")
		if _, err := os.Stat(defaultConfig); err == nil {
			kindConfigPath = defaultConfig
		}
	}

	return &ClusterManager{
		kubectlBin:      "kubectl",
		kindBin:         "kind",
		kindClusterName: clusterName,
		kindConfigPath:  kindConfigPath,
	}
}

func defaultKindClusterName(cwd string) string {
	base := strings.TrimSpace(filepath.Base(cwd))
	if base == "" || base == "." || base == string(filepath.Separator) {
		return ""
	}
	return base + "-kind"
}

func (m *ClusterManager) Status(ctx context.Context) (ClusterStatus, error) {
	status := ClusterStatus{KindClusterName: m.kindClusterName}

	if _, err := exec.LookPath(m.kubectlBin); err == nil {
		status.KubectlAvailable = true
		contextOut, contextErr := runCommand(ctx, m.kubectlBin, "config", "current-context")
		if contextErr == nil {
			status.CurrentContext = strings.TrimSpace(contextOut)
		} else if status.Message == "" {
			status.Message = "kubectl current-context ist nicht verfuegbar"
		}
	} else {
		status.Message = fmt.Sprintf("%s nicht gefunden", m.kubectlBin)
	}

	if _, err := exec.LookPath(m.kindBin); err == nil {
		status.KindAvailable = true
		clustersOut, clustersErr := runCommand(ctx, m.kindBin, "get", "clusters")
		if clustersErr != nil {
			if status.Message == "" {
				status.Message = "kind cluster list ist nicht verfuegbar"
			}
		} else {
			for _, line := range strings.Split(clustersOut, "\n") {
				if strings.TrimSpace(line) == m.kindClusterName {
					status.KindClusterExists = true
					break
				}
			}
		}
	} else if status.Message == "" {
		status.Message = fmt.Sprintf("%s nicht gefunden", m.kindBin)
	}

	target, targetErr := LoadTarget(ctx, TargetOptions{ClusterName: m.kindClusterName})
	if targetErr == nil {
		status.ClusterReachable = true
		_ = target.Close()
	} else if status.Message == "" {
		status.Message = "kubernetes API is not reachable"
	}

	return status, nil
}

func (m *ClusterManager) CreateKindCluster(ctx context.Context) (string, error) {
	args := []string{"create", "cluster", "--name", m.kindClusterName}
	if m.kindConfigPath != "" {
		args = append(args, "--config", m.kindConfigPath)
	}
	if _, err := runCommand(ctx, m.kindBin, args...); err != nil {
		if isKindClusterAlreadyExists(err) {
			return fmt.Sprintf("Kind-Cluster %q existiert bereits", m.kindClusterName), nil
		}
		return "", err
	}

	return fmt.Sprintf("Kind-Cluster %q wurde erstellt", m.kindClusterName), nil
}

func (m *ClusterManager) DeleteKindCluster(ctx context.Context) (string, error) {
	if _, err := runCommand(ctx, m.kindBin, "delete", "cluster", "--name", m.kindClusterName); err != nil {
		if isKindClusterAlreadyRemoved(err) {
			return fmt.Sprintf("Kind-Cluster %q ist bereits entfernt", m.kindClusterName), nil
		}
		return "", err
	}

	return fmt.Sprintf("Kind-Cluster %q wurde geloescht", m.kindClusterName), nil
}

// CommandError reports a failed external command without exposing raw command
// output, arguments, or environment details. Classification fields remain
// available for callers and structured diagnostics.
type CommandError struct {
	Binary        string
	Operation     string
	ExitCode      int
	StderrPresent bool
	StdoutPresent bool
	Category      string

	alreadyExists       bool
	kindClustersRemoved bool
}

func (e *CommandError) Error() string {
	if e == nil {
		return "command failed"
	}
	if e.Operation != "" {
		return fmt.Sprintf("%s %s failed", e.Binary, e.Operation)
	}
	return fmt.Sprintf("%s command failed", e.Binary)
}

func (e *CommandError) ErrorCategory() string {
	if e == nil {
		return ""
	}
	return e.Category
}

func (e *CommandError) DiagnosticAttrs() []any {
	if e == nil {
		return nil
	}
	return []any{
		"command", e.Binary,
		"commandOperation", e.Operation,
		"commandExitCode", e.ExitCode,
		"stderrPresent", e.StderrPresent,
		"stdoutPresent", e.StdoutPresent,
	}
}

func isKindClusterAlreadyExists(err error) bool {
	if err == nil {
		return false
	}
	var commandErr *CommandError
	if errors.As(err, &commandErr) {
		return commandErr.alreadyExists
	}
	return strings.Contains(strings.ToLower(err.Error()), "already exists")
}

func isKindClusterAlreadyRemoved(err error) bool {
	if err == nil {
		return false
	}
	var commandErr *CommandError
	if errors.As(err, &commandErr) {
		return commandErr.kindClustersRemoved
	}
	return strings.Contains(strings.ToLower(err.Error()), "no kind clusters found")
}

func commandOperation(args []string) string {
	parts := make([]string, 0, 2)
	for _, arg := range args {
		if arg == "" || strings.HasPrefix(arg, "-") {
			continue
		}
		if len(parts) == 2 {
			break
		}
		parts = append(parts, arg)
	}
	return strings.Join(parts, " ")
}

func runCommand(ctx context.Context, bin string, args ...string) (string, error) {
	// #nosec G204 -- command and args are controlled by the application, not raw user input.
	cmd := exec.CommandContext(ctx, bin, args...)
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		stderrText := stderr.String()
		stdoutText := stdout.String()
		combinedLower := strings.ToLower(stderrText + "\n" + stdoutText)
		commandErr := &CommandError{
			Binary:              filepath.Base(bin),
			Operation:           commandOperation(args),
			ExitCode:            -1,
			StderrPresent:       strings.TrimSpace(stderrText) != "",
			StdoutPresent:       strings.TrimSpace(stdoutText) != "",
			alreadyExists:       strings.Contains(combinedLower, "already exists"),
			kindClustersRemoved: strings.Contains(combinedLower, "no kind clusters found"),
		}

		var exitErr *exec.ExitError
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			commandErr.Category = "timeout"
		case errors.Is(err, context.Canceled):
			commandErr.Category = "canceled"
		case errors.As(err, &exitErr):
			commandErr.ExitCode = exitErr.ExitCode()
			commandErr.Category = "command_failed"
		default:
			commandErr.Category = "command_start_failed"
		}
		if commandErr.alreadyExists {
			commandErr.Category = "already_exists"
		} else if commandErr.kindClustersRemoved {
			commandErr.Category = "not_found"
		}
		return "", commandErr
	}

	return stdout.String(), nil
}
