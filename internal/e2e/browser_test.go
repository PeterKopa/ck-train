package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testBrowserUUID            = "01234567-89ab-cdef-0123-456789abcdef"
	testBrowserContainerID     = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	testBrowserContainerNm     = "ck-train-e2e-browser-0123456789abcdef"
	testMismatchedBrowserVer   = "999.999.999.999"
	testSyntheticBrowserVer    = "123.4.5.6"
	testSyntheticBrowserDigest = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func productionBrowserMetadata() browserDockerfileMetadata {
	metadata, err := parseBrowserDockerfile(embeddedBrowserDockerfile)
	if err != nil {
		panic("embedded browser Dockerfile metadata is invalid: " + err.Error())
	}
	return metadata
}

func testBrowserImageSHA() string {
	return "sha256:" + strings.Repeat("a", 64)
}

func testBrowserPrepared() *preparedBrowserImage {
	metadata := productionBrowserMetadata()
	return &preparedBrowserImage{
		Tag:     defaultBrowserImageTag,
		ID:      testBrowserImageSHA(),
		Version: metadata.BaseVersion,
		Labels:  cloneStringMap(metadata.Labels),
	}
}

func newTestBrowserManager(t *testing.T) *browserManager {
	t.Helper()
	manager := newBrowserManager(t.TempDir(), defaultBrowserImageTag)
	manager.lockPath = filepath.Join(t.TempDir(), "browser.lock")
	manager.cacheBaseDir = filepath.Join(t.TempDir(), "cache-base")
	manager.timeouts = browserTimeouts{
		build:        time.Second,
		scan:         time.Second,
		startup:      500 * time.Millisecond,
		perRequest:   200 * time.Millisecond,
		cleanup:      time.Second,
		lockWait:     100 * time.Millisecond,
		pollInterval: time.Millisecond,
	}
	manager.ops.lookPath = func(name string) (string, error) { return name, nil }
	manager.ops.environ = func() []string {
		return []string{
			"PATH=/usr/bin",
			"HOME=/home/tester",
			"TRIVY_CONFIG=/tmp/hostile-trivy.yaml",
			"TRIVY_IGNOREFILE=/tmp/hostile.trivyignore",
			"TRIVY_DEBUG=true",
			"trivy_cache_dir=/tmp/hostile-cache",
		}
	}
	manager.ops.acquireLock = func(context.Context, string, time.Duration) (func(), error) {
		return func() {}, nil
	}
	manager.ops.checkPorts = func() error { return nil }
	manager.ops.randomHex = func(count int) (string, error) {
		if count != 8 {
			t.Fatalf("random byte count=%d want 8", count)
		}
		return "0123456789abcdef", nil
	}
	return manager
}

