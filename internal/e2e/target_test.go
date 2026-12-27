package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/PeterKopa/ck-train/internal/kube"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

func writeTargetRepo(t *testing.T, postCreate string) string {
	t.Helper()
	repo := t.TempDir()
	devcontainer := filepath.Join(repo, ".devcontainer")
	if err := os.MkdirAll(devcontainer, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(devcontainer, "post-create.sh"), []byte(postCreate), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(devcontainer, "kindconfig.yaml"), []byte("kind: Cluster\napiVersion: kind.x-k8s.io/v1alpha4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return repo
}

func testEnvLookup(values map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) {
		value, ok := values[key]
		return value, ok
	}
}

func defaultTargetTestOptions(t *testing.T, repo string, calls *[][]string) targetOptions {
	t.Helper()
	return targetOptions{
		RepoRoot:  repo,
		KindPath:  "kind",
		lookupEnv: testEnvLookup(map[string]string{"CKTRAIN_KIND_CLUSTER": "ck-train-kind"}),
		runCommand: func(_ context.Context, name string, args ...string) (string, error) {
			*calls = append(*calls, append([]string{name}, args...))
			return "", errors.New("unexpected command")
		},
		loadTarget: func(_ context.Context, options kube.TargetOptions) (*kube.Target, error) {
			return &kube.Target{
				KindClusterName: options.ClusterName,
				KubeconfigPath:  options.KubeconfigPath,
			}, nil
		},
		dynamicClientFor: func(*kube.Target) (dynamic.Interface, error) {
			return dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()), nil
		},
		waitReady: func(context.Context, *kube.Target, dynamic.Interface) error { return nil },
	}
}

func TestResolveKindClusterNamePrecedence(t *testing.T) {
	repo := t.TempDir()
	validPost := "export KIND_NODE_IMAGE=\"kindest/node:v1.37.0\"\n"
	_ = validPost
	baseRepo := filepath.Join(repo, "my-repo")
	if err := os.MkdirAll(baseRepo, 0o750); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name    string
		opts    targetOptions
		want    string
		wantErr bool
	}{
		{
			name: "KIND_CLUSTER_NAME wins",
			opts: targetOptions{RepoRoot: baseRepo, lookupEnv: testEnvLookup(map[string]string{
				"KIND_CLUSTER_NAME":    "first",
				"CKTRAIN_KIND_CLUSTER": "second",
			})},
			want: "first",
		},
		{
			name: "CKTRAIN_KIND_CLUSTER second",
			opts: targetOptions{RepoRoot: baseRepo, lookupEnv: testEnvLookup(map[string]string{
				"CKTRAIN_KIND_CLUSTER": "second",
			})},
			want: "second",
		},
		{
			name: "derived directory default",
			opts: targetOptions{RepoRoot: baseRepo, lookupEnv: testEnvLookup(map[string]string{})},
			want: "my-repo-kind",
		},
		{
			name: "invalid derived falls back",
			opts: targetOptions{RepoRoot: filepath.Join(repo, "bad name"), lookupEnv: testEnvLookup(map[string]string{})},
			want: "ck-train-kind",
		},
		{
			name: "invalid KIND_CLUSTER_NAME fails",
			opts: targetOptions{RepoRoot: baseRepo, lookupEnv: testEnvLookup(map[string]string{
				"KIND_CLUSTER_NAME": "bad name",
			})},
			wantErr: true,
		},
		{
			name: "invalid CKTRAIN_KIND_CLUSTER fails",
			opts: targetOptions{RepoRoot: baseRepo, lookupEnv: testEnvLookup(map[string]string{
				"CKTRAIN_KIND_CLUSTER": "bad/name",
			})},
			wantErr: true,
		},
		{
			name: "explicit cluster option",
			opts: targetOptions{RepoRoot: baseRepo, ClusterName: "explicit-cluster", lookupEnv: testEnvLookup(map[string]string{})},
			want: "explicit-cluster",
		},
		{
			name:    "invalid explicit option fails",
			opts:    targetOptions{RepoRoot: baseRepo, ClusterName: "bad space", lookupEnv: testEnvLookup(map[string]string{})},
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveKindClusterName(tc.opts)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("resolved %q, want %q", got, tc.want)
			}
		})
	}
}

