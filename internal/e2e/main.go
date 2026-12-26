package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	exitPassed  = 0
	exitFailed  = 1
	exitInvalid = 2
)

const (
	preflightCommandTimeout = 10 * time.Second
	editorProbeTimeout      = 2 * time.Second
	boundedCommandOutput    = 64 << 10
)

type mainMode int

const (
	mainModeSuite mainMode = iota
	mainModeBrowserBuild
	mainModeBrowserScan
)

type mainDeps struct {
	getwd         func() (string, error)
	lookupEnv     func(string) (string, bool)
	lookPath      func(string) (string, error)
	stat          func(string) (os.FileInfo, error)
	lstat         func(string) (os.FileInfo, error)
	runCommand    func(ctx context.Context, name string, args ...string) ([]byte, error)
	runSuite      func(context.Context, Options) (Report, error)
	buildBrowser  func(context.Context, string, string) (*preparedBrowserImage, error)
	scanBrowser   func(context.Context, string, string, string) (*preparedBrowserImage, error)
	probeWritable func(string) error
}

func (deps mainDeps) withDefaults() mainDeps {
	if deps.getwd == nil {
		deps.getwd = os.Getwd
	}
	if deps.lookupEnv == nil {
		deps.lookupEnv = os.LookupEnv
	}
	if deps.lookPath == nil {
		deps.lookPath = exec.LookPath
	}
	if deps.stat == nil {
		deps.stat = os.Stat
	}
	if deps.lstat == nil {
		deps.lstat = os.Lstat
	}
	if deps.runCommand == nil {
		deps.runCommand = defaultRunCommand
	}
	if deps.runSuite == nil {
		deps.runSuite = Run
	}
	if deps.buildBrowser == nil {
		deps.buildBrowser = func(ctx context.Context, repoRoot, tag string) (*preparedBrowserImage, error) {
			return newBrowserManager(repoRoot, tag).BuildAndValidate(ctx)
		}
	}
	if deps.scanBrowser == nil {
		deps.scanBrowser = func(ctx context.Context, repoRoot, tag, expectedID string) (*preparedBrowserImage, error) {
			manager := newBrowserManager(repoRoot, tag)
			if expectedID != "" {
				return manager.ValidateAndScanExpected(ctx, expectedID)
			}
			return manager.ValidateAndScan(ctx)
		}
	}
	if deps.probeWritable == nil {
		deps.probeWritable = probeWritableDirectory
	}
	return deps
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := runMainArgs(ctx, os.Stdout, os.Stderr, os.Args[1:], mainDeps{})
	stop()
	os.Exit(code)
}

func runMain(ctx context.Context, stdout, stderr io.Writer, deps mainDeps) int {
	return runMainArgs(ctx, stdout, stderr, nil, deps)
}

func parseMainMode(args []string) (mainMode, error) {
	mode := mainModeSuite
	for _, arg := range args {
		var selected mainMode
		switch arg {
		case "--browser-build":
			selected = mainModeBrowserBuild
		case "--browser-scan":
			selected = mainModeBrowserScan
		default:
			return mainModeSuite, errors.New("unsupported argument; use --browser-build or --browser-scan")
		}
		if mode != mainModeSuite && mode != selected {
			return mainModeSuite, errors.New("only one browser mode can be selected")
		}
		mode = selected
	}
	return mode, nil
}

