package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type recordingSuiteResult struct {
	called bool
	opts   Options
	report Report
	err    error
}

func testBrowserImageID() string {
	return "sha256:" + strings.Repeat("a", 64)
}

const mainTestGUIFeature = `Feature: GUI baseline

  Scenario Outline: Baseline through <channel>
    Given I started challenge "basic-workload" through "<channel>"
    Then only these checks pass after Start:
      | check ID |
      | namespace-exists |

    Examples:
      | channel |
      | GUI     |
`

const mainTestCLIFeature = `Feature: CLI baseline

  Scenario Outline: Baseline through <channel>
    Given I started challenge "basic-workload" through "<channel>"
    Then only these checks pass after Start:
      | check ID |
      | namespace-exists |

    Examples:
      | channel |
      | CLI     |
`

func writeMainTestFeatures(t *testing.T, repo, feature string) {
	t.Helper()
	featuresDir := filepath.Join(repo, "internal", "e2e", "features")
	if err := os.RemoveAll(featuresDir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(featuresDir, "playability"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(featuresDir, "playability", "fixture.feature"), []byte(feature), 0o600); err != nil {
		t.Fatal(err)
	}
}

func ensureMainTestSuiteFixture(t *testing.T, repo string) {
	t.Helper()
	challengeDir := filepath.Join(repo, "challenges", "basic-workload")
	if _, err := os.Stat(challengeDir); errors.Is(err, os.ErrNotExist) {
		source := filepath.Join(repoRootForTest(t), "challenges", "basic-workload")
		if err := copyChallengeTree(source, challengeDir); err != nil {
			t.Fatal(err)
		}
	} else if err != nil {
		t.Fatal(err)
	}
	featuresDir := filepath.Join(repo, "internal", "e2e", "features")
	if _, err := os.Stat(featuresDir); errors.Is(err, os.ErrNotExist) {
		writeMainTestFeatures(t, repo, mainTestGUIFeature)
	} else if err != nil {
		t.Fatal(err)
	}
}

func newMainTestDeps(t *testing.T, repo string, extraEnv map[string]string) (mainDeps, *recordingSuiteResult) {
	t.Helper()
	ensureMainTestSuiteFixture(t, repo)
	rec := &recordingSuiteResult{}
	envValues := map[string]string{}
	for key, value := range extraEnv {
		envValues[key] = value
	}
	available := map[string]string{
		"kind":    "/usr/bin/kind",
		"docker":  "/usr/bin/docker",
		"kubectl": "/usr/bin/kubectl",
		"trivy":   "/usr/local/bin/trivy",
		"tee":     "/usr/bin/tee",
		"ls":      "/usr/bin/ls",
		"whoami":  "/usr/bin/whoami",
		"vim":     "/usr/bin/vim",
	}
	deps := mainDeps{
		getwd:     func() (string, error) { return repo, nil },
		lookupEnv: testEnvLookup(envValues),
		lookPath: func(name string) (string, error) {
			if path, ok := available[name]; ok {
				return path, nil
			}
			return "", errors.New("executable not found")
		},
		runCommand: func(_ context.Context, name string, args ...string) ([]byte, error) {
			switch name {
			case "docker":
				if len(args) > 0 && args[0] == "info" {
					return []byte("ok"), nil
				}
				if len(args) > 1 && args[0] == "buildx" && args[1] == "version" {
					return []byte("github.com/docker/buildx v0.0.0\n"), nil
				}
			case "/usr/bin/vi":
				return []byte("-Z restricted mode"), nil
			}
			return nil, errors.New("unexpected command")
		},
		buildBrowser: func(_ context.Context, _ string, tag string) (*preparedBrowserImage, error) {
			prepared := testBrowserPrepared()
			prepared.Tag = tag
			return prepared, nil
		},
		scanBrowser: func(_ context.Context, _ string, tag, expectedID string) (*preparedBrowserImage, error) {
			prepared := testBrowserPrepared()
			prepared.Tag = tag
			if expectedID != "" {
				prepared.ID = expectedID
			}
			return prepared, nil
		},
		runSuite: func(_ context.Context, opts Options) (Report, error) {
			rec.called = true
			rec.opts = opts
			return rec.report, rec.err
		},
	}
	return deps, rec
}

func TestRunMainPassingRunPrintsOutcomesArtifactsAndRecovery(t *testing.T) {
	repo := t.TempDir()
	deps, rec := newMainTestDeps(t, repo, nil)
	rec.report = Report{
		Cluster: ClusterReport{
			Name:             "ck-train-kind",
			Context:          "kind-ck-train-kind",
			Ownership:        ownershipReused,
			ManualDeleteHint: "kind delete cluster --name ck-train-kind",
		},
		ClusterName:      "ck-train-kind",
		Context:          "kind-ck-train-kind",
		Ownership:        ownershipReused,
		ManualDeleteHint: "kind delete cluster --name ck-train-kind",
		Examples: []ExampleReport{{
			FeatureURI:       "playability/basic-workload.feature",
			Channel:          "GUI",
			ChallengeID:      "basic-workload",
			Namespace:        "ck-train-e2e-abc",
			NamespaceUID:     "uid-1",
			Passed:           true,
			DeletionState:    namespaceDeletionConfirmed,
			DeletionAccepted: true,
			Artifacts:        []string{"/tmp/artifacts/verified-terminal.png"},
		}},
		Passed: true,
	}
	var stdout, stderr bytes.Buffer
	code := runMain(context.Background(), &stdout, &stderr, deps)
	if code != exitPassed {
		t.Fatalf("exit code=%d want %d; stderr=%s", code, exitPassed, stderr.String())
	}
	if !rec.called {
		t.Fatal("suite was not called after successful preflight")
	}
	if rec.opts.preparedBrowser == nil || rec.opts.preparedBrowser.ID != testBrowserImageID() {
		t.Fatalf("browser gate was not passed to suite: %+v", rec.opts.preparedBrowser)
	}
	if rec.opts.BrowserImageTag != defaultBrowserImageTag {
		t.Fatalf("default browser image tag=%q want %q", rec.opts.BrowserImageTag, defaultBrowserImageTag)
	}
	output := stdout.String()
	for _, wanted := range []string{
		"E2E suite: passed",
		"example: channel=GUI challenge=basic-workload namespace=ck-train-e2e-abc passed=true",
		"artifact: /tmp/artifacts/verified-terminal.png",
		"cluster: name=ck-train-kind context=kind-ck-train-kind ownership=reused",
		"manualDeleteHint: kind delete cluster --name ck-train-kind",
		"Recovery guidance",
		"freshKubeconfig:",
	} {
		if !strings.Contains(output, wanted) {
			t.Fatalf("stdout missing %q:\n%s", wanted, output)
		}
	}
	if stderr.Len() != 0 {
		t.Fatalf("unexpected stderr: %s", stderr.String())
	}
}

func TestProbeWritableDirectoryCreatesAndRemovesProbe(t *testing.T) {
	dir := t.TempDir()
	if err := probeWritableDirectory(dir); err != nil {
		t.Fatalf("probe writable directory: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("probe left files behind: %v", entries)
	}
	if err := probeWritableDirectory(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("probe of missing directory unexpectedly succeeded")
	}
}

func TestRunMainArtifactDestinationProbeFailureExitsTwoAndNeverCallsRun(t *testing.T) {
	t.Run("existing destination probe denied", func(t *testing.T) {
		repo := t.TempDir()
		destination := filepath.Join(repo, "artifact-destination")
		if err := os.MkdirAll(destination, 0o755); err != nil { //nolint:gosec // test directory permissions intentionally look writable by mode bits.
			t.Fatal(err)
		}
		deps, rec := newMainTestDeps(t, repo, map[string]string{"E2E_ARTIFACT_DIR": destination})
		probed := ""
		deps.probeWritable = func(path string) error {
			probed = path
			return errors.New("permission denied")
		}
		var stdout, stderr bytes.Buffer
		code := runMain(context.Background(), &stdout, &stderr, deps)
		if code != exitInvalid {
			t.Fatalf("exit code=%d want %d; stderr=%s", code, exitInvalid, stderr.String())
		}
		if rec.called {
			t.Fatal("inaccessible artifact destination called Run")
		}
		if probed != destination {
			t.Fatalf("probe path=%q want %q", probed, destination)
		}
		if !strings.Contains(stderr.String(), "artifact destination is not writable or traversable") {
			t.Fatalf("stderr missing effective-write diagnostic: %s", stderr.String())
		}
	})

	t.Run("missing child probes nearest existing ancestor", func(t *testing.T) {
		repo := t.TempDir()
		ancestor := filepath.Join(repo, "existing-parent")
		if err := os.MkdirAll(ancestor, 0o755); err != nil { //nolint:gosec // test directory permissions intentionally look writable by mode bits.
			t.Fatal(err)
		}
		destination := filepath.Join(ancestor, "missing", "artifacts")
		deps, rec := newMainTestDeps(t, repo, map[string]string{"E2E_ARTIFACT_DIR": destination})
		probed := ""
		deps.probeWritable = func(path string) error {
			probed = path
			return errors.New("permission denied")
		}
		var stdout, stderr bytes.Buffer
		code := runMain(context.Background(), &stdout, &stderr, deps)
		if code != exitInvalid {
			t.Fatalf("exit code=%d want %d; stderr=%s", code, exitInvalid, stderr.String())
		}
		if rec.called {
			t.Fatal("inaccessible artifact parent called Run")
		}
		if probed != ancestor {
			t.Fatalf("probe path=%q want ancestor %q", probed, ancestor)
		}
		if !strings.Contains(stderr.String(), "artifact destination parent is not writable or traversable") {
			t.Fatalf("stderr missing parent effective-write diagnostic: %s", stderr.String())
		}
	})

	t.Run("missing child under symlinked ancestor probes traversable ancestor", func(t *testing.T) {
		repo := t.TempDir()
		target := filepath.Join(repo, "real-parent")
		if err := os.MkdirAll(target, 0o755); err != nil { //nolint:gosec // test directory permissions intentionally look writable by mode bits.
			t.Fatal(err)
		}
		link := filepath.Join(repo, "linked-parent")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		destination := filepath.Join(link, "missing", "artifacts")
		deps, rec := newMainTestDeps(t, repo, map[string]string{"E2E_ARTIFACT_DIR": destination})
		probed := ""
		deps.probeWritable = func(path string) error {
			probed = path
			return errors.New("permission denied")
		}
		var stdout, stderr bytes.Buffer
		code := runMain(context.Background(), &stdout, &stderr, deps)
		if code != exitInvalid {
			t.Fatalf("exit code=%d want %d; stderr=%s", code, exitInvalid, stderr.String())
		}
		if rec.called {
			t.Fatal("inaccessible symlinked artifact parent called Run")
		}
		if probed != link {
			t.Fatalf("probe path=%q want symlinked ancestor %q", probed, link)
		}
		if !strings.Contains(stderr.String(), "artifact destination parent is not writable or traversable") {
			t.Fatalf("stderr missing symlinked-ancestor effective-write diagnostic: %s", stderr.String())
		}
	})
}

func TestRunMainRendersWorkloadTimeoutDiagnosticsWithoutSensitiveContent(t *testing.T) {
	repo := t.TempDir()
	deps, rec := newMainTestDeps(t, repo, nil)
	int64Ptr := func(value int64) *int64 { return &value }
	diagnostics := []workloadDiagnostic{{
		APIVersion:         "apps/v1",
		Kind:               "Deployment",
		Name:               "web",
		Namespace:          "ck-train-e2e-timeout",
		Exists:             true,
		Replicas:           int64Ptr(3),
		ReadyReplicas:      int64Ptr(1),
		AvailableReplicas:  int64Ptr(1),
		ObservedGeneration: int64Ptr(4),
	}, {
		APIVersion: "apps/v1",
		Kind:       "Deployment",
		Name:       "SENTINEL_NAME\n",
		Namespace:  "ns\nSENTINEL_NAMESPACE",
		Exists:     true,
		Problem:    "SENTINEL_PROBLEM",
	}, {
		APIVersion: "apps/v1",
		Kind:       "SENTINEL_KIND",
		Name:       "web",
		Namespace:  "ck-train-e2e-timeout",
	}}
	for index := 0; index < 10; index++ {
		diagnostics = append(diagnostics, workloadDiagnostic{
			APIVersion: "apps/v1",
			Kind:       "Deployment",
			Name:       "extra",
			Namespace:  "ck-train-e2e-timeout",
			Exists:     true,
		})
	}
	rec.report = Report{
		Examples: []ExampleReport{{
			Channel:             "CLI",
			ChallengeID:         "basic-workload",
			Namespace:           "ck-train-e2e-timeout",
			Passed:              false,
			DeletionState:       namespaceDeletionRetained,
			Errors:              []string{"verification_timeout attempts=4 deployment_available(deployment_available) available=1 expected=3"},
			WorkloadDiagnostics: diagnostics,
		}},
		Passed: false,
	}
	rec.err = errors.New("1 of 1 examples failed")
	var stdout, stderr bytes.Buffer
	code := runMain(context.Background(), &stdout, &stderr, deps)
	if code != exitFailed {
		t.Fatalf("exit code=%d want %d", code, exitFailed)
	}
	output := stdout.String()
	if !strings.Contains(output, "workloadDiagnostic: Deployment/web namespace=ck-train-e2e-timeout exists=true replicas=3 ready=1 available=1 observedGeneration=4") {
		t.Fatalf("stdout missing workload timeout diagnostics:\n%s", output)
	}
	if !strings.Contains(output, "verification_timeout attempts=4") {
		t.Fatalf("stdout missing timeout error summary:\n%s", output)
	}
	if strings.Contains(output+stderr.String(), "SENTINEL") {
		t.Fatalf("diagnostic output leaked sensitive content:\nstdout=%s\nstderr=%s", output, stderr.String())
	}
	if count := strings.Count(output, "workloadDiagnostic:"); count != 10 {
		t.Fatalf("rendered diagnostics=%d want bounded 10", count)
	}
}

func TestRunMainPreflightFailuresExitTwoAndNeverCallRun(t *testing.T) {
	cases := []struct {
		name     string
		setup    func(t *testing.T, repo string) (mainDeps, *recordingSuiteResult)
		wantText string
	}{
		{
			name: "missing kind",
			setup: func(t *testing.T, repo string) (mainDeps, *recordingSuiteResult) {
				deps, rec := newMainTestDeps(t, repo, nil)
				original := deps.lookPath
				deps.lookPath = func(name string) (string, error) {
					if name == "kind" {
						return "", errors.New("not found")
					}
					return original(name)
				}
				return deps, rec
			},
			wantText: "kind executable not found",
		},
		{
			name: "docker daemon unreachable",
			setup: func(t *testing.T, repo string) (mainDeps, *recordingSuiteResult) {
				deps, rec := newMainTestDeps(t, repo, nil)
				base := deps.runCommand
				deps.runCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
					if name == "docker" {
						return []byte("raw daemon diagnostic"), errors.New("exit status 1")
					}
					return base(ctx, name, args...)
				}
				return deps, rec
			},
			wantText: "docker daemon is not reachable",
		},
		{
			name: "docker buildx missing or broken",
			setup: func(t *testing.T, repo string) (mainDeps, *recordingSuiteResult) {
				deps, rec := newMainTestDeps(t, repo, nil)
				base := deps.runCommand
				deps.runCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
					if name == "docker" && len(args) > 1 && args[0] == "buildx" && args[1] == "version" {
						return []byte("docker: 'buildx' is not a docker command"), errors.New("exit status 1")
					}
					return base(ctx, name, args...)
				}
				return deps, rec
			},
			wantText: "docker buildx plugin is missing or broken",
		},
		{
			name: "missing kubectl",
			setup: func(t *testing.T, repo string) (mainDeps, *recordingSuiteResult) {
				deps, rec := newMainTestDeps(t, repo, nil)
				original := deps.lookPath
				deps.lookPath = func(name string) (string, error) {
					if name == "kubectl" {
						return "", errors.New("not found")
					}
					return original(name)
				}
				return deps, rec
			},
			wantText: "kubectl executable not found",
		},
		{
			name: "missing trivy",
			setup: func(t *testing.T, repo string) (mainDeps, *recordingSuiteResult) {
				deps, rec := newMainTestDeps(t, repo, nil)
				original := deps.lookPath
				deps.lookPath = func(name string) (string, error) {
					if name == "trivy" {
						return "", errors.New("not found")
					}
					return original(name)
				}
				return deps, rec
			},
			wantText: "trivy executable not found",
		},
		{
			name: "missing bash",
			setup: func(t *testing.T, repo string) (mainDeps, *recordingSuiteResult) {
				deps, rec := newMainTestDeps(t, repo, nil)
				deps.stat = func(path string) (os.FileInfo, error) {
					if path == "/bin/bash" {
						return nil, os.ErrNotExist
					}
					return os.Stat(path)
				}
				return deps, rec
			},
			wantText: "/bin/bash is required",
		},
		{
			name: "missing terminal tool",
			setup: func(t *testing.T, repo string) (mainDeps, *recordingSuiteResult) {
				deps, rec := newMainTestDeps(t, repo, nil)
				original := deps.lookPath
				deps.lookPath = func(name string) (string, error) {
					if name == "tee" {
						return "", errors.New("not found")
					}
					return original(name)
				}
				return deps, rec
			},
			wantText: "tee executable not found",
		},
		{
			name: "missing supported editor",
			setup: func(t *testing.T, repo string) (mainDeps, *recordingSuiteResult) {
				deps, rec := newMainTestDeps(t, repo, nil)
				original := deps.lookPath
				deps.lookPath = func(name string) (string, error) {
					if name == "vim" || name == "vi" {
						return "", errors.New("not found")
					}
					return original(name)
				}
				return deps, rec
			},
			wantText: "no supported editor found",
		},
		{
			name: "vi without restricted mode",
			setup: func(t *testing.T, repo string) (mainDeps, *recordingSuiteResult) {
				deps, rec := newMainTestDeps(t, repo, nil)
				originalLookPath := deps.lookPath
				deps.lookPath = func(name string) (string, error) {
					if name == "vim" {
						return "", errors.New("not found")
					}
					if name == "vi" {
						return "/usr/bin/vi", nil
					}
					return originalLookPath(name)
				}
				base := deps.runCommand
				deps.runCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
					if name == "/usr/bin/vi" {
						return []byte("plain vi help"), nil
					}
					return base(ctx, name, args...)
				}
				return deps, rec
			},
			wantText: "vi is installed without restricted-mode",
		},
		{
			name: "browser image destination tag invalid",
			setup: func(t *testing.T, repo string) (mainDeps, *recordingSuiteResult) {
				deps, rec := newMainTestDeps(t, repo, map[string]string{
					"CKTRAIN_E2E_BROWSER_IMAGE": "chromedp/headless-shell:" + testSyntheticBrowserVer + "@" + testSyntheticBrowserDigest,
				})
				return deps, rec
			},
			wantText: "browser image destination tag",
		},
		{
			name: "browser gate blocked by findings",
			setup: func(t *testing.T, repo string) (mainDeps, *recordingSuiteResult) {
				deps, rec := newMainTestDeps(t, repo, nil)
				deps.scanBrowser = func(context.Context, string, string, string) (*preparedBrowserImage, error) {
					return nil, errors.New("browser image scan blocked: HIGH/CRITICAL findings or scanner error")
				}
				return deps, rec
			},
			wantText: "browser image scan blocked",
		},
		{
			name: "invalid artifact destination",
			setup: func(t *testing.T, repo string) (mainDeps, *recordingSuiteResult) {
				blocked := filepath.Join(repo, "artifact-file")
				if err := os.WriteFile(blocked, []byte("not a directory"), 0o600); err != nil {
					t.Fatal(err)
				}
				deps, rec := newMainTestDeps(t, repo, map[string]string{"E2E_ARTIFACT_DIR": blocked})
				return deps, rec
			},
			wantText: "artifact destination is not a directory",
		},
		{
			name: "invalid cluster name",
			setup: func(t *testing.T, repo string) (mainDeps, *recordingSuiteResult) {
				deps, rec := newMainTestDeps(t, repo, map[string]string{"KIND_CLUSTER_NAME": "bad cluster"})
				return deps, rec
			},
			wantText: "invalid kind cluster name",
		},
		{
			name: "invalid reuse-only value",
			setup: func(t *testing.T, repo string) (mainDeps, *recordingSuiteResult) {
				deps, rec := newMainTestDeps(t, repo, map[string]string{"CKTRAIN_E2E_REUSE_ONLY": "yes"})
				return deps, rec
			},
			wantText: "CKTRAIN_E2E_REUSE_ONLY must be 0 or 1",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := t.TempDir()
			deps, rec := tc.setup(t, repo)
			var stdout, stderr bytes.Buffer
			code := runMain(context.Background(), &stdout, &stderr, deps)
			if code != exitInvalid {
				t.Fatalf("exit code=%d want %d; stdout=%s stderr=%s", code, exitInvalid, stdout.String(), stderr.String())
			}
			if rec.called {
				t.Fatal("failed preflight called Run")
			}
			if !strings.Contains(stderr.String(), tc.wantText) {
				t.Fatalf("stderr missing %q:\n%s", tc.wantText, stderr.String())
			}
			for _, sensitive := range []string{"SENTINEL_LDD_DETAIL", "SENTINEL_CHROME_OUTPUT", "raw daemon diagnostic"} {
				if strings.Contains(stdout.String()+stderr.String(), sensitive) {
					t.Fatalf("preflight leaked raw command output %q:\nstdout=%s\nstderr=%s", sensitive, stdout.String(), stderr.String())
				}
			}
		})
	}
}