func TestOpenTargetDiscoveryUsesExactNameAndNeverCreatesOnPrefix(t *testing.T) {
	repo := writeTargetRepo(t, "export KIND_NODE_IMAGE=\"kindest/node:v1.37.0\"\n")
	var calls [][]string
	opts := defaultTargetTestOptions(t, repo, &calls)
	opts.ReuseOnly = true
	opts.runCommand = func(_ context.Context, name string, args ...string) (string, error) {
		calls = append(calls, append([]string{name}, args...))
		return "ck-train-kind-suffix\n", nil
	}

	target, err := openTarget(context.Background(), opts)
	if err == nil || target != nil {
		t.Fatalf("expected absence failure, got target=%v err=%v", target, err)
	}
	var failure *targetFailure
	if !errors.As(err, &failure) {
		t.Fatalf("expected targetFailure, got %T: %v", err, err)
	}
	if failure.Ownership != ownershipNotAcquired {
		t.Fatalf("ownership=%q want %q", failure.Ownership, ownershipNotAcquired)
	}
	if !strings.Contains(failure.ManualDeleteHint, "kind delete cluster --name ck-train-kind") {
		t.Fatalf("manual hint=%q", failure.ManualDeleteHint)
	}
	if len(calls) != 1 || !reflect.DeepEqual(calls[0], []string{"kind", "get", "clusters"}) {
		t.Fatalf("unexpected calls: %#v", calls)
	}
}

