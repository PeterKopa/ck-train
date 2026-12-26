package main

import (
	"bytes"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/remote"
)

const (
	defaultBrowserImageTag     = "ck-train-e2e-browser:local"
	browserDockerfileSource    = "internal/e2e/browser.Dockerfile"
	browserImageIDEnv          = "CKTRAIN_E2E_BROWSER_IMAGE_ID"
	browserImageMarkerLabel    = "dev.cktrain.e2e.browser.image"
	browserImageMarkerValue    = "derived"
	browserImageSourceLabel    = "dev.cktrain.e2e.browser.source"
	browserContainerMarker     = "dev.cktrain.e2e.browser.container"
	browserContainerMarkerVal  = "owned"
	browserContainerOwnerLabel = "dev.cktrain.e2e.browser.owner"
	browserExpectedEntrypoint  = "/usr/local/bin/ck-train-e2e-browser-entrypoint"
	browserEntrypointSource    = "browser-entrypoint.sh"
	browserEntrypointSocatLine = "socat TCP4-LISTEN:9222,fork,bind=127.0.0.1 TCP4:127.0.0.1:9223 &"
	browserEntrypointExecLine  = `exec /headless-shell/headless-shell --no-sandbox --use-gl=angle --use-angle=swiftshader --remote-debugging-port=9223 "$@"`
	browserCDPLoopback         = "127.0.0.1:9222"
	browserCDPInternal         = "127.0.0.1:9223"
	browserCDPVersionPath      = "/json/version"
	browserCommandOutputLimit  = 64 << 10
	browserMaxResponseBytes    = 64 << 10
	browserContainerShmSize    = 2 * 1024 * 1024 * 1024
	browserWindowSize          = "1280,900"
	dockerBuildxRemediation    = "install the Docker buildx plugin (for example the docker-buildx-plugin package or ~/.docker/cli-plugins/docker-buildx) or run in the devcontainer/CI (buildx included)"
)

//go:embed browser.Dockerfile
var embeddedBrowserDockerfile []byte

//go:embed browser-entrypoint.sh
var embeddedBrowserEntrypoint []byte

var (
	browserImageTagExpr      = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}:[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
	browserImageIDExpr       = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	browserContainerIDExpr   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	browserContainerNameExpr = regexp.MustCompile(`^ck-train-e2e-browser-[0-9a-f]{16}$`)
	browserBaseRefExpr       = regexp.MustCompile(`^chromedp/headless-shell:([0-9]+\.[0-9]+\.[0-9]+\.[0-9]+)@sha256:([0-9a-f]{64})$`)
	browserDevToolsLineExpr  = regexp.MustCompile(`^DevTools listening on ws://127\.0\.0\.1:9223/devtools/browser/([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})$`)
	browserUUIDExpr          = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
)

func validateBrowserImageTag(tag string) error {
	if tag == "" || strings.TrimSpace(tag) != tag || strings.Contains(tag, "@") ||
		strings.HasPrefix(strings.ToLower(tag), "sha256:") || !browserImageTagExpr.MatchString(tag) {
		return errors.New("browser image destination tag must be a local <repository>:<tag> reference without a digest or registry")
	}
	return nil
}

func browserTagFromEnv(lookup func(string) (string, bool)) (string, error) {
	tag := defaultBrowserImageTag
	if value, ok := lookup("CKTRAIN_E2E_BROWSER_IMAGE"); ok && strings.TrimSpace(value) != "" {
		tag = strings.TrimSpace(value)
	}
	if err := validateBrowserImageTag(tag); err != nil {
		return "", err
	}
	return tag, nil
}

func expectedBrowserImageIDFromEnv(lookup func(string) (string, bool)) (string, error) {
	if value, ok := lookup(browserImageIDEnv); ok && strings.TrimSpace(value) != "" {
		id := strings.TrimSpace(value)
		if !browserImageIDExpr.MatchString(id) {
			return "", errors.New(browserImageIDEnv + " must be an immutable sha256 image ID")
		}
		return id, nil
	}
	return "", nil
}

func validateBrowserEntrypointScript(content []byte) error {
	normalized := strings.ReplaceAll(string(content), "\r\n", "\n")
	if strings.Contains(normalized, "TCP6") || strings.Contains(normalized, "0.0.0.0") || strings.Contains(normalized, "::") {
		return errors.New("browser entrypoint script must keep the CDP proxy on IPv4 loopback only")
	}
	lines := strings.Split(strings.TrimRight(normalized, "\n"), "\n")
	if len(lines) == 0 || lines[0] != "#!/bin/sh" {
		return errors.New("browser entrypoint script must start with a POSIX sh shebang")
	}
	var hasSet, hasSocat, hasExec bool
	for _, raw := range lines[1:] {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		switch line {
		case "set -eu":
			hasSet = true
		case browserEntrypointSocatLine:
			hasSocat = true
		case browserEntrypointExecLine:
			hasExec = true
		default:
			return errors.New("browser entrypoint script contains an unexpected command")
		}
	}
	if !hasSet || !hasSocat || !hasExec {
		return errors.New("browser entrypoint script is missing required startup commands")
	}
	return nil
}

type browserDockerfileMetadata struct {
	BaseRef     string
	BaseVersion string
	BaseDigest  string
	Entrypoint  string
	Labels      map[string]string
}