func TestRunMainExitOneOnSuiteFailureAndEmptyReport(t *testing.T) {
	t.Run("failed example and cleanup failure", func(t *testing.T) {
		repo := t.TempDir()
		deps, rec := newMainTestDeps(t, repo, nil)
		rec.report = Report{
			Cluster: ClusterReport{
				Name:             "ck-train-kind",
				Context:          "kind-ck-train-kind",
				Ownership:        ownershipReused,
				ManualDeleteHint: "kind delete cluster --name ck-train-kind",
			},
			ClusterName:      "ck-train-kind",
			Context:          "kind-ck-train-kind",
			Ownership:        ownershipReused,
			ManualDeleteHint: "kind delete cluster --name ck-train-kind",
			Examples: []ExampleReport{{
				FeatureURI:    "playability/basic-workload.feature",
				Channel:       "GUI",
				ChallengeID:   "basic-workload",
				Namespace:     "ck-train-e2e-retained",
				NamespaceUID:  "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
				Passed:        false,
				DeletionState: namespaceDeletionRetained,
				Errors:        []string{"namespace_cleanup_failed state=retained"},
			}},
			Errors: []string{"suite_run_failed"},
			Passed: false,
		}
		rec.err = errors.New("1 of 2 examples failed")
		var stdout, stderr bytes.Buffer
		code := runMain(context.Background(), &stdout, &stderr, deps)
		if code != exitFailed {
			t.Fatalf("exit code=%d want %d", code, exitFailed)
		}
		output := stdout.String()
		for _, wanted := range []string{
			"E2E suite: failed",
			"passed=false",
			"namespace_cleanup_failed state=retained",
			"suiteErrors: suite_run_failed",
			"manualDeleteHint: kind delete cluster --name ck-train-kind",
			"Recovery guidance",
			"namespace=ck-train-e2e-retained",
			"cleanupHelper: CleanupRecoveryNamespace",
		} {
			if !strings.Contains(output, wanted) {
				t.Fatalf("stdout missing %q:\n%s", wanted, output)
			}
		}
		if !strings.Contains(stderr.String(), "e2e suite error:") {
			t.Fatalf("stderr missing suite error: %s", stderr.String())
		}
	})

	t.Run("empty report", func(t *testing.T) {
		repo := t.TempDir()
		deps, rec := newMainTestDeps(t, repo, nil)
		rec.report = Report{}
		var stdout, stderr bytes.Buffer
		code := runMain(context.Background(), &stdout, &stderr, deps)
		if code != exitFailed {
			t.Fatalf("exit code=%d want %d", code, exitFailed)
		}
		if !strings.Contains(stdout.String(), "E2E suite: failed") || !strings.Contains(stdout.String(), "examples: none") {
			t.Fatalf("empty report output=%s", stdout.String())
		}
		if strings.Contains(stdout.String(), "Recovery guidance") {
			t.Fatalf("empty report should not render recovery guidance:\n%s", stdout.String())
		}
		if stderr.Len() != 0 {
			t.Fatalf("unexpected stderr: %s", stderr.String())
		}
	})

	t.Run("attempted target recovery rendering", func(t *testing.T) {
		repo := t.TempDir()
		deps, rec := newMainTestDeps(t, repo, nil)
		rec.report = Report{
			Cluster: ClusterReport{
				Name:             "ck-train-kind",
				Context:          "kind-ck-train-kind",
				Ownership:        ownershipCreationAttempted,
				ManualDeleteHint: "kind delete cluster --name ck-train-kind",
			},
			ClusterName:      "ck-train-kind",
			Context:          "kind-ck-train-kind",
			Ownership:        ownershipCreationAttempted,
			ManualDeleteHint: "kind delete cluster --name ck-train-kind",
			Errors:           []string{"target_acquisition_failed"},
			Passed:           false,
		}
		rec.err = errors.New("target acquisition failed")
		var stdout, stderr bytes.Buffer
		code := runMain(context.Background(), &stdout, &stderr, deps)
		if code != exitFailed {
			t.Fatalf("exit code=%d want %d", code, exitFailed)
		}
		output := stdout.String()
		for _, wanted := range []string{
			"ownership=creation-attempted",
			"manualDeleteHint: kind delete cluster --name ck-train-kind",
			"Recovery guidance",
			"freshKubeconfig:",
			"target_acquisition_failed",
		} {
			if !strings.Contains(output, wanted) {
				t.Fatalf("stdout missing %q:\n%s", wanted, output)
			}
		}
	})
}