func runMainArgs(ctx context.Context, stdout, stderr io.Writer, args []string, deps mainDeps) int {
	if ctx == nil {
		ctx = context.Background()
	}
	deps = deps.withDefaults()
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}

	mode, err := parseMainMode(args)
	if err != nil {
		writef(stderr, "e2e setup error: %s\n", sanitizeError(err))
		return exitInvalid
	}
	cwd, err := deps.getwd()
	if err != nil {
		writef(stderr, "e2e setup error: working directory could not be resolved\n")
		return exitInvalid
	}
	repoRoot := findRepoRoot(cwd)
	opts, err := optionsFromEnv(repoRoot, deps.lookupEnv)
	if err != nil {
		writef(stderr, "e2e setup error: %s\n", sanitizeError(err))
		return exitInvalid
	}
	needsBrowser := mode != mainModeSuite
	var suiteCases []*caseSpec
	if mode == mainModeSuite {
		var suiteNeedsBrowser bool
		opts, suiteCases, suiteNeedsBrowser, err = prepareSuitePreflight(opts)
		if err != nil {
			writef(stderr, "e2e preflight failed: %s\n", sanitizeError(err))
			writef(stderr, "Resolve the suite or feature configuration error and retry `make test-e2e` (see docs/development.md).\n")
			return exitInvalid
		}
		needsBrowser = suiteNeedsBrowser
	}
	if err := runPreflightFor(ctx, repoRoot, opts, deps, needsBrowser); err != nil {
		writef(stderr, "e2e preflight failed: %s\n", sanitizeError(err))
		writef(stderr, "Resolve the missing prerequisite and retry `make test-e2e` (see docs/development.md).\n")
		return exitInvalid
	}

	if mode != mainModeSuite {
		switch mode {
		case mainModeBrowserBuild:
			writef(stdout, "[e2e] standalone browser image build\n")
			prepared, err := deps.buildBrowser(ctx, repoRoot, opts.BrowserImageTag)
			if err != nil || prepared == nil {
				if err == nil {
					err = errors.New("browser image build did not return an image identity")
				}
				writef(stderr, "e2e browser build failed: %s\n", sanitizeError(err))
				return exitInvalid
			}
			if !browserImageIDExpr.MatchString(prepared.ID) {
				writef(stderr, "e2e browser build failed: browser image ID is malformed\n")
				return exitInvalid
			}
			if opts.BrowserImageID != "" && prepared.ID != opts.BrowserImageID {
				writef(stderr, "e2e browser build failed: browser image identity does not match %s\n", browserImageIDEnv)
				return exitInvalid
			}
			writef(stdout, "E2E browser image: built and validated\n")
			writef(stdout, "E2E browser image ID: %s\n", prepared.ID)
			return exitPassed
		case mainModeBrowserScan:
			writef(stdout, "[e2e] standalone browser image scan\n")
			prepared, err := deps.scanBrowser(ctx, repoRoot, opts.BrowserImageTag, opts.BrowserImageID)
			if err != nil || prepared == nil {
				if err == nil {
					err = errors.New("browser image scan did not return an image identity")
				}
				writef(stderr, "e2e browser scan failed: %s\n", sanitizeError(err))
				return exitInvalid
			}
			if !browserImageIDExpr.MatchString(prepared.ID) {
				writef(stderr, "e2e browser scan failed: browser image ID is malformed\n")
				return exitInvalid
			}
			if opts.BrowserImageID != "" && prepared.ID != opts.BrowserImageID {
				writef(stderr, "e2e browser scan failed: scanned image identity does not match %s\n", browserImageIDEnv)
				return exitInvalid
			}
			writef(stdout, "E2E browser image: scan passed\n")
			writef(stdout, "E2E browser scanned image ID: %s\n", prepared.ID)
			return exitPassed
		}
	}

	opts.preflightCases = suiteCases
	if needsBrowser {
		writef(stdout, "[e2e] stage 1/3: browser image build\n")
		built, err := deps.buildBrowser(ctx, repoRoot, opts.BrowserImageTag)
		if err != nil || built == nil {
			if err == nil {
				err = errors.New("browser image build did not return an image identity")
			}
			writef(stderr, "e2e preflight failed: %s\n", sanitizeError(err))
			writef(stderr, "Resolve the browser image build prerequisite and retry `make test-e2e` (see docs/development.md).\n")
			return exitInvalid
		}
		if !browserImageIDExpr.MatchString(built.ID) {
			writef(stderr, "e2e preflight failed: browser image build returned a malformed image ID\n")
			return exitInvalid
		}
		if opts.BrowserImageID != "" && built.ID != opts.BrowserImageID {
			writef(stderr, "e2e preflight failed: built browser image identity does not match %s before scan\n", browserImageIDEnv)
			return exitInvalid
		}
		writef(stdout, "E2E browser image: built and validated\n")
		writef(stdout, "E2E browser image ID: %s\n", built.ID)

		writef(stdout, "[e2e] stage 2/3: browser image scan (built image ID %s)\n", built.ID)
		scanned, err := deps.scanBrowser(ctx, repoRoot, opts.BrowserImageTag, built.ID)
		if err != nil || scanned == nil {
			if err == nil {
				err = errors.New("browser image scan did not return an image identity")
			}
			writef(stderr, "e2e preflight failed: %s\n", sanitizeError(err))
			writef(stderr, "Resolve the browser image scan prerequisite and retry `make test-e2e` (see docs/development.md).\n")
			return exitInvalid
		}
		if !browserImageIDExpr.MatchString(scanned.ID) {
			writef(stderr, "e2e preflight failed: browser image scan returned a malformed image ID\n")
			return exitInvalid
		}
		if scanned.ID != built.ID {
			writef(stderr, "e2e preflight failed: browser image scan identity does not match the built immutable image ID\n")
			return exitInvalid
		}
		writef(stdout, "E2E browser image: scan passed\n")
		writef(stdout, "E2E browser scanned image ID: %s\n", scanned.ID)

		writef(stdout, "[e2e] stage 3/3: e2e suite (scanned image ID %s)\n", scanned.ID)
		opts.preparedBrowser = scanned
	} else {
		writef(stdout, "[e2e] browser gate skipped: suite has no default GUI channel examples\n")
		writef(stdout, "[e2e] stage 3/3: e2e suite (browser gate not required)\n")
	}
	report, err := deps.runSuite(ctx, opts)
	writeReport(stdout, report)
	if err != nil {
		writef(stderr, "e2e suite error: %s\n", sanitizeError(err))
	}
	if err != nil || !report.Passed {
		return exitFailed
	}
	return exitPassed
}

