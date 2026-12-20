package kube

import (
	"bytes"
	"context"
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

func NewClusterManager() *ClusterManager {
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
		}

		if _, reachErr := runCommand(ctx, m.kubectlBin, "cluster-info"); reachErr == nil {
			status.ClusterReachable = true
		} else {
			status.Message = reachErr.Error()
		}
	} else {
		status.Message = fmt.Sprintf("%s nicht gefunden", m.kubectlBin)
	}

	if _, err := exec.LookPath(m.kindBin); err == nil {
		status.KindAvailable = true
		clustersOut, clustersErr := runCommand(ctx, m.kindBin, "get", "clusters")
		if clustersErr != nil {
			if status.Message == "" {
				status.Message = clustersErr.Error()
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

	return status, nil
}

func (m *ClusterManager) CreateKindCluster(ctx context.Context) (string, error) {
	args := []string{"create", "cluster", "--name", m.kindClusterName}
	if m.kindConfigPath != "" {
		args = append(args, "--config", m.kindConfigPath)
	}
	out, err := runCommand(ctx, m.kindBin, args...)
	if err != nil {
		if strings.Contains(err.Error(), "already exists") {
			return fmt.Sprintf("Kind-Cluster %q existiert bereits", m.kindClusterName), nil
		}
		return "", err
	}

	if strings.TrimSpace(out) == "" {
		return fmt.Sprintf("Kind-Cluster %q wurde erstellt", m.kindClusterName), nil
	}
	return strings.TrimSpace(out), nil
}

func (m *ClusterManager) DeleteKindCluster(ctx context.Context) (string, error) {
	out, err := runCommand(ctx, m.kindBin, "delete", "cluster", "--name", m.kindClusterName)
	if err != nil {
		if isKindClusterAlreadyRemoved(err) {
			return fmt.Sprintf("Kind-Cluster %q ist bereits entfernt", m.kindClusterName), nil
		}
		return "", err
	}

	if strings.TrimSpace(out) == "" {
		return fmt.Sprintf("Kind-Cluster %q wurde geloescht", m.kindClusterName), nil
	}
	return strings.TrimSpace(out), nil
}

func isKindClusterAlreadyRemoved(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "no kind clusters found")
}

func runCommand(ctx context.Context, bin string, args ...string) (string, error) {
	// #nosec G204 -- command and args are controlled by the application, not raw user input.
	cmd := exec.CommandContext(ctx, bin, args...)
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = strings.TrimSpace(stdout.String())
		}
		if detail == "" {
			detail = err.Error()
		}
		return "", fmt.Errorf("%s %v fehlgeschlagen: %s", bin, args, detail)
	}

	return stdout.String(), nil
}