func TestRunMainPassesValidatedOptionsToSuite(t *testing.T) {
	repo := t.TempDir()
	artifactDir := filepath.Join(t.TempDir(), "artifacts")
	deps, rec := newMainTestDeps(t, repo, map[string]string{
		"E2E_CONCURRENCY":           "2",
		"E2E_BROWSER_CONCURRENCY":   "1",
		"E2E_PARALLEL_CHANNELS":     "true",
		"E2E_SCREENSHOTS":           "always",
		"E2E_VIDEO":                 "on-failure",
		"CKTRAIN_E2E_REUSE_ONLY":    "1",
		"E2E_ARTIFACT_DIR":          artifactDir,
		"CKTRAIN_KIND_CLUSTER":      "ck-train-kind",
		"CKTRAIN_E2E_BROWSER_IMAGE": "ck-train-e2e-browser:custom",
	})
	rec.report = Report{Passed: true}
	var stdout, stderr bytes.Buffer
	code := runMain(context.Background(), &stdout, &stderr, deps)
	if code != exitPassed {
		t.Fatalf("exit code=%d want %d; stderr=%s", code, exitPassed, stderr.String())
	}
	if !rec.called {
		t.Fatal("suite was not called")
	}
	opts := rec.opts
	if opts.Concurrency != 2 || opts.BrowserConcurrency != 1 || !opts.ParallelChannels ||
		opts.Screenshots != "always" || opts.Video != "on-failure" || !opts.ReuseOnly ||
		opts.ArtifactDir != artifactDir || opts.BrowserImageTag != "ck-train-e2e-browser:custom" ||
		opts.preparedBrowser == nil || opts.preparedBrowser.ID != testBrowserImageID() {
		t.Fatalf("unexpected options passed to suite: %+v", opts)
	}
}