func TestOpenTargetReusesHealthyClusterWithoutTouchingDeveloperConfig(t *testing.T) {
	repo := writeTargetRepo(t, "export KIND_NODE_IMAGE=\"kindest/node:v1.37.0\"\n")
	developerConfig := filepath.Join(t.TempDir(), "developer-kubeconfig")
	developerContent := []byte("apiVersion: v1\nkind: Config\ncurrent-context: developer\n")
	if err := os.WriteFile(developerConfig, developerContent, 0o600); err != nil {
		t.Fatal(err)
	}

	for run := 0; run < 2; run++ {
		var calls [][]string
		var rawPaths []string
		opts := targetOptions{
			RepoRoot: repo,
			lookupEnv: testEnvLookup(map[string]string{
				"CKTRAIN_KIND_CLUSTER": "ck-train-kind",
				"KUBECONFIG":           developerConfig,
			}),
			runCommand: func(_ context.Context, name string, args ...string) (string, error) {
				calls = append(calls, append([]string{name}, args...))
				switch {
				case reflect.DeepEqual(args, []string{"get", "clusters"}):
					return "ck-train-kind\nother-cluster\n", nil
				case reflect.DeepEqual(args, []string{"get", "kubeconfig", "--name", "ck-train-kind"}):
					return "apiVersion: v1\nkind: Config\nclusters: []\n", nil
				default:
					return "", errors.New("unexpected kind command")
				}
			},
			loadTarget: func(_ context.Context, options kube.TargetOptions) (*kube.Target, error) {
				if options.ClusterName != "ck-train-kind" {
					t.Fatalf("cluster=%q", options.ClusterName)
				}
				if options.KubeconfigPath == "" || options.KubeconfigPath == developerConfig {
					t.Fatalf("unsafe raw kubeconfig path %q", options.KubeconfigPath)
				}
				info, err := os.Stat(options.KubeconfigPath)
				if err != nil {
					t.Fatalf("raw kubeconfig missing: %v", err)
				}
				if info.Mode().Perm() != 0o600 {
					t.Fatalf("raw kubeconfig mode=%o want 600", info.Mode().Perm())
				}
				dirInfo, err := os.Stat(filepath.Dir(options.KubeconfigPath))
				if err != nil {
					t.Fatalf("raw dir missing: %v", err)
				}
				if dirInfo.Mode().Perm() != 0o700 {
					t.Fatalf("raw dir mode=%o want 700", dirInfo.Mode().Perm())
				}
				rawPaths = append(rawPaths, options.KubeconfigPath)
				return &kube.Target{KindClusterName: options.ClusterName, KubeconfigPath: options.KubeconfigPath}, nil
			},
			dynamicClientFor: func(*kube.Target) (dynamic.Interface, error) {
				return dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()), nil
			},
			waitReady: func(context.Context, *kube.Target, dynamic.Interface) error { return nil },
		}
		target, err := openTarget(context.Background(), opts)
		if err != nil {
			t.Fatalf("openTarget run %d: %v", run, err)
		}
		if target.Ownership != ownershipReused || target.ClusterName != "ck-train-kind" || target.Context != "kind-ck-train-kind" {
			t.Fatalf("unexpected target %+v", target)
		}
		if target.ManualDeleteHint != "kind delete cluster --name ck-train-kind" {
			t.Fatalf("hint=%q", target.ManualDeleteHint)
		}
		if len(calls) != 2 || calls[0][1] != "get" || calls[0][2] != "clusters" || calls[1][2] != "kubeconfig" || calls[1][3] != "--name" || calls[1][4] != "ck-train-kind" {
			t.Fatalf("unexpected kind calls: %#v", calls)
		}
		for _, call := range calls {
			for _, arg := range call {
				if arg == "create" || arg == "delete" || arg == "export" {
					t.Fatalf("reuse must not mutate clusters: %#v", calls)
				}
			}
		}
		if len(rawPaths) != 1 {
			t.Fatalf("rawPaths=%v", rawPaths)
		}
		if _, err := os.Stat(rawPaths[0]); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("raw kubeconfig was not removed: %v", err)
		}
		if err := target.Close(); err != nil {
			t.Fatalf("close: %v", err)
		}
	}
	after, err := os.ReadFile(developerConfig) //nolint:gosec // test-controlled developer kubeconfig path.
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(developerContent) {
		t.Fatalf("developer kubeconfig changed: %q", after)
	}
}

func TestOpenTargetUnhealthyExistingFailsWithoutReplacement(t *testing.T) {
	repo := writeTargetRepo(t, "export KIND_NODE_IMAGE=\"kindest/node:v1.37.0\"\n")
	var calls [][]string
	var rawPath string
	opts := targetOptions{
		RepoRoot:  repo,
		lookupEnv: testEnvLookup(map[string]string{"CKTRAIN_KIND_CLUSTER": "ck-train-kind"}),
		runCommand: func(_ context.Context, name string, args ...string) (string, error) {
			calls = append(calls, append([]string{name}, args...))
			if reflect.DeepEqual(args, []string{"get", "clusters"}) {
				return "ck-train-kind\n", nil
			}
			if reflect.DeepEqual(args, []string{"get", "kubeconfig", "--name", "ck-train-kind"}) {
				return "apiVersion: v1\nkind: Config\n", nil
			}
			return "", errors.New("unexpected command")
		},
		loadTarget: func(_ context.Context, options kube.TargetOptions) (*kube.Target, error) {
			rawPath = options.KubeconfigPath
			return &kube.Target{KindClusterName: options.ClusterName, KubeconfigPath: options.KubeconfigPath}, nil
		},
		dynamicClientFor: func(*kube.Target) (dynamic.Interface, error) {
			return dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()), nil
		},
		waitReady: func(context.Context, *kube.Target, dynamic.Interface) error {
			return errors.New("node is not Ready")
		},
	}
	target, err := openTarget(context.Background(), opts)
	if err == nil || target != nil {
		t.Fatalf("expected unhealthy failure, got %+v %v", target, err)
	}
	var failure *targetFailure
	if !errors.As(err, &failure) || failure.Ownership != ownershipNotAcquired {
		t.Fatalf("unexpected error %T %v", err, err)
	}
	if _, statErr := os.Stat(rawPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("raw kubeconfig retained: %v", statErr)
	}
	for _, call := range calls {
		for _, arg := range call {
			if arg == "create" || arg == "delete" {
				t.Fatalf("unhealthy reuse must not replace: %#v", calls)
			}
		}
	}
}

