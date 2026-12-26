package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v4"
)

type e2eWorkflowFile struct {
	Jobs map[string]e2eWorkflowJob `yaml:"jobs"`
}

type e2eWorkflowJob struct {
	TimeoutMinutes int               `yaml:"timeout-minutes"`
	Steps          []e2eWorkflowStep `yaml:"steps"`
}

type e2eWorkflowStep struct {
	Name           string `yaml:"name"`
	If             string `yaml:"if"`
	Uses           string `yaml:"uses"`
	Run            string `yaml:"run"`
	TimeoutMinutes int    `yaml:"timeout-minutes"`
}

func loadE2EWorkflowJobForTest(t *testing.T) e2eWorkflowJob {
	t.Helper()
	path := filepath.Join(repoRootForTest(t), ".github", "workflows", "e2e.yml")
	content, err := os.ReadFile(path) //nolint:gosec // path is a repository workflow fixture in test.
	if err != nil {
		t.Fatal(err)
	}
	var workflow e2eWorkflowFile
	if err := yaml.Unmarshal(content, &workflow); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	job, ok := workflow.Jobs["e2e"]
	if !ok {
		t.Fatal("workflow has no e2e job")
	}
	return job
}

func findE2EWorkflowStepForTest(t *testing.T, job e2eWorkflowJob, name string) (int, e2eWorkflowStep) {
	t.Helper()
	for index, step := range job.Steps {
		if step.Name == name {
			return index, step
		}
	}
	t.Fatalf("workflow step %q not found", name)
	return -1, e2eWorkflowStep{}
}

func TestE2EWorkflowStepTimeoutsBoundSuiteAndPreserveTeardown(t *testing.T) {
	job := loadE2EWorkflowJobForTest(t)
	if job.TimeoutMinutes != 30 {
		t.Fatalf("job timeout-minutes=%d want 30", job.TimeoutMinutes)
	}
	_, createCluster := findE2EWorkflowStepForTest(t, job, "Create job-owned kind cluster")
	if createCluster.TimeoutMinutes != 6 {
		t.Fatalf("Create job-owned kind cluster timeout-minutes=%d want 6", createCluster.TimeoutMinutes)
	}
	suiteIndex, suite := findE2EWorkflowStepForTest(t, job, "Run E2E suite")
	if suite.TimeoutMinutes != 20 {
		t.Fatalf("Run E2E suite timeout-minutes=%d want 20", suite.TimeoutMinutes)
	}
	if suite.TimeoutMinutes >= job.TimeoutMinutes {
		t.Fatalf("suite timeout %d must leave nominal job time within job timeout %d", suite.TimeoutMinutes, job.TimeoutMinutes)
	}
	for _, name := range []string{
		"Stage allowlisted E2E artifacts",
		"Upload E2E artifacts",
		"Delete job-owned kind cluster",
	} {
		index, step := findE2EWorkflowStepForTest(t, job, name)
		if index <= suiteIndex {
			t.Fatalf("teardown step %q must come after Run E2E suite (index %d, suite index %d)", name, index, suiteIndex)
		}
		if strings.TrimSpace(step.If) != "always()" {
			t.Fatalf("teardown step %q must be always(): %+v", name, step)
		}
	}
}

func workflowTestEnvForTest(t *testing.T, overrides map[string]string) []string {
	t.Helper()
	env := make([]string, 0, len(os.Environ())+len(overrides))
	for _, entry := range os.Environ() {
		key, _, found := strings.Cut(entry, "=")
		if !found {
			continue
		}
		if _, overridden := overrides[key]; overridden {
			continue
		}
		env = append(env, entry)
	}
	for key, value := range overrides {
		env = append(env, key+"="+value)
	}
	return env
}

func runE2EStagingScriptForTest(t *testing.T, script string, env []string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bash", "-c", script) //nolint:gosec // script comes from the repository E2E workflow fixture in test.
	cmd.Env = env
	output, err := cmd.CombinedOutput()
	return string(output), err
}

func writeE2EStagingArtifactsForTest(t *testing.T, runnerTemp string) string {
	t.Helper()
	artifactDir := filepath.Join(runnerTemp, "e2e-artifacts")
	if err := os.MkdirAll(filepath.Join(artifactDir, "nested"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(artifactDir, "nested", "ready-terminal.png"), []byte("allowed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(artifactDir, "nested", "secret.txt"), []byte("denied"), 0o600); err != nil {
		t.Fatal(err)
	}
	return artifactDir
}

func TestE2EWorkflowStagingFailsWhenFindFails(t *testing.T) {
	job := loadE2EWorkflowJobForTest(t)
	_, staging := findE2EWorkflowStepForTest(t, job, "Stage allowlisted E2E artifacts")

	t.Run("successful staging publishes allowlisted files only", func(t *testing.T) {
		runnerTemp := t.TempDir()
		artifactDir := writeE2EStagingArtifactsForTest(t, runnerTemp)
		output, err := runE2EStagingScriptForTest(t, staging.Run, workflowTestEnvForTest(t, map[string]string{
			"RUNNER_TEMP":      runnerTemp,
			"E2E_ARTIFACT_DIR": artifactDir,
		}))
		if err != nil {
			t.Fatalf("staging script failed: %v\n%s", err, output)
		}
		content, err := os.ReadFile(filepath.Join(runnerTemp, "e2e-upload", "nested", "ready-terminal.png")) //nolint:gosec // path is under a test-controlled temporary directory.
		if err != nil || string(content) != "allowed" {
			t.Fatalf("allowlisted artifact not staged: content=%q err=%v", string(content), err)
		}
		if _, err := os.Stat(filepath.Join(runnerTemp, "e2e-upload", "nested", "secret.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("non-allowlisted artifact was staged: %v", err)
		}
		if _, err := os.Stat(filepath.Join(runnerTemp, "e2e-upload-staging")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("staging directory was not moved: %v", err)
		}
	})

	t.Run("failing find aborts before publishing upload", func(t *testing.T) {
		runnerTemp := t.TempDir()
		artifactDir := writeE2EStagingArtifactsForTest(t, runnerTemp)
		uploadDir := filepath.Join(runnerTemp, "e2e-upload")
		fakeBin := t.TempDir()
		fakeFind := filepath.Join(fakeBin, "find")
		if err := os.WriteFile(fakeFind, []byte("#!/bin/sh\necho SENTINEL_FIND_FAILURE >&2\nexit 1\n"), 0o700); err != nil { //nolint:gosec // test stub must be executable.
			t.Fatal(err)
		}
		envOverrides := map[string]string{
			"RUNNER_TEMP":      runnerTemp,
			"E2E_ARTIFACT_DIR": artifactDir,
			"PATH":             fakeBin + string(os.PathListSeparator) + os.Getenv("PATH"),
		}
		output, err := runE2EStagingScriptForTest(t, staging.Run, workflowTestEnvForTest(t, envOverrides))
		if err == nil {
			t.Fatalf("staging script succeeded despite failing find:\n%s", output)
		}
		if !strings.Contains(output, "SENTINEL_FIND_FAILURE") {
			t.Fatalf("expected failing find output, got:\n%s", output)
		}
		if _, err := os.Stat(uploadDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("partial upload was published despite find failure: %v", err)
		}
		if _, err := os.Stat(filepath.Join(runnerTemp, "e2e-upload-staging")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("staging directory was left behind: %v", err)
		}
		entries, err := os.ReadDir(runnerTemp)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if entry.Name() == "e2e-artifacts" {
				continue
			}
			t.Fatalf("unexpected leftover %q in RUNNER_TEMP after find failure", entry.Name())
		}
	})
}