func testImageInfoJSON(t *testing.T, id string, mutate func(*dockerImageInfo)) []byte {
	t.Helper()
	metadata := productionBrowserMetadata()
	info := dockerImageInfo{ID: id, OS: "linux", Arch: runtime.GOARCH}
	info.Config.Labels = cloneStringMap(metadata.Labels)
	info.Config.Entrypoint = []string{metadata.Entrypoint}
	info.Config.ExposedPorts = map[string]json.RawMessage{
		"9222/tcp": json.RawMessage(`{}`),
		"9223/tcp": json.RawMessage(`{}`),
	}
	if mutate != nil {
		mutate(&info)
	}
	encoded, err := json.Marshal([]dockerImageInfo{info})
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func testContainerInfo(id, name, imageID string, mutate func(*dockerContainerInfo)) []byte {
	info := dockerContainerInfo{ID: id, Name: "/" + name, Image: imageID}
	info.Config.Image = imageID
	info.Config.User = "nobody"
	info.Config.Labels = map[string]string{
		browserContainerMarker:     browserContainerMarkerVal,
		browserContainerOwnerLabel: name,
		browserImageMarkerLabel:    browserImageMarkerValue,
		browserImageSourceLabel:    browserDockerfileSource,
	}
	info.Config.Env = []string{"HOME=/tmp"}
	info.State = struct {
		Status     string `json:"Status"`
		Running    bool   `json:"Running"`
		Paused     bool   `json:"Paused"`
		Restarting bool   `json:"Restarting"`
		Dead       bool   `json:"Dead"`
		ExitCode   int    `json:"ExitCode"`
	}{Status: "running", Running: true}
	info.HostConfig.NetworkMode = "host"
	info.HostConfig.ReadonlyRootfs = true
	info.HostConfig.CapDrop = []string{"ALL"}
	info.HostConfig.SecurityOpt = []string{"no-new-privileges"}
	info.HostConfig.Init = true
	info.HostConfig.ShmSize = browserContainerShmSize
	info.HostConfig.Tmpfs = map[string]string{"/tmp": "rw,nosuid,size=128m"}
	info.HostConfig.PortBindings = map[string]any{}
	info.HostConfig.Devices = []any{}
	if mutate != nil {
		mutate(&info)
	}
	encoded, err := json.Marshal([]dockerContainerInfo{info})
	if err != nil {
		panic(err)
	}
	return encoded
}

func validCDPVersionBody(uuid string) []byte {
	return []byte(`{"Browser":"Chrome/` + productionBrowserMetadata().BaseVersion + `","Protocol-Version":"1.3","webSocketDebuggerUrl":"ws://127.0.0.1:9222/devtools/browser/` + uuid + `"}`)
}

type fakeSharedBrowserStub struct {
	mu      sync.Mutex
	closed  bool
	created int
	session *browserSession
}

func (f *fakeSharedBrowserStub) NewExampleContext(parent context.Context) (context.Context, context.CancelFunc, error) {
	f.mu.Lock()
	f.created++
	f.mu.Unlock()
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	return ctx, cancel, nil
}

func (f *fakeSharedBrowserStub) Close() error {
	f.mu.Lock()
	f.closed = true
	session := f.session
	f.mu.Unlock()
	if session != nil {
		return session.Close()
	}
	return nil
}

func syntheticBrowserDockerfile(version, digest string) string {
	return "FROM chromedp/headless-shell:" + version + "@" + digest + "\n" +
		"LABEL dev.cktrain.e2e.browser.image=\"derived\" dev.cktrain.e2e.browser.source=\"internal/e2e/browser.Dockerfile\"\n" +
		"COPY --chmod=0755 browser-entrypoint.sh /usr/local/bin/ck-train-e2e-browser-entrypoint\n" +
		"ENTRYPOINT [\"/usr/local/bin/ck-train-e2e-browser-entrypoint\"]\n"
}

func TestParseBrowserDockerfilePinsBaseAndLabels(t *testing.T) {
	synthetic := syntheticBrowserDockerfile(testSyntheticBrowserVer, testSyntheticBrowserDigest)
	metadata, err := parseBrowserDockerfile([]byte(synthetic))
	if err != nil {
		t.Fatalf("parse synthetic Dockerfile: %v", err)
	}
	if metadata.BaseVersion != testSyntheticBrowserVer {
		t.Fatalf("base version=%q want %q", metadata.BaseVersion, testSyntheticBrowserVer)
	}
	if metadata.BaseDigest != testSyntheticBrowserDigest {
		t.Fatalf("base digest=%q want %q", metadata.BaseDigest, testSyntheticBrowserDigest)
	}
	if metadata.Entrypoint != browserExpectedEntrypoint {
		t.Fatalf("entrypoint=%q want %q", metadata.Entrypoint, browserExpectedEntrypoint)
	}
	if metadata.Labels[browserImageMarkerLabel] != browserImageMarkerValue ||
		metadata.Labels[browserImageSourceLabel] != browserDockerfileSource {
		t.Fatalf("marker labels=%v", metadata.Labels)
	}

	production := productionBrowserMetadata()
	if production.BaseVersion == "" || production.BaseDigest == "" || production.BaseRef == "" {
		t.Fatalf("production Dockerfile parse is incomplete: %+v", production)
	}
	if production.Entrypoint != browserExpectedEntrypoint {
		t.Fatalf("production Dockerfile entrypoint contract=%+v", production)
	}
	if strings.Contains(string(embeddedBrowserDockerfile), "/headless-shell/run.sh") {
		t.Fatal("production Dockerfile still references the upstream run.sh script")
	}
	if !strings.Contains(string(embeddedBrowserDockerfile), "COPY --chmod=0755 browser-entrypoint.sh "+browserExpectedEntrypoint) {
		t.Fatal("production Dockerfile does not install the owned entrypoint script")
	}

	syntheticDigest := "sha256:" + strings.Repeat("a", 64)
	for _, invalid := range []string{
		"FROM chromedp/headless-shell:" + testSyntheticBrowserVer + "\nLABEL dev.cktrain.e2e.browser.image=\"derived\" dev.cktrain.e2e.browser.source=\"internal/e2e/browser.Dockerfile\"\n",
		"FROM chromedp/headless-shell:" + testSyntheticBrowserVer + "@sha256:short\nLABEL dev.cktrain.e2e.browser.image=\"derived\" dev.cktrain.e2e.browser.source=\"internal/e2e/browser.Dockerfile\"\n",
		"FROM chromedp/headless-shell:" + testSyntheticBrowserVer + "@" + syntheticDigest + "\n",
		"FROM example/browser:" + testSyntheticBrowserVer + "@" + syntheticDigest + "\nLABEL dev.cktrain.e2e.browser.image=\"derived\" dev.cktrain.e2e.browser.source=\"internal/e2e/browser.Dockerfile\"\n",
		"FROM chromedp/headless-shell:" + testSyntheticBrowserVer + "@" + syntheticDigest + "\nLABEL dev.cktrain.e2e.browser.image=\"other\" dev.cktrain.e2e.browser.source=\"internal/e2e/browser.Dockerfile\"\n",
		strings.Replace(synthetic, "COPY --chmod=0755 ", "COPY ", 1),
		strings.Replace(synthetic, "browser-entrypoint.sh", "other-entrypoint.sh", 1),
		strings.Replace(synthetic, "ENTRYPOINT [\"/usr/local/bin/ck-train-e2e-browser-entrypoint\"]", "ENTRYPOINT [\"/headless-shell/run.sh\"]", 1),
		strings.Replace(synthetic, "ENTRYPOINT [\"/usr/local/bin/ck-train-e2e-browser-entrypoint\"]", "ENTRYPOINT /usr/local/bin/ck-train-e2e-browser-entrypoint", 1),
	} {
		if _, err := parseBrowserDockerfile([]byte(invalid)); err == nil {
			t.Fatalf("expected invalid Dockerfile rejection:\n%s", invalid)
		}
	}
}

func TestBrowserEntrypointScriptOwnsLoopbackAndFlags(t *testing.T) {
	script := string(embeddedBrowserEntrypoint)
	if err := validateBrowserEntrypointScript([]byte(script)); err != nil {
		t.Fatalf("embedded browser entrypoint rejected: %v", err)
	}
	if !strings.Contains(script, browserEntrypointSocatLine+"\n") {
		t.Fatalf("entrypoint missing loopback CDP proxy line:\n%s", script)
	}
	if !strings.Contains(script, browserEntrypointExecLine+"\n") {
		t.Fatalf("entrypoint missing owned Chromium flags:\n%s", script)
	}
	info, err := os.Stat(browserEntrypointSource)
	if err != nil || info.Mode()&0o111 == 0 {
		t.Fatalf("browser entrypoint script is not executable: info=%v err=%v", info, err)
	}
	for _, invalid := range []string{
		strings.Replace(script, "bind=127.0.0.1 ", "", 1),
		strings.Replace(script, "TCP4-LISTEN:9222", "TCP6-LISTEN:9222", 1),
		strings.Replace(script, "--use-angle=swiftshader ", "", 1),
		strings.Replace(script, `"$@"`, "", 1),
		script + "echo unexpected\n",
	} {
		if invalid == script {
			t.Fatal("test fixture replacement did not change the script")
		}
		if err := validateBrowserEntrypointScript([]byte(invalid)); err == nil {
			t.Fatalf("invalid entrypoint script accepted:\n%s", invalid)
		}
	}
}

func TestValidateBrowserImageTagDestinationOnly(t *testing.T) {
	for _, valid := range []string{"ck-train-e2e-browser:local", "ck-train-e2e-browser:custom_1.2"} {
		if err := validateBrowserImageTag(valid); err != nil {
			t.Fatalf("valid tag %q rejected: %v", valid, err)
		}
	}
	for _, invalid := range []string{
		"",
		"ck-train-e2e-browser",
		" sha256:" + strings.Repeat("a", 64),
		"sha256:" + strings.Repeat("a", 64),
		"chromedp/headless-shell:" + testSyntheticBrowserVer + "@" + testSyntheticBrowserDigest,
		"registry.example/ck-train-e2e-browser:local",
		"ck-train-e2e-browser:bad tag",
		"--browser-build",
	} {
		if err := validateBrowserImageTag(invalid); err == nil {
			t.Fatalf("invalid tag %q accepted", invalid)
		}
	}
}

func TestBrowserPrepareBuildsIdentityValidatesAndScansSameImmutableImage(t *testing.T) {
	manager := newTestBrowserManager(t)
	imageID := testBrowserImageSHA()
	var buildCalls, resolveCalls, imageInspectCalls int
	var commands []browserCommand
	manager.ops.runCommand = func(_ context.Context, command browserCommand) browserCommandResult {
		commands = append(commands, command)
		switch command.Name {
		case "docker":
			args := command.Args
			if len(args) == 0 {
				return browserCommandResult{ExitCode: 1}
			}
			switch args[0] {
			case "info":
				return browserCommandResult{ExitCode: 0}
			case "buildx":
				return browserCommandResult{Stdout: []byte("github.com/docker/buildx v0.0.0\n"), ExitCode: 0}
			case "build":
				buildCalls++
				for _, wanted := range []string{"--pull=false", "--no-cache", "-q", "--tag"} {
					if !stringSliceContains(args, wanted) {
						t.Errorf("build args %v missing %q", args, wanted)
					}
				}
				buildContext := ""
				if len(args) > 0 {
					buildContext = args[len(args)-1]
				}
				if buildContext == "" {
					t.Error("build context was not staged")
				} else {
					entries, err := os.ReadDir(buildContext)
					if err != nil {
						t.Fatalf("read staged build context: %v", err)
					}
					seen := map[string]bool{}
					for _, entry := range entries {
						seen[entry.Name()] = true
					}
					if !seen["browser.Dockerfile"] || !seen[browserEntrypointSource] {
						t.Fatalf("staged build context missing Dockerfile or entrypoint script: %v", seen)
					}
					stagedScript, err := os.ReadFile(filepath.Join(buildContext, browserEntrypointSource))
					if err != nil {
						t.Fatalf("read staged entrypoint script: %v", err)
					}
					if err := validateBrowserEntrypointScript(stagedScript); err != nil {
						t.Fatalf("staged entrypoint script invalid: %v", err)
					}
					info, err := os.Stat(filepath.Join(buildContext, browserEntrypointSource))
					if err != nil || info.Mode()&0o100 == 0 {
						t.Fatalf("staged entrypoint script is not owner-executable: info=%v err=%v", info, err)
					}
				}
				return browserCommandResult{Stdout: []byte(imageID + "\n"), ExitCode: 0}
			case "image":
				if len(args) >= 3 && args[1] == "inspect" && args[2] == "--format" {
					resolveCalls++
					return browserCommandResult{Stdout: []byte(imageID + "\n"), ExitCode: 0}
				}
				if len(args) == 3 && args[1] == "inspect" {
					imageInspectCalls++
					if args[2] != imageID {
						t.Errorf("image inspect ref=%q want %q", args[2], imageID)
					}
					return browserCommandResult{Stdout: testImageInfoJSON(t, imageID, nil), ExitCode: 0}
				}
			}
		case "trivy":
			// verified below
			return browserCommandResult{ExitCode: 0}
		}
		return browserCommandResult{ExitCode: 1}
	}
	prepared, err := manager.Prepare(context.Background())
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	metadata := productionBrowserMetadata()
	if prepared.ID != imageID || prepared.Version != metadata.BaseVersion || prepared.Tag != defaultBrowserImageTag {
		t.Fatalf("prepared=%+v", prepared)
	}
	if buildCalls != 1 || resolveCalls != 1 || imageInspectCalls != 1 {
		t.Fatalf("calls build=%d resolve=%d inspect=%d", buildCalls, resolveCalls, imageInspectCalls)
	}
	var trivyCmd *browserCommand
	for index := range commands {
		if commands[index].Name == "trivy" {
			trivyCmd = &commands[index]
		}
	}
	if trivyCmd == nil {
		t.Fatal("trivy scan was not invoked")
	}
	for index := range trivyCmd.Args {
		if trivyCmd.Args[index] == imageID {
			break
		}
		if index == len(trivyCmd.Args)-1 {
			t.Fatalf("trivy args do not scan immutable image ID: %v", trivyCmd.Args)
		}
	}
	for _, wanted := range []string{
		"--image-src", "docker",
		"--scanners", "vuln",
		"--ignore-unfixed",
		"--severity", "HIGH,CRITICAL",
		"--exit-code", "1",
		"--no-progress",
	} {
		if !stringSliceContains(trivyCmd.Args, wanted) {
			t.Errorf("trivy args %v missing %q", trivyCmd.Args, wanted)
		}
	}
	joined := strings.Join(trivyCmd.Args, " ")
	if !strings.Contains(joined, "-c  --ignorefile  ") && !strings.Contains(joined, "-c  --ignorefile") {
		t.Fatalf("trivy args do not disable config and ignorefile: %v", trivyCmd.Args)
	}
	if trivyCmd.Dir == "" || trivyCmd.Dir == os.TempDir() {
		t.Fatalf("trivy CWD not controlled: %q", trivyCmd.Dir)
	}
	if _, err := os.Stat(trivyCmd.Dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("trivy workspace was not removed after scan: err=%v", err)
	}
	cacheDir := browserArgumentValue(trivyCmd.Args, "--cache-dir")
	if cacheDir == "" || cacheDir == trivyCmd.Dir || !strings.HasPrefix(cacheDir, manager.cacheBaseDir) {
		t.Fatalf("trivy persistent cache dir=%q base=%q workspace=%q", cacheDir, manager.cacheBaseDir, trivyCmd.Dir)
	}
	cacheInfo, err := os.Stat(cacheDir)
	if err != nil || !cacheInfo.IsDir() || cacheInfo.Mode().Perm() != 0o700 {
		t.Fatalf("trivy persistent cache is not a private directory: info=%v err=%v", cacheInfo, err)
	}
	for _, entry := range trivyCmd.Env {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(strings.ToUpper(key), "TRIVY_") &&
			key != "TRIVY_CACHE_DIR" && key != "TRIVY_TEMP_DIR" {
			t.Fatalf("ambient trivy environment survived: %s", entry)
		}
	}
	if !stringSliceContains(trivyCmd.Env, "TRIVY_CACHE_DIR="+cacheDir) || !stringSliceContains(trivyCmd.Env, "TRIVY_TEMP_DIR="+trivyCmd.Dir) {
		t.Fatalf("controlled trivy cache/temp environment missing: %v", trivyCmd.Env)
	}
}

func browserArgumentValue(args []string, flag string) string {
	for index := 0; index+1 < len(args); index++ {
		if args[index] == flag {
			return args[index+1]
		}
	}
	return ""
}

func TestBrowserBuildRequiresWorkingDockerBuildxBeforeBuild(t *testing.T) {
	imageID := testBrowserImageSHA()
	cases := []struct {
		name       string
		result     browserCommandResult
		wantPhrase string
	}{
		{
			name:       "missing buildx plugin",
			result:     browserCommandResult{ExitCode: 1, Stderr: []byte("docker: 'buildx' is not a docker command")},
			wantPhrase: "docker buildx plugin is missing or broken",
		},
		{
			name:       "buildx plugin failed to start",
			result:     browserCommandResult{FailedToStart: true, ExitCode: -1},
			wantPhrase: "docker buildx plugin is missing or broken",
		},
		{
			name:       "buildx check timed out",
			result:     browserCommandResult{TimedOut: true, ExitCode: -1},
			wantPhrase: "timed out",
		},
		{
			name:       "buildx check canceled",
			result:     browserCommandResult{Canceled: true, ExitCode: -1},
			wantPhrase: "canceled",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, operation := range []struct {
				name  string
				check func(*browserManager) (*preparedBrowserImage, error)
			}{
				{name: "BuildAndValidate", check: func(manager *browserManager) (*preparedBrowserImage, error) {
					return manager.BuildAndValidate(context.Background())
				}},
				{name: "Prepare", check: func(manager *browserManager) (*preparedBrowserImage, error) {
					return manager.Prepare(context.Background())
				}},
			} {
				t.Run(operation.name, func(t *testing.T) {
					manager := newTestBrowserManager(t)
					buildCalls := 0
					manager.ops.runCommand = func(_ context.Context, command browserCommand) browserCommandResult {
						if command.Name == "docker" {
							switch command.Args[0] {
							case "info":
								return browserCommandResult{ExitCode: 0}
							case "buildx":
								if len(command.Args) < 2 || command.Args[1] != "version" {
									t.Errorf("buildx args=%v want version probe", command.Args)
								}
								return tc.result
							case "build":
								buildCalls++
								return browserCommandResult{Stdout: []byte(imageID), ExitCode: 0}
							}
						}
						if command.Name == "trivy" {
							t.Error("trivy ran despite failed buildx prerequisite")
						}
						return browserCommandResult{ExitCode: 1}
					}
					_, err := operation.check(manager)
					if err == nil || !strings.Contains(err.Error(), tc.wantPhrase) {
						t.Fatalf("error=%v want phrase %q", err, tc.wantPhrase)
					}
					for _, wanted := range []string{
						"docker-buildx-plugin",
						"~/.docker/cli-plugins/docker-buildx",
						"devcontainer/CI",
					} {
						if !strings.Contains(err.Error(), wanted) {
							t.Fatalf("error=%v missing actionable remediation %q", err, wanted)
						}
					}
					if buildCalls != 0 {
						t.Fatalf("build ran %d time(s) despite failed buildx prerequisite", buildCalls)
					}
				})
			}
		})
	}

	t.Run("buildx probe precedes build command", func(t *testing.T) {
		manager := newTestBrowserManager(t)
		var sequence []string
		manager.ops.runCommand = func(_ context.Context, command browserCommand) browserCommandResult {
			if command.Name == "docker" {
				switch command.Args[0] {
				case "info":
					sequence = append(sequence, "info")
					return browserCommandResult{ExitCode: 0}
				case "buildx":
					sequence = append(sequence, "buildx "+strings.Join(command.Args[1:], " "))
					return browserCommandResult{Stdout: []byte("github.com/docker/buildx v0.0.0\n"), ExitCode: 0}
				case "build":
					sequence = append(sequence, "build")
					return browserCommandResult{Stdout: []byte(imageID), ExitCode: 0}
				case "image":
					if len(command.Args) >= 4 && command.Args[1] == "inspect" && command.Args[2] == "--format" {
						sequence = append(sequence, "resolve")
						return browserCommandResult{Stdout: []byte(imageID), ExitCode: 0}
					}
					sequence = append(sequence, "inspect")
					return browserCommandResult{Stdout: testImageInfoJSON(t, imageID, nil), ExitCode: 0}
				}
			}
			if command.Name == "trivy" {
				sequence = append(sequence, "scan")
				return browserCommandResult{ExitCode: 0}
			}
			return browserCommandResult{ExitCode: 1}
		}
		prepared, err := manager.Prepare(context.Background())
		if err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		if prepared.ID != imageID {
			t.Fatalf("prepared ID=%q want %q", prepared.ID, imageID)
		}
		if len(sequence) < 3 || sequence[0] != "info" || sequence[1] != "buildx version" || sequence[2] != "build" {
			t.Fatalf("command order=%v want info, buildx version, build first", sequence)
		}
	})
}