func TestRunMainBrowserModesUseSameGoGateAndExitContract(t *testing.T) {
	t.Run("build and scan mode success", func(t *testing.T) {
		for _, mode := range []struct {
			arg   string
			label string
		}{
			{"--browser-build", "built and validated"},
			{"--browser-scan", "scan passed"},
		} {
			repo := t.TempDir()
			deps, rec := newMainTestDeps(t, repo, map[string]string{"CKTRAIN_E2E_BROWSER_IMAGE": "ck-train-e2e-browser:mode"})
			var buildCalls, scanCalls int
			var gotTag string
			deps.buildBrowser = func(_ context.Context, repoRoot, tag string) (*preparedBrowserImage, error) {
				buildCalls++
				gotTag = tag
				if repoRoot != repo {
					t.Errorf("build repoRoot=%q want %q", repoRoot, repo)
				}
				prepared := testBrowserPrepared()
				prepared.Tag = tag
				return prepared, nil
			}
			var gotExpectedID string
			deps.scanBrowser = func(_ context.Context, repoRoot, tag, expectedID string) (*preparedBrowserImage, error) {
				scanCalls++
				gotTag = tag
				gotExpectedID = expectedID
				if repoRoot != repo {
					t.Errorf("scan repoRoot=%q want %q", repoRoot, repo)
				}
				prepared := testBrowserPrepared()
				prepared.Tag = tag
				if expectedID != "" {
					prepared.ID = expectedID
				}
				return prepared, nil
			}
			var stdout, stderr bytes.Buffer
			code := runMainArgs(context.Background(), &stdout, &stderr, []string{mode.arg}, deps)
			if code != exitPassed {
				t.Fatalf("%s exit=%d want %d stderr=%s", mode.arg, code, exitPassed, stderr.String())
			}
			if rec.called {
				t.Fatalf("%s invoked the suite", mode.arg)
			}
			if gotTag != "ck-train-e2e-browser:mode" {
				t.Fatalf("%s tag=%q", mode.arg, gotTag)
			}
			if mode.arg == "--browser-scan" && gotExpectedID != "" {
				t.Fatalf("scan mode received unexpected expected ID %q", gotExpectedID)
			}
			if mode.arg == "--browser-build" && (buildCalls != 1 || scanCalls != 0) {
				t.Fatalf("build mode calls build=%d scan=%d", buildCalls, scanCalls)
			}
			if mode.arg == "--browser-scan" && (buildCalls != 0 || scanCalls != 1) {
				t.Fatalf("scan mode calls build=%d scan=%d", buildCalls, scanCalls)
			}
			if !strings.Contains(stdout.String(), mode.label) {
				t.Fatalf("%s stdout missing %q: %s", mode.arg, mode.label, stdout.String())
			}
		}
	})

	t.Run("blocked mode exits two and never calls suite", func(t *testing.T) {
		for _, mode := range []string{"--browser-build", "--browser-scan"} {
			repo := t.TempDir()
			deps, rec := newMainTestDeps(t, repo, nil)
			deps.buildBrowser = func(context.Context, string, string) (*preparedBrowserImage, error) {
				return nil, errors.New("browser image build failed")
			}
			deps.scanBrowser = func(context.Context, string, string, string) (*preparedBrowserImage, error) {
				return nil, errors.New("browser image scan blocked")
			}
			var stdout, stderr bytes.Buffer
			code := runMainArgs(context.Background(), &stdout, &stderr, []string{mode}, deps)
			if code != exitInvalid {
				t.Fatalf("%s exit=%d want %d", mode, code, exitInvalid)
			}
			if rec.called {
				t.Fatalf("%s blocked mode called suite", mode)
			}
			if stderr.Len() == 0 {
				t.Fatalf("%s missing failure diagnostic", mode)
			}
		}
	})

	t.Run("invalid arguments and destination tags exit two", func(t *testing.T) {
		repo := t.TempDir()
		deps, rec := newMainTestDeps(t, repo, map[string]string{"CKTRAIN_E2E_BROWSER_IMAGE": "registry.example/ck-train-e2e-browser:local"})
		var stdout, stderr bytes.Buffer
		if code := runMainArgs(context.Background(), &stdout, &stderr, []string{"--browser-build"}, deps); code != exitInvalid {
			t.Fatalf("invalid tag exit=%d want %d", code, exitInvalid)
		}
		if rec.called {
			t.Fatal("invalid tag called suite")
		}
		deps, rec = newMainTestDeps(t, repo, nil)
		for _, args := range [][]string{{"--unknown"}, {"--browser-build", "--browser-scan"}} {
			var out, errOut bytes.Buffer
			if code := runMainArgs(context.Background(), &out, &errOut, args, deps); code != exitInvalid {
				t.Fatalf("args %v exit=%d want %d", args, code, exitInvalid)
			}
			if rec.called {
				t.Fatalf("args %v called suite", args)
			}
		}
	})
}

