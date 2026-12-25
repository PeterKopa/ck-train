package app

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PeterKopa/ck-train/internal/kube"
)

func terminalPrerequisiteUnavailable(t *testing.T, format string, args ...any) {
	t.Helper()
	if os.Getenv("CKTRAIN_REQUIRE_TERMINAL_TOOLS") != "" {
		t.Fatalf(format, args...)
	}
	t.Skipf(format, args...)
}

func TestTerminalPrerequisiteUnavailableHelper(t *testing.T) {
	const marker = "missing required terminal tool for strict mode check"
	for _, tc := range []struct {
		name       string
		require    string
		wantStatus string
		wantFail   bool
	}{
		{name: "strict", require: "1", wantStatus: "--- FAIL: TestTerminalPrerequisiteUnavailableSubprocess", wantFail: true},
		{name: "auto skip", require: "", wantStatus: "--- SKIP: TestTerminalPrerequisiteUnavailableSubprocess"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			//nolint:gosec // test re-executes its own test binary.
			cmd := exec.Command(os.Args[0], "-test.run=^TestTerminalPrerequisiteUnavailableSubprocess$", "-test.v")
			cmd.Env = append(os.Environ(),
				"CKTRAIN_REQUIRE_TERMINAL_TOOLS="+tc.require,
				"CKTRAIN_TEST_TERMINAL_PREREQUISITE_HELPER=1",
			)
			out, err := cmd.CombinedOutput()
			if !strings.Contains(string(out), marker) || !strings.Contains(string(out), tc.wantStatus) {
				t.Fatalf("expected %q and %q in subprocess output, got: %s", marker, tc.wantStatus, out)
			}
			if tc.wantFail && err == nil {
				t.Fatalf("expected strict prerequisite check to fail, got success: %s", out)
			}
			if !tc.wantFail && err != nil {
				t.Fatalf("expected local prerequisite check to skip, got %v: %s", err, out)
			}
		})
	}
}

func TestTerminalPrerequisiteUnavailableSubprocess(t *testing.T) {
	if os.Getenv("CKTRAIN_TEST_TERMINAL_PREREQUISITE_HELPER") == "" {
		return
	}
	terminalPrerequisiteUnavailable(t, "missing required terminal tool for strict mode check")
}

type fakeTerminalTools struct {
	binDir         string
	kubectlRecord  string
	kubeconfigPath string
}

func newFakeTerminalTools(t *testing.T) *fakeTerminalTools {
	t.Helper()

	binDir := t.TempDir()
	record := filepath.Join(binDir, "kubectl-calls")
	kubeconfigPath := filepath.Join(t.TempDir(), "training-kubeconfig")
	if err := os.WriteFile(kubeconfigPath, []byte("apiVersion: v1\nkind: Config\n"), 0o400); err != nil {
		t.Fatalf("write training kubeconfig: %v", err)
	}

	kubectlScript := `#!/bin/bash
printf '%s\n' "$@" >> "$FAKE_KUBECTL_RECORD"
printf 'KUBECONFIG=%s\n' "${KUBECONFIG-UNSET}" >> "$FAKE_KUBECTL_RECORD"
printf 'KUBERNETES_MASTER=%s\n' "${KUBERNETES_MASTER-UNSET}" >> "$FAKE_KUBECTL_RECORD"
printf 'KUBERC=%s\n' "${KUBERC-UNSET}" >> "$FAKE_KUBECTL_RECORD"
printf 'KUBECTL_KUBERC=%s\n' "${KUBECTL_KUBERC-UNSET}" >> "$FAKE_KUBECTL_RECORD"
if [[ "${1:-}" == "--kubeconfig" ]]; then shift 2; fi
if [[ "${1:-}" == "completion" ]]; then
  printf '# fake kubectl completion\n'
  exit 0
fi
exit 0
`
	teeBin, err := exec.LookPath("tee")
	if err != nil {
		terminalPrerequisiteUnavailable(t, "skipping terminal test because tee is not installed: %v", err)
	}
	lsBin, err := exec.LookPath("ls")
	if err != nil {
		terminalPrerequisiteUnavailable(t, "skipping terminal test because ls is not installed: %v", err)
	}
	whoamiBin, err := exec.LookPath("whoami")
	if err != nil {
		terminalPrerequisiteUnavailable(t, "skipping terminal test because whoami is not installed: %v", err)
	}

	scripts := map[string]string{
		"kubectl": kubectlScript,
		"tee":     "#!/bin/bash\nexec " + shellQuote(teeBin) + " \"$@\"\n",
		"whoami":  "#!/bin/bash\nexec " + shellQuote(whoamiBin) + " \"$@\"\n",
		"ls": "#!/bin/bash\n" +
			"if [[ \"${1:-}\" == \"--flood\" ]]; then\n" +
			"  for ((i=0; i<40000; i++)); do printf '%0500d\\n' 0; done\n" +
			"  exit 0\n" +
			"fi\n" +
			"exec " + shellQuote(lsBin) + " \"$@\"\n",
		"vim": "#!/bin/bash\n" +
			"if [[ \"${1:-}\" == \"--help\" ]]; then echo '-Z restricted'; exit 0; fi\n" +
			"echo 'fake vim invoked' >&2\n" +
			"exit 2\n",
	}
	for name, script := range scripts {
		if err := os.WriteFile(filepath.Join(binDir, name), []byte(script), 0o700); err != nil { //nolint:gosec // test stub must be executable.
			t.Fatalf("write fake %s: %v", name, err)
		}
	}
	t.Setenv("FAKE_KUBECTL_RECORD", record)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return &fakeTerminalTools{binDir: binDir, kubectlRecord: record, kubeconfigPath: kubeconfigPath}
}