func TestBrowserValidateAndScanExpectedBindsBuiltImmutableID(t *testing.T) {
	imageID := testBrowserImageSHA()
	otherID := "sha256:" + strings.Repeat("b", 64)

	t.Run("success scans the expected immutable ID", func(t *testing.T) {
		manager := newTestBrowserManager(t)
		var resolveCalls, inspectCalls, scanCalls int
		var scanned string
		manager.ops.runCommand = func(_ context.Context, command browserCommand) browserCommandResult {
			if command.Name == "docker" {
				switch command.Args[0] {
				case "info":
					return browserCommandResult{ExitCode: 0}
				case "image":
					if len(command.Args) >= 4 && command.Args[1] == "inspect" && command.Args[2] == "--format" {
						resolveCalls++
						return browserCommandResult{Stdout: []byte(imageID), ExitCode: 0}
					}
					inspectCalls++
					if command.Args[2] != imageID {
						t.Errorf("inspect ref=%q want %q", command.Args[2], imageID)
					}
					return browserCommandResult{Stdout: testImageInfoJSON(t, imageID, nil), ExitCode: 0}
				}
			}
			if command.Name == "trivy" {
				scanCalls++
				scanned = command.Args[len(command.Args)-1]
				return browserCommandResult{ExitCode: 0}
			}
			return browserCommandResult{ExitCode: 1}
		}
		prepared, err := manager.ValidateAndScanExpected(context.Background(), imageID)
		if err != nil {
			t.Fatalf("ValidateAndScanExpected: %v", err)
		}
		if prepared.ID != imageID || scanned != imageID || resolveCalls != 1 || inspectCalls != 1 || scanCalls != 1 {
			t.Fatalf("prepared=%+v scanned=%q resolve=%d inspect=%d scan=%d", prepared, scanned, resolveCalls, inspectCalls, scanCalls)
		}
	})

	t.Run("tag retargeted after build blocks before scan", func(t *testing.T) {
		manager := newTestBrowserManager(t)
		var inspectCalls, scanCalls int
		manager.ops.runCommand = func(_ context.Context, command browserCommand) browserCommandResult {
			if command.Name == "docker" {
				switch command.Args[0] {
				case "info":
					return browserCommandResult{ExitCode: 0}
				case "image":
					if len(command.Args) >= 4 && command.Args[1] == "inspect" && command.Args[2] == "--format" {
						return browserCommandResult{Stdout: []byte(otherID), ExitCode: 0}
					}
					inspectCalls++
					return browserCommandResult{Stdout: testImageInfoJSON(t, imageID, nil), ExitCode: 0}
				}
			}
			if command.Name == "trivy" {
				scanCalls++
				return browserCommandResult{ExitCode: 0}
			}
			return browserCommandResult{ExitCode: 1}
		}
		_, err := manager.ValidateAndScanExpected(context.Background(), imageID)
		if err == nil || !strings.Contains(err.Error(), "identity mismatch before scan") {
			t.Fatalf("error=%v want pre-scan identity mismatch", err)
		}
		if inspectCalls != 0 || scanCalls != 0 {
			t.Fatalf("inspect=%d scan=%d after identity mismatch", inspectCalls, scanCalls)
		}
	})

	t.Run("malformed expected ID fails before commands", func(t *testing.T) {
		manager := newTestBrowserManager(t)
		manager.ops.runCommand = func(_ context.Context, command browserCommand) browserCommandResult {
			t.Fatalf("unexpected command after invalid expected ID: %+v", command)
			return browserCommandResult{ExitCode: 1}
		}
		for _, invalid := range []string{"", "not-an-id", "ck-train-e2e-browser:local"} {
			if _, err := manager.ValidateAndScanExpected(context.Background(), invalid); err == nil ||
				!strings.Contains(err.Error(), browserImageIDEnv) {
				t.Fatalf("invalid expected ID %q error=%v", invalid, err)
			}
		}
	})
}

func TestBrowserPrepareWithExpectedAlwaysBuildsAndScans(t *testing.T) {
	imageID := testBrowserImageSHA()
	otherID := "sha256:" + strings.Repeat("b", 64)
	newManager := func(t *testing.T, mutate func(*browserCommand) browserCommandResult) (*browserManager, map[string]int) {
		t.Helper()
		manager := newTestBrowserManager(t)
		calls := map[string]int{}
		manager.ops.runCommand = func(_ context.Context, command browserCommand) browserCommandResult {
			if command.Name == "docker" {
				switch command.Args[0] {
				case "info":
					return browserCommandResult{ExitCode: 0}
				case "buildx":
					return browserCommandResult{Stdout: []byte("github.com/docker/buildx v0.0.0\n"), ExitCode: 0}
				case "build":
					calls["build"]++
				case "image":
					if len(command.Args) >= 4 && command.Args[1] == "inspect" && command.Args[2] == "--format" {
						calls["resolve"]++
					} else {
						calls["inspect"]++
					}
				}
			}
			if command.Name == "trivy" {
				calls["scan"]++
			}
			if mutate != nil {
				if result, handled := func() (browserCommandResult, bool) {
					if command.Name == "docker" && command.Args[0] == "build" {
						if custom := mutate(&command); custom.ExitCode != 0 || custom.TimedOut || custom.Canceled || custom.FailedToStart {
							return custom, true
						}
					}
					if command.Name == "trivy" {
						if custom := mutate(&command); custom.ExitCode != 0 || custom.TimedOut || custom.Canceled || custom.FailedToStart {
							return custom, true
						}
					}
					return browserCommandResult{}, false
				}(); handled {
					return result
				}
			}
			switch command.Name {
			case "docker":
				switch command.Args[0] {
				case "build":
					return browserCommandResult{Stdout: []byte(imageID), ExitCode: 0}
				case "image":
					if len(command.Args) >= 4 && command.Args[1] == "inspect" && command.Args[2] == "--format" {
						return browserCommandResult{Stdout: []byte(imageID), ExitCode: 0}
					}
					return browserCommandResult{Stdout: testImageInfoJSON(t, imageID, nil), ExitCode: 0}
				}
			case "trivy":
				return browserCommandResult{ExitCode: 0}
			}
			return browserCommandResult{ExitCode: 1}
		}
		return manager, calls
	}

	t.Run("matching expected ID still builds validates and scans", func(t *testing.T) {
		manager, calls := newManager(t, nil)
		prepared, err := manager.PrepareWithExpected(context.Background(), imageID)
		if err != nil {
			t.Fatalf("PrepareWithExpected: %v", err)
		}
		if prepared.ID != imageID || calls["build"] != 1 || calls["resolve"] != 1 || calls["inspect"] != 1 || calls["scan"] != 1 {
			t.Fatalf("prepared=%+v calls=%v", prepared, calls)
		}
	})

	t.Run("expected ID mismatch blocks before scan", func(t *testing.T) {
		manager, calls := newManager(t, nil)
		_, err := manager.PrepareWithExpected(context.Background(), otherID)
		if err == nil || !strings.Contains(err.Error(), "identity mismatch before scan") {
			t.Fatalf("error=%v want pre-scan identity mismatch", err)
		}
		if calls["build"] != 1 || calls["scan"] != 0 {
			t.Fatalf("mismatch calls=%v want build=1 scan=0", calls)
		}
	})

	t.Run("matching expected ID cannot skip a failed build", func(t *testing.T) {
		manager, calls := newManager(t, func(command *browserCommand) browserCommandResult {
			if command.Name == "docker" && command.Args[0] == "build" {
				return browserCommandResult{ExitCode: 1}
			}
			return browserCommandResult{}
		})
		_, err := manager.PrepareWithExpected(context.Background(), imageID)
		if err == nil || !strings.Contains(err.Error(), "build failed") {
			t.Fatalf("error=%v want build failure", err)
		}
		if calls["build"] != 1 || calls["scan"] != 0 {
			t.Fatalf("failed build calls=%v want build=1 scan=0", calls)
		}
	})

	t.Run("matching expected ID cannot skip a failed scan", func(t *testing.T) {
		manager, calls := newManager(t, func(command *browserCommand) browserCommandResult {
			if command.Name == "trivy" {
				return browserCommandResult{ExitCode: 1}
			}
			return browserCommandResult{}
		})
		_, err := manager.PrepareWithExpected(context.Background(), imageID)
		if err == nil || !strings.Contains(err.Error(), "blocked") {
			t.Fatalf("error=%v want blocked scan", err)
		}
		if calls["build"] != 1 || calls["scan"] != 1 {
			t.Fatalf("failed scan calls=%v want build=1 scan=1", calls)
		}
	})

	t.Run("malformed expected ID fails before commands", func(t *testing.T) {
		manager := newTestBrowserManager(t)
		manager.ops.runCommand = func(_ context.Context, command browserCommand) browserCommandResult {
			t.Fatalf("unexpected command after invalid expected ID: %+v", command)
			return browserCommandResult{ExitCode: 1}
		}
		if _, err := manager.PrepareWithExpected(context.Background(), "not-an-id"); err == nil ||
			!strings.Contains(err.Error(), browserImageIDEnv) {
			t.Fatalf("invalid expected ID error=%v", err)
		}
	})
}