func TestRunMainStagedBrowserIDConstraints(t *testing.T) {
	stagedImageID := "sha256:" + strings.Repeat("a", 64)
	otherImageID := "sha256:" + strings.Repeat("b", 64)

	t.Run("browser build emits immutable image ID", func(t *testing.T) {
		repo := t.TempDir()
		deps, rec := newMainTestDeps(t, repo, nil)
		var stdout, stderr bytes.Buffer
		code := runMainArgs(context.Background(), &stdout, &stderr, []string{"--browser-build"}, deps)
		if code != exitPassed {
			t.Fatalf("exit=%d want %d stderr=%s", code, exitPassed, stderr.String())
		}
		if !strings.Contains(stdout.String(), "E2E browser image ID: "+stagedImageID) {
			t.Fatalf("stdout missing immutable image ID: %s", stdout.String())
		}
		if rec.called {
			t.Fatal("browser build mode invoked the suite")
		}
	})

	t.Run("browser scan accepts matching built image ID and emits scanned ID", func(t *testing.T) {
		repo := t.TempDir()
		deps, rec := newMainTestDeps(t, repo, map[string]string{browserImageIDEnv: stagedImageID})
		var scanCalls int
		var gotExpected string
		deps.scanBrowser = func(_ context.Context, _, _ string, expectedID string) (*preparedBrowserImage, error) {
			scanCalls++
			gotExpected = expectedID
			prepared := testBrowserPrepared()
			prepared.ID = stagedImageID
			return prepared, nil
		}
		var stdout, stderr bytes.Buffer
		code := runMainArgs(context.Background(), &stdout, &stderr, []string{"--browser-scan"}, deps)
		if code != exitPassed {
			t.Fatalf("exit=%d want %d stderr=%s", code, exitPassed, stderr.String())
		}
		if scanCalls != 1 || gotExpected != stagedImageID || rec.called {
			t.Fatalf("scan=%d expected=%q suiteCalled=%t", scanCalls, gotExpected, rec.called)
		}
		if !strings.Contains(stdout.String(), "E2E browser scanned image ID: "+stagedImageID) {
			t.Fatalf("stdout missing scanned image ID: %s", stdout.String())
		}
	})

	t.Run("browser scan rejects retargeted image ID", func(t *testing.T) {
		repo := t.TempDir()
		deps, rec := newMainTestDeps(t, repo, map[string]string{browserImageIDEnv: stagedImageID})
		deps.scanBrowser = func(context.Context, string, string, string) (*preparedBrowserImage, error) {
			prepared := testBrowserPrepared()
			prepared.ID = otherImageID
			return prepared, nil
		}
		var stdout, stderr bytes.Buffer
		code := runMainArgs(context.Background(), &stdout, &stderr, []string{"--browser-scan"}, deps)
		if code != exitInvalid {
			t.Fatalf("exit=%d want %d", code, exitInvalid)
		}
		if rec.called {
			t.Fatal("retargeted scan invoked the suite")
		}
		if !strings.Contains(stderr.String(), browserImageIDEnv) {
			t.Fatalf("stderr missing identity binding diagnostic: %s", stderr.String())
		}
	})

	t.Run("invalid expected image ID fails setup before work", func(t *testing.T) {
		repo := t.TempDir()
		for _, mode := range []string{"--browser-scan", "--browser-build", ""} {
			deps, rec := newMainTestDeps(t, repo, map[string]string{browserImageIDEnv: "not-an-image-id"})
			var buildCalls, scanCalls int
			deps.buildBrowser = func(context.Context, string, string) (*preparedBrowserImage, error) {
				buildCalls++
				return nil, errors.New("unexpected build")
			}
			deps.scanBrowser = func(context.Context, string, string, string) (*preparedBrowserImage, error) {
				scanCalls++
				return nil, errors.New("unexpected scan")
			}
			var stdout, stderr bytes.Buffer
			var args []string
			if mode != "" {
				args = []string{mode}
			}
			code := runMainArgs(context.Background(), &stdout, &stderr, args, deps)
			if code != exitInvalid {
				t.Fatalf("mode %q exit=%d want %d", mode, code, exitInvalid)
			}
			if rec.called || buildCalls != 0 || scanCalls != 0 {
				t.Fatalf("mode %q worked after invalid expected ID: suite=%t build=%d scan=%d", mode, rec.called, buildCalls, scanCalls)
			}
			if !strings.Contains(stderr.String(), browserImageIDEnv) {
				t.Fatalf("mode %q stderr missing env diagnostic: %s", mode, stderr.String())
			}
		}
	})

	t.Run("suite matching expected ID visibly builds then scans then runs suite", func(t *testing.T) {
		repo := t.TempDir()
		deps, rec := newMainTestDeps(t, repo, map[string]string{browserImageIDEnv: stagedImageID})
		rec.report = Report{Passed: true}
		var order []string
		var seenScanExpected string
		deps.buildBrowser = func(_ context.Context, _, tag string) (*preparedBrowserImage, error) {
			order = append(order, "build")
			prepared := testBrowserPrepared()
			prepared.Tag = tag
			prepared.ID = stagedImageID
			return prepared, nil
		}
		deps.scanBrowser = func(_ context.Context, _, tag, expectedID string) (*preparedBrowserImage, error) {
			order = append(order, "scan")
			seenScanExpected = expectedID
			prepared := testBrowserPrepared()
			prepared.Tag = tag
			prepared.ID = stagedImageID
			return prepared, nil
		}
		originalSuite := deps.runSuite
		deps.runSuite = func(ctx context.Context, opts Options) (Report, error) {
			order = append(order, "suite")
			return originalSuite(ctx, opts)
		}
		var stdout, stderr bytes.Buffer
		code := runMainArgs(context.Background(), &stdout, &stderr, nil, deps)
		if code != exitPassed {
			t.Fatalf("exit=%d want %d stderr=%s", code, exitPassed, stderr.String())
		}
		if strings.Join(order, ",") != "build,scan,suite" {
			t.Fatalf("stage order=%v want build,scan,suite", order)
		}
		if seenScanExpected != stagedImageID {
			t.Fatalf("scan expected ID=%q want built ID %q", seenScanExpected, stagedImageID)
		}
		if !rec.called || rec.opts.BrowserImageID != stagedImageID {
			t.Fatalf("suiteCalled=%t expectedID=%q", rec.called, rec.opts.BrowserImageID)
		}
		if rec.opts.preparedBrowser == nil || rec.opts.preparedBrowser.ID != stagedImageID {
			t.Fatalf("suite prepared browser=%+v", rec.opts.preparedBrowser)
		}
		output := stdout.String()
		for _, wanted := range []string{
			"[e2e] stage 1/3: browser image build",
			"E2E browser image: built and validated",
			"E2E browser image ID: " + stagedImageID,
			"[e2e] stage 2/3: browser image scan",
			"E2E browser image: scan passed",
			"E2E browser scanned image ID: " + stagedImageID,
			"[e2e] stage 3/3: e2e suite",
		} {
			if !strings.Contains(output, wanted) {
				t.Fatalf("stdout missing %q:\n%s", wanted, output)
			}
		}
		index1, index2, index3 := strings.Index(output, "stage 1/3"), strings.Index(output, "stage 2/3"), strings.Index(output, "stage 3/3")
		if index1 < 0 || index2 < 0 || index3 < 0 || index1 >= index2 || index2 >= index3 {
			t.Fatalf("stage labels out of order: %d %d %d\n%s", index1, index2, index3, output)
		}
	})

	t.Run("suite rejects expected ID mismatch before scan", func(t *testing.T) {
		repo := t.TempDir()
		deps, rec := newMainTestDeps(t, repo, map[string]string{browserImageIDEnv: stagedImageID})
		deps.buildBrowser = func(context.Context, string, string) (*preparedBrowserImage, error) {
			prepared := testBrowserPrepared()
			prepared.ID = otherImageID
			return prepared, nil
		}
		var scanCalls int
		deps.scanBrowser = func(context.Context, string, string, string) (*preparedBrowserImage, error) {
			scanCalls++
			return nil, errors.New("scan must not run after identity mismatch")
		}
		var stdout, stderr bytes.Buffer
		code := runMainArgs(context.Background(), &stdout, &stderr, nil, deps)
		if code != exitInvalid {
			t.Fatalf("mismatch exit=%d want %d", code, exitInvalid)
		}
		if rec.called || scanCalls != 0 {
			t.Fatalf("mismatch suiteCalled=%t scanCalls=%d want false/0", rec.called, scanCalls)
		}
		if !strings.Contains(stderr.String(), browserImageIDEnv) {
			t.Fatalf("mismatch stderr missing identity diagnostic: %s", stderr.String())
		}
	})

	t.Run("suite rejects scanned image identity mismatch before suite", func(t *testing.T) {
		repo := t.TempDir()
		deps, rec := newMainTestDeps(t, repo, map[string]string{browserImageIDEnv: stagedImageID})
		deps.buildBrowser = func(context.Context, string, string) (*preparedBrowserImage, error) {
			prepared := testBrowserPrepared()
			prepared.ID = stagedImageID
			return prepared, nil
		}
		var scanCalls int
		deps.scanBrowser = func(context.Context, string, string, string) (*preparedBrowserImage, error) {
			scanCalls++
			prepared := testBrowserPrepared()
			prepared.ID = otherImageID
			return prepared, nil
		}
		var stdout, stderr bytes.Buffer
		code := runMainArgs(context.Background(), &stdout, &stderr, nil, deps)
		if code != exitInvalid {
			t.Fatalf("scan mismatch exit=%d want %d", code, exitInvalid)
		}
		if rec.called || scanCalls != 1 {
			t.Fatalf("scan mismatch suiteCalled=%t scanCalls=%d want false/1", rec.called, scanCalls)
		}
		if !strings.Contains(stderr.String(), "scan identity") {
			t.Fatalf("scan mismatch stderr missing diagnostic: %s", stderr.String())
		}
	})

	t.Run("matching expected ID cannot skip failed build or scan", func(t *testing.T) {
		repo := t.TempDir()
		t.Run("failed build", func(t *testing.T) {
			deps, rec := newMainTestDeps(t, repo, map[string]string{browserImageIDEnv: stagedImageID})
			var scanCalls int
			deps.buildBrowser = func(context.Context, string, string) (*preparedBrowserImage, error) {
				return nil, errors.New("browser image build failed")
			}
			deps.scanBrowser = func(context.Context, string, string, string) (*preparedBrowserImage, error) {
				scanCalls++
				return nil, errors.New("unexpected scan after failed build")
			}
			var stdout, stderr bytes.Buffer
			code := runMainArgs(context.Background(), &stdout, &stderr, nil, deps)
			if code != exitInvalid {
				t.Fatalf("failed build exit=%d want %d", code, exitInvalid)
			}
			if rec.called || scanCalls != 0 {
				t.Fatalf("failed build suite=%t scan=%d", rec.called, scanCalls)
			}
			if !strings.Contains(stderr.String(), "browser image build failed") {
				t.Fatalf("stderr missing build failure: %s", stderr.String())
			}
		})
		t.Run("failed scan", func(t *testing.T) {
			deps, rec := newMainTestDeps(t, repo, map[string]string{browserImageIDEnv: stagedImageID})
			var buildCalls, scanCalls int
			deps.buildBrowser = func(context.Context, string, string) (*preparedBrowserImage, error) {
				buildCalls++
				prepared := testBrowserPrepared()
				prepared.ID = stagedImageID
				return prepared, nil
			}
			deps.scanBrowser = func(context.Context, string, string, string) (*preparedBrowserImage, error) {
				scanCalls++
				return nil, errors.New("browser image scan blocked")
			}
			var stdout, stderr bytes.Buffer
			code := runMainArgs(context.Background(), &stdout, &stderr, nil, deps)
			if code != exitInvalid {
				t.Fatalf("failed scan exit=%d want %d", code, exitInvalid)
			}
			if rec.called || buildCalls != 1 || scanCalls != 1 {
				t.Fatalf("failed scan suite=%t build=%d scan=%d", rec.called, buildCalls, scanCalls)
			}
			if !strings.Contains(stderr.String(), "data") && !strings.Contains(stderr.String(), "blocked") {
				t.Fatalf("stderr missing scan failure: %s", stderr.String())
			}
		})
	})
}