func (f *fakeTerminalTools) record() string {
	content, err := os.ReadFile(f.kubectlRecord)
	if err != nil {
		return ""
	}
	return string(content)
}

func (f *fakeTerminalTools) kubeconfigCalls() int {
	content := f.record()
	if content == "" {
		return 0
	}
	return strings.Count(content, "KUBECONFIG=")
}

// TestMain configures short, fixed terminal session timeouts once for the test
// binary so WebSocket lifecycle and heartbeat behavior stay fast without
// mutating package variables while handler goroutines are running.
func TestMain(m *testing.M) {
	terminalWriteTimeout = 20 * time.Millisecond
	terminalControlWriteTimeout = 200 * time.Millisecond
	terminalPongWait = 400 * time.Millisecond
	terminalPingInterval = 60 * time.Millisecond
	terminalShellWaitTimeout = 300 * time.Millisecond
	terminalInputBuffer = 1
	switch os.Getenv("CKTRAIN_TEST_TERMINAL_MODE") {
	case "stalled-write":
		terminalPongWait = 0
		terminalPingInterval = 0
	case "setup-timeout":
		terminalSetupTimeout = 50 * time.Millisecond
	case "drain-budget":
		// An effectively zero drain budget makes budget exhaustion
		// deterministic on normal shell exit without PTY/socket races.
		terminalDrainTimeout = time.Nanosecond
	case "setup-subprocess-timeout":
		terminalSetupTimeout = time.Second
		terminalCommandWaitDelay = 50 * time.Millisecond
	}
	os.Exit(m.Run())
}

func pollUntil(t *testing.T, timeout time.Duration, condition func() bool, description string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", description)
}

func tempDirEntriesWithPrefix(dir string, prefix string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var matches []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), prefix) {
			matches = append(matches, entry.Name())
		}
	}
	return matches
}

type syncBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func captureSlogLogs(t *testing.T) *syncBuffer {
	t.Helper()
	buffer := &syncBuffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(buffer, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return buffer
}

func websocketUpgradeHeaders(origin string) http.Header {
	headers := make(http.Header)
	headers.Set("Connection", "Upgrade")
	headers.Set("Upgrade", "websocket")
	headers.Set("Sec-WebSocket-Version", "13")
	headers.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	headers.Set("Origin", origin)
	return headers
}

func trustedRequest(method, target string) *http.Request {
	req := httptest.NewRequest(method, target, nil)
	req.Header.Set("Origin", "http://127.0.0.1:8080")
	return req
}

func writeAppKubeconfig(t *testing.T, path string, clusterName string, serverURL string, execPlugin bool) {
	t.Helper()
	content := "apiVersion: v1\nkind: Config\ncurrent-context: kind-" + clusterName + "\n" +
		"clusters:\n- name: kind-" + clusterName + "\n  cluster:\n    server: " + serverURL + "\n" +
		"contexts:\n- name: kind-" + clusterName + "\n  context:\n    cluster: kind-" + clusterName + "\n    user: kind-" + clusterName + "\n" +
		"users:\n- name: kind-" + clusterName + "\n  user:\n"
	if execPlugin {
		content += "    exec:\n      apiVersion: client.authentication.k8s.io/v1beta1\n      command: /bin/true\n"
	} else {
		content += "    token: training-token\n"
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write kubeconfig: %v", err)
	}
}

func newFakeTargetWithServer(serverURL string, kubeconfigPath string) *kube.Target {
	return &kube.Target{KindClusterName: "test", Server: serverURL, KubeconfigPath: kubeconfigPath}
}