func TestBrowserScanReusesPersistentPrivateCache(t *testing.T) {
	manager := newTestBrowserManager(t)
	imageID := testBrowserImageSHA()
	var cacheDirs, workDirs []string
	manager.ops.runCommand = func(_ context.Context, command browserCommand) browserCommandResult {
		if command.Name == "docker" {
			switch command.Args[0] {
			case "info":
				return browserCommandResult{ExitCode: 0}
			case "buildx":
				return browserCommandResult{Stdout: []byte("github.com/docker/buildx v0.0.0\n"), ExitCode: 0}
			case "build":
				return browserCommandResult{Stdout: []byte(imageID), ExitCode: 0}
			case "image":
				if len(command.Args) >= 4 && command.Args[1] == "inspect" && command.Args[2] == "--format" {
					return browserCommandResult{Stdout: []byte(imageID), ExitCode: 0}
				}
				return browserCommandResult{Stdout: testImageInfoJSON(t, imageID, nil), ExitCode: 0}
			}
		}
		if command.Name == "trivy" {
			workDirs = append(workDirs, command.Dir)
			cacheDir := browserArgumentValue(command.Args, "--cache-dir")
			cacheDirs = append(cacheDirs, cacheDir)
			if !stringSliceContains(command.Env, "TRIVY_CACHE_DIR="+cacheDir) || !stringSliceContains(command.Env, "TRIVY_TEMP_DIR="+command.Dir) {
				t.Errorf("trivy cache/temp env mismatch: args=%v env=%v", command.Args, command.Env)
			}
			if err := os.WriteFile(filepath.Join(cacheDir, "trivy.db"), []byte("cached-db"), 0o600); err != nil {
				t.Errorf("write persistent cache marker: %v", err)
			}
			return browserCommandResult{ExitCode: 0}
		}
		return browserCommandResult{ExitCode: 1}
	}
	for run := 0; run < 2; run++ {
		if _, err := manager.Prepare(context.Background()); err != nil {
			t.Fatalf("Prepare run %d: %v", run+1, err)
		}
	}
	if len(cacheDirs) != 2 || cacheDirs[0] == "" || cacheDirs[0] != cacheDirs[1] {
		t.Fatalf("cache dirs=%v want stable persistent cache", cacheDirs)
	}
	if cacheDirs[0] == workDirs[0] || workDirs[0] == workDirs[1] {
		t.Fatalf("scanner workspaces/cache not isolated: cache=%v work=%v", cacheDirs, workDirs)
	}
	for _, workDir := range workDirs {
		if _, err := os.Stat(workDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("scanner workspace %q was not removed: err=%v", workDir, err)
		}
	}
	info, err := os.Stat(cacheDirs[0])
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatalf("persistent cache stat=%v err=%v", info, err)
	}
	marker, err := os.ReadFile(filepath.Join(cacheDirs[0], "trivy.db"))
	if err != nil || string(marker) != "cached-db" {
		t.Fatalf("persistent cache marker missing: marker=%q err=%v", marker, err)
	}
}

func TestBrowserScannerCacheRejectsSymlink(t *testing.T) {
	manager := newTestBrowserManager(t)
	base := filepath.Join(t.TempDir(), "cache-base")
	if err := os.MkdirAll(filepath.Join(base, "ck-train"), 0o700); err != nil {
		t.Fatal(err)
	}
	target := t.TempDir()
	if err := os.Symlink(target, filepath.Join(base, "ck-train", "e2e-trivy-cache")); err != nil {
		t.Fatal(err)
	}
	manager.cacheBaseDir = base
	if _, err := manager.scannerCacheDir(); err == nil || !strings.Contains(err.Error(), "not a private directory") {
		t.Fatalf("symlinked cache directory error=%v", err)
	}
}