func writef(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, format, args...)
}

func findRepoRoot(cwd string) string {
	dir := filepath.Clean(cwd)
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return filepath.Clean(cwd)
		}
		dir = parent
	}
}

func writeReport(w io.Writer, report Report) {
	if w == nil {
		return
	}
	status := "failed"
	if report.Passed {
		status = "passed"
	}
	writef(w, "E2E suite: %s\n", status)
	if len(report.Examples) == 0 {
		writef(w, "examples: none\n")
	}
	for _, example := range report.Examples {
		writef(w, "example: channel=%s challenge=%s namespace=%s passed=%t blocked=%t deletionState=%s deletionAccepted=%t\n",
			sanitizeText(example.Channel, 32),
			safeRecoveryIdentifier(example.ChallengeID),
			safeRecoveryIdentifier(example.Namespace),
			example.Passed,
			example.Blocked,
			sanitizeText(example.DeletionState, 64),
			example.DeletionAccepted)
		if example.FeatureURI != "" {
			writef(w, "  feature: %s\n", sanitizeText(example.FeatureURI, 160))
		}
		if example.NamespaceUID != "" {
			writef(w, "  namespaceUid: %s\n", safeRecoveryIdentifier(example.NamespaceUID))
		}
		if len(example.Errors) > 0 {
			writef(w, "  errors: %s\n", sanitizeText(strings.Join(example.Errors, ", "), 512))
		}
		if len(example.CaptureErrors) > 0 {
			writef(w, "  captureErrors: %s\n", sanitizeText(strings.Join(example.CaptureErrors, ", "), 512))
		}
		for _, diagnostic := range sanitizeWorkloadDiagnostics(example.WorkloadDiagnostics) {
			writef(w, "  workloadDiagnostic: %s\n", sanitizeText(formatWorkloadDiagnostic(diagnostic), 512))
		}
		for _, artifact := range example.Artifacts {
			writef(w, "  artifact: %s\n", sanitizeText(artifact, 512))
		}
	}
	if len(report.Errors) > 0 {
		writef(w, "suiteErrors: %s\n", sanitizeText(strings.Join(report.Errors, ", "), 512))
	}
	if reportHasTarget(report) {
		cluster := report.Cluster
		if cluster.Name == "" {
			cluster.Name = report.ClusterName
		}
		if cluster.Context == "" {
			cluster.Context = report.Context
		}
		if cluster.Ownership == "" {
			cluster.Ownership = report.Ownership
		}
		if cluster.ManualDeleteHint == "" {
			cluster.ManualDeleteHint = report.ManualDeleteHint
		}
		writef(w, "cluster: name=%s context=%s ownership=%s\n",
			safeRecoveryIdentifier(cluster.Name),
			safeRecoveryIdentifier(cluster.Context),
			sanitizeText(cluster.Ownership, 64))
		if cluster.ManualDeleteHint != "" {
			writef(w, "manualDeleteHint: %s\n", sanitizeText(cluster.ManualDeleteHint, 256))
		}
		writef(w, "%s\n", RenderRecoveryReport(report))
	}
}

func reportHasTarget(report Report) bool {
	if report.ClusterName != "" || report.Cluster.Name != "" ||
		report.Context != "" || report.Cluster.Context != "" ||
		report.Ownership != "" || report.Cluster.Ownership != "" {
		return true
	}
	return report.ManualDeleteHint != "" || report.Cluster.ManualDeleteHint != ""
}

func runPreflight(ctx context.Context, repoRoot string, opts Options, deps mainDeps) error {
	return runPreflightFor(ctx, repoRoot, opts, deps, true)
}

func runPreflightFor(ctx context.Context, repoRoot string, opts Options, deps mainDeps, needsBrowser bool) error {
	if err := runCommonPreflight(ctx, repoRoot, opts, deps); err != nil {
		return err
	}
	if needsBrowser {
		return runBrowserPreflight(ctx, repoRoot, deps)
	}
	return nil
}

