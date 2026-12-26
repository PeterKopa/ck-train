package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/PeterKopa/ck-train/internal/kube"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

const (
	ownershipReused            = "reused"
	ownershipCreated           = "created"
	ownershipCreationAttempted = "creation-attempted"
	ownershipNotAcquired       = "not-acquired"
)

var (
	kindClusterNamePattern = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	kindNodeImagePattern   = `kindest/node:v[0-9]+\.[0-9]+\.[0-9]+`
	kindNodeImageLine      = regexp.MustCompile(`^export KIND_NODE_IMAGE="(` + kindNodeImagePattern + `)"$`)
	kindNodeDeclaration    = regexp.MustCompile(`^[ \t]*(?:export[ \t]+)?KIND_NODE_IMAGE[ \t]*=`)
)

type targetOptions struct {
	RepoRoot    string
	ClusterName string
	KindPath    string
	ReuseOnly   bool

	// Injectable test hooks; nil selects production behavior.
	lookupEnv        func(string) (string, bool)
	runCommand       func(ctx context.Context, name string, args ...string) (string, error)
	readFile         func(string) ([]byte, error)
	kindconfigPath   string
	postCreatePath   string
	loadTarget       func(context.Context, kube.TargetOptions) (*kube.Target, error)
	dynamicClientFor func(*kube.Target) (dynamic.Interface, error)
	waitReady        func(context.Context, *kube.Target, dynamic.Interface) error

	readyTimeout  time.Duration
	readyInterval time.Duration
	createWait    string
	createTimeout time.Duration
}

type suiteTarget struct {
	Snapshot         *kube.Target
	Client           dynamic.Interface
	ClusterName      string
	Ownership        string
	Context          string
	ManualDeleteHint string
}

func (t *suiteTarget) Close() error {
	if t == nil || t.Snapshot == nil {
		return nil
	}
	snapshot := t.Snapshot
	t.Snapshot = nil
	return snapshot.Close()
}

type targetFailure struct {
	ClusterName      string
	Context          string
	Ownership        string
	ManualDeleteHint string
	Err              error
}

func (e *targetFailure) Error() string {
	if e == nil {
		return "kind target acquisition failed"
	}
	message := "target not acquired"
	if e.Err != nil {
		message = e.Err.Error()
	}
	if e.ManualDeleteHint == "" {
		return fmt.Sprintf("kind target: %s", message)
	}
	return fmt.Sprintf("kind cluster %q (%s, ownership=%s): %s; cleanup: %s",
		e.ClusterName, e.Context, e.Ownership, message, e.ManualDeleteHint)
}

func (e *targetFailure) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func manualKindDeleteHint(clusterName string) string {
	if clusterName == "" {
		return ""
	}
	return "kind delete cluster --name " + clusterName
}

func targetKnobs(opts targetOptions) targetOptions {
	if opts.lookupEnv == nil {
		opts.lookupEnv = os.LookupEnv
	}
	if opts.runCommand == nil {
		opts.runCommand = runExternalCommand
	}
	if opts.readFile == nil {
		opts.readFile = os.ReadFile
	}
	if opts.loadTarget == nil {
		opts.loadTarget = kube.LoadTarget
	}
	if opts.KindPath == "" {
		opts.KindPath = "kind"
	}
	if opts.readyTimeout <= 0 {
		opts.readyTimeout = 120 * time.Second
	}
	if opts.readyInterval <= 0 {
		opts.readyInterval = time.Second
	}
	if opts.createWait == "" {
		opts.createWait = "120s"
	}
	if opts.createTimeout <= 0 {
		opts.createTimeout = 3 * time.Minute
	}
	if opts.dynamicClientFor == nil {
		opts.dynamicClientFor = func(target *kube.Target) (dynamic.Interface, error) {
			restConfig, err := target.RESTConfig()
			if err != nil {
				return nil, err
			}
			return dynamic.NewForConfig(restConfig)
		}
	}
	if opts.waitReady == nil {
		opts.waitReady = func(ctx context.Context, _ *kube.Target, client dynamic.Interface) error {
			return waitNodesReady(ctx, client, opts.readyTimeout, opts.readyInterval)
		}
	}
	return opts
}

func resolveTargetRepoRoot(opts targetOptions) string {
	if strings.TrimSpace(opts.RepoRoot) != "" {
		return opts.RepoRoot
	}
	if cwd, err := os.Getwd(); err == nil {
		return cwd
	}
	return ""
}