func TestBrowserScanBoundTrivyMiseResolutionUnderScanTimeout(t *testing.T) {
	manager := newTestBrowserManager(t)
	manager.timeouts.scan = 40 * time.Millisecond
	misePath := filepath.Join(t.TempDir(), "mise")
	if err := os.WriteFile(misePath, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil { //nolint:gosec // test stub must be executable.
		t.Fatal(err)
	}
	baseLookPath := manager.ops.lookPath
	manager.ops.lookPath = func(name string) (string, error) {
		if name == "trivy" {
			return misePath, nil
		}
		return baseLookPath(name)
	}
	imageID := testBrowserImageSHA()
	var miseHadDeadline bool
	manager.ops.runCommand = func(ctx context.Context, command browserCommand) browserCommandResult {
		if command.Name == "mise" && len(command.Args) == 2 && command.Args[0] == "which" && command.Args[1] == "trivy" {
			if _, ok := ctx.Deadline(); ok {
				miseHadDeadline = true
			}
			<-ctx.Done()
			return browserCommandResult{TimedOut: true, ExitCode: -1}
		}
		if command.Name == "docker" {
			switch command.Args[0] {
			case "info":
				return browserCommandResult{ExitCode: 0}
			case "image":
				if len(command.Args) >= 4 && command.Args[1] == "inspect" && command.Args[2] == "--format" {
					return browserCommandResult{Stdout: []byte(imageID), ExitCode: 0}
				}
				return browserCommandResult{Stdout: testImageInfoJSON(t, imageID, nil), ExitCode: 0}
			}
		}
		if command.Name == "trivy" {
			t.Error("trivy ran despite unresolved mise shim timeout")
		}
		return browserCommandResult{ExitCode: 1}
	}
	start := time.Now()
	_, err := manager.ValidateAndScan(context.Background())
	if err == nil || !strings.Contains(err.Error(), "could not be resolved through mise") {
		t.Fatalf("mise resolution timeout error=%v", err)
	}
	if !miseHadDeadline {
		t.Fatal("mise which trivy was not bounded by the scan timeout context")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("scan resolution timeout took too long: %s", elapsed)
	}
}

func TestBrowserScanRejectsAmbientSuppressionAttempts(t *testing.T) {
	manager := newTestBrowserManager(t)
	hostile := t.TempDir()
	if err := os.WriteFile(filepath.Join(hostile, "trivy.yaml"), []byte("severity: LOW\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hostile, ".trivyignore"), []byte("CVE-2026-0001\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(hostile)
	imageID := testBrowserImageSHA()
	var captured browserCommand
	var workspaceEntries []os.DirEntry
	manager.ops.runCommand = func(_ context.Context, command browserCommand) browserCommandResult {
		if command.Name == "docker" {
			switch command.Args[0] {
			case "info":
				return browserCommandResult{ExitCode: 0}
			case "buildx":
				return browserCommandResult{Stdout: []byte("github.com/docker/buildx v0.0.0\n"), ExitCode: 0}
			case "build":
				return browserCommandResult{Stdout: []byte(imageID), ExitCode: 0}
			case "image":
				if len(command.Args) >= 4 && command.Args[1] == "inspect" && command.Args[2] == "--format" {
					return browserCommandResult{Stdout: []byte(imageID), ExitCode: 0}
				}
				return browserCommandResult{Stdout: testImageInfoJSON(t, imageID, nil), ExitCode: 0}
			}
		}
		if command.Name == "trivy" {
			captured = command
			entries, err := os.ReadDir(command.Dir)
			if err != nil {
				t.Fatalf("scanner workspace unreadable during invocation: %v", err)
			}
			workspaceEntries = entries
			return browserCommandResult{ExitCode: 1}
		}
		return browserCommandResult{ExitCode: 1}
	}
	if _, err := manager.Prepare(context.Background()); err == nil || !strings.Contains(err.Error(), "blocked") {
		t.Fatalf("expected blocked scan error, got %v", err)
	}
	if captured.Name == "" {
		t.Fatal("trivy was not invoked")
	}
	if captured.Dir == hostile || captured.Dir == "" {
		t.Fatalf("scanner CWD=%q must be a clean private directory, not hostile CWD %q", captured.Dir, hostile)
	}
	if len(workspaceEntries) != 0 {
		t.Fatalf("scanner workspace was not clean before scan: %v", workspaceEntries)
	}
	if _, err := os.Stat(captured.Dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("scanner workspace was not removed after scan: err=%v", err)
	}
	cacheDir := browserArgumentValue(captured.Args, "--cache-dir")
	for _, entry := range captured.Env {
		upper := strings.ToUpper(entry)
		if strings.HasPrefix(upper, "TRIVY_CONFIG=") || strings.HasPrefix(upper, "TRIVY_IGNOREFILE=") || strings.HasPrefix(upper, "TRIVY_DEBUG=") {
			t.Fatalf("ambient suppression env leaked into scanner: %s", entry)
		}
		if strings.HasPrefix(upper, "TRIVY_CACHE_DIR=") && entry != "TRIVY_CACHE_DIR="+cacheDir {
			t.Fatalf("unexpected scanner cache env: %s", entry)
		}
		if strings.HasPrefix(upper, "TRIVY_TEMP_DIR=") && entry != "TRIVY_TEMP_DIR="+captured.Dir {
			t.Fatalf("unexpected scanner temp env: %s", entry)
		}
	}
	if !stringSliceContains(captured.Env, "TRIVY_CACHE_DIR="+cacheDir) || !stringSliceContains(captured.Env, "TRIVY_TEMP_DIR="+captured.Dir) {
		t.Fatalf("controlled scanner cache/temp env missing: %v", captured.Env)
	}
	info, err := os.Stat(cacheDir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatalf("persistent scanner cache not private: info=%v err=%v", info, err)
	}
	args := captured.Args
	for index := 0; index < len(args)-1; index++ {
		if args[index] == "-c" && args[index+1] != "" {
			t.Fatalf("trivy config was not disabled: %v", args)
		}
		if args[index] == "--ignorefile" && args[index+1] != "" {
			t.Fatalf("trivy ignorefile was not disabled: %v", args)
		}
	}
}

func TestBrowserBuildAndScanFailuresBlock(t *testing.T) {
	imageID := testBrowserImageSHA()
	cases := []struct {
		name       string
		mutate     func(t *testing.T, manager *browserManager, calls *[]browserCommand)
		wantPhrase string
	}{
		{
			name: "missing trivy",
			mutate: func(t *testing.T, manager *browserManager, calls *[]browserCommand) {
				base := manager.ops.lookPath
				manager.ops.lookPath = func(name string) (string, error) {
					if name == "trivy" {
						return "", errors.New("not found")
					}
					return base(name)
				}
			},
			wantPhrase: "trivy executable not found",
		},
		{
			name: "build failure",
			mutate: func(t *testing.T, manager *browserManager, calls *[]browserCommand) {
				base := manager.ops.runCommand
				manager.ops.runCommand = func(ctx context.Context, command browserCommand) browserCommandResult {
					*calls = append(*calls, command)
					if command.Name == "docker" && command.Args[0] == "build" {
						return browserCommandResult{Stdout: []byte("SENTINEL_BUILD_OUTPUT"), ExitCode: 1}
					}
					return base(ctx, command)
				}
			},
			wantPhrase: "browser image build failed",
		},
		{
			name: "malformed build ID",
			mutate: func(t *testing.T, manager *browserManager, calls *[]browserCommand) {
				base := manager.ops.runCommand
				manager.ops.runCommand = func(ctx context.Context, command browserCommand) browserCommandResult {
					*calls = append(*calls, command)
					if command.Name == "docker" && command.Args[0] == "build" {
						return browserCommandResult{Stdout: []byte("not-an-image-id"), ExitCode: 0}
					}
					return base(ctx, command)
				}
			},
			wantPhrase: "malformed",
		},
		{
			name: "tag retargeted after build",
			mutate: func(t *testing.T, manager *browserManager, calls *[]browserCommand) {
				base := manager.ops.runCommand
				manager.ops.runCommand = func(ctx context.Context, command browserCommand) browserCommandResult {
					*calls = append(*calls, command)
					if command.Name == "docker" && command.Args[0] == "build" {
						return browserCommandResult{Stdout: []byte(imageID), ExitCode: 0}
					}
					if command.Name == "docker" && len(command.Args) > 2 && command.Args[0] == "image" && command.Args[2] == "--format" {
						return browserCommandResult{Stdout: []byte("sha256:" + strings.Repeat("b", 64)), ExitCode: 0}
					}
					return base(ctx, command)
				}
			},
			wantPhrase: "identity mismatch",
		},
		{
			name: "findings block scan",
			mutate: func(t *testing.T, manager *browserManager, calls *[]browserCommand) {
				base := manager.ops.runCommand
				manager.ops.runCommand = func(ctx context.Context, command browserCommand) browserCommandResult {
					*calls = append(*calls, command)
					if command.Name == "trivy" {
						return browserCommandResult{ExitCode: 1, Stderr: []byte("SENTINEL_TRIVY_FINDING")}
					}
					return base(ctx, command)
				}
			},
			wantPhrase: "blocked",
		},
		{
			name: "scanner database error",
			mutate: func(t *testing.T, manager *browserManager, calls *[]browserCommand) {
				base := manager.ops.runCommand
				manager.ops.runCommand = func(ctx context.Context, command browserCommand) browserCommandResult {
					*calls = append(*calls, command)
					if command.Name == "trivy" {
						return browserCommandResult{ExitCode: 2, Stderr: []byte("SENTINEL_DB_ERROR")}
					}
					return base(ctx, command)
				}
			},
			wantPhrase: "scan failed",
		},
		{
			name: "scanner timeout",
			mutate: func(t *testing.T, manager *browserManager, calls *[]browserCommand) {
				base := manager.ops.runCommand
				manager.ops.runCommand = func(ctx context.Context, command browserCommand) browserCommandResult {
					*calls = append(*calls, command)
					if command.Name == "trivy" {
						return browserCommandResult{TimedOut: true, ExitCode: -1}
					}
					return base(ctx, command)
				}
			},
			wantPhrase: "timed out",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			manager := newTestBrowserManager(t)
			var calls []browserCommand
			manager.ops.runCommand = func(_ context.Context, command browserCommand) browserCommandResult {
				calls = append(calls, command)
				if command.Name == "docker" {
					switch command.Args[0] {
					case "info":
						return browserCommandResult{ExitCode: 0}
					case "buildx":
						return browserCommandResult{Stdout: []byte("github.com/docker/buildx v0.0.0\n"), ExitCode: 0}
					case "build":
						return browserCommandResult{Stdout: []byte(imageID), ExitCode: 0}
					case "image":
						if len(command.Args) >= 4 && command.Args[1] == "inspect" && command.Args[2] == "--format" {
							return browserCommandResult{Stdout: []byte(imageID), ExitCode: 0}
						}
						return browserCommandResult{Stdout: testImageInfoJSON(t, imageID, nil), ExitCode: 0}
					}
				}
				if command.Name == "trivy" {
					return browserCommandResult{ExitCode: 0}
				}
				return browserCommandResult{ExitCode: 1}
			}
			tc.mutate(t, manager, &calls)
			_, err := manager.Prepare(context.Background())
			if err == nil || !strings.Contains(err.Error(), tc.wantPhrase) {
				t.Fatalf("Prepare error=%v want phrase %q", err, tc.wantPhrase)
			}
			if strings.Contains(err.Error(), "SENTINEL") {
				t.Fatalf("scanner/build raw output leaked into error: %v", err)
			}
			if td := manager.connectShared; td != nil {
				t.Fatal("unexpected shared connector")
			}
		})
	}
}

func TestBrowserImageValidationRejectsMismatches(t *testing.T) {
	imageID := testBrowserImageSHA()
	cases := []struct {
		name   string
		mutate func(*dockerImageInfo)
	}{
		{name: "unrelated ID", mutate: func(info *dockerImageInfo) { info.ID = "sha256:" + strings.Repeat("c", 64) }},
		{name: "missing marker label", mutate: func(info *dockerImageInfo) { delete(info.Config.Labels, browserImageMarkerLabel) }},
		{name: "wrong source label", mutate: func(info *dockerImageInfo) { info.Config.Labels[browserImageSourceLabel] = "other.Dockerfile" }},
		{name: "wrong entrypoint", mutate: func(info *dockerImageInfo) { info.Config.Entrypoint = []string{"/bin/sh"} }},
		{name: "extra entrypoint", mutate: func(info *dockerImageInfo) { info.Config.Entrypoint = append(info.Config.Entrypoint, "--arg") }},
		{name: "unexpected user", mutate: func(info *dockerImageInfo) { info.Config.User = "root" }},
		{name: "unexpected working dir", mutate: func(info *dockerImageInfo) { info.Config.WorkingDir = "/work" }},
		{name: "unexpected cmd", mutate: func(info *dockerImageInfo) { info.Config.Cmd = []string{"--foo"} }},
		{name: "missing exposed port", mutate: func(info *dockerImageInfo) { delete(info.Config.ExposedPorts, "9222/tcp") }},
		{name: "wrong platform", mutate: func(info *dockerImageInfo) { info.Arch = "other" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			manager := newTestBrowserManager(t)
			manager.ops.runCommand = func(_ context.Context, command browserCommand) browserCommandResult {
				switch {
				case command.Name == "docker" && command.Args[0] == "info":
					return browserCommandResult{ExitCode: 0}
				case command.Name == "docker" && command.Args[0] == "buildx":
					return browserCommandResult{Stdout: []byte("github.com/docker/buildx v0.0.0\n"), ExitCode: 0}
				case command.Name == "docker" && command.Args[0] == "build":
					return browserCommandResult{Stdout: []byte(imageID), ExitCode: 0}
				case command.Name == "docker" && command.Args[0] == "image" && len(command.Args) >= 4 && command.Args[2] == "--format":
					return browserCommandResult{Stdout: []byte(imageID), ExitCode: 0}
				case command.Name == "docker" && command.Args[0] == "image":
					return browserCommandResult{Stdout: testImageInfoJSON(t, imageID, tc.mutate), ExitCode: 0}
				}
				return browserCommandResult{ExitCode: 1}
			}
			_, err := manager.BuildAndValidate(context.Background())
			if err == nil {
				t.Fatal("mismatched image unexpectedly validated")
			}
			if strings.Contains(err.Error(), "SENTINEL") {
				t.Fatalf("raw inspect leaked: %v", err)
			}
		})
	}
}

func TestBrowserValidateExistingScanUsesTagResolvedOnceThenImmutableID(t *testing.T) {
	manager := newTestBrowserManager(t)
	imageID := testBrowserImageSHA()
	var resolveCalls, inspectCalls int
	var scanned string
	manager.ops.runCommand = func(_ context.Context, command browserCommand) browserCommandResult {
		if command.Name == "docker" {
			switch command.Args[0] {
			case "info":
				return browserCommandResult{ExitCode: 0}
			case "image":
				if command.Args[2] == "--format" {
					resolveCalls++
					return browserCommandResult{Stdout: []byte(imageID), ExitCode: 0}
				}
				inspectCalls++
				if command.Args[2] != imageID {
					t.Errorf("inspect ref=%q want immutable ID", command.Args[2])
				}
				return browserCommandResult{Stdout: testImageInfoJSON(t, imageID, nil), ExitCode: 0}
			}
		}
		if command.Name == "trivy" {
			scanned = command.Args[len(command.Args)-1]
			return browserCommandResult{ExitCode: 0}
		}
		return browserCommandResult{ExitCode: 1}
	}
	prepared, err := manager.ValidateAndScan(context.Background())
	if err != nil {
		t.Fatalf("ValidateAndScan: %v", err)
	}
	if prepared.ID != imageID || scanned != imageID || resolveCalls != 1 || inspectCalls != 1 {
		t.Fatalf("prepared=%+v scanned=%q resolve=%d inspect=%d", prepared, scanned, resolveCalls, inspectCalls)
	}
}

func TestBrowserValidateExistingImageMissingFails(t *testing.T) {
	manager := newTestBrowserManager(t)
	manager.ops.runCommand = func(_ context.Context, command browserCommand) browserCommandResult {
		if command.Name == "docker" && command.Args[0] == "info" {
			return browserCommandResult{ExitCode: 0}
		}
		if command.Name == "docker" && command.Args[0] == "image" {
			return browserCommandResult{ExitCode: 1, Stderr: []byte("No such image")}
		}
		t.Fatalf("unexpected command: %v", command)
		return browserCommandResult{ExitCode: 1}
	}
	if _, err := manager.ValidateAndScan(context.Background()); err == nil || !strings.Contains(err.Error(), "not available locally") {
		t.Fatalf("missing local image error=%v", err)
	}
}

func TestBrowserContainerRuntimeValidationChecksHardeningAndProxyEnv(t *testing.T) {
	containerID := testBrowserContainerID
	name := testBrowserContainerNm
	imageID := testBrowserImageSHA()
	cases := []struct {
		name   string
		mutate func(info *dockerContainerInfo)
	}{
		{name: "not running", mutate: func(info *dockerContainerInfo) { info.State.Running = false; info.State.Status = "exited" }},
		{name: "paused", mutate: func(info *dockerContainerInfo) { info.State.Paused = true }},
		{name: "wrong user", mutate: func(info *dockerContainerInfo) { info.Config.User = "root" }},
		{name: "wrong network", mutate: func(info *dockerContainerInfo) { info.HostConfig.NetworkMode = "bridge" }},
		{name: "writable root", mutate: func(info *dockerContainerInfo) { info.HostConfig.ReadonlyRootfs = false }},
		{name: "privileged", mutate: func(info *dockerContainerInfo) { info.HostConfig.Privileged = true }},
		{name: "capabilities not dropped", mutate: func(info *dockerContainerInfo) { info.HostConfig.CapDrop = nil }},
		{name: "capabilities added", mutate: func(info *dockerContainerInfo) { info.HostConfig.CapAdd = []string{"NET_ADMIN"} }},
		{name: "no new privileges missing", mutate: func(info *dockerContainerInfo) { info.HostConfig.SecurityOpt = nil }},
		{name: "bind mount", mutate: func(info *dockerContainerInfo) {
			info.HostConfig.Binds = []string{"/var/run/docker.sock:/var/run/docker.sock"}
		}},
		{name: "mount", mutate: func(info *dockerContainerInfo) { info.Mounts = []any{map[string]any{"Type": "bind"}} }},
		{name: "port binding", mutate: func(info *dockerContainerInfo) { info.HostConfig.PortBindings = map[string]any{"9222/tcp": []any{}} }},
		{name: "wrong shm size", mutate: func(info *dockerContainerInfo) { info.HostConfig.ShmSize = 64 << 20 }},
		{name: "missing tmpfs", mutate: func(info *dockerContainerInfo) { info.HostConfig.Tmpfs = nil }},
		{name: "wrong init", mutate: func(info *dockerContainerInfo) { info.HostConfig.Init = false }},
		{name: "proxy sentinel", mutate: func(info *dockerContainerInfo) {
			info.Config.Env = append(info.Config.Env, "HTTP_PROXY=http://user:SENTINEL_PROXY@proxy.example:8080")
		}},
		{name: "proxy sentinel uppercase", mutate: func(info *dockerContainerInfo) {
			info.Config.Env = append(info.Config.Env, "https_proxy=SENTINEL_PROXY")
		}},
		{name: "wrong owner label", mutate: func(info *dockerContainerInfo) {
			info.Config.Labels[browserContainerOwnerLabel] = "ck-train-e2e-browser-ffffffffffffffff"
		}},
		{name: "wrong scanned image", mutate: func(info *dockerContainerInfo) { info.Config.Image = "ck-train-e2e-browser:local" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var infos []dockerContainerInfo
			if err := json.Unmarshal(testContainerInfo(containerID, name, imageID, tc.mutate), &infos); err != nil {
				t.Fatal(err)
			}
			if err := validateContainerRuntime(infos[0], containerID, name, imageID); err == nil {
				t.Fatal("invalid runtime configuration unexpectedly accepted")
			}
		})
	}
}

func TestBrowserCDPMetadataValidationRejectsMalformedAndForeignEndpoints(t *testing.T) {
	version := productionBrowserMetadata().BaseVersion
	validBody := validCDPVersionBody(testBrowserUUID)
	wsURL, err := validateBrowserCDPResponse(validBody, version, testBrowserUUID)
	if err != nil {
		t.Fatalf("valid CDP metadata rejected: %v", err)
	}
	if wsURL != "ws://127.0.0.1:9222/devtools/browser/"+testBrowserUUID {
		t.Fatalf("allocator URL=%q", wsURL)
	}
	otherUUID := "11111111-2222-3333-4444-555555555555"
	cases := []struct {
		name string
		body string
	}{
		{name: "wrong version", body: `{"Browser":"Chrome/` + testMismatchedBrowserVer + `","webSocketDebuggerUrl":"ws://127.0.0.1:9222/devtools/browser/` + testBrowserUUID + `"}`},
		{name: "missing version", body: `{"webSocketDebuggerUrl":"ws://127.0.0.1:9222/devtools/browser/` + testBrowserUUID + `"}`},
		{name: "foreign authority", body: `{"Browser":"Chrome/` + version + `","webSocketDebuggerUrl":"ws://127.0.0.1:9333/devtools/browser/` + testBrowserUUID + `"}`},
		{name: "foreign host", body: `{"Browser":"Chrome/` + version + `","webSocketDebuggerUrl":"ws://example.com:9222/devtools/browser/` + testBrowserUUID + `"}`},
		{name: "userinfo", body: `{"Browser":"Chrome/` + version + `","webSocketDebuggerUrl":"ws://user:pass@127.0.0.1:9222/devtools/browser/` + testBrowserUUID + `"}`},
		{name: "query", body: `{"Browser":"Chrome/` + version + `","webSocketDebuggerUrl":"ws://127.0.0.1:9222/devtools/browser/` + testBrowserUUID + `?token=x"}`},
		{name: "fragment", body: `{"Browser":"Chrome/` + version + `","webSocketDebuggerUrl":"ws://127.0.0.1:9222/devtools/browser/` + testBrowserUUID + `#frag"}`},
		{name: "wrong scheme", body: `{"Browser":"Chrome/` + version + `","webSocketDebuggerUrl":"http://127.0.0.1:9222/devtools/browser/` + testBrowserUUID + `"}`},
		{name: "different UUID", body: string(validCDPVersionBody(otherUUID))},
		{name: "malformed JSON", body: `{"Browser":`},
		{name: "trailing JSON", body: string(validBody) + `{}`},
		{name: "redirect HTML", body: `<html>redirect</html>`},
		{name: "oversized body", body: string(validBody) + strings.Repeat(" ", browserMaxResponseBytes)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := validateBrowserCDPResponse([]byte(tc.body), version, testBrowserUUID); err == nil {
				t.Fatal("invalid CDP metadata accepted")
			}
		})
	}
}

func TestExtractDevToolsUUIDStates(t *testing.T) {
	valid := []byte("+ exec /headless-shell/headless-shell ...\n\nDevTools listening on ws://127.0.0.1:9223/devtools/browser/" + testBrowserUUID + "\n")
	uuid, state := extractDevToolsUUID(valid)
	if state != devToolsUUIDOK || uuid != testBrowserUUID {
		t.Fatalf("valid logs uuid=%q state=%d", uuid, state)
	}
	if _, state := extractDevToolsUUID([]byte("starting browser")); state != devToolsUUIDMissing {
		t.Fatalf("missing logs state=%d", state)
	}
	ambiguous := append(append([]byte(nil), valid...), []byte("DevTools listening on ws://127.0.0.1:9223/devtools/browser/11111111-2222-3333-4444-555555555555\n")...)
	if _, state := extractDevToolsUUID(ambiguous); state != devToolsUUIDAmbiguous {
		t.Fatalf("ambiguous logs state=%d", state)
	}
	for _, malformed := range []string{
		"DevTools listening on ws://0.0.0.0:9223/devtools/browser/" + testBrowserUUID,
		"DevTools listening on ws://127.0.0.1:9222/devtools/browser/" + testBrowserUUID,
		"DevTools listening on ws://127.0.0.1:9223/devtools/browser/not-a-uuid",
		"DevTools listening on http://127.0.0.1:9223/devtools/browser/" + testBrowserUUID,
	} {
		if _, state := extractDevToolsUUID([]byte(malformed)); state != devToolsUUIDMalformed {
			t.Fatalf("malformed logs %q state=%d", malformed, state)
		}
	}
}

type browserStartFake struct {
	mu                 sync.Mutex
	t                  *testing.T
	imageID            string
	containerID        string
	name               string
	removed            bool
	removalLeaves      bool
	removeFails        bool
	runResult          *browserCommandResult
	logs               []byte
	cdpStatus          int
	cdpBody            []byte
	cdpErr             error
	inspectInfo        func() []byte
	inspectAbsent      bool
	inspectError       bool
	calls              []browserCommand
	runArgs            []string
	cleanupSawCanceled bool
	cleanupHasDeadline bool
}

func (f *browserStartFake) runCommand(ctx context.Context, command browserCommand) browserCommandResult {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, command)
	if _, ok := ctx.Deadline(); ok && len(command.Args) > 0 && command.Args[0] != "run" {
		f.cleanupHasDeadline = true
	}
	if command.Name == "docker" {
		if len(command.Args) == 0 {
			return browserCommandResult{ExitCode: 1}
		}
		if command.Args[0] != "run" && ctx.Err() != nil {
			f.cleanupSawCanceled = true
		}
		switch command.Args[0] {
		case "info":
			return browserCommandResult{ExitCode: 0}
		case "run":
			f.runArgs = append([]string(nil), command.Args...)
			if f.runResult != nil {
				return *f.runResult
			}
			return browserCommandResult{Stdout: []byte(f.containerID), ExitCode: 0}
		case "container":
			if f.inspectError {
				return browserCommandResult{ExitCode: 1, Stderr: []byte("SENTINEL_INSPECT_ERROR")}
			}
			if f.inspectAbsent || f.removed {
				return browserCommandResult{ExitCode: 1, Stderr: []byte("Error: No such object: " + command.Args[2])}
			}
			if f.inspectInfo != nil {
				return browserCommandResult{Stdout: f.inspectInfo(), ExitCode: 0}
			}
			return browserCommandResult{Stdout: testContainerInfo(f.containerID, f.name, f.imageID, nil), ExitCode: 0}
		case "logs":
			return browserCommandResult{Stdout: f.logs, ExitCode: 0}
		case "rm":
			if f.removeFails {
				return browserCommandResult{ExitCode: 1, Stderr: []byte("SENTINEL_RM_FAILURE")}
			}
			if !f.removalLeaves {
				f.removed = true
			}
			return browserCommandResult{Stdout: []byte(command.Args[2]), ExitCode: 0}
		}
	}
	return browserCommandResult{ExitCode: 1}
}