func TestOpenTargetDiscoveryErrorFailsWithoutCreate(t *testing.T) {
	repo := writeTargetRepo(t, "export KIND_NODE_IMAGE=\"kindest/node:v1.37.0\"\n")
	var calls [][]string
	opts := defaultTargetTestOptions(t, repo, &calls)
	opts.runCommand = func(_ context.Context, name string, args ...string) (string, error) {
		calls = append(calls, append([]string{name}, args...))
		return "", errors.New("kind is unavailable")
	}
	_, err := openTarget(context.Background(), opts)
	if err == nil {
		t.Fatal("expected discovery error")
	}
	if len(calls) != 1 {
		t.Fatalf("discovery failure invoked more commands: %#v", calls)
	}
}

func TestOpenTargetReuseOnlyAbsentDoesNotCreate(t *testing.T) {
	repo := writeTargetRepo(t, "export KIND_NODE_IMAGE=\"kindest/node:v1.37.0\"\n")
	var calls [][]string
	opts := defaultTargetTestOptions(t, repo, &calls)
	opts.ReuseOnly = true
	opts.runCommand = func(_ context.Context, name string, args ...string) (string, error) {
		calls = append(calls, append([]string{name}, args...))
		return "other\n", nil
	}
	_, err := openTarget(context.Background(), opts)
	if err == nil || !strings.Contains(err.Error(), "reuse-only") {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(calls) != 1 {
		t.Fatalf("reuse-only absence invoked more commands: %#v", calls)
	}
}

func TestOpenTargetCreatesOnlyOnConfirmedAbsence(t *testing.T) {
	repo := writeTargetRepo(t, "echo would-run\n# export KIND_NODE_IMAGE=\"kindest/node:v0.0.0\"\nexport KIND_NODE_IMAGE=\"kindest/node:v1.37.0\"\n")
	var calls [][]string
	var createArgs []string
	var rawPath string
	opts := targetOptions{
		RepoRoot:  repo,
		lookupEnv: testEnvLookup(map[string]string{"CKTRAIN_KIND_CLUSTER": "ck-train-kind"}),
		runCommand: func(_ context.Context, name string, args ...string) (string, error) {
			calls = append(calls, append([]string{name}, args...))
			switch args[0] {
			case "get":
				return "other\n", nil
			case "create":
				createArgs = append([]string(nil), args...)
				for index := 0; index < len(args)-1; index++ {
					if args[index] == "--kubeconfig" {
						rawPath = args[index+1]
						if err := os.WriteFile(rawPath, []byte("apiVersion: v1\nkind: Config\n"), 0o600); err != nil {
							return "", err
						}
					}
				}
				return "creating cluster", nil
			default:
				return "", errors.New("unexpected kind command")
			}
		},
		loadTarget: func(_ context.Context, options kube.TargetOptions) (*kube.Target, error) {
			if options.KubeconfigPath != rawPath {
				t.Fatalf("load path=%q want %q", options.KubeconfigPath, rawPath)
			}
			info, err := os.Stat(options.KubeconfigPath)
			if err != nil {
				t.Fatalf("raw create kubeconfig missing: %v", err)
			}
			if info.Mode().Perm() != 0o600 {
				t.Fatalf("created raw kubeconfig mode=%o", info.Mode().Perm())
			}
			return &kube.Target{KindClusterName: options.ClusterName, KubeconfigPath: options.KubeconfigPath}, nil
		},
		dynamicClientFor: func(*kube.Target) (dynamic.Interface, error) {
			return dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()), nil
		},
		waitReady: func(context.Context, *kube.Target, dynamic.Interface) error { return nil },
	}
	target, err := openTarget(context.Background(), opts)
	if err != nil {
		t.Fatalf("openTarget: %v", err)
	}
	if target.Ownership != ownershipCreated {
		t.Fatalf("ownership=%q", target.Ownership)
	}
	wantParts := []string{
		"create", "cluster",
		"--config", filepath.Join(repo, ".devcontainer", "kindconfig.yaml"),
		"--name", "ck-train-kind",
		"--image", "kindest/node:v1.37.0",
		"--kubeconfig", rawPath,
		"--retain",
		"--wait", "120s",
	}
	if !reflect.DeepEqual(createArgs, wantParts) {
		t.Fatalf("create args=%#v want=%#v", createArgs, wantParts)
	}
	for _, call := range calls {
		for _, arg := range call {
			if arg == "delete" || arg == "export" {
				t.Fatalf("unexpected mutation call: %#v", calls)
			}
		}
	}
	if _, err := os.Stat(rawPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("raw create kubeconfig was not removed: %v", err)
	}
}