func runCommonPreflight(ctx context.Context, repoRoot string, opts Options, deps mainDeps) error {
	if _, err := resolveKindClusterName(targetOptions{RepoRoot: repoRoot, lookupEnv: deps.lookupEnv}); err != nil {
		return err
	}
	if err := validateArtifactDestination(opts.ArtifactDir, deps); err != nil {
		return err
	}
	if _, err := deps.lookPath("kind"); err != nil {
		return errors.New("kind executable not found; install kind (for example `mise install kind` in the devcontainer)")
	}
	if _, err := deps.lookPath("kubectl"); err != nil {
		return errors.New("kubectl executable not found; install kubectl (for example `mise install kubectl` in the devcontainer)")
	}
	if err := checkExecutableFile("/bin/bash", deps); err != nil {
		return errors.New("/bin/bash is required for the terminal sandbox but was not found as an executable")
	}
	for _, tool := range []string{"tee", "ls", "whoami"} {
		if _, err := deps.lookPath(tool); err != nil {
			return fmt.Errorf("%s executable not found in PATH; install the terminal prerequisites", tool)
		}
	}
	return checkSupportedEditor(ctx, deps)
}

func runBrowserPreflight(ctx context.Context, repoRoot string, deps mainDeps) error {
	if _, err := deps.lookPath("docker"); err != nil {
		return errors.New("docker executable not found; install Docker and start the daemon")
	}
	if _, err := runBoundedCommand(ctx, deps, preflightCommandTimeout, "docker", "info"); err != nil {
		return errors.New("docker daemon is not reachable; start Docker and retry (the devcontainer uses Docker-in-Docker)")
	}
	if _, err := runBoundedCommand(ctx, deps, preflightCommandTimeout, "docker", "buildx", "version"); err != nil {
		return errors.New("docker buildx plugin is missing or broken; " + dockerBuildxRemediation)
	}
	if _, err := deps.lookPath("trivy"); err != nil {
		return errors.New("trivy executable not found; install trivy (for example `mise install aqua:aquasecurity/trivy` in the devcontainer)")
	}
	return validateTrivyExecutable(ctx, repoRoot, deps)
}

type liveBrowserLoader func(context.Context, Options) (*browserManager, *preparedBrowserImage, error)

func defaultLiveBrowserLoader(ctx context.Context, opts Options) (*browserManager, *preparedBrowserImage, error) {
	manager := newBrowserManager(opts.RepoRoot, opts.BrowserImageTag)
	prepared, err := manager.PrepareWithExpected(ctx, opts.BrowserImageID)
	if err != nil {
		return manager, nil, err
	}
	return manager, prepared, nil
}

func prepareLiveEnvironment(ctx context.Context, repoRoot string, lookupEnv func(string) (string, bool), deps mainDeps, load liveBrowserLoader) (Options, *browserManager, *preparedBrowserImage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if lookupEnv == nil {
		lookupEnv = deps.lookupEnv
	}
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	deps.lookupEnv = lookupEnv
	deps = deps.withDefaults()
	opts, err := optionsFromEnv(repoRoot, lookupEnv)
	if err != nil {
		return Options{}, nil, nil, err
	}
	opts, _, _, err = prepareSuitePreflight(opts)
	if err != nil {
		return Options{}, nil, nil, err
	}
	if err := runPreflight(ctx, repoRoot, opts, deps); err != nil {
		return Options{}, nil, nil, err
	}
	if load == nil {
		load = defaultLiveBrowserLoader
	}
	manager, prepared, err := load(ctx, opts)
	if err != nil {
		return opts, manager, nil, err
	}
	return opts, manager, prepared, nil
}

func validateTrivyExecutable(ctx context.Context, repoRoot string, deps mainDeps) error {
	trivyPath, err := deps.lookPath("trivy")
	if err != nil {
		return errors.New("trivy executable not found; install trivy (for example `mise install aqua:aquasecurity/trivy` in the devcontainer)")
	}
	resolved, err := filepath.EvalSymlinks(trivyPath)
	if err != nil || filepath.Base(resolved) != "mise" {
		return nil
	}
	misePath, err := deps.lookPath("mise")
	if err != nil {
		return errors.New("trivy is provided by a mise shim but mise is not available in PATH")
	}
	output, err := runBoundedCommand(ctx, deps, preflightCommandTimeout, misePath, "which", "trivy")
	if err != nil {
		return errors.New("trivy executable could not be resolved through mise")
	}
	actual := strings.TrimSpace(string(output))
	if actual == "" || strings.ContainsAny(actual, "\r\n") || !filepath.IsAbs(actual) {
		return errors.New("trivy executable could not be resolved through mise")
	}
	return nil
}