func newBrowserStartFixture(t *testing.T, mutate func(*browserManager, *browserStartFake)) (*browserManager, *browserStartFake, *fakeSharedBrowserStub) {
	t.Helper()
	manager := newTestBrowserManager(t)
	imageID := testBrowserImageSHA()
	fake := &browserStartFake{
		t:           t,
		imageID:     imageID,
		containerID: testBrowserContainerID,
		name:        testBrowserContainerNm,
		logs:        []byte("DevTools listening on ws://127.0.0.1:9223/devtools/browser/" + testBrowserUUID + "\n"),
		cdpStatus:   http.StatusOK,
		cdpBody:     validCDPVersionBody(testBrowserUUID),
	}
	if mutate != nil {
		mutate(manager, fake)
	}
	manager.ops.runCommand = fake.runCommand
	manager.ops.cdpGet = func(context.Context) (int, []byte, error) {
		return fake.cdpStatus, fake.cdpBody, fake.cdpErr
	}
	shared := &fakeSharedBrowserStub{}
	manager.connectShared = func(_ context.Context, session *browserSession) (sharedBrowser, error) {
		shared.session = session
		return shared, nil
	}
	return manager, fake, shared
}

func TestBrowserStartLaunchesHardenedOwnedImmutableContainer(t *testing.T) {
	manager, fake, shared := newBrowserStartFixture(t, nil)
	prepared := testBrowserPrepared()
	got, err := manager.Start(context.Background(), prepared)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if got != shared {
		t.Fatal("Start did not return shared browser")
	}
	if len(fake.runArgs) == 0 {
		t.Fatal("docker run was not called")
	}
	args := fake.runArgs
	for _, wanted := range []string{
		"--pull=never",
		"--name", testBrowserContainerNm,
		"--network", "host",
		"--user", "nobody",
		"--shm-size", "2G",
		"--init",
		"--cap-drop=ALL",
		"--security-opt", "no-new-privileges",
		"--read-only",
		"--tmpfs", "/tmp:rw,nosuid,size=128m",
		"-e", "HOME=/tmp",
	} {
		if !stringSliceContains(args, wanted) {
			t.Errorf("run args %v missing %q", args, wanted)
		}
	}
	imageIndex := indexOfString(args, prepared.ID)
	if imageIndex < 0 {
		t.Fatalf("run args do not launch immutable scanned image ID: %v", args)
	}
	if args[imageIndex+1] != "--window-size=1280,900" {
		t.Fatalf("browser args after image=%v", args[imageIndex+1:])
	}
	for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "FTP_PROXY", "NO_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "ftp_proxy", "no_proxy", "all_proxy"} {
		found := false
		for index := 0; index+1 < len(args); index++ {
			if args[index] == "-e" && args[index+1] == key+"=" {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("run args missing explicit empty proxy env %s: %v", key, args)
		}
	}
	if strings.Contains(strings.Join(args, " "), "/var/run/docker.sock") || stringSliceContains(args, "--mount") || stringSliceContains(args, "-v") {
		t.Fatalf("run args mount host paths or Docker socket: %v", args)
	}
	if err := got.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !shared.closed {
		t.Fatal("shared browser was not closed")
	}
	if !fake.removed {
		t.Fatal("owned container was not removed")
	}
}

