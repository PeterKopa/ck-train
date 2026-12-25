package app

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestNewTerminalShellCommand_UsesRestrictedBash(t *testing.T) {
	t.Parallel()

	cmd := newTerminalShellCommand("/tmp/shell.rc", "/tmp/sandbox", "/tmp/tools", "challenge-1", "/tmp/approved-kubeconfig")

	if cmd.Path != "/bin/bash" {
		t.Fatalf("expected /bin/bash, got %q", cmd.Path)
	}

	wantArgs := []string{"/bin/bash", "--restricted", "--noprofile", "--rcfile", "/tmp/shell.rc", "-i"}
	if len(cmd.Args) != len(wantArgs) {
		t.Fatalf("unexpected args length: got %d want %d (%v)", len(cmd.Args), len(wantArgs), cmd.Args)
	}

	for i := range wantArgs {
		if cmd.Args[i] != wantArgs[i] {
			t.Fatalf("arg[%d] mismatch: got %q want %q", i, cmd.Args[i], wantArgs[i])
		}
	}

	if cmd.Dir != "/tmp/sandbox" {
		t.Fatalf("expected sandbox dir %q, got %q", "/tmp/sandbox", cmd.Dir)
	}
}

func TestNewTerminalShellCommand_RestrictsPathToToolDir(t *testing.T) {
	t.Parallel()

	cmd := newTerminalShellCommand("/tmp/shell.rc", "/tmp/sandbox", "/tmp/tools", "challenge-abc", "/tmp/approved-kubeconfig")

	pathValue, ok := envLastValue(cmd.Env, "PATH")
	if !ok {
		t.Fatalf("PATH not set in shell env")
	}
	if pathValue != "/tmp/tools" {
		t.Fatalf("PATH must only point to tool dir, got %q", pathValue)
	}

	homeValue, ok := envLastValue(cmd.Env, "HOME")
	if !ok {
		t.Fatalf("HOME not set in shell env")
	}
	if homeValue != "/tmp/sandbox" {
		t.Fatalf("expected HOME to sandbox, got %q", homeValue)
	}

	termProgramValue, ok := envLastValue(cmd.Env, "TERM_PROGRAM")
	if !ok {
		t.Fatalf("TERM_PROGRAM not set in shell env")
	}
	if termProgramValue != "ck-train" {
		t.Fatalf("expected TERM_PROGRAM override, got %q", termProgramValue)
	}

	kubectlActiveHelpValue, ok := envLastValue(cmd.Env, "KUBECTL_ACTIVE_HELP")
	if !ok {
		t.Fatalf("KUBECTL_ACTIVE_HELP not set in shell env")
	}
	if kubectlActiveHelpValue != "0" {
		t.Fatalf("expected KUBECTL_ACTIVE_HELP=0, got %q", kubectlActiveHelpValue)
	}

	challengeValue, ok := envLastValue(cmd.Env, "CK_TRAIN_CHALLENGE_ID")
	if !ok {
		t.Fatalf("CK_TRAIN_CHALLENGE_ID not set in shell env")
	}
	if challengeValue != "challenge-abc" {
		t.Fatalf("unexpected challenge id env: got %q", challengeValue)
	}

	kubeconfigValue, ok := envLastValue(cmd.Env, "KUBECONFIG")
	if !ok || kubeconfigValue != "/tmp/approved-kubeconfig" {
		t.Fatalf("expected dedicated KUBECONFIG, got %q (found=%t)", kubeconfigValue, ok)
	}
}