func TestOpenTargetFailedCreationRetainsClusterAndReportsAttempted(t *testing.T) {
	repo := writeTargetRepo(t, "export KIND_NODE_IMAGE=\"kindest/node:v1.37.0\"\n")
	var calls [][]string
	var rawPath string
	opts := defaultTargetTestOptions(t, repo, &calls)
	opts.runCommand = func(_ context.Context, name string, args ...string) (string, error) {
		calls = append(calls, append([]string{name}, args...))
		switch args[0] {
		case "get":
			return "", nil
		case "create":
			for index := 0; index < len(args)-1; index++ {
				if args[index] == "--kubeconfig" {
					rawPath = args[index+1]
				}
			}
			return "creation failed", errors.New("kind create failed")
		default:
			return "", errors.New("unexpected command")
		}
	}
	_, err := openTarget(context.Background(), opts)
	if err == nil {
		t.Fatal("expected creation failure")
	}
	var failure *targetFailure
	if !errors.As(err, &failure) {
		t.Fatalf("expected targetFailure, got %T", err)
	}
	if failure.Ownership != ownershipCreationAttempted {
		t.Fatalf("ownership=%q want creation-attempted", failure.Ownership)
	}
	if !strings.Contains(failure.ManualDeleteHint, "kind delete cluster --name ck-train-kind") {
		t.Fatalf("hint=%q", failure.ManualDeleteHint)
	}
	for _, call := range calls {
		for _, arg := range call {
			if arg == "delete" {
				t.Fatalf("failed creation must not delete cluster: %#v", calls)
			}
		}
	}
	if rawPath == "" {
		t.Fatal("create command did not include private kubeconfig path")
	}
	if _, err := os.Stat(rawPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed creation left raw kubeconfig: %v", err)
	}
}

func TestWaitNodesReadyRequiresNonEmptyAllReady(t *testing.T) {
	nodesGVR := schema.GroupVersionResource{Version: "v1", Resource: "nodes"}
	readyNode := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Node",
		"metadata":   map[string]any{"name": "worker"},
		"status": map[string]any{"conditions": []any{
			map[string]any{"type": "Ready", "status": "True"},
		}},
	}}
	notReadyNode := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Node",
		"metadata":   map[string]any{"name": "worker"},
		"status": map[string]any{"conditions": []any{
			map[string]any{"type": "Ready", "status": "False"},
		}},
	}}
	clientFor := func(objects ...runtime.Object) dynamic.Interface {
		return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
			nodesGVR: "NodeList",
		}, objects...)
	}
	if err := waitNodesReady(context.Background(), clientFor(readyNode), 100*time.Millisecond, 5*time.Millisecond); err != nil {
		t.Fatalf("ready nodes rejected: %v", err)
	}
	if err := waitNodesReady(context.Background(), clientFor(), 30*time.Millisecond, 5*time.Millisecond); err == nil {
		t.Fatal("empty node list accepted")
	}
	if err := waitNodesReady(context.Background(), clientFor(notReadyNode), 30*time.Millisecond, 5*time.Millisecond); err == nil {
		t.Fatal("not-ready node accepted")
	}
}

