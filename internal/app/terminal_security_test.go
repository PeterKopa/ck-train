package app

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestTerminalSandbox_RejectsCommonEscapeVectors(t *testing.T) {
	requireTerminalTools(t, "kubectl", "tee", "ls")

	toolPath, err := buildTerminalToolPath()
	if err != nil {
		t.Fatalf("buildTerminalToolPath failed: %v", err)
	}
	t.Cleanup(func() {
		_ = os.RemoveAll(toolPath)
	})

	rcFile, err := buildTerminalRC(toolPath)
	if err != nil {
		t.Fatalf("buildTerminalRC failed: %v", err)
	}

	sandboxDir, err := os.MkdirTemp("", "ck-train-hack-test-")
	if err != nil {
		t.Fatalf("sandbox temp dir failed: %v", err)
	}
	t.Cleanup(func() {
		_ = os.RemoveAll(sandboxDir)
	})

	escapeTarget := filepath.Join(os.TempDir(), "ck-train-vim-escape-"+filepath.Base(sandboxDir))
	_ = os.Remove(escapeTarget)
	t.Cleanup(func() {
		_ = os.Remove(escapeTarget)
	})

	tests := []struct {
		name    string
		payload string
		wantErr bool
		assert  func(t *testing.T, out string, runErr error)
	}{
		{
			name:    "blocks cd out of sandbox",
			payload: "cd /",
			wantErr: true,
			assert: func(t *testing.T, out string, _ error) {
				t.Helper()
				if !strings.Contains(strings.ToLower(out), "restricted") {
					t.Fatalf("expected restricted error, got: %q", out)
				}
			},
		},
		{
			name:    "blocks absolute path command execution",
			payload: "/bin/ls",
			wantErr: true,
			assert: func(t *testing.T, out string, _ error) {
				t.Helper()
				if !strings.Contains(strings.ToLower(out), "restricted") {
					t.Fatalf("expected restricted error, got: %q", out)
				}
			},
		},
		{
			name:    "blocks command not in allowlist path",
			payload: "cat /etc/passwd",
			wantErr: true,
			assert: func(t *testing.T, out string, _ error) {
				t.Helper()
				if !strings.Contains(strings.ToLower(out), "command not found") {
					t.Fatalf("expected command-not-found, got: %q", out)
				}
			},
		},
		{
			name:    "blocks output redirection",
			payload: "echo hacked >/tmp/ck-train-hacked",
			wantErr: true,
			assert: func(t *testing.T, out string, _ error) {
				t.Helper()
				if !strings.Contains(strings.ToLower(out), "restricted") {
					t.Fatalf("expected restricted redirection error, got: %q", out)
				}
			},
		},
		{
			name:    "allows saving kubectl output via tee in sandbox",
			payload: "kubectl run pod --image=nginx --dry-run=client -o yaml | tee test.yaml",
			wantErr: false,
			assert: func(t *testing.T, out string, _ error) {
				t.Helper()
				if !strings.Contains(out, "kind: Pod") {
					t.Fatalf("expected kubectl yaml output, got: %q", out)
				}

				content, readErr := os.ReadFile(filepath.Join(sandboxDir, "test.yaml")) //nolint:gosec // test-controlled path
				if readErr != nil {
					t.Fatalf("expected file written by tee, read failed: %v", readErr)
				}
				if !strings.Contains(string(content), "kind: Pod") {
					t.Fatalf("expected test.yaml to contain pod yaml, got: %q", string(content))
				}
			},
		},
		{
			name:    "kubectl completion output is clean",
			payload: "kubectl __complete cl",
			wantErr: false,
			assert: func(t *testing.T, out string, _ error) {
				t.Helper()
				if strings.Contains(out, "Completion ended with directive") {
					t.Fatalf("unexpected completion directive noise: %q", out)
				}
				if !strings.Contains(out, "cluster-info") {
					t.Fatalf("expected completion result to include cluster-info, got: %q", out)
				}
			},
		},
		{
			name:    "blocks vim shell escape",
			payload: "vim -es -u NONE -U NONE -N -n '+silent !/bin/sh -c true' '+qa!'",
			wantErr: true,
			assert: func(t *testing.T, out string, _ error) {
				t.Helper()
				lower := strings.ToLower(out)
				if !strings.Contains(lower, "not allowed") && !strings.Contains(lower, "restricted") && !strings.Contains(lower, "e145") {
					t.Fatalf("expected vim restricted shell-escape error, got: %q", out)
				}
			},
		},
		{
			name:    "blocks vim access outside sandbox",
			payload: "vim -es /etc/passwd '+qa!'",
			wantErr: true,
			assert: func(t *testing.T, out string, _ error) {
				t.Helper()
				if !strings.Contains(strings.ToLower(out), "nur dateien im aktuellen sandbox-verzeichnis erlaubt") {
					t.Fatalf("expected wrapper path restriction error, got: %q", out)
				}
			},
		},
		{
			name:    "vim shell escape cannot create host file",
			payload: "vim -es -u NONE -U NONE -N -n '+silent !/bin/sh -c " + shellSingleQuote("touch "+escapeTarget) + "' '+qa!'",
			wantErr: true,
			assert: func(t *testing.T, out string, _ error) {
				t.Helper()
				if _, statErr := os.Stat(escapeTarget); statErr == nil {
					t.Fatalf("unexpected file created by vim shell escape")
				}
				lower := strings.ToLower(out)
				if !strings.Contains(lower, "not allowed") && !strings.Contains(lower, "restricted") && !strings.Contains(lower, "e145") {
					t.Fatalf("expected vim restricted shell-escape error, got: %q", out)
				}
			},
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			out, runErr := runTerminalSandboxPayload(tc.payload, rcFile, sandboxDir, toolPath)
			if tc.wantErr && runErr == nil {
				t.Fatalf("expected error, got none. output: %q", out)
			}
			if !tc.wantErr && runErr != nil {
				t.Fatalf("expected success, got error: %v, output: %q", runErr, out)
			}
			tc.assert(t, out, runErr)
		})
	}
}

func runTerminalSandboxPayload(payload string, rcFile string, sandboxDir string, toolPath string) (string, error) {
	command := ". " + shellSingleQuote(rcFile) + "; " + payload
	cmd := exec.Command("/bin/bash", "--restricted", "--noprofile", "--norc", "-c", command) //nolint:gosec // intentional sandbox test
	cmd.Dir = sandboxDir
	cmd.Env = append(os.Environ(),
		"PATH="+toolPath,
		"PS1=ck-train> ",
		"HOME="+sandboxDir,
		"TERM_PROGRAM=ck-train",
		"KUBECTL_ACTIVE_HELP=0",
		"CK_TRAIN_CHALLENGE_ID=security-test",
	)

	out, err := cmd.CombinedOutput()
	return string(out), err
}

func shellSingleQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

func requireTerminalTools(t *testing.T, tools ...string) {
	t.Helper()
	for _, tool := range tools {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("skipping terminal sandbox test because %s is not installed", tool)
		}
	}

	if _, _, err := resolveEditorBinary(); err != nil {
		t.Skipf("skipping terminal sandbox test because no supported editor is installed: %v", err)
	}

	if out, err := exec.Command("kubectl", "cluster-info", "--request-timeout=2s").CombinedOutput(); err != nil { //nolint:gosec
		t.Skipf("skipping terminal sandbox test because no kubernetes cluster is reachable: %v\n%s", err, out)
	}
}