func TestTerminalSecurityShellEnvUsesOnlyDedicatedKubeconfig(t *testing.T) {
	t.Setenv("KUBECONFIG", "/ambient/kubeconfig")
	t.Setenv("KUBERNETES_MASTER", "https://ambient.invalid")
	t.Setenv("KUBERC", "/ambient/kuberc.yaml")
	t.Setenv("KUBECTL_KUBERC", "true")

	env := terminalShellEnv("/tmp/sandbox", "/tmp/tools", "challenge-abc", "/tmp/training-kubeconfig")
	joined := strings.Join(env, "\n")

	if strings.Contains(joined, "/ambient/") || strings.Contains(joined, "KUBERNETES_MASTER=") {
		t.Fatalf("ambient cluster config leaked into shell env: %s", joined)
	}
	for _, want := range []string{"KUBECONFIG=/tmp/training-kubeconfig", "KUBERC=off", "KUBECTL_KUBERC=false"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in shell env: %s", want, joined)
		}
	}
	kubeconfigValues := 0
	for _, entry := range env {
		if strings.HasPrefix(entry, "KUBECONFIG=") {
			kubeconfigValues++
			if entry != "KUBECONFIG=/tmp/training-kubeconfig" {
				t.Fatalf("unexpected KUBECONFIG entry: %q", entry)
			}
		}
	}
	if kubeconfigValues != 1 {
		t.Fatalf("expected exactly one KUBECONFIG entry, got %d", kubeconfigValues)
	}
}

func TestSanitizeKubectlCompletionScript_RemovesForbiddenRedirects(t *testing.T) {
	t.Parallel()

	input := strings.Join([]string{
		"if declare -F _init_completion >/dev/null 2>&1; then",
		"  _init_completion -n =: || return",
		"fi",
		"if (x=${PS1@P}) 2> /dev/null; then",
		"  true",
		"fi",
		"pushd \"$subdir\" >/dev/null 2>&1 && _filedir -d && popd >/dev/null 2>&1 || return",
	}, "\n")

	got := sanitizeKubectlCompletionScript(input)

	forbidden := []string{
		">/dev/null",
		"> /dev/null",
		"2>/dev/null",
		"2> /dev/null",
	}
	for _, token := range forbidden {
		if strings.Contains(got, token) {
			t.Fatalf("forbidden redirect %q still present: %q", token, got)
		}
	}

	if strings.Contains(got, "& ||") {
		t.Fatalf("invalid syntax artifact produced by sanitizer: %q", got)
	}
}

func TestTerminalUpgraderRejectsEmptyOrigin(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest("GET", "http://127.0.0.1:8080/api/challenges/test/terminal", nil)
	if terminalUpgrader.CheckOrigin(req) {
		t.Fatalf("expected empty origin to be rejected")
	}
}

func TestTerminalUpgraderAllowsLoopbackOriginMatch(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest("GET", "http://127.0.0.1:8080/api/challenges/test/terminal", nil)
	req.Header.Set("Origin", "http://localhost:8080")
	if !terminalUpgrader.CheckOrigin(req) {
		t.Fatalf("expected localhost origin to be accepted for loopback host")
	}
}

func TestTerminalUpgraderRejectsLoopbackOriginWithDifferentPort(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest("GET", "http://127.0.0.1:8080/api/challenges/test/terminal", nil)
	req.Header.Set("Origin", "http://localhost:9090")
	if terminalUpgrader.CheckOrigin(req) {
		t.Fatalf("expected loopback origin with different port to be rejected")
	}
}

func TestTerminalUpgraderRejectsLoopbackOriginWithDifferentScheme(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest("GET", "http://127.0.0.1:8080/api/challenges/test/terminal", nil)
	req.Header.Set("Origin", "https://localhost:8080")
	if terminalUpgrader.CheckOrigin(req) {
		t.Fatalf("expected loopback origin with different scheme to be rejected")
	}
}

func TestTerminalUpgraderRejectsNonLoopbackHost(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest("GET", "http://example.test:8080/api/challenges/test/terminal", nil)
	req.Host = "example.test:8080"
	req.Header.Set("Origin", "http://example.test:8080")
	if terminalUpgrader.CheckOrigin(req) {
		t.Fatalf("expected non-loopback host to be rejected")
	}
}

func envLastValue(env []string, key string) (string, bool) {
	prefix := key + "="
	value := ""
	found := false
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			value = strings.TrimPrefix(entry, prefix)
			found = true
		}
	}

	return value, found
}