func TestRunMainDefaultChannelCLIOnlySkipsBrowserProvisioning(t *testing.T) {
	repo := t.TempDir()
	deps, rec := newMainTestDeps(t, repo, nil)
	writeMainTestFeatures(t, repo, mainTestCLIFeature)
	var buildCalls, scanCalls int
	deps.buildBrowser = func(context.Context, string, string) (*preparedBrowserImage, error) {
		buildCalls++
		return nil, errors.New("browser build must not run for CLI-only suite")
	}
	deps.scanBrowser = func(context.Context, string, string, string) (*preparedBrowserImage, error) {
		scanCalls++
		return nil, errors.New("browser scan must not run for CLI-only suite")
	}
	baseLookPath := deps.lookPath
	deps.lookPath = func(name string) (string, error) {
		if name == "docker" || name == "trivy" || name == "mise" {
			return "", errors.New("browser prerequisite must not be required for CLI-only suite")
		}
		return baseLookPath(name)
	}
	baseRunCommand := deps.runCommand
	deps.runCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "docker" {
			t.Fatalf("browser prerequisite command ran for CLI-only suite: docker %v", args)
		}
		return baseRunCommand(ctx, name, args...)
	}
	rec.report = Report{Passed: true}
	var stdout, stderr bytes.Buffer
	code := runMain(context.Background(), &stdout, &stderr, deps)
	if code != exitPassed {
		t.Fatalf("exit=%d want %d stdout=%s stderr=%s", code, exitPassed, stdout.String(), stderr.String())
	}
	if !rec.called {
		t.Fatal("CLI-only suite was not invoked")
	}
	if buildCalls != 0 || scanCalls != 0 {
		t.Fatalf("CLI-only suite provisioned browser: build=%d scan=%d", buildCalls, scanCalls)
	}
	if rec.opts.preparedBrowser != nil {
		t.Fatalf("CLI-only suite received prepared browser: %+v", rec.opts.preparedBrowser)
	}
	if strings.Contains(stdout.String(), "stage 1/3") || strings.Contains(stdout.String(), "stage 2/3") {
		t.Fatalf("CLI-only stdout showed browser stages:\n%s", stdout.String())
	}
}