func checkExecutableFile(path string, deps mainDeps) error {
	info, err := deps.stat(path)
	if err != nil || info == nil || info.IsDir() || info.Mode()&0o111 == 0 {
		return errors.New("executable file is unavailable")
	}
	return nil
}

func probeWritableDirectory(directory string) error {
	file, err := os.CreateTemp(directory, ".ck-train-e2e-write-probe-*")
	if err != nil {
		return err
	}
	name := file.Name()
	if err := file.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	return os.Remove(name)
}

func validateArtifactDestination(dir string, deps mainDeps) error {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return errors.New("artifact destination is empty; set E2E_ARTIFACT_DIR to a writable directory")
	}
	absolute, err := filepath.Abs(trimmed)
	if err != nil {
		return errors.New("artifact destination could not be resolved; set E2E_ARTIFACT_DIR to a writable directory")
	}
	info, err := deps.lstat(absolute)
	if err == nil {
		if info == nil {
			return errors.New("artifact destination could not be inspected; choose a writable directory for E2E_ARTIFACT_DIR")
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return errors.New("artifact destination must be a regular directory, not a symlink")
		}
		if !info.IsDir() {
			return errors.New("artifact destination is not a directory; set E2E_ARTIFACT_DIR to a writable directory")
		}
		if probeErr := deps.probeWritable(absolute); probeErr != nil {
			return errors.New("artifact destination is not writable or traversable; choose a writable directory for E2E_ARTIFACT_DIR")
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return errors.New("artifact destination could not be inspected; choose a writable directory for E2E_ARTIFACT_DIR")
	}
	// Walk up to the nearest existing ancestor: the suite creates the artifact
	// root later, and preflight verifies effective write and traversal there.
	cursor := filepath.Dir(absolute)
	for {
		info, statErr := deps.lstat(cursor)
		if statErr == nil {
			if info == nil {
				return errors.New("artifact destination parent could not be inspected; choose a writable directory for E2E_ARTIFACT_DIR")
			}
			if info.Mode()&os.ModeSymlink != 0 {
				target, targetErr := deps.stat(cursor)
				if targetErr != nil || target == nil || !target.IsDir() {
					return errors.New("artifact destination parent is not a traversable directory; choose a writable directory for E2E_ARTIFACT_DIR")
				}
			} else if !info.IsDir() {
				return errors.New("artifact destination parent is not a directory; choose a writable directory for E2E_ARTIFACT_DIR")
			}
			if probeErr := deps.probeWritable(cursor); probeErr != nil {
				return errors.New("artifact destination parent is not writable or traversable; choose a writable directory for E2E_ARTIFACT_DIR")
			}
			return nil
		}
		if !errors.Is(statErr, os.ErrNotExist) {
			return errors.New("artifact destination parent could not be inspected; choose a writable directory for E2E_ARTIFACT_DIR")
		}
		parent := filepath.Dir(cursor)
		if parent == cursor {
			return errors.New("artifact destination has no writable parent directory; set E2E_ARTIFACT_DIR")
		}
		cursor = parent
	}
}

func checkSupportedEditor(ctx context.Context, deps mainDeps) error {
	if _, err := deps.lookPath("vim"); err == nil {
		return nil
	}
	viPath, err := deps.lookPath("vi")
	if err != nil {
		return errors.New("no supported editor found; install vim or a vi that supports restricted mode (-Z)")
	}
	output, _ := runBoundedCommand(ctx, deps, editorProbeTimeout, viPath, "--help")
	help := strings.ToLower(string(output))
	if strings.Contains(help, "-z") || strings.Contains(help, "restricted") {
		return nil
	}
	return errors.New("vi is installed without restricted-mode (-Z) support; install vim or a supported vi")
}

func runBoundedCommand(parent context.Context, deps mainDeps, timeout time.Duration, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	return deps.runCommand(ctx, name, args...)
}

func runCombinedBounded(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
	// #nosec G204 -- executable paths and arguments are fixed by preflight checks.
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = env
	cmd.WaitDelay = 2 * time.Second
	output := &boundedBuffer{limit: boundedCommandOutput}
	cmd.Stdout = output
	cmd.Stderr = output
	err := cmd.Run()
	return append([]byte(nil), output.buffer.Bytes()...), err
}

func defaultRunCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	return runCombinedBounded(ctx, os.Environ(), name, args...)
}