func TestClampPTYSize_ReturnsOriginalWhenWithinBounds(t *testing.T) {
	t.Parallel()

	cols, rows := clampPTYSize(80, 24)
	if cols != 80 || rows != 24 {
		t.Fatalf("expected 80x24, got %dx%d", cols, rows)
	}
}

func TestClampPTYSize_ClampsColsAtMax(t *testing.T) {
	t.Parallel()

	cols, rows := clampPTYSize(ptyMaxCols+1, 24)
	if cols != ptyMaxCols {
		t.Fatalf("cols: expected %d, got %d", ptyMaxCols, cols)
	}
	if rows != 24 {
		t.Fatalf("rows: expected 24, got %d", rows)
	}
}

func TestClampPTYSize_ClampsRowsAtMax(t *testing.T) {
	t.Parallel()

	cols, rows := clampPTYSize(80, ptyMaxRows+1)
	if cols != 80 {
		t.Fatalf("cols: expected 80, got %d", cols)
	}
	if rows != ptyMaxRows {
		t.Fatalf("rows: expected %d, got %d", ptyMaxRows, rows)
	}
}

func TestTerminalCommandContextReservesWaitDelayFromParentBudget(t *testing.T) {
	t.Parallel()

	parent, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	parentDeadline, _ := parent.Deadline()

	child, childCancel := terminalCommandContext(parent, 2*time.Second)
	defer childCancel()
	childDeadline, ok := child.Deadline()
	if !ok {
		t.Fatal("expected child context to have a deadline")
	}
	want := parentDeadline.Add(-terminalCommandWaitDelay)
	if delta := childDeadline.Sub(want); delta < -20*time.Millisecond || delta > 20*time.Millisecond {
		t.Fatalf("parent-limited deadline = %v, want %v", childDeadline, want)
	}

	start := time.Now()
	shorter, shorterCancel := terminalCommandContext(t.Context(), 600*time.Millisecond)
	defer shorterCancel()
	shorterDeadline, ok := shorter.Deadline()
	if !ok {
		t.Fatal("expected max-limited context to have a deadline")
	}
	want = start.Add(600*time.Millisecond - terminalCommandWaitDelay)
	if delta := shorterDeadline.Sub(want); delta < -50*time.Millisecond || delta > 50*time.Millisecond {
		t.Fatalf("max-limited deadline = %v, want %v", shorterDeadline, want)
	}

	for _, max := range []time.Duration{0, terminalCommandWaitDelay / 2} {
		expired, expiredCancel := terminalCommandContext(t.Context(), max)
		if expired.Err() == nil {
			t.Errorf("expected non-positive budget for max=%s to be canceled", max)
		}
		expiredCancel()
	}
}

func TestWaitForTerminalDrainExpirationBetweenPhases(t *testing.T) {
	t.Parallel()

	stopCh := make(chan struct{})
	done := make(chan struct{})
	deadline := time.Now().Add(40 * time.Millisecond)
	close(done)

	completed, stopped := waitForTerminalDrain(deadline, done, stopCh)
	if !completed || stopped {
		t.Fatalf("future deadline with closed done: got (%t,%t), want (true,false)", completed, stopped)
	}

	time.Sleep(60 * time.Millisecond)
	completed, stopped = waitForTerminalDrain(deadline, done, stopCh)
	if completed || stopped {
		t.Fatalf("expired deadline with closed done: got (%t,%t), want (false,false)", completed, stopped)
	}

	close(stopCh)
	completed, stopped = waitForTerminalDrain(time.Now().Add(time.Second), make(chan struct{}), stopCh)
	if completed || !stopped {
		t.Fatalf("stopped channel: got (%t,%t), want (false,true)", completed, stopped)
	}
}

func TestClampPTYSize_ClampsBothAtMax(t *testing.T) {
	t.Parallel()

	cols, rows := clampPTYSize(60000, 60000)
	if cols != ptyMaxCols || rows != ptyMaxRows {
		t.Fatalf("expected %dx%d, got %dx%d", ptyMaxCols, ptyMaxRows, cols, rows)
	}
}