func TestRunMainMalformedFeatureTreeFailsBeforeBrowserProvisioning(t *testing.T) {
	repo := t.TempDir()
	deps, rec := newMainTestDeps(t, repo, nil)
	writeMainTestFeatures(t, repo, `Feature: Broken

  Scenario Outline: Broken through <channel>
    Given I started challenge "basic-workload" through "<channel>"
    Then an unsupported step
    Examples:
      | channel |
      | CLI     |
`)
	var buildCalls, scanCalls int
	deps.buildBrowser = func(context.Context, string, string) (*preparedBrowserImage, error) {
		buildCalls++
		return nil, errors.New("unexpected browser build")
	}
	deps.scanBrowser = func(context.Context, string, string, string) (*preparedBrowserImage, error) {
		scanCalls++
		return nil, errors.New("unexpected browser scan")
	}
	deps.runCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		t.Fatalf("preflight command ran after malformed feature tree: %s %v", name, args)
		return nil, errors.New("unexpected command")
	}
	var stdout, stderr bytes.Buffer
	code := runMain(context.Background(), &stdout, &stderr, deps)
	if code != exitInvalid {
		t.Fatalf("exit=%d want %d stdout=%s stderr=%s", code, exitInvalid, stdout.String(), stderr.String())
	}
	if rec.called || buildCalls != 0 || scanCalls != 0 {
		t.Fatalf("malformed feature tree reached work: suite=%t build=%d scan=%d", rec.called, buildCalls, scanCalls)
	}
	if !strings.Contains(stderr.String(), "unsupported step") {
		t.Fatalf("stderr missing malformed feature diagnostic: %s", stderr.String())
	}
}

func TestPrepareLiveEnvironmentSharesValidationAndPreflight(t *testing.T) {
	t.Run("invalid reuse-only value blocks provisioning", func(t *testing.T) {
		repo := t.TempDir()
		deps, _ := newMainTestDeps(t, repo, map[string]string{"CKTRAIN_E2E_REUSE_ONLY": "yes"})
		loadCalls := 0
		load := func(context.Context, Options) (*browserManager, *preparedBrowserImage, error) {
			loadCalls++
			return nil, nil, errors.New("unexpected provisioning")
		}
		_, _, _, err := prepareLiveEnvironment(context.Background(), repo, deps.lookupEnv, deps, load)
		if err == nil || !strings.Contains(err.Error(), "CKTRAIN_E2E_REUSE_ONLY must be 0 or 1") {
			t.Fatalf("invalid reuse-only error=%v", err)
		}
		if loadCalls != 0 {
			t.Fatalf("invalid reuse-only provisioned %d time(s)", loadCalls)
		}
	})

	t.Run("missing prerequisites block provisioning", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			missing    string
			wantPhrase string
		}{
			{name: "missing kind", missing: "kind", wantPhrase: "kind executable not found"},
			{name: "missing trivy", missing: "trivy", wantPhrase: "trivy executable not found"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				repo := t.TempDir()
				deps, _ := newMainTestDeps(t, repo, nil)
				baseLookPath := deps.lookPath
				deps.lookPath = func(name string) (string, error) {
					if name == tc.missing {
						return "", errors.New("not found")
					}
					return baseLookPath(name)
				}
				loadCalls := 0
				load := func(context.Context, Options) (*browserManager, *preparedBrowserImage, error) {
					loadCalls++
					return nil, nil, errors.New("unexpected provisioning")
				}
				_, _, _, err := prepareLiveEnvironment(context.Background(), repo, deps.lookupEnv, deps, load)
				if err == nil || !strings.Contains(err.Error(), tc.wantPhrase) {
					t.Fatalf("missing prerequisite error=%v want phrase %q", err, tc.wantPhrase)
				}
				if loadCalls != 0 {
					t.Fatalf("missing prerequisite provisioned %d time(s)", loadCalls)
				}
			})
		}
	})

	t.Run("validated options reach provisioning including expected ID", func(t *testing.T) {
		repo := t.TempDir()
		expectedID := "sha256:" + strings.Repeat("b", 64)
		deps, _ := newMainTestDeps(t, repo, map[string]string{
			"CKTRAIN_E2E_REUSE_ONLY":    "1",
			browserImageIDEnv:           expectedID,
			"CKTRAIN_E2E_BROWSER_IMAGE": "ck-train-e2e-browser:live",
		})
		loadCalls := 0
		load := func(_ context.Context, opts Options) (*browserManager, *preparedBrowserImage, error) {
			loadCalls++
			if !opts.ReuseOnly || opts.BrowserImageID != expectedID || opts.BrowserImageTag != "ck-train-e2e-browser:live" {
				t.Fatalf("live options not validated/shared: %+v", opts)
			}
			return newTestBrowserManager(t), testBrowserPrepared(), nil
		}
		opts, manager, prepared, err := prepareLiveEnvironment(context.Background(), repo, deps.lookupEnv, deps, load)
		if err != nil {
			t.Fatalf("prepareLiveEnvironment: %v", err)
		}
		if loadCalls != 1 || opts.BrowserImageID != expectedID || !opts.ReuseOnly || manager == nil || prepared == nil {
			t.Fatalf("live setup load=%d opts=%+v manager=%v prepared=%v", loadCalls, opts, manager, prepared)
		}
	})

	t.Run("expected ID mismatch blocks scan", func(t *testing.T) {
		repo := t.TempDir()
		expectedID := "sha256:" + strings.Repeat("b", 64)
		actualID := testBrowserImageSHA()
		deps, _ := newMainTestDeps(t, repo, map[string]string{browserImageIDEnv: expectedID})
		loadCalls, buildCalls, scanCalls := 0, 0, 0
		load := func(ctx context.Context, opts Options) (*browserManager, *preparedBrowserImage, error) {
			loadCalls++
			if opts.BrowserImageID != expectedID {
				t.Fatalf("expected ID not propagated: %q", opts.BrowserImageID)
			}
			manager := newTestBrowserManager(t)
			manager.ops.runCommand = func(_ context.Context, command browserCommand) browserCommandResult {
				switch command.Name {
				case "docker":
					switch command.Args[0] {
					case "info":
						return browserCommandResult{ExitCode: 0}
					case "buildx":
						return browserCommandResult{Stdout: []byte("github.com/docker/buildx v0.0.0\n"), ExitCode: 0}
					case "build":
						buildCalls++
						return browserCommandResult{Stdout: []byte(actualID), ExitCode: 0}
					case "image":
						if len(command.Args) >= 4 && command.Args[1] == "inspect" && command.Args[2] == "--format" {
							return browserCommandResult{Stdout: []byte(actualID), ExitCode: 0}
						}
						return browserCommandResult{Stdout: testImageInfoJSON(t, actualID, nil), ExitCode: 0}
					}
				case "trivy":
					scanCalls++
					return browserCommandResult{ExitCode: 0}
				}
				return browserCommandResult{ExitCode: 1}
			}
			prepared, err := manager.PrepareWithExpected(ctx, opts.BrowserImageID)
			return manager, prepared, err
		}
		_, _, _, err := prepareLiveEnvironment(context.Background(), repo, deps.lookupEnv, deps, load)
		if err == nil || !strings.Contains(err.Error(), "identity mismatch") {
			t.Fatalf("expected-ID mismatch error=%v", err)
		}
		if loadCalls != 1 || buildCalls != 1 || scanCalls != 0 {
			t.Fatalf("mismatch load=%d build=%d scan=%d want 1/1/0", loadCalls, buildCalls, scanCalls)
		}
	})
}