func parseBrowserDockerfile(content []byte) (browserDockerfileMetadata, error) {
	var metadata browserDockerfileMetadata
	normalized := strings.ReplaceAll(string(content), "\r\n", "\n")
	var instructions []string
	var buffer strings.Builder
	for _, rawLine := range strings.Split(normalized, "\n") {
		line := strings.TrimSpace(rawLine)
		if buffer.Len() == 0 {
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
		} else if strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasSuffix(line, `\`) {
			buffer.WriteString(strings.TrimSpace(strings.TrimSuffix(line, `\`)))
			buffer.WriteByte(' ')
			continue
		}
		buffer.WriteString(line)
		instructions = append(instructions, strings.TrimSpace(buffer.String()))
		buffer.Reset()
	}
	if buffer.Len() > 0 {
		return metadata, errors.New("browser Dockerfile has an unterminated continuation line")
	}

	fromCount := 0
	copyCount := 0
	entrypointCount := 0
	labels := make(map[string]string)
	for _, instruction := range instructions {
		fields := strings.Fields(instruction)
		if len(fields) == 0 {
			continue
		}
		switch strings.ToUpper(fields[0]) {
		case "FROM":
			fromCount++
			if fromCount > 1 || len(fields) != 2 {
				return metadata, errors.New("browser Dockerfile must contain exactly one pinned FROM instruction")
			}
			ref := fields[1]
			match := browserBaseRefExpr.FindStringSubmatch(ref)
			if len(match) != 3 {
				return metadata, errors.New("browser Dockerfile FROM must pin chromedp/headless-shell with a four-part tag and digest")
			}
			metadata.BaseRef = ref
			metadata.BaseVersion = match[1]
			metadata.BaseDigest = "sha256:" + match[2]
		case "LABEL":
			for _, token := range fields[1:] {
				key, value, ok := strings.Cut(token, "=")
				if !ok || key == "" || !strings.HasPrefix(value, `"`) || !strings.HasSuffix(value, `"`) || len(value) < 2 {
					return metadata, errors.New("browser Dockerfile has a malformed LABEL instruction")
				}
				labels[key] = strings.TrimSuffix(strings.TrimPrefix(value, `"`), `"`)
			}
		case "COPY":
			copyCount++
			if copyCount > 1 {
				return metadata, errors.New("browser Dockerfile must contain exactly one entrypoint COPY instruction")
			}
			chmodOK := false
			paths := make([]string, 0, 2)
			for _, field := range fields[1:] {
				if strings.HasPrefix(field, "--") {
					if field == "--chmod=0755" {
						chmodOK = true
						continue
					}
					return metadata, errors.New("browser Dockerfile COPY has an unsupported flag")
				}
				paths = append(paths, field)
			}
			if !chmodOK || len(paths) != 2 || paths[0] != browserEntrypointSource || paths[1] != browserExpectedEntrypoint {
				return metadata, errors.New("browser Dockerfile must install the owned executable entrypoint script")
			}
		case "ENTRYPOINT":
			entrypointCount++
			if entrypointCount > 1 {
				return metadata, errors.New("browser Dockerfile must contain exactly one ENTRYPOINT instruction")
			}
			rest := strings.TrimSpace(instruction[len(fields[0]):])
			var argv []string
			if err := json.Unmarshal([]byte(rest), &argv); err != nil || len(argv) != 1 || argv[0] != browserExpectedEntrypoint {
				return metadata, errors.New("browser Dockerfile ENTRYPOINT must reference the owned entrypoint path")
			}
			metadata.Entrypoint = argv[0]
		}
	}
	if fromCount != 1 || copyCount != 1 || entrypointCount != 1 {
		return metadata, errors.New("browser Dockerfile must contain one pinned FROM, entrypoint COPY, and ENTRYPOINT instruction")
	}
	if labels[browserImageMarkerLabel] != browserImageMarkerValue || labels[browserImageSourceLabel] != browserDockerfileSource {
		return metadata, errors.New("browser Dockerfile is missing the derived image marker or source label")
	}
	metadata.Labels = labels
	return metadata, nil
}

type preparedBrowserImage struct {
	Tag     string
	ID      string
	Version string
	Labels  map[string]string
}

type browserTimeouts struct {
	build        time.Duration
	scan         time.Duration
	startup      time.Duration
	perRequest   time.Duration
	cleanup      time.Duration
	lockWait     time.Duration
	pollInterval time.Duration
}

func defaultBrowserTimeouts() browserTimeouts {
	return browserTimeouts{
		build:        10 * time.Minute,
		scan:         5 * time.Minute,
		startup:      30 * time.Second,
		perRequest:   5 * time.Second,
		cleanup:      20 * time.Second,
		lockWait:     10 * time.Second,
		pollInterval: 100 * time.Millisecond,
	}
}

type browserCommand struct {
	Name string
	Args []string
	Env  []string
	Dir  string
}

type browserCommandResult struct {
	Stdout        []byte
	Stderr        []byte
	ExitCode      int
	TimedOut      bool
	Canceled      bool
	FailedToStart bool
}

type browserOps struct {
	lookPath    func(string) (string, error)
	runCommand  func(context.Context, browserCommand) browserCommandResult
	environ     func() []string
	acquireLock func(context.Context, string, time.Duration) (func(), error)
	checkPorts  func() error
	cdpGet      func(context.Context) (int, []byte, error)
	randomHex   func(int) (string, error)
	sleep       func(context.Context, time.Duration) error
	now         func() time.Time
}

func defaultBrowserOps() browserOps {
	return browserOps{
		lookPath:    exec.LookPath,
		runCommand:  runBrowserCommand,
		environ:     func() []string { return append([]string(nil), os.Environ()...) },
		acquireLock: acquireBrowserLock,
		checkPorts:  checkBrowserPortContention,
		cdpGet:      defaultBrowserCDPGet,
		randomHex:   browserRandomHex,
		sleep:       browserSleep,
		now:         time.Now,
	}
}

func browserRandomHex(count int) (string, error) {
	if count <= 0 {
		return "", errors.New("invalid random byte count")
	}
	buffer := make([]byte, count)
	if _, err := rand.Read(buffer); err != nil {
		return "", errors.New("random bytes unavailable")
	}
	return hex.EncodeToString(buffer), nil
}

func browserSleep(ctx context.Context, duration time.Duration) error {
	if duration <= 0 {
		duration = time.Millisecond
	}
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func runBrowserCommand(ctx context.Context, command browserCommand) browserCommandResult {
	// #nosec G204 -- commands are fixed browser gate commands with validated arguments.
	cmd := exec.CommandContext(ctx, command.Name, command.Args...)
	if command.Env != nil {
		cmd.Env = append([]string(nil), command.Env...)
	}
	cmd.Dir = command.Dir
	cmd.WaitDelay = 2 * time.Second
	stdout := &boundedBuffer{limit: browserCommandOutputLimit}
	stderr := &boundedBuffer{limit: browserCommandOutputLimit}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	result := browserCommandResult{
		Stdout: append([]byte(nil), stdout.buffer.Bytes()...),
		Stderr: append([]byte(nil), stderr.buffer.Bytes()...),
	}
	if err == nil {
		return result
	}
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		result.TimedOut = true
		result.ExitCode = -1
	case errors.Is(ctx.Err(), context.Canceled):
		result.Canceled = true
		result.ExitCode = -1
	default:
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			result.ExitCode = exitErr.ExitCode()
			return result
		}
		result.FailedToStart = true
		result.ExitCode = -1
	}
	return result
}

func acquireBrowserLock(ctx context.Context, path string, timeout time.Duration) (func(), error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("browser lock path is required")
	}
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	if ctx == nil {
		ctx = context.Background()
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // lock path is a fixed application lock file.
	if err != nil {
		return nil, errors.New("browser session lock could not be opened")
	}
	deadline := time.Now().Add(timeout)
	for {
		err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			var once sync.Once
			release := func() {
				once.Do(func() {
					_ = syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
					_ = file.Close()
				})
			}
			return release, nil
		}
		if err != syscall.EWOULDBLOCK && err != syscall.EAGAIN {
			_ = file.Close()
			return nil, errors.New("browser session lock is unavailable")
		}
		if !time.Now().Before(deadline) {
			_ = file.Close()
			return nil, errors.New("browser session lock is busy")
		}
		wait := time.Until(deadline)
		if wait > 50*time.Millisecond {
			wait = 50 * time.Millisecond
		}
		if err := browserSleep(ctx, wait); err != nil {
			_ = file.Close()
			return nil, errors.New("browser session lock wait canceled")
		}
	}
}

func checkBrowserPortContention() error {
	for _, address := range []string{browserCDPLoopback, browserCDPInternal} {
		listener, err := net.Listen("tcp4", address)
		if err != nil {
			return fmt.Errorf("browser port %s is already in use; stop the competing service and retry", address)
		}
		if err := listener.Close(); err != nil {
			return fmt.Errorf("browser port %s could not be checked; retry when the port is free", address)
		}
	}
	return nil
}

func newBrowserCDPClient(dialContext func(context.Context, string, string) (net.Conn, error)) *http.Client {
	transport := &http.Transport{
		Proxy:             nil,
		ForceAttemptHTTP2: false,
		DisableKeepAlives: true,
		DialContext:       dialContext,
	}
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func browserCDPLoopbackDialContext(dialCtx context.Context, network, address string) (net.Conn, error) {
	_ = network
	if address != browserCDPLoopback {
		return nil, errors.New("unexpected browser CDP dial address")
	}
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	return dialer.DialContext(dialCtx, "tcp4", browserCDPLoopback)
}

func browserCDPGetWithDial(ctx context.Context, dialContext func(context.Context, string, string) (net.Conn, error)) (int, []byte, error) {
	client := newBrowserCDPClient(dialContext)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+browserCDPLoopback+browserCDPVersionPath, nil)
	if err != nil {
		return 0, nil, errors.New("browser CDP request could not be created")
	}
	response, err := client.Do(request)
	if err != nil {
		return 0, nil, errors.New("browser CDP request failed")
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(response.Body, browserMaxResponseBytes+1))
	if err != nil {
		return 0, nil, errors.New("browser CDP response could not be read")
	}
	if len(body) > browserMaxResponseBytes {
		return 0, nil, errors.New("browser CDP response exceeded the size bound")
	}
	return response.StatusCode, body, nil
}

func defaultBrowserCDPGet(ctx context.Context) (int, []byte, error) {
	return browserCDPGetWithDial(ctx, browserCDPLoopbackDialContext)
}

type browserManager struct {
	repoRoot      string
	imageTag      string
	dockerfile    []byte
	entrypoint    []byte
	metadata      browserDockerfileMetadata
	parseErr      error
	ops           browserOps
	timeouts      browserTimeouts
	lockPath      string
	cacheBaseDir  string
	connectShared func(context.Context, *browserSession) (sharedBrowser, error)
}

func newBrowserManager(repoRoot, imageTag string) *browserManager {
	if strings.TrimSpace(imageTag) == "" {
		imageTag = defaultBrowserImageTag
	}
	metadata, err := parseBrowserDockerfile(embeddedBrowserDockerfile)
	return &browserManager{
		repoRoot:   repoRoot,
		imageTag:   imageTag,
		dockerfile: embeddedBrowserDockerfile,
		entrypoint: embeddedBrowserEntrypoint,
		metadata:   metadata,
		parseErr:   err,
		ops:        defaultBrowserOps(),
		timeouts:   defaultBrowserTimeouts(),
		lockPath:   filepath.Join(os.TempDir(), "ck-train-e2e-browser.lock"),
	}
}

func (m *browserManager) validateSetup() error {
	if m == nil {
		return errors.New("browser manager is not configured")
	}
	if m.parseErr != nil {
		return errors.New("browser Dockerfile metadata is invalid")
	}
	if metadata, err := parseBrowserDockerfile(m.dockerfile); err != nil || metadata.Entrypoint != browserExpectedEntrypoint || metadata.BaseVersion != m.metadata.BaseVersion {
		return errors.New("browser Dockerfile metadata is invalid")
	}
	if err := validateBrowserEntrypointScript(m.entrypoint); err != nil {
		return errors.New("browser entrypoint script is invalid")
	}
	return validateBrowserImageTag(m.imageTag)
}

func (m *browserManager) ensureDocker(ctx context.Context) error {
	if _, err := m.ops.lookPath("docker"); err != nil {
		return errors.New("docker executable not found; install Docker and start the daemon")
	}
	result := m.runDocker(ctx, m.timeouts.perRequest, "info")
	if result.TimedOut || result.Canceled {
		return errors.New("docker daemon check timed out")
	}
	if result.FailedToStart || result.ExitCode != 0 {
		return errors.New("docker daemon is not reachable; start Docker and retry")
	}
	return nil
}

func (m *browserManager) ensureDockerBuildx(ctx context.Context) error {
	result := m.runDocker(ctx, m.timeouts.perRequest, "buildx", "version")
	if result.TimedOut || result.Canceled {
		return errors.New("docker buildx prerequisite check timed out or was canceled; " + dockerBuildxRemediation)
	}
	if result.FailedToStart || result.ExitCode != 0 {
		return errors.New("docker buildx plugin is missing or broken; " + dockerBuildxRemediation)
	}
	return nil
}

func (m *browserManager) ensureTrivy() error {
	if _, err := m.ops.lookPath("trivy"); err != nil {
		return errors.New("trivy executable not found; install trivy (for example `mise install aqua:aquasecurity/trivy` in the devcontainer)")
	}
	return nil
}

func (m *browserManager) runDocker(parent context.Context, timeout time.Duration, args ...string) browserCommandResult {
	if parent == nil {
		parent = context.Background()
	}
	if timeout <= 0 {
		timeout = m.timeouts.perRequest
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	return m.ops.runCommand(ctx, browserCommand{
		Name: "docker",
		Args: append([]string(nil), args...),
		Env:  m.ops.environ(),
	})
}

func parseBrowserImageID(output string) (string, error) {
	id := strings.TrimSpace(output)
	if !browserImageIDExpr.MatchString(id) {
		return "", errors.New("browser image ID is malformed")
	}
	return id, nil
}

func parseBrowserContainerID(output string) (string, error) {
	id := strings.TrimSpace(output)
	if !browserContainerIDExpr.MatchString(id) {
		return "", errors.New("browser container ID is malformed")
	}
	return id, nil
}

func (m *browserManager) BuildAndValidate(ctx context.Context) (*preparedBrowserImage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := m.validateSetup(); err != nil {
		return nil, err
	}
	if err := m.ensureDocker(ctx); err != nil {
		return nil, err
	}
	return m.buildAndValidate(ctx)
}

func (m *browserManager) Prepare(ctx context.Context) (*preparedBrowserImage, error) {
	return m.PrepareWithExpected(ctx, "")
}

func (m *browserManager) PrepareWithExpected(ctx context.Context, expectedID string) (*preparedBrowserImage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := m.validateSetup(); err != nil {
		return nil, err
	}
	if expectedID != "" && !browserImageIDExpr.MatchString(expectedID) {
		return nil, errors.New(browserImageIDEnv + " must be an immutable sha256 image ID")
	}
	if err := m.ensureDocker(ctx); err != nil {
		return nil, err
	}
	if err := m.ensureTrivy(); err != nil {
		return nil, err
	}
	prepared, err := m.buildAndValidate(ctx)
	if err != nil {
		return nil, err
	}
	if expectedID != "" && prepared.ID != expectedID {
		return nil, errors.New("browser image identity mismatch before scan")
	}
	if err := m.scanImage(ctx, prepared.ID); err != nil {
		return nil, err
	}
	return prepared, nil
}

func (m *browserManager) ValidateAndScan(ctx context.Context) (*preparedBrowserImage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := m.validateSetup(); err != nil {
		return nil, err
	}
	if err := m.ensureDocker(ctx); err != nil {
		return nil, err
	}
	if err := m.ensureTrivy(); err != nil {
		return nil, err
	}
	imageID, err := m.resolveTag(ctx, m.imageTag)
	if err != nil {
		return nil, err
	}
	return m.validateAndScanImage(ctx, imageID)
}

func (m *browserManager) ValidateAndScanExpected(ctx context.Context, expectedID string) (*preparedBrowserImage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := m.validateSetup(); err != nil {
		return nil, err
	}
	if !browserImageIDExpr.MatchString(expectedID) {
		return nil, errors.New(browserImageIDEnv + " must be an immutable sha256 image ID")
	}
	if err := m.ensureDocker(ctx); err != nil {
		return nil, err
	}
	if err := m.ensureTrivy(); err != nil {
		return nil, err
	}
	imageID, err := m.resolveTag(ctx, m.imageTag)
	if err != nil {
		return nil, err
	}
	if imageID != expectedID {
		return nil, errors.New("browser image tag identity mismatch before scan")
	}
	return m.validateAndScanImage(ctx, imageID)
}

func (m *browserManager) validateAndScanImage(ctx context.Context, imageID string) (*preparedBrowserImage, error) {
	if err := m.inspectAndValidateImage(ctx, imageID); err != nil {
		return nil, err
	}
	if err := m.scanImage(ctx, imageID); err != nil {
		return nil, err
	}
	prepared := &preparedBrowserImage{
		Tag:     m.imageTag,
		ID:      imageID,
		Version: m.metadata.BaseVersion,
		Labels:  cloneStringMap(m.metadata.Labels),
	}
	return prepared, nil
}

func (m *browserManager) buildAndValidate(ctx context.Context) (*preparedBrowserImage, error) {
	if err := m.ensureDockerBuildx(ctx); err != nil {
		return nil, err
	}
	buildDir, err := os.MkdirTemp("", "ck-train-e2e-browser-build-*")
	if err != nil {
		return nil, errors.New("browser build directory could not be created")
	}
	defer func() { _ = os.RemoveAll(buildDir) }()
	if err := os.Chmod(buildDir, 0o700); err != nil { //nolint:gosec // private build directory needs owner traversal.
		return nil, errors.New("browser build directory could not be protected")
	}
	dockerfilePath := filepath.Join(buildDir, "browser.Dockerfile")
	if err := os.WriteFile(dockerfilePath, m.dockerfile, 0o600); err != nil {
		return nil, errors.New("browser Dockerfile could not be staged")
	}
	entrypointPath := filepath.Join(buildDir, browserEntrypointSource)
	if err := os.WriteFile(entrypointPath, m.entrypoint, 0o600); err != nil {
		return nil, errors.New("browser entrypoint script could not be staged")
	}
	if err := os.Chmod(entrypointPath, 0o700); err != nil { //nolint:gosec // staged entrypoint needs owner executable bit for the build context.
		return nil, errors.New("browser entrypoint script could not be staged")
	}
	result := m.runDocker(ctx, m.timeouts.build,
		"build",
		"--pull=false",
		"--no-cache",
		"-q",
		"--file", dockerfilePath,
		"--tag", m.imageTag,
		buildDir,
	)
	if result.TimedOut {
		return nil, errors.New("browser image build timed out")
	}
	if result.Canceled {
		return nil, errors.New("browser image build canceled")
	}
	if result.FailedToStart || result.ExitCode != 0 {
		return nil, errors.New("browser image build failed")
	}
	imageID, err := parseBrowserImageID(string(result.Stdout))
	if err != nil {
		return nil, err
	}
	resolvedID, err := m.resolveTag(ctx, m.imageTag)
	if err != nil {
		return nil, err
	}
	if resolvedID != imageID {
		return nil, errors.New("browser image tag identity mismatch after build")
	}
	if err := m.inspectAndValidateImage(ctx, imageID); err != nil {
		return nil, err
	}
	return &preparedBrowserImage{
		Tag:     m.imageTag,
		ID:      imageID,
		Version: m.metadata.BaseVersion,
		Labels:  cloneStringMap(m.metadata.Labels),
	}, nil
}

func (m *browserManager) resolveTag(ctx context.Context, tag string) (string, error) {
	result := m.runDocker(ctx, m.timeouts.perRequest, "image", "inspect", "--format", "{{.Id}}", tag)
	if result.TimedOut || result.Canceled {
		return "", errors.New("browser image identity check timed out")
	}
	if result.FailedToStart || result.ExitCode != 0 {
		return "", errors.New("browser image is not available locally; build it with `make e2e-browser-build`")
	}
	imageID, err := parseBrowserImageID(string(result.Stdout))
	if err != nil {
		return "", errors.New("browser image tag resolved to a malformed image ID")
	}
	return imageID, nil
}

type dockerImageInfo struct {
	ID     string `json:"Id"`
	OS     string `json:"Os"`
	Arch   string `json:"Architecture"`
	Config struct {
		Labels       map[string]string          `json:"Labels"`
		Entrypoint   []string                   `json:"Entrypoint"`
		User         string                     `json:"User"`
		WorkingDir   string                     `json:"WorkingDir"`
		Cmd          []string                   `json:"Cmd"`
		ExposedPorts map[string]json.RawMessage `json:"ExposedPorts"`
	} `json:"Config"`
}

func (m *browserManager) inspectAndValidateImage(ctx context.Context, imageID string) error {
	if !browserImageIDExpr.MatchString(imageID) {
		return errors.New("browser image ID is malformed")
	}
	result := m.runDocker(ctx, m.timeouts.perRequest, "image", "inspect", imageID)
	if result.TimedOut || result.Canceled {
		return errors.New("browser image inspection timed out")
	}
	if result.FailedToStart || result.ExitCode != 0 {
		return errors.New("browser image could not be inspected")
	}
	decoder := json.NewDecoder(bytes.NewReader(result.Stdout))
	var infos []dockerImageInfo
	if err := decoder.Decode(&infos); err != nil || ensureDecoderEOF(decoder) != nil || len(infos) != 1 {
		return errors.New("browser image metadata is malformed")
	}
	info := infos[0]
	if info.ID != imageID {
		return errors.New("browser image ID does not match the built image")
	}
	if info.OS != "linux" || info.Arch != runtime.GOARCH {
		return errors.New("browser image platform does not match this host")
	}
	for key, wanted := range m.metadata.Labels {
		if info.Config.Labels[key] != wanted {
			return errors.New("browser image marker label does not match the repository Dockerfile")
		}
	}
	if len(info.Config.Entrypoint) != 1 || info.Config.Entrypoint[0] != browserExpectedEntrypoint || m.metadata.Entrypoint != browserExpectedEntrypoint {
		return errors.New("browser image entrypoint does not match the repository Dockerfile contract")
	}
	if info.Config.User != "" || info.Config.WorkingDir != "" || len(info.Config.Cmd) != 0 {
		return errors.New("browser image runtime configuration differs from the repository Dockerfile contract")
	}
	for _, port := range []string{"9222/tcp", "9223/tcp"} {
		if _, ok := info.Config.ExposedPorts[port]; !ok {
			return errors.New("browser image runtime configuration is missing expected CDP ports")
		}
	}
	return nil
}

func cloneStringMap(source map[string]string) map[string]string {
	if source == nil {
		return nil
	}
	copied := make(map[string]string, len(source))
	for key, value := range source {
		copied[key] = value
	}
	return copied
}

func browserTrivyEnv(base []string, cacheDir, tempDir string) []string {
	filtered := make([]string, 0, len(base)+2)
	for _, entry := range base {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(strings.ToUpper(key), "TRIVY_") {
			continue
		}
		filtered = append(filtered, entry)
	}
	filtered = append(filtered,
		"TRIVY_CACHE_DIR="+cacheDir,
		"TRIVY_TEMP_DIR="+tempDir,
	)
	return filtered
}

func ensurePrivateBrowserCacheDir(path string) (string, error) {
	info, err := os.Lstat(path)
	switch {
	case err == nil:
		if info == nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", errors.New("browser scanner cache path is not a private directory")
		}
	case errors.Is(err, os.ErrNotExist):
		if mkErr := os.Mkdir(path, 0o700); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
			return "", errors.New("browser scanner cache directory could not be created")
		}
	default:
		return "", errors.New("browser scanner cache directory could not be inspected")
	}
	if err := os.Chmod(path, 0o700); err != nil { //nolint:gosec // owner-only persistence for the scanner database cache.
		return "", errors.New("browser scanner cache directory could not be protected")
	}
	info, err = os.Lstat(path)
	if err != nil || info == nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", errors.New("browser scanner cache directory is not a private directory")
	}
	return path, nil
}

func (m *browserManager) scannerCacheDir() (string, error) {
	base := strings.TrimSpace(m.cacheBaseDir)
	if base == "" {
		userCache, err := os.UserCacheDir()
		if err != nil || strings.TrimSpace(userCache) == "" {
			return "", errors.New("browser scanner cache directory could not be resolved")
		}
		base = userCache
	}
	if err := os.MkdirAll(base, 0o700); err != nil {
		return "", errors.New("browser scanner cache directory could not be created")
	}
	info, err := os.Lstat(base)
	if err != nil || info == nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", errors.New("browser scanner cache base is not a directory")
	}
	parent, err := ensurePrivateBrowserCacheDir(filepath.Join(base, "ck-train"))
	if err != nil {
		return "", err
	}
	return ensurePrivateBrowserCacheDir(filepath.Join(parent, "e2e-trivy-cache"))
}

func (m *browserManager) resolveTrivy(ctx context.Context) (string, error) {
	path, err := m.ops.lookPath("trivy")
	if err != nil {
		return "", errors.New("trivy executable not found; install trivy (for example `mise install aqua:aquasecurity/trivy` in the devcontainer)")
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || filepath.Base(resolved) != "mise" {
		return path, nil
	}
	misePath, err := m.ops.lookPath("mise")
	if err != nil {
		return "", errors.New("trivy is provided by a mise shim but mise is not available in PATH")
	}
	result := m.ops.runCommand(ctx, browserCommand{
		Name: misePath,
		Args: []string{"which", "trivy"},
		Env:  m.ops.environ(),
		Dir:  m.repoRoot,
	})
	if result.TimedOut || result.Canceled || result.FailedToStart || result.ExitCode != 0 {
		return "", errors.New("trivy executable could not be resolved through mise")
	}
	actual := strings.TrimSpace(string(result.Stdout))
	if actual == "" || strings.ContainsAny(actual, "\r\n") || !filepath.IsAbs(actual) {
		return "", errors.New("trivy executable could not be resolved through mise")
	}
	return actual, nil
}

func (m *browserManager) scanImage(parent context.Context, imageID string) error {
	if !browserImageIDExpr.MatchString(imageID) {
		return errors.New("browser image scan requires an immutable image ID")
	}
	scanCtx, cancel := context.WithTimeout(parent, m.timeouts.scan)
	defer cancel()
	trivyPath, err := m.resolveTrivy(scanCtx)
	if err != nil {
		return err
	}
	workDir, err := os.MkdirTemp("", "ck-train-e2e-trivy-*")
	if err != nil {
		return errors.New("browser scanner workspace could not be created")
	}
	defer func() { _ = os.RemoveAll(workDir) }()
	if err := os.Chmod(workDir, 0o700); err != nil { //nolint:gosec // private scanner workspace needs owner traversal.
		return errors.New("browser scanner workspace could not be protected")
	}
	cacheDir, err := m.scannerCacheDir()
	if err != nil {
		return err
	}
	result := m.ops.runCommand(scanCtx, browserCommand{
		Name: trivyPath,
		Args: []string{
			"image",
			"-c", "",
			"--ignorefile", "",
			"--cache-dir", cacheDir,
			"--image-src", "docker",
			"--scanners", "vuln",
			"--ignore-unfixed",
			"--severity", "HIGH,CRITICAL",
			"--exit-code", "1",
			"--no-progress",
			imageID,
		},
		Env: browserTrivyEnv(m.ops.environ(), cacheDir, workDir),
		Dir: workDir,
	})
	switch {
	case result.TimedOut:
		return errors.New("browser image scan timed out")
	case result.Canceled:
		return errors.New("browser image scan canceled")
	case result.FailedToStart:
		return errors.New("browser image scan failed to start")
	case result.ExitCode == 0:
		return nil
	case result.ExitCode == 1:
		return errors.New("browser image scan blocked: HIGH/CRITICAL findings or scanner error")
	default:
		return errors.New("browser image scan failed")
	}
}

type dockerContainerInfo struct {
	ID     string `json:"Id"`
	Name   string `json:"Name"`
	Image  string `json:"Image"`
	Config struct {
		Image  string            `json:"Image"`
		User   string            `json:"User"`
		Labels map[string]string `json:"Labels"`
		Env    []string          `json:"Env"`
	} `json:"Config"`
	State struct {
		Status     string `json:"Status"`
		Running    bool   `json:"Running"`
		Paused     bool   `json:"Paused"`
		Restarting bool   `json:"Restarting"`
		Dead       bool   `json:"Dead"`
		ExitCode   int    `json:"ExitCode"`
	} `json:"State"`
	HostConfig struct {
		NetworkMode     string            `json:"NetworkMode"`
		ReadonlyRootfs  bool              `json:"ReadonlyRootfs"`
		CapDrop         []string          `json:"CapDrop"`
		CapAdd          []string          `json:"CapAdd"`
		SecurityOpt     []string          `json:"SecurityOpt"`
		Privileged      bool              `json:"Privileged"`
		Binds           []string          `json:"Binds"`
		Init            bool              `json:"Init"`
		PublishAllPorts bool              `json:"PublishAllPorts"`
		PortBindings    map[string]any    `json:"PortBindings"`
		Tmpfs           map[string]string `json:"Tmpfs"`
		ShmSize         int64             `json:"ShmSize"`
		Devices         []any             `json:"Devices"`
	} `json:"HostConfig"`
	Mounts []any `json:"Mounts"`
}

func browserContainerNotFound(result browserCommandResult) bool {
	combined := strings.ToLower(string(result.Stdout) + "\n" + string(result.Stderr))
	return strings.Contains(combined, "no such object") || strings.Contains(combined, "no such container")
}

func (m *browserManager) inspectContainer(ctx context.Context, reference string) (dockerContainerInfo, bool, error) {
	result := m.runDocker(ctx, m.timeouts.perRequest, "container", "inspect", reference)
	if result.TimedOut || result.Canceled {
		return dockerContainerInfo{}, false, errors.New("browser container inspection timed out")
	}
	if result.FailedToStart {
		return dockerContainerInfo{}, false, errors.New("browser container inspection failed to start")
	}
	if result.ExitCode != 0 {
		if browserContainerNotFound(result) {
			return dockerContainerInfo{}, false, nil
		}
		return dockerContainerInfo{}, false, errors.New("browser container inspection failed")
	}
	decoder := json.NewDecoder(bytes.NewReader(result.Stdout))
	var infos []dockerContainerInfo
	if err := decoder.Decode(&infos); err != nil || ensureDecoderEOF(decoder) != nil {
		return dockerContainerInfo{}, false, errors.New("browser container metadata is malformed")
	}
	if len(infos) == 0 {
		return dockerContainerInfo{}, false, nil
	}
	if len(infos) != 1 {
		return dockerContainerInfo{}, false, errors.New("browser container metadata is ambiguous")
	}
	return infos[0], true, nil
}

func browserContainerIdentityMatches(info dockerContainerInfo, expectedID, expectedName, expectedImageID string) bool {
	if expectedID != "" && info.ID != expectedID {
		return false
	}
	if info.Name != "/"+expectedName {
		return false
	}
	if expectedImageID != "" && info.Image != expectedImageID {
		return false
	}
	if info.Config.Labels[browserContainerMarker] != browserContainerMarkerVal {
		return false
	}
	if info.Config.Labels[browserContainerOwnerLabel] != expectedName {
		return false
	}
	return true
}

func browserProxyEnvKeys() map[string]struct{} {
	return map[string]struct{}{
		"HTTP_PROXY": {}, "HTTPS_PROXY": {}, "FTP_PROXY": {}, "NO_PROXY": {}, "ALL_PROXY": {},
		"http_proxy": {}, "https_proxy": {}, "ftp_proxy": {}, "no_proxy": {}, "all_proxy": {},
	}
}

func validateContainerRuntime(info dockerContainerInfo, expectedID, expectedName, expectedImageID string) error {
	if !browserContainerIdentityMatches(info, expectedID, expectedName, expectedImageID) {
		return errors.New("browser container ownership check failed")
	}
	if info.Config.Image != expectedImageID {
		return errors.New("browser container did not start from the scanned image ID")
	}
	if !info.State.Running || info.State.Paused || info.State.Restarting || info.State.Dead || info.State.Status != "running" {
		return errors.New("browser container exited before CDP was ready")
	}
	if info.Config.User != "nobody" {
		return errors.New("browser container is not running as the restricted runtime user")
	}
	if info.HostConfig.NetworkMode != "host" ||
		!info.HostConfig.ReadonlyRootfs ||
		info.HostConfig.Privileged ||
		len(info.HostConfig.Binds) != 0 ||
		len(info.Mounts) != 0 ||
		info.HostConfig.PublishAllPorts ||
		len(info.HostConfig.PortBindings) != 0 ||
		len(info.HostConfig.Devices) != 0 ||
		!info.HostConfig.Init ||
		info.HostConfig.ShmSize != browserContainerShmSize ||
		info.HostConfig.Tmpfs["/tmp"] != "rw,nosuid,size=128m" {
		return errors.New("browser container hardening configuration is invalid")
	}
	if !stringSliceContains(info.HostConfig.CapDrop, "ALL") || len(info.HostConfig.CapAdd) != 0 {
		return errors.New("browser container capabilities are not dropped")
	}
	if !stringSliceContainsPrefix(info.HostConfig.SecurityOpt, "no-new-privileges") {
		return errors.New("browser container security options are invalid")
	}
	proxyKeys := browserProxyEnvKeys()
	for _, entry := range info.Config.Env {
		key, value, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if _, proxy := proxyKeys[key]; proxy && value != "" {
			return errors.New("browser container proxy environment was not neutralized")
		}
	}
	return nil
}

func stringSliceContains(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}

func stringSliceContainsPrefix(values []string, prefix string) bool {
	for _, value := range values {
		if strings.HasPrefix(value, prefix) {
			return true
		}
	}
	return false
}

func safeBrowserContainerName(name string) string {
	if browserContainerNameExpr.MatchString(name) {
		return name
	}
	return "owned-container"
}

func browserCleanupUnconfirmed(name string) error {
	return errors.New("browser container cleanup unconfirmed: " + safeBrowserContainerName(name))
}

func (m *browserManager) cleanupOwnedContainer(expectedID, expectedName, expectedImageID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), m.timeouts.cleanup)
	defer cancel()
	reference := expectedID
	if reference == "" {
		reference = expectedName
	}
	info, found, err := m.inspectContainer(ctx, reference)
	if err != nil {
		return browserCleanupUnconfirmed(expectedName)
	}
	if !found {
		return nil
	}
	if !browserContainerIdentityMatches(info, expectedID, expectedName, expectedImageID) {
		return browserCleanupUnconfirmed(expectedName)
	}
	_ = m.runDocker(ctx, m.timeouts.cleanup, "rm", "-f", info.ID)
	if ctx.Err() != nil {
		return browserCleanupUnconfirmed(expectedName)
	}
	_, stillFound, verifyErr := m.inspectContainer(ctx, info.ID)
	if verifyErr != nil || stillFound {
		return browserCleanupUnconfirmed(expectedName)
	}
	return nil
}

func joinBrowserCleanup(primary, cleanup error) error {
	if cleanup == nil {
		return primary
	}
	if primary == nil {
		return cleanup
	}
	return errors.Join(primary, cleanup)
}

func (m *browserManager) runDockerRequest(parent context.Context, args ...string) browserCommandResult {
	return m.runDocker(parent, m.timeouts.perRequest, args...)
}

func (m *browserManager) newContainerName() (string, error) {
	suffix, err := m.ops.randomHex(8)
	if err != nil {
		return "", errors.New("browser container name could not be generated")
	}
	name := "ck-train-e2e-browser-" + suffix
	if !browserContainerNameExpr.MatchString(name) {
		return "", errors.New("browser container name is invalid")
	}
	return name, nil
}

func (m *browserManager) dockerRunArgs(name, imageID string) []string {
	args := []string{
		"run", "-d",
		"--pull=never",
		"--name", name,
		"--network", "host",
		"--user", "nobody",
		"--shm-size", "2G",
		"--init",
		"--cap-drop=ALL",
		"--security-opt", "no-new-privileges",
		"--read-only",
		"--tmpfs", "/tmp:rw,nosuid,size=128m",
		"--label", browserContainerMarker + "=" + browserContainerMarkerVal,
		"--label", browserContainerOwnerLabel + "=" + name,
	}
	for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "FTP_PROXY", "NO_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "ftp_proxy", "no_proxy", "all_proxy"} {
		args = append(args, "-e", key+"=")
	}
	args = append(args,
		"-e", "HOME=/tmp",
		imageID,
		"--window-size="+browserWindowSize,
	)
	return args
}

type devToolsUUIDState int

const (
	devToolsUUIDMissing devToolsUUIDState = iota
	devToolsUUIDOK
	devToolsUUIDAmbiguous
	devToolsUUIDMalformed
)

func extractDevToolsUUID(logs []byte) (string, devToolsUUIDState) {
	if len(logs) > browserMaxResponseBytes {
		logs = logs[:browserMaxResponseBytes]
	}
	normalized := strings.ReplaceAll(string(logs), "\r\n", "\n")
	var found []string
	for _, rawLine := range strings.Split(normalized, "\n") {
		line := strings.TrimSpace(rawLine)
		if !strings.Contains(line, "DevTools listening") && !strings.Contains(line, "devtools/browser/") {
			continue
		}
		match := browserDevToolsLineExpr.FindStringSubmatch(line)
		if len(match) != 2 || !browserUUIDExpr.MatchString(match[1]) {
			return "", devToolsUUIDMalformed
		}
		found = append(found, match[1])
	}
	switch {
	case len(found) == 0:
		return "", devToolsUUIDMissing
	case len(found) > 1:
		return "", devToolsUUIDAmbiguous
	default:
		return found[0], devToolsUUIDOK
	}
}

func validateBrowserCDPResponse(body []byte, expectedVersion, logUUID string) (string, error) {
	if len(body) == 0 || len(body) > browserMaxResponseBytes {
		return "", errors.New("browser CDP metadata is malformed")
	}
	if !browserUUIDExpr.MatchString(logUUID) {
		return "", errors.New("browser startup UUID is invalid")
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	var payload map[string]json.RawMessage
	if err := decoder.Decode(&payload); err != nil || ensureDecoderEOF(decoder) != nil {
		return "", errors.New("browser CDP metadata is malformed")
	}
	browserRaw, ok := payload["Browser"]
	if !ok {
		return "", errors.New("browser CDP metadata is missing the browser version")
	}
	var browserName string
	if err := json.Unmarshal(browserRaw, &browserName); err != nil {
		return "", errors.New("browser CDP metadata is malformed")
	}
	if browserName != "Chrome/"+expectedVersion {
		return "", errors.New("browser CDP version does not match the pinned derived image")
	}
	urlRaw, ok := payload["webSocketDebuggerUrl"]
	if !ok {
		return "", errors.New("browser CDP metadata is missing the websocket endpoint")
	}
	var advertised string
	if err := json.Unmarshal(urlRaw, &advertised); err != nil {
		return "", errors.New("browser CDP metadata is malformed")
	}
	parsed, err := url.Parse(advertised)
	if err != nil || parsed.Scheme != "ws" || parsed.Opaque != "" || parsed.User != nil {
		return "", errors.New("browser CDP endpoint authority is not approved")
	}
	if parsed.Host != browserCDPLoopback || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.ForceQuery || parsed.RawFragment != "" {
		return "", errors.New("browser CDP endpoint authority is not approved")
	}
	if parsed.Path != "/devtools/browser/"+logUUID || parsed.EscapedPath() != parsed.Path {
		return "", errors.New("browser CDP endpoint UUID does not match owned startup logs")
	}
	expected := "ws://" + browserCDPLoopback + "/devtools/browser/" + logUUID
	if advertised != expected {
		return "", errors.New("browser CDP endpoint authority is not approved")
	}
	return expected, nil
}

type browserSession struct {
	manager     *browserManager
	containerID string
	name        string
	imageID     string
	wsURL       string
	version     string
	releaseLock func()
	closeOnce   sync.Once
	closeErr    error
}

func (s *browserSession) Close() error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		s.closeErr = s.manager.cleanupOwnedContainer(s.containerID, s.name, s.imageID)
		if s.releaseLock != nil {
			s.releaseLock()
		}
	})
	return s.closeErr
}

func (m *browserManager) startSession(ctx context.Context, prepared *preparedBrowserImage) (*browserSession, error) {
	if prepared == nil || !browserImageIDExpr.MatchString(prepared.ID) || prepared.Version == "" || prepared.Version != m.metadata.BaseVersion {
		return nil, errors.New("browser image identity is incomplete")
	}
	releaseLock, err := m.ops.acquireLock(ctx, m.lockPath, m.timeouts.lockWait)
	if err != nil {
		return nil, errors.New("another e2e browser session may own 127.0.0.1:9222/9223; browser session lock is busy")
	}
	lockHeld := true
	release := func() {
		if lockHeld && releaseLock != nil {
			lockHeld = false
			releaseLock()
		}
	}

	if err := m.ops.checkPorts(); err != nil {
		release()
		return nil, err
	}
	name, err := m.newContainerName()
	if err != nil {
		release()
		return nil, err
	}
	startupCtx, cancelStartup := context.WithTimeout(ctx, m.timeouts.startup)
	defer cancelStartup()

	runResult := m.runDocker(startupCtx, m.timeouts.startup, m.dockerRunArgs(name, prepared.ID)...)
	if runResult.TimedOut {
		cleanupErr := m.cleanupOwnedContainer("", name, prepared.ID)
		release()
		return nil, joinBrowserCleanup(errors.New("browser container start timed out"), cleanupErr)
	}
	if runResult.Canceled || runResult.FailedToStart || runResult.ExitCode != 0 {
		cleanupErr := m.cleanupOwnedContainer("", name, prepared.ID)
		release()
		return nil, joinBrowserCleanup(errors.New("browser container start failed"), cleanupErr)
	}
	containerID, err := parseBrowserContainerID(string(runResult.Stdout))
	if err != nil {
		cleanupErr := m.cleanupOwnedContainer("", name, prepared.ID)
		release()
		return nil, joinBrowserCleanup(errors.New("browser container start returned a malformed ID"), cleanupErr)
	}

	failStart := func(primary error) (*browserSession, error) {
		cleanupErr := m.cleanupOwnedContainer(containerID, name, prepared.ID)
		release()
		return nil, joinBrowserCleanup(primary, cleanupErr)
	}

	info, found, inspectErr := m.inspectContainer(startupCtx, containerID)
	if inspectErr != nil || !found {
		return failStart(errors.New("browser container ownership could not be inspected"))
	}
	if err := validateContainerRuntime(info, containerID, name, prepared.ID); err != nil {
		return failStart(err)
	}

	var logUUID string
	lastIssue := errors.New("browser CDP startup timed out")
	for {
		if err := startupCtx.Err(); err != nil {
			return failStart(lastIssue)
		}
		info, found, err := m.inspectContainer(startupCtx, containerID)
		if err != nil || !found {
			return failStart(errors.New("browser container ownership check failed during startup"))
		}
		if err := validateContainerRuntime(info, containerID, name, prepared.ID); err != nil {
			return failStart(err)
		}
		logsResult := m.runDockerRequest(startupCtx, "logs", containerID)
		if logsResult.TimedOut || logsResult.Canceled {
			return failStart(errors.New("browser startup logs timed out"))
		}
		if logsResult.FailedToStart || logsResult.ExitCode != 0 {
			lastIssue = errors.New("browser startup logs are unavailable")
		} else {
			logs := make([]byte, 0, len(logsResult.Stdout)+len(logsResult.Stderr))
			logs = append(logs, logsResult.Stdout...)
			logs = append(logs, logsResult.Stderr...)
			uuid, state := extractDevToolsUUID(logs)
			switch state {
			case devToolsUUIDOK:
				if logUUID == "" {
					logUUID = uuid
				} else if logUUID != uuid {
					return failStart(errors.New("browser startup logs contain ambiguous CDP UUIDs"))
				}
			case devToolsUUIDAmbiguous:
				return failStart(errors.New("browser startup logs contain ambiguous CDP UUIDs"))
			case devToolsUUIDMalformed:
				return failStart(errors.New("browser startup logs contain malformed CDP metadata"))
			default:
				lastIssue = errors.New("browser CDP startup log line is missing")
			}
		}
		if logUUID != "" {
			requestCtx, cancelRequest := context.WithTimeout(startupCtx, m.timeouts.perRequest)
			status, body, getErr := m.ops.cdpGet(requestCtx)
			cancelRequest()
			switch {
			case getErr != nil:
				lastIssue = errors.New("browser CDP endpoint is not ready")
			case status >= 300 && status < 400:
				return failStart(errors.New("browser CDP endpoint redirect was rejected"))
			case status != http.StatusOK:
				return failStart(errors.New("browser CDP endpoint returned an invalid status"))
			default:
				wsURL, validateErr := validateBrowserCDPResponse(body, m.metadata.BaseVersion, logUUID)
				if validateErr != nil {
					return failStart(validateErr)
				}
				info, found, err := m.inspectContainer(startupCtx, containerID)
				if err != nil || !found {
					return failStart(errors.New("browser container ownership recheck failed"))
				}
				if err := validateContainerRuntime(info, containerID, name, prepared.ID); err != nil {
					return failStart(err)
				}
				return &browserSession{
					manager:     m,
					containerID: containerID,
					name:        name,
					imageID:     prepared.ID,
					wsURL:       wsURL,
					version:     m.metadata.BaseVersion,
					releaseLock: release,
				}, nil
			}
		}
		if err := m.ops.sleep(startupCtx, m.timeouts.pollInterval); err != nil {
			return failStart(lastIssue)
		}
	}
}

type sharedBrowser interface {
	NewExampleContext(parent context.Context) (context.Context, context.CancelFunc, error)
	Close() error
}

type sharedBrowserWithDisposal interface {
	NewExampleContextWithDisposal(parent context.Context) (context.Context, func() error, error)
}

type sharedBrowserHandle struct {
	cancel        func() error
	errorRecorded bool
}

type defaultSharedBrowser struct {
	manager        *browserManager
	session        *browserSession
	wsURL          string
	mu             sync.Mutex
	closed         bool
	active         map[*sharedBrowserHandle]struct{}
	disposalErrors []error
	closeOnce      sync.Once
	closeErr       error
}

func (m *browserManager) newSharedConnection(parent context.Context, wsURL string) (context.Context, func() error, <-chan struct{}) {
	if parent == nil {
		parent = context.Background()
	}
	allocCtx, cancelAlloc := remote.NewAllocator(parent, wsURL, remote.WithDialTimeout(m.timeouts.perRequest))
	rootCtx, _ := chromedp.NewContext(allocCtx, chromedp.WithNewBrowserContext())
	timeout := m.timeouts.perRequest
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	var once sync.Once
	var mu sync.Mutex
	var result error
	done := make(chan struct{})
	cancel := func() error {
		once.Do(func() {
			go func() {
				disposeCtx, disposeCancel := context.WithTimeout(context.WithoutCancel(rootCtx), timeout)
				err := chromedp.Cancel(disposeCtx)
				disposeCancel()
				cancelAlloc()
				mu.Lock()
				result = err
				mu.Unlock()
				close(done)
			}()
		})
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case <-done:
			mu.Lock()
			err := result
			mu.Unlock()
			return err
		case <-timer.C:
			cancelAlloc()
			return errors.New("browser CDP connection close timed out")
		}
	}
	return rootCtx, cancel, done
}

func runChromedpStartup(parent context.Context, rootCtx context.Context, dispose func() error, timeout time.Duration, action func(context.Context) error) error {
	if parent == nil {
		parent = context.Background()
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	done := make(chan error, 1)
	go func() {
		done <- action(rootCtx)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	waitStopped := func() {
		if dispose != nil {
			_ = dispose()
		}
		select {
		case err := <-done:
			_ = err
		case <-time.After(2 * time.Second):
		}
	}
	select {
	case err := <-done:
		if err != nil {
			if dispose != nil {
				_ = dispose()
			}
			return errors.New("browser CDP startup failed: " + sanitizeBrowserCDPError(err))
		}
		return nil
	case <-timer.C:
		waitStopped()
		return errors.New("browser CDP startup timed out")
	case <-parent.Done():
		waitStopped()
		return errors.New("browser CDP startup canceled")
	}
}

func sanitizeBrowserCDPError(err error) string {
	if err == nil {
		return ""
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timed out"
	case errors.Is(err, context.Canceled):
		return "canceled"
	}
	text := sanitizeText(err.Error(), 160)
	if strings.Contains(text, "ws://") || strings.Contains(text, "wss://") || strings.Contains(text, "http://") || strings.Contains(text, "https://") {
		return "protocol error"
	}
	if text == "" {
		return "protocol error"
	}
	return text
}

func (b *defaultSharedBrowser) NewExampleContext(parent context.Context) (context.Context, context.CancelFunc, error) {
	ctx, cancel, err := b.NewExampleContextWithDisposal(parent)
	if err != nil {
		return nil, nil, err
	}
	return ctx, func() {
		_ = cancel()
	}, nil
}

func (b *defaultSharedBrowser) NewExampleContextWithDisposal(parent context.Context) (context.Context, func() error, error) {
	if b == nil || b.wsURL == "" || b.manager == nil {
		return nil, nil, errors.New("shared browser is not initialized")
	}
	if parent == nil {
		parent = context.Background()
	}
	if err := parent.Err(); err != nil {
		return nil, nil, err
	}
	b.mu.Lock()
	closed := b.closed
	b.mu.Unlock()
	if closed {
		return nil, nil, errors.New("shared browser is closed")
	}
	ctx, cancel, done := b.manager.newSharedConnection(parent, b.wsURL)
	var once sync.Once
	var disposeErr error
	handle := &sharedBrowserHandle{}
	recordErr := func(err error) {
		if err == nil {
			return
		}
		b.mu.Lock()
		if !handle.errorRecorded {
			handle.errorRecorded = true
			b.disposalErrors = append(b.disposalErrors, err)
		}
		b.mu.Unlock()
	}
	remove := func() {
		b.mu.Lock()
		delete(b.active, handle)
		b.mu.Unlock()
	}
	wrapped := func() error {
		once.Do(func() {
			disposeErr = cancel()
			recordErr(disposeErr)
			select {
			case <-done:
				remove()
			default:
				go func() {
					<-done
					remove()
				}()
			}
		})
		return disposeErr
	}
	handle.cancel = wrapped
	b.mu.Lock()
	if b.active == nil {
		b.active = make(map[*sharedBrowserHandle]struct{})
	}
	if b.closed {
		b.mu.Unlock()
		_ = wrapped()
		return nil, nil, errors.New("shared browser is closed")
	}
	b.active[handle] = struct{}{}
	b.mu.Unlock()
	return ctx, wrapped, nil
}

func runBoundedCancel(cancel func() error, timeout time.Duration) error {
	if cancel == nil {
		return nil
	}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	done := make(chan error, 1)
	go func() {
		done <- cancel()
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		return errors.New("browser CDP connection close timed out")
	}
}

func (b *defaultSharedBrowser) Close() error {
	if b == nil {
		return nil
	}
	b.closeOnce.Do(func() {
		b.mu.Lock()
		b.closed = true
		handles := make([]*sharedBrowserHandle, 0, len(b.active))
		for handle := range b.active {
			handles = append(handles, handle)
		}
		b.mu.Unlock()
		for _, handle := range handles {
			if handle.cancel != nil {
				_ = handle.cancel()
			}
		}
		var errs []error
		if b.session != nil {
			if err := b.session.Close(); err != nil {
				errs = append(errs, err)
			}
		}
		b.mu.Lock()
		errs = append(errs, b.disposalErrors...)
		b.mu.Unlock()
		b.closeErr = errors.Join(errs...)
	})
	return b.closeErr
}

func (m *browserManager) connectSharedBrowser(ctx context.Context, session *browserSession) (sharedBrowser, error) {
	if session == nil || session.wsURL == "" {
		if session != nil {
			_ = session.Close()
		}
		return nil, errors.New("browser CDP session is incomplete")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	probeCtx, cancelProbe, _ := m.newSharedConnection(context.Background(), session.wsURL)
	startupErr := runChromedpStartup(ctx, probeCtx, cancelProbe, m.timeouts.startup, func(callCtx context.Context) error {
		_, err := chromedp.Run(callCtx, chromedp.Evaluate[bool]("true"))
		return err
	})
	disposeErr := cancelProbe()
	if startupErr != nil {
		cleanupErr := session.Close()
		primary := errors.New("browser CDP connection failed: " + startupErr.Error())
		if disposeErr != nil {
			primary = errors.Join(primary, disposeErr)
		}
		return nil, joinBrowserCleanup(primary, cleanupErr)
	}
	if disposeErr != nil {
		cleanupErr := session.Close()
		primary := errors.New("browser CDP connection failed: probe disposal failed: " + sanitizeBrowserCDPError(disposeErr))
		return nil, joinBrowserCleanup(primary, cleanupErr)
	}
	return &defaultSharedBrowser{
		manager: m,
		session: session,
		wsURL:   session.wsURL,
		active:  make(map[*sharedBrowserHandle]struct{}),
	}, nil
}

func (m *browserManager) Start(ctx context.Context, prepared *preparedBrowserImage) (sharedBrowser, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	session, err := m.startSession(ctx, prepared)
	if err != nil {
		return nil, err
	}
	if m.connectShared != nil {
		shared, err := m.connectShared(ctx, session)
		if err != nil {
			cleanupErr := session.Close()
			return nil, joinBrowserCleanup(err, cleanupErr)
		}
		return shared, nil
	}
	return m.connectSharedBrowser(ctx, session)
}