func TestParseKindNodeImage(t *testing.T) {
	markerPath := filepath.Join(t.TempDir(), "should-not-exist")
	valid := "#!/usr/bin/env bash\nset -euo pipefail\n# comment\nexport KIND_NODE_IMAGE=\"kindest/node:v1.37.0\"\necho $(touch " + markerPath + ")\n"
	image, err := parseKindNodeImage([]byte(valid))
	if err != nil || image != "kindest/node:v1.37.0" {
		t.Fatalf("image=%q err=%v", image, err)
	}
	if _, err := os.Stat(markerPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("post-create content was executed: %v", err)
	}
	cases := []struct {
		name    string
		content string
		wantErr bool
	}{
		{name: "missing", content: "set -e\n", wantErr: true},
		{name: "multiple", content: "export KIND_NODE_IMAGE=\"kindest/node:v1.37.0\"\nexport KIND_NODE_IMAGE=\"kindest/node:v1.37.0\"\n", wantErr: true},
		{name: "unquoted", content: "export KIND_NODE_IMAGE=kindest/node:v1.37.0\n", wantErr: true},
		{name: "wrong image", content: "export KIND_NODE_IMAGE=\"kindest/node:latest\"\n", wantErr: true},
		{name: "extra args", content: "export KIND_NODE_IMAGE=\"kindest/node:v1.37.0\" extra\n", wantErr: true},
		{name: "empty", content: "", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseKindNodeImage([]byte(tc.content))
			if tc.wantErr && err == nil {
				t.Fatal("expected error")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestRunExternalCommandCategories(t *testing.T) {
	t.Run("deadline classifies killed child as timeout", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		defer cancel()
		_, err := runExternalCommand(ctx, "sleep", "5")
		var cmdErr *targetCommandError
		if !errors.As(err, &cmdErr) {
			t.Fatalf("expected targetCommandError, got %T: %v", err, err)
		}
		if cmdErr.Category != "timeout" {
			t.Fatalf("category=%q want timeout (err=%v)", cmdErr.Category, err)
		}
	})
	t.Run("canceled context classifies as canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			time.Sleep(80 * time.Millisecond)
			cancel()
		}()
		_, err := runExternalCommand(ctx, "sleep", "5")
		var cmdErr *targetCommandError
		if !errors.As(err, &cmdErr) {
			t.Fatalf("expected targetCommandError, got %T: %v", err, err)
		}
		if cmdErr.Category != "canceled" {
			t.Fatalf("category=%q want canceled (err=%v)", cmdErr.Category, err)
		}
	})
	t.Run("nonzero exit preserves command_failed and exit code", func(t *testing.T) {
		_, err := runExternalCommand(context.Background(), "sh", "-c", "echo SENTINEL_STDERR >&2; exit 7")
		var cmdErr *targetCommandError
		if !errors.As(err, &cmdErr) {
			t.Fatalf("expected targetCommandError, got %T: %v", err, err)
		}
		if cmdErr.Category != "command_failed" {
			t.Fatalf("category=%q want command_failed (err=%v)", cmdErr.Category, err)
		}
		if cmdErr.ExitCode != 7 {
			t.Fatalf("exit code=%d want 7", cmdErr.ExitCode)
		}
		if !cmdErr.StderrPresent {
			t.Fatalf("stderr presence not recorded: %+v", cmdErr)
		}
	})
}