func resolveKindClusterName(opts targetOptions) (string, error) {
	if opts.ClusterName != "" {
		if !kindClusterNamePattern.MatchString(opts.ClusterName) {
			return "", fmt.Errorf("invalid kind cluster name from options: must match ^[A-Za-z0-9._-]+$")
		}
		return opts.ClusterName, nil
	}

	lookupEnv := opts.lookupEnv
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	if value, ok := lookupEnv("KIND_CLUSTER_NAME"); ok && value != "" {
		if !kindClusterNamePattern.MatchString(value) {
			return "", errors.New("invalid kind cluster name from KIND_CLUSTER_NAME: must match ^[A-Za-z0-9._-]+$")
		}
		return value, nil
	}
	if value, ok := lookupEnv("CKTRAIN_KIND_CLUSTER"); ok && value != "" {
		if !kindClusterNamePattern.MatchString(value) {
			return "", errors.New("invalid kind cluster name from CKTRAIN_KIND_CLUSTER: must match ^[A-Za-z0-9._-]+$")
		}
		return value, nil
	}

	repoRoot := resolveTargetRepoRoot(opts)
	derived := ""
	if repoRoot != "" {
		base := strings.TrimSpace(filepath.Base(filepath.Clean(repoRoot)))
		if base != "" && base != "." && base != string(filepath.Separator) {
			derived = base + "-kind"
		}
	}
	if !kindClusterNamePattern.MatchString(derived) {
		derived = "ck-train-kind"
	}
	return derived, nil
}

func targetKindconfigPath(opts targetOptions) string {
	if opts.kindconfigPath != "" {
		return opts.kindconfigPath
	}
	return filepath.Join(resolveTargetRepoRoot(opts), ".devcontainer", "kindconfig.yaml")
}

func targetPostCreatePath(opts targetOptions) string {
	if opts.postCreatePath != "" {
		return opts.postCreatePath
	}
	return filepath.Join(resolveTargetRepoRoot(opts), ".devcontainer", "post-create.sh")
}

func openTarget(ctx context.Context, opts targetOptions) (*suiteTarget, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	opts = targetKnobs(opts)

	clusterName, err := resolveKindClusterName(opts)
	if err != nil {
		return nil, &targetFailure{Ownership: ownershipNotAcquired, Err: err}
	}
	expectedContext := "kind-" + clusterName
	failure := func(ownership string, cause error) (*suiteTarget, error) {
		return nil, &targetFailure{
			ClusterName:      clusterName,
			Context:          expectedContext,
			Ownership:        ownership,
			ManualDeleteHint: manualKindDeleteHint(clusterName),
			Err:              cause,
		}
	}
	if err := ctx.Err(); err != nil {
		return failure(ownershipNotAcquired, err)
	}

	clustersOutput, err := opts.runCommand(ctx, opts.KindPath, "get", "clusters")
	if err != nil {
		return failure(ownershipNotAcquired, fmt.Errorf("list kind clusters: %w", err))
	}
	if !containsExactCluster(clustersOutput, clusterName) {
		if opts.ReuseOnly {
			return failure(ownershipNotAcquired, fmt.Errorf("kind cluster %q is absent and reuse-only mode forbids creation", clusterName))
		}
		return createTarget(ctx, opts, clusterName, expectedContext)
	}
	return reuseTarget(ctx, opts, clusterName, expectedContext)
}

func containsExactCluster(output, clusterName string) bool {
	for _, line := range strings.Split(output, "\n") {
		if strings.TrimSpace(line) == clusterName {
			return true
		}
	}
	return false
}

func reuseTarget(ctx context.Context, opts targetOptions, clusterName, expectedContext string) (*suiteTarget, error) {
	failure := func(cause error) (*suiteTarget, error) {
		return nil, &targetFailure{
			ClusterName:      clusterName,
			Context:          expectedContext,
			Ownership:        ownershipNotAcquired,
			ManualDeleteHint: manualKindDeleteHint(clusterName),
			Err:              cause,
		}
	}

	privateDir, err := os.MkdirTemp("", "ck-train-e2e-kind-*")
	if err != nil {
		return failure(errors.New("private kubeconfig directory could not be created"))
	}
	defer func() { _ = os.RemoveAll(privateDir) }()
	if err := os.Chmod(privateDir, 0o700); err != nil { //nolint:gosec // owner-only directory permission; execute bit is required for traversal.
		return failure(errors.New("private kubeconfig directory could not be protected"))
	}
	rawPath := filepath.Join(privateDir, "kubeconfig")

	output, err := opts.runCommand(ctx, opts.KindPath, "get", "kubeconfig", "--name", clusterName)
	if err != nil {
		return failure(fmt.Errorf("get kubeconfig for kind cluster: %w", err))
	}
	if strings.TrimSpace(output) == "" {
		return failure(errors.New("kind returned an empty kubeconfig"))
	}
	if err := os.WriteFile(rawPath, []byte(output), 0o600); err != nil {
		return failure(errors.New("private kubeconfig could not be written"))
	}
	if err := os.Chmod(rawPath, 0o600); err != nil {
		return failure(errors.New("private kubeconfig could not be protected"))
	}

	target, client, err := loadValidatedTarget(ctx, opts, clusterName, rawPath)
	if err != nil {
		return failure(err)
	}
	return &suiteTarget{
		Snapshot:         target,
		Client:           client,
		ClusterName:      clusterName,
		Ownership:        ownershipReused,
		Context:          expectedContext,
		ManualDeleteHint: manualKindDeleteHint(clusterName),
	}, nil
}