func TestBrowserStartDockerRunUsesStartupBudget(t *testing.T) {
	t.Run("docker run longer than perRequest succeeds within startup timeout", func(t *testing.T) {
		manager, fake, _ := newBrowserStartFixture(t, func(manager *browserManager, _ *browserStartFake) {
			manager.timeouts.perRequest = 30 * time.Millisecond
			manager.timeouts.startup = 500 * time.Millisecond
		})
		base := manager.ops.runCommand
		runHadStartupBudget := false
		manager.ops.runCommand = func(ctx context.Context, command browserCommand) browserCommandResult {
			if command.Name == "docker" && len(command.Args) > 0 && command.Args[0] == "run" {
				if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) > 2*manager.timeouts.perRequest {
					runHadStartupBudget = true
				}
				select {
				case <-time.After(3 * manager.timeouts.perRequest):
				case <-ctx.Done():
					return browserCommandResult{TimedOut: true, ExitCode: -1}
				}
			}
			return base(ctx, command)
		}
		shared, err := manager.Start(context.Background(), testBrowserPrepared())
		if err != nil {
			t.Fatalf("Start failed for docker run within startup budget: %v", err)
		}
		if !runHadStartupBudget {
			t.Fatal("docker run was not bounded by the startup timeout budget")
		}
		if err := shared.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if !fake.removed {
			t.Fatal("owned container was not removed after close")
		}
	})

	t.Run("docker run exceeding startup timeout fails and cleans up", func(t *testing.T) {
		manager, fake, _ := newBrowserStartFixture(t, func(manager *browserManager, _ *browserStartFake) {
			manager.timeouts.perRequest = 100 * time.Millisecond
			manager.timeouts.startup = 25 * time.Millisecond
		})
		base := manager.ops.runCommand
		manager.ops.runCommand = func(ctx context.Context, command browserCommand) browserCommandResult {
			if command.Name == "docker" && len(command.Args) > 0 && command.Args[0] == "run" {
				<-ctx.Done()
				return browserCommandResult{TimedOut: true, ExitCode: -1}
			}
			return base(ctx, command)
		}
		shared, err := manager.Start(context.Background(), testBrowserPrepared())
		if shared != nil || err == nil || !strings.Contains(err.Error(), "browser container start timed out") {
			t.Fatalf("Start timeout shared=%v err=%v", shared, err)
		}
		if !fake.removed {
			t.Fatal("owned container was not cleaned up after startup timeout")
		}
		if strings.Contains(err.Error(), "cleanup unconfirmed") {
			t.Fatalf("startup timeout cleanup was unconfirmed: %v", err)
		}
	})
}

func TestBrowserStartProxyInjectionSentinelIsNeutralized(t *testing.T) {
	t.Run("explicit empty proxy env prevents config injection", func(t *testing.T) {
		manager, fake, _ := newBrowserStartFixture(t, func(_ *browserManager, fake *browserStartFake) {
			fake.inspectInfo = func() []byte {
				// Simulate Docker CLI proxy injection only if explicit empty proxy env is missing.
				injected := false
				for index := 0; index+1 < len(fake.runArgs); index++ {
					if fake.runArgs[index] == "-e" && fake.runArgs[index+1] == "HTTP_PROXY=" {
						injected = true
					}
				}
				if injected {
					return testContainerInfo(fake.containerID, fake.name, fake.imageID, nil)
				}
				return testContainerInfo(fake.containerID, fake.name, fake.imageID, func(info *dockerContainerInfo) {
					info.Config.Env = append(info.Config.Env, "HTTP_PROXY=http://user:SENTINEL_PROXY@proxy.example:8080")
				})
			}
		})
		shared, err := manager.Start(context.Background(), testBrowserPrepared())
		if err != nil {
			t.Fatalf("Start with explicit empty proxy env failed: %v", err)
		}
		_ = shared.Close()
		if strings.Contains(strings.Join(fake.runArgs, " "), "SENTINEL") {
			t.Fatalf("run args leaked sentinel: %v", fake.runArgs)
		}
	})
	t.Run("non-empty proxy env fails closed", func(t *testing.T) {
		manager, fake, _ := newBrowserStartFixture(t, func(_ *browserManager, fake *browserStartFake) {
			fake.inspectInfo = func() []byte {
				return testContainerInfo(fake.containerID, fake.name, fake.imageID, func(info *dockerContainerInfo) {
					info.Config.Env = append(info.Config.Env, "HTTP_PROXY=http://user:SENTINEL_PROXY@proxy.example:8080")
				})
			}
		})
		if _, err := manager.Start(context.Background(), testBrowserPrepared()); err == nil || !strings.Contains(err.Error(), "proxy") {
			t.Fatalf("proxy-injected container error=%v", err)
		}
		if !fake.removed {
			t.Fatal("owned proxy-injected container was not cleaned up")
		}
	})
}

func TestBrowserStartFailsClosedOnContentionLogsAndCDP(t *testing.T) {
	cases := []struct {
		name       string
		mutate     func(*browserManager, *browserStartFake)
		wantPhrase string
		wantRemove bool
	}{
		{
			name: "port contention",
			mutate: func(manager *browserManager, _ *browserStartFake) {
				manager.ops.checkPorts = func() error {
					return errors.New("browser port 127.0.0.1:9222 is already in use; stop the competing service and retry")
				}
			},
			wantPhrase: "already in use",
		},
		{
			name: "lock contention",
			mutate: func(manager *browserManager, _ *browserStartFake) {
				manager.ops.acquireLock = func(context.Context, string, time.Duration) (func(), error) {
					return nil, errors.New("busy")
				}
			},
			wantPhrase: "lock is busy",
		},
		{
			name: "container exited",
			mutate: func(_ *browserManager, fake *browserStartFake) {
				fake.inspectInfo = func() []byte {
					return testContainerInfo(fake.containerID, fake.name, fake.imageID, func(info *dockerContainerInfo) {
						info.State.Status = "exited"
						info.State.Running = false
					})
				}
			},
			wantPhrase: "exited",
			wantRemove: true,
		},
		{
			name: "missing logs",
			mutate: func(manager *browserManager, fake *browserStartFake) {
				manager.timeouts.startup = 15 * time.Millisecond
				fake.logs = []byte("starting browser")
			},
			wantPhrase: "missing",
			wantRemove: true,
		},
		{
			name: "ambiguous logs",
			mutate: func(_ *browserManager, fake *browserStartFake) {
				fake.logs = append(fake.logs, []byte("DevTools listening on ws://127.0.0.1:9223/devtools/browser/11111111-2222-3333-4444-555555555555\n")...)
			},
			wantPhrase: "ambiguous",
			wantRemove: true,
		},
		{
			name: "malformed logs",
			mutate: func(_ *browserManager, fake *browserStartFake) {
				fake.logs = []byte("DevTools listening on ws://0.0.0.0:9223/devtools/browser/" + testBrowserUUID + "\n")
			},
			wantPhrase: "malformed",
			wantRemove: true,
		},
		{
			name: "CDP redirect",
			mutate: func(_ *browserManager, fake *browserStartFake) {
				fake.cdpStatus = http.StatusFound
				fake.cdpBody = []byte{}
			},
			wantPhrase: "redirect",
			wantRemove: true,
		},
		{
			name: "CDP wrong version",
			mutate: func(_ *browserManager, fake *browserStartFake) {
				fake.cdpBody = []byte(`{"Browser":"Chrome/` + testMismatchedBrowserVer + `","webSocketDebuggerUrl":"ws://127.0.0.1:9222/devtools/browser/` + testBrowserUUID + `"}`)
			},
			wantPhrase: "version",
			wantRemove: true,
		},
		{
			name: "CDP competing listener UUID mismatch",
			mutate: func(_ *browserManager, fake *browserStartFake) {
				fake.cdpBody = validCDPVersionBody("11111111-2222-3333-4444-555555555555")
			},
			wantPhrase: "UUID",
			wantRemove: true,
		},
		{
			name: "CDP malformed metadata",
			mutate: func(_ *browserManager, fake *browserStartFake) {
				fake.cdpBody = []byte(`{"Browser":`)
			},
			wantPhrase: "malformed",
			wantRemove: true,
		},
		{
			name: "CDP foreign endpoint",
			mutate: func(_ *browserManager, fake *browserStartFake) {
				fake.cdpBody = []byte(`{"Browser":"Chrome/` + productionBrowserMetadata().BaseVersion + `","webSocketDebuggerUrl":"ws://192.0.2.10:9222/devtools/browser/` + testBrowserUUID + `"}`)
			},
			wantPhrase: "authority",
			wantRemove: true,
		},
		{
			name: "CDP endpoint unavailable",
			mutate: func(manager *browserManager, fake *browserStartFake) {
				manager.timeouts.startup = 15 * time.Millisecond
				fake.cdpErr = errors.New("connection refused")
			},
			wantPhrase: "not ready",
			wantRemove: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			manager, fake, _ := newBrowserStartFixture(t, tc.mutate)
			_, err := manager.Start(context.Background(), testBrowserPrepared())
			if err == nil || !strings.Contains(err.Error(), tc.wantPhrase) {
				t.Fatalf("Start error=%v want phrase %q", err, tc.wantPhrase)
			}
			if tc.wantRemove && !fake.removed {
				t.Fatal("owned container was not cleaned up after start failure")
			}
			if strings.Contains(err.Error(), "SENTINEL") || strings.Contains(err.Error(), "ws://") {
				t.Fatalf("start error leaked raw logs or CDP URL: %v", err)
			}
		})
	}
}