func TestLivePlayabilitySuitePreflightBlocksBeforeProvisioningAndTargetAcquisition(t *testing.T) {
	cases := []struct {
		name     string
		mutate   func(t *testing.T, repo string)
		wantText string
	}{
		{
			name: "missing paired GUI row",
			mutate: func(t *testing.T, repo string) {
				t.Helper()
				writeMainTestFeatures(t, repo, `Feature: Pair

  @paired-playability
  Scenario Outline: Pair
    Given I started challenge "basic-workload" through "<channel>"
    Then only these checks pass after Start:
      | check ID |
      | namespace-exists |
    Examples:
      | channel |
      | CLI |
`)
			},
			wantText: "requires exactly one CLI row and one GUI row",
		},
		{
			name: "invalid fixture",
			mutate: func(t *testing.T, repo string) {
				t.Helper()
				path := filepath.Join(repo, "challenges", "basic-workload", "solution", "solution.yaml")
				overwriteFile(t, path, readFileString(t, path)+"\n---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: bad\n  namespace: exam-basic\n")
			},
			wantText: "fixture preflight",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := t.TempDir()
			deps, _ := newMainTestDeps(t, repo, nil)
			tc.mutate(t, repo)
			loadCalls := 0
			load := func(context.Context, Options) (*browserManager, *preparedBrowserImage, error) {
				loadCalls++
				return nil, nil, errors.New("unexpected browser provisioning")
			}
			openCalls := 0
			open := func(context.Context, targetOptions) (*suiteTarget, error) {
				openCalls++
				return nil, errors.New("unexpected target acquisition")
			}
			_, err := prepareLivePlayability(context.Background(), repo, deps.lookupEnv, deps, load, open)
			if err == nil || !strings.Contains(err.Error(), tc.wantText) {
				t.Fatalf("prepareLivePlayability error=%v want text %q", err, tc.wantText)
			}
			if loadCalls != 0 || openCalls != 0 {
				t.Fatalf("preflight failure provisioned=%d openedTarget=%d want 0/0", loadCalls, openCalls)
			}
		})
	}
}

func TestRunMainValidatesSetupBeforeBrowserBuildOrScan(t *testing.T) {
	repo := t.TempDir()
	fileDestination := filepath.Join(repo, "artifact-file")
	if err := os.WriteFile(fileDestination, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	invalidEnvCases := []struct {
		name string
		env  map[string]string
	}{
		{name: "invalid screenshots", env: map[string]string{"E2E_SCREENSHOTS": "sometimes"}},
		{name: "invalid video", env: map[string]string{"E2E_VIDEO": "sometimes"}},
		{name: "invalid reuse-only", env: map[string]string{"CKTRAIN_E2E_REUSE_ONLY": "yes"}},
		{name: "invalid concurrency too large", env: map[string]string{"E2E_CONCURRENCY": "1001"}},
		{name: "invalid browser concurrency too large", env: map[string]string{"E2E_BROWSER_CONCURRENCY": "1001"}},
		{name: "invalid parallel channels", env: map[string]string{"E2E_PARALLEL_CHANNELS": "sometimes"}},
		{name: "invalid artifact destination", env: map[string]string{"E2E_ARTIFACT_DIR": fileDestination}},
	}
	for _, tc := range invalidEnvCases {
		for _, mode := range []string{"", "--browser-build", "--browser-scan"} {
			name := tc.name
			args := []string(nil)
			if mode != "" {
				name += " " + mode
				args = []string{mode}
			}
			t.Run(name, func(t *testing.T) {
				deps, rec := newMainTestDeps(t, repo, tc.env)
				var buildCalls, scanCalls int
				deps.buildBrowser = func(context.Context, string, string) (*preparedBrowserImage, error) {
					buildCalls++
					return testBrowserPrepared(), nil
				}
				deps.scanBrowser = func(context.Context, string, string, string) (*preparedBrowserImage, error) {
					scanCalls++
					return testBrowserPrepared(), nil
				}
				var stdout, stderr bytes.Buffer
				code := runMainArgs(context.Background(), &stdout, &stderr, args, deps)
				if code != exitInvalid {
					t.Fatalf("exit=%d want %d stdout=%s stderr=%s", code, exitInvalid, stdout.String(), stderr.String())
				}
				if rec.called || buildCalls != 0 || scanCalls != 0 {
					t.Fatalf("invalid setup reached work: suite=%t build=%d scan=%d", rec.called, buildCalls, scanCalls)
				}
				if stderr.Len() == 0 {
					t.Fatal("invalid setup missing diagnostic")
				}
			})
		}
	}

	preflightCases := []struct {
		name   string
		mutate func(*mainDeps, string) error
	}{
		{
			name: "missing kind",
			mutate: func(deps *mainDeps, _ string) error {
				original := deps.lookPath
				deps.lookPath = func(name string) (string, error) {
					if name == "kind" {
						return "", errors.New("not found")
					}
					return original(name)
				}
				return nil
			},
		},
		{
			name: "missing docker buildx",
			mutate: func(deps *mainDeps, _ string) error {
				base := deps.runCommand
				deps.runCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
					if name == "docker" && len(args) > 1 && args[0] == "buildx" {
						return nil, errors.New("buildx missing")
					}
					return base(ctx, name, args...)
				}
				return nil
			},
		},
		{
			name: "missing kubectl",
			mutate: func(deps *mainDeps, _ string) error {
				original := deps.lookPath
				deps.lookPath = func(name string) (string, error) {
					if name == "kubectl" {
						return "", errors.New("not found")
					}
					return original(name)
				}
				return nil
			},
		},
		{
			name: "missing trivy",
			mutate: func(deps *mainDeps, _ string) error {
				original := deps.lookPath
				deps.lookPath = func(name string) (string, error) {
					if name == "trivy" {
						return "", errors.New("not found")
					}
					return original(name)
				}
				return nil
			},
		},
		{
			name: "missing editor",
			mutate: func(deps *mainDeps, _ string) error {
				original := deps.lookPath
				deps.lookPath = func(name string) (string, error) {
					if name == "vim" || name == "vi" {
						return "", errors.New("not found")
					}
					return original(name)
				}
				return nil
			},
		},
	}
	for _, tc := range preflightCases {
		for _, mode := range []string{"", "--browser-build", "--browser-scan"} {
			t.Run(tc.name+" "+mode, func(t *testing.T) {
				deps, rec := newMainTestDeps(t, repo, nil)
				if err := tc.mutate(&deps, repo); err != nil {
					t.Fatal(err)
				}
				var buildCalls, scanCalls int
				deps.buildBrowser = func(context.Context, string, string) (*preparedBrowserImage, error) {
					buildCalls++
					return testBrowserPrepared(), nil
				}
				deps.scanBrowser = func(context.Context, string, string, string) (*preparedBrowserImage, error) {
					scanCalls++
					return testBrowserPrepared(), nil
				}
				args := []string(nil)
				if mode != "" {
					args = []string{mode}
				}
				var stdout, stderr bytes.Buffer
				code := runMainArgs(context.Background(), &stdout, &stderr, args, deps)
				if code != exitInvalid {
					t.Fatalf("exit=%d want %d stderr=%s", code, exitInvalid, stderr.String())
				}
				if rec.called || buildCalls != 0 || scanCalls != 0 {
					t.Fatalf("failed preflight reached work: suite=%t build=%d scan=%d", rec.called, buildCalls, scanCalls)
				}
			})
		}
	}
}