func createTarget(ctx context.Context, opts targetOptions, clusterName, expectedContext string) (*suiteTarget, error) {
	failure := func(ownership string, cause error) (*suiteTarget, error) {
		return nil, &targetFailure{
			ClusterName:      clusterName,
			Context:          expectedContext,
			Ownership:        ownership,
			ManualDeleteHint: manualKindDeleteHint(clusterName),
			Err:              cause,
		}
	}

	image, err := readKindNodeImage(opts)
	if err != nil {
		return failure(ownershipNotAcquired, err)
	}

	kindconfigPath := targetKindconfigPath(opts)
	configContent, err := opts.readFile(kindconfigPath)
	if err != nil || len(strings.TrimSpace(string(configContent))) == 0 {
		return failure(ownershipNotAcquired, errors.New("kindconfig could not be read"))
	}

	privateDir, err := os.MkdirTemp("", "ck-train-e2e-kind-*")
	if err != nil {
		return failure(ownershipNotAcquired, errors.New("private kubeconfig directory could not be created"))
	}
	defer func() { _ = os.RemoveAll(privateDir) }()
	if err := os.Chmod(privateDir, 0o700); err != nil { //nolint:gosec // owner-only directory permission; execute bit is required for traversal.
		return failure(ownershipNotAcquired, errors.New("private kubeconfig directory could not be protected"))
	}
	rawPath := filepath.Join(privateDir, "kubeconfig")

	createCtx, cancel := context.WithTimeout(ctx, opts.createTimeout)
	defer cancel()
	args := []string{
		"create", "cluster",
		"--config", kindconfigPath,
		"--name", clusterName,
		"--image", image,
		"--kubeconfig", rawPath,
		"--retain",
		"--wait", opts.createWait,
	}
	if _, err := opts.runCommand(createCtx, opts.KindPath, args...); err != nil {
		// Kind retains nodes on failure; this suite never deletes the cluster.
		return failure(ownershipCreationAttempted, fmt.Errorf("create kind cluster: %w", err))
	}

	info, err := os.Stat(rawPath)
	if err != nil || !info.Mode().IsRegular() {
		return failure(ownershipCreationAttempted, errors.New("kind did not write the private kubeconfig"))
	}
	if err := os.Chmod(rawPath, 0o600); err != nil {
		return failure(ownershipCreationAttempted, errors.New("private kubeconfig could not be protected"))
	}

	target, client, err := loadValidatedTarget(ctx, opts, clusterName, rawPath)
	if err != nil {
		return failure(ownershipCreationAttempted, err)
	}
	return &suiteTarget{
		Snapshot:         target,
		Client:           client,
		ClusterName:      clusterName,
		Ownership:        ownershipCreated,
		Context:          expectedContext,
		ManualDeleteHint: manualKindDeleteHint(clusterName),
	}, nil
}