func TestBrowserStartFailureCleansOwnedContainerAndPreservesPrimaryError(t *testing.T) {
	t.Run("partial create cleanup and cancellation use fresh bounded context", func(t *testing.T) {
		manager, fake, _ := newBrowserStartFixture(t, func(_ *browserManager, fake *browserStartFake) {
			fake.runResult = &browserCommandResult{Canceled: true, ExitCode: -1}
		})
		parent, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := manager.Start(parent, testBrowserPrepared())
		if err == nil || !strings.Contains(err.Error(), "browser container start failed") {
			t.Fatalf("Start cancellation error=%v", err)
		}
		if !fake.cleanupHasDeadline {
			t.Fatal("cleanup did not use a fresh bounded context")
		}
		fake.mu.Lock()
		cleanupCanceled := fake.cleanupSawCanceled
		fake.mu.Unlock()
		if cleanupCanceled {
			t.Fatal("cleanup context inherited canceled parent")
		}
		if !fake.removed {
			t.Fatal("partial create container was not removed")
		}
	})
	t.Run("cleanup failure surfaces owned name without masking primary", func(t *testing.T) {
		manager, _, _ := newBrowserStartFixture(t, func(_ *browserManager, fake *browserStartFake) {
			fake.runResult = &browserCommandResult{ExitCode: 1}
			fake.removalLeaves = true
		})
		_, err := manager.Start(context.Background(), testBrowserPrepared())
		if err == nil {
			t.Fatal("Start unexpectedly succeeded")
		}
		if !strings.Contains(err.Error(), "browser container start failed") {
			t.Fatalf("primary error missing: %v", err)
		}
		if !strings.Contains(err.Error(), "cleanup unconfirmed: "+testBrowserContainerNm) {
			t.Fatalf("cleanup failure did not surface owned name: %v", err)
		}
		if strings.Contains(err.Error(), "SENTINEL") {
			t.Fatalf("raw cleanup output leaked: %v", err)
		}
	})
	t.Run("competing or unrelated container is never removed", func(t *testing.T) {
		manager, fake, _ := newBrowserStartFixture(t, func(_ *browserManager, fake *browserStartFake) {
			fake.inspectInfo = func() []byte {
				return testContainerInfo(fake.containerID, "someone-else", fake.imageID, nil)
			}
		})
		_, err := manager.Start(context.Background(), testBrowserPrepared())
		if err == nil {
			t.Fatal("Start accepted unrelated container")
		}
		if fake.removed {
			t.Fatal("unrelated container was removed")
		}
		if !strings.Contains(err.Error(), "cleanup unconfirmed") {
			t.Fatalf("unconfirmed cleanup not surfaced: %v", err)
		}
	})
}

func TestBrowserCleanupBoundsAndVerification(t *testing.T) {
	t.Run("success and failure cleanup fresh bounded on close", func(t *testing.T) {
		manager, fake, shared := newBrowserStartFixture(t, nil)
		if _, err := manager.Start(context.Background(), testBrowserPrepared()); err != nil {
			t.Fatal(err)
		}
		if err := shared.Close(); err != nil {
			t.Fatal(err)
		}
		if !fake.removed {
			t.Fatal("container not removed on shared close")
		}
	})
	t.Run("cleanup timeout bounded", func(t *testing.T) {
		manager, fake, _ := newBrowserStartFixture(t, nil)
		manager.timeouts.cleanup = 20 * time.Millisecond
		manager.ops.runCommand = func(ctx context.Context, command browserCommand) browserCommandResult {
			if command.Name == "docker" && len(command.Args) > 0 && command.Args[0] == "container" {
				<-ctx.Done()
				return browserCommandResult{TimedOut: true, ExitCode: -1}
			}
			return fake.runCommand(ctx, command)
		}
		err := manager.cleanupOwnedContainer(testBrowserContainerID, testBrowserContainerNm, testBrowserImageSHA())
		if err == nil || !strings.Contains(err.Error(), "cleanup unconfirmed: "+testBrowserContainerNm) {
			t.Fatalf("bounded cleanup error=%v", err)
		}
	})
	t.Run("already absent cleanup succeeds", func(t *testing.T) {
		manager := newTestBrowserManager(t)
		manager.ops.runCommand = func(_ context.Context, command browserCommand) browserCommandResult {
			return browserCommandResult{ExitCode: 1, Stderr: []byte("Error: No such object: " + testBrowserContainerID)}
		}
		if err := manager.cleanupOwnedContainer(testBrowserContainerID, testBrowserContainerNm, testBrowserImageSHA()); err != nil {
			t.Fatalf("already absent cleanup error=%v", err)
		}
	})
}

func TestBrowserLockSerializesProcessesAndBoundsWait(t *testing.T) {
	path := filepath.Join(t.TempDir(), "browser.lock")
	release1, err := acquireBrowserLock(context.Background(), path, time.Second)
	if err != nil {
		t.Fatalf("first lock: %v", err)
	}
	if _, err := acquireBrowserLock(context.Background(), path, 20*time.Millisecond); err == nil {
		t.Fatal("second lock unexpectedly acquired while held")
	}
	release1()
	release2, err := acquireBrowserLock(context.Background(), path, time.Second)
	if err != nil {
		t.Fatalf("lock after release: %v", err)
	}
	release2()
}

func TestDefaultBrowserCDPClientUsesFixedLoopbackAuthority(t *testing.T) {
	request, err := http.NewRequest(http.MethodGet, "http://"+browserCDPLoopback+browserCDPVersionPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	if request.URL.Host != browserCDPLoopback || request.URL.Path != browserCDPVersionPath || request.URL.RawQuery != "" || request.URL.Fragment != "" {
		t.Fatalf("CDP request URL=%s", request.URL.String())
	}
	if _, err := browserCDPLoopbackDialContext(context.Background(), "tcp4", "127.0.0.1:9333"); err == nil {
		t.Fatal("default CDP dial accepted a non-approved loopback authority")
	}
	if _, err := browserCDPLoopbackDialContext(context.Background(), "tcp4", "example.com:9222"); err == nil {
		t.Fatal("default CDP dial accepted a remote host")
	}

	t.Run("ignores proxy environment and dials fixed loopback authority", func(t *testing.T) {
		t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
		t.Setenv("http_proxy", "http://127.0.0.1:1")
		var sawRedirect bool
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/redirected" {
				sawRedirect = true
				w.WriteHeader(http.StatusOK)
				return
			}
			if r.URL.Path != browserCDPVersionPath {
				t.Errorf("unexpected CDP request path %q", r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Browser":"Chrome/test"}`))
		}))
		defer server.Close()
		var dialAddresses []string
		status, body, err := browserCDPGetWithDial(context.Background(), func(ctx context.Context, network, address string) (net.Conn, error) {
			dialAddresses = append(dialAddresses, address)
			if address != browserCDPLoopback {
				return nil, errors.New("unexpected CDP dial address")
			}
			var dialer net.Dialer
			return dialer.DialContext(ctx, network, server.Listener.Addr().String())
		})
		if err != nil || status != http.StatusOK || string(body) != `{"Browser":"Chrome/test"}` {
			t.Fatalf("CDP GET status=%d body=%q err=%v", status, body, err)
		}
		if len(dialAddresses) != 1 || dialAddresses[0] != browserCDPLoopback {
			t.Fatalf("CDP dial addresses=%v want [%s]", dialAddresses, browserCDPLoopback)
		}
		if sawRedirect {
			t.Fatal("CDP client unexpectedly followed redirected request")
		}
	})

	t.Run("rejects redirects without following", func(t *testing.T) {
		var sawRedirect bool
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/redirected" {
				sawRedirect = true
				w.WriteHeader(http.StatusOK)
				return
			}
			http.Redirect(w, r, "/redirected", http.StatusFound)
		}))
		defer server.Close()
		status, _, err := browserCDPGetWithDial(context.Background(), func(ctx context.Context, network, address string) (net.Conn, error) {
			if address != browserCDPLoopback {
				return nil, errors.New("unexpected CDP dial address")
			}
			var dialer net.Dialer
			return dialer.DialContext(ctx, network, server.Listener.Addr().String())
		})
		if err != nil {
			t.Fatalf("redirect response GET error=%v", err)
		}
		if status != http.StatusFound {
			t.Fatalf("CDP redirect status=%d want %d", status, http.StatusFound)
		}
		if sawRedirect {
			t.Fatal("CDP client followed redirect")
		}
	})

	t.Run("bounds oversized response body", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(strings.Repeat("x", browserMaxResponseBytes+1)))
		}))
		defer server.Close()
		_, _, err := browserCDPGetWithDial(context.Background(), func(ctx context.Context, network, address string) (net.Conn, error) {
			if address != browserCDPLoopback {
				return nil, errors.New("unexpected CDP dial address")
			}
			var dialer net.Dialer
			return dialer.DialContext(ctx, network, server.Listener.Addr().String())
		})
		if err == nil || !strings.Contains(err.Error(), "size bound") {
			t.Fatalf("oversized CDP response error=%v", err)
		}
	})
}

func TestBrowserManagerRejectsMissingImageAndStartsNothing(t *testing.T) {
	manager := newTestBrowserManager(t)
	if _, err := manager.Start(context.Background(), nil); err == nil {
		t.Fatal("Start accepted nil prepared image")
	}
	prepared := testBrowserPrepared()
	prepared.ID = "not-an-id"
	if _, err := manager.Start(context.Background(), prepared); err == nil {
		t.Fatal("Start accepted malformed image ID")
	}
	prepared = testBrowserPrepared()
	prepared.Version = "1.2.3.4"
	if _, err := manager.Start(context.Background(), prepared); err == nil {
		t.Fatal("Start accepted mismatched expected version")
	}
}

func indexOfString(values []string, wanted string) int {
	for index, value := range values {
		if value == wanted {
			return index
		}
	}
	return -1
}