func loadValidatedTarget(ctx context.Context, opts targetOptions, clusterName, rawPath string) (*kube.Target, dynamic.Interface, error) {
	target, err := opts.loadTarget(ctx, kube.TargetOptions{
		KubeconfigPath: rawPath,
		ClusterName:    clusterName,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("validate target kubeconfig: %w", err)
	}
	if target == nil {
		return nil, nil, errors.New("target loader returned no target")
	}
	client, err := opts.dynamicClientFor(target)
	if err != nil {
		_ = target.Close()
		return nil, nil, errors.New("cluster client could not be created")
	}
	if client == nil {
		_ = target.Close()
		return nil, nil, errors.New("cluster client could not be created")
	}
	if err := opts.waitReady(ctx, target, client); err != nil {
		_ = target.Close()
		return nil, nil, fmt.Errorf("cluster readiness failed: %w", err)
	}
	return target, client, nil
}

func readKindNodeImage(opts targetOptions) (string, error) {
	content, err := opts.readFile(targetPostCreatePath(opts))
	if err != nil {
		return "", errors.New("post-create script could not be read for kind node image")
	}
	return parseKindNodeImage(content)
}

func parseKindNodeImage(content []byte) (string, error) {
	normalized := strings.ReplaceAll(string(content), "\r\n", "\n")
	declarations := 0
	image := ""
	for _, rawLine := range strings.Split(normalized, "\n") {
		if !kindNodeDeclaration.MatchString(rawLine) {
			continue
		}
		declarations++
		line := strings.TrimSpace(rawLine)
		match := kindNodeImageLine.FindStringSubmatch(line)
		if len(match) != 2 {
			continue
		}
		image = match[1]
	}
	switch {
	case declarations == 0:
		return "", errors.New("post-create script has no KIND_NODE_IMAGE declaration")
	case declarations > 1:
		return "", errors.New("post-create script has multiple KIND_NODE_IMAGE declarations")
	case image == "":
		return "", errors.New("post-create script has a malformed KIND_NODE_IMAGE declaration")
	}
	return image, nil
}

func runExternalCommand(ctx context.Context, name string, args ...string) (string, error) {
	// #nosec G204 -- command paths and arguments are selected by validated suite code.
	cmd := exec.CommandContext(ctx, name, args...)
	var stdout strings.Builder
	var stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		category := "command_failed"
		exitCode := -1
		var exitErr *exec.ExitError
		switch {
		case errors.Is(ctx.Err(), context.DeadlineExceeded), errors.Is(err, context.DeadlineExceeded):
			category = "timeout"
		case errors.Is(ctx.Err(), context.Canceled), errors.Is(err, context.Canceled):
			category = "canceled"
		case errors.As(err, &exitErr):
			exitCode = exitErr.ExitCode()
		default:
			category = "command_start_failed"
		}
		return "", &targetCommandError{
			Binary:        filepath.Base(name),
			Operation:     firstCommandWords(args),
			Category:      category,
			ExitCode:      exitCode,
			StderrPresent: strings.TrimSpace(stderr.String()) != "",
			StdoutPresent: strings.TrimSpace(stdout.String()) != "",
		}
	}
	return stdout.String(), nil
}

type targetCommandError struct {
	Binary        string
	Operation     string
	Category      string
	ExitCode      int
	StderrPresent bool
	StdoutPresent bool
}

func (e *targetCommandError) Error() string {
	if e == nil {
		return "command failed"
	}
	if e.Operation != "" {
		return fmt.Sprintf("%s %s failed (%s)", e.Binary, e.Operation, e.Category)
	}
	return fmt.Sprintf("%s command failed (%s)", e.Binary, e.Category)
}

func firstCommandWords(args []string) string {
	words := make([]string, 0, 2)
	for _, arg := range args {
		if arg == "" || strings.HasPrefix(arg, "-") {
			continue
		}
		words = append(words, arg)
		if len(words) == 2 {
			break
		}
	}
	return strings.Join(words, " ")
}

func waitNodesReady(ctx context.Context, client dynamic.Interface, timeout, interval time.Duration) error {
	if client == nil {
		return errors.New("cluster client is required")
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	nodes := client.Resource(schema.GroupVersionResource{Version: "v1", Resource: "nodes"})

	var lastProblem string
	for {
		list, err := nodes.List(waitCtx, metav1.ListOptions{})
		switch {
		case err != nil:
			lastProblem = "node list failed"
		case len(list.Items) == 0:
			lastProblem = "cluster has no nodes"
		default:
			allReady := true
			for index := range list.Items {
				if !nodeReady(list.Items[index].Object) {
					allReady = false
					break
				}
			}
			if allReady {
				return nil
			}
			lastProblem = "cluster has a node that is not Ready"
		}
		if waitCtx.Err() != nil {
			return fmt.Errorf("node readiness not confirmed: %s", lastProblem)
		}
		timer := time.NewTimer(interval)
		select {
		case <-waitCtx.Done():
			timer.Stop()
			return fmt.Errorf("node readiness not confirmed: %s", lastProblem)
		case <-timer.C:
		}
	}
}

func nodeReady(object map[string]any) bool {
	status, ok := object["status"].(map[string]any)
	if !ok {
		return false
	}
	conditions, ok := status["conditions"].([]any)
	if !ok {
		return false
	}
	for _, raw := range conditions {
		condition, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if condition["type"] == "Ready" && condition["status"] == "True" {
			return true
		}
	}
	return false
}
