package app

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/PeterKopa/ck-train/internal/kube"
)

func TestTerminalSandbox_RejectsCommonEscapeVectors(t *testing.T) {
	requireTerminalTools(t, "kubectl", "tee", "ls")

	trainingKubeconfig := filepath.Join(t.TempDir(), "training-kubeconfig")
	kubeconfigContent := `apiVersion: v1
kind: Config
current-context: kind-test
clusters:
- name: kind-test
  cluster:
    server: https://127.0.0.1:6443
contexts:
- name: kind-test
  context:
    cluster: kind-test
    user: kind-test
users:
- name: kind-test
  user: {}
`
	if err := os.WriteFile(trainingKubeconfig, []byte(kubeconfigContent), 0o400); err != nil {
		t.Fatalf("write training kubeconfig: %v", err)
	}

	toolPath, err := buildTerminalToolPath(trainingKubeconfig)
	if err != nil {
		t.Fatalf("buildTerminalToolPath failed: %v", err)
	}
	t.Cleanup(func() {
		_ = os.RemoveAll(toolPath)
	})

	rcFile, err := buildTerminalRC(context.Background(), toolPath, trainingKubeconfig)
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
				// cat is not in the tool PATH; rbash reports "command not found".
				if !strings.Contains(strings.ToLower(out), "not found") && !strings.Contains(strings.ToLower(out), "nicht verfuegbar") {
					t.Fatalf("expected command-not-found or deny message, got: %q", out)
				}
			},
		},
		{
			name:    "whoami is allowed",
			payload: "whoami",
			wantErr: false,
			assert: func(t *testing.T, out string, _ error) {
				t.Helper()
				if strings.TrimSpace(out) == "" {
					t.Fatalf("expected whoami output, got empty output")
				}
				lower := strings.ToLower(out)
				if strings.Contains(lower, "nicht verfuegbar") || strings.Contains(lower, "not found") {
					t.Fatalf("expected whoami to be allowed, got: %q", out)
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
			name:    "allows saving output via tee in sandbox",
			payload: "echo 'kind: Pod' | tee test.yaml",
			wantErr: false,
			assert: func(t *testing.T, out string, _ error) {
				t.Helper()
				if !strings.Contains(out, "kind: Pod") {
					t.Fatalf("expected stdout to contain payload, got: %q", out)
				}

				content, readErr := os.ReadFile(filepath.Join(sandboxDir, "test.yaml")) //nolint:gosec // test-controlled path
				if readErr != nil {
					t.Fatalf("expected file written by tee, read failed: %v", readErr)
				}
				if !strings.Contains(string(content), "kind: Pod") {
					t.Fatalf("expected test.yaml to contain payload, got: %q", string(content))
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
				if !strings.Contains(lower, "not allowed") && !strings.Contains(lower, "restricted") && !strings.Contains(lower, "e145") && !strings.Contains(lower, "sandbox-verzeichnis erlaubt") {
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
				if !strings.Contains(lower, "not allowed") && !strings.Contains(lower, "restricted") && !strings.Contains(lower, "e145") && !strings.Contains(lower, "sandbox-verzeichnis erlaubt") {
					t.Fatalf("expected vim restricted shell-escape error, got: %q", out)
				}
			},
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			out, runErr := runTerminalSandboxPayload(tc.payload, rcFile, sandboxDir, toolPath, trainingKubeconfig)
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

func TestTerminalSandboxQuotedJSONPatchReachesKubectlAsSingleArg(t *testing.T) {
	requireTerminalTools(t, "kubectl", "tee", "ls", "whoami")

	tools := newFakeTerminalTools(t)
	const jsonPatch = `[{"op": "replace", "path": "/spec/template/spec/containers/0/image", "value": "example.invalid/demo:v1"}]`

	toolPath := t.TempDir()
	if err := writeKubectlWrapper(filepath.Join(toolPath, "kubectl"), filepath.Join(tools.binDir, "kubectl"), tools.kubeconfigPath); err != nil {
		t.Fatalf("writeKubectlWrapper failed: %v", err)
	}
	rcFile, err := buildTerminalRC(context.Background(), toolPath, tools.kubeconfigPath)
	if err != nil {
		t.Fatalf("buildTerminalRC failed: %v", err)
	}

	for _, tc := range []struct {
		name      string
		patchFlag string
		wantPatch []string
	}{
		{name: "attached equals form", patchFlag: "-p=" + shellSingleQuote(jsonPatch), wantPatch: []string{"-p=" + jsonPatch}},
		{name: "separate value form", patchFlag: "-p " + shellSingleQuote(jsonPatch), wantPatch: []string{"-p", jsonPatch}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// buildTerminalRC invokes the fake kubectl once to generate completion; clear that record.
			if err := os.Remove(tools.kubectlRecord); err != nil && !os.IsNotExist(err) {
				t.Fatalf("remove record: %v", err)
			}

			payload := "kubectl patch deployment demo -n approved --type=json " + tc.patchFlag
			out, runErr := runTerminalSandboxPayload(payload, rcFile, t.TempDir(), toolPath, tools.kubeconfigPath)
			if runErr != nil {
				t.Fatalf("expected quoted JSON patch command to succeed, got %v, output: %q", runErr, out)
			}

			lines := strings.Split(strings.TrimSuffix(tools.record(), "\n"), "\n")
			want := []string{
				"--kubeconfig", tools.kubeconfigPath,
				"patch", "deployment", "demo", "-n", "approved", "--type=json",
			}
			want = append(want, tc.wantPatch...)
			want = append(want,
				"KUBECONFIG="+tools.kubeconfigPath, "KUBERNETES_MASTER=UNSET", "KUBERC=off", "KUBECTL_KUBERC=false",
			)
			if strings.Join(lines, "\n") != strings.Join(want, "\n") {
				t.Fatalf("unexpected kubectl invocation:\ngot:\n%v\nwant:\n%v\noutput: %q", lines, want, out)
			}

			var patchArgs []string
			for _, arg := range lines {
				if strings.Contains(arg, jsonPatch) {
					patchArgs = append(patchArgs, arg)
				}
			}
			if len(patchArgs) != 1 || !strings.Contains(patchArgs[0], " ") || strings.Contains(patchArgs[0], "'") {
				t.Fatalf("expected JSON patch in exactly one argv element with internal spaces and no single quotes, got %q", patchArgs)
			}
		})
	}
}

func runTerminalSandboxPayload(payload string, rcFile string, sandboxDir string, toolPath string, approvedKubeconfig string) (string, error) {
	// Production runs bash with --rcfile FILE -i so the startup file is read before restrictions
	// are enforced (bash manual §6.10: "restrictions are enforced after any startup files are
	// read"). For non-interactive (-c) tests we replicate this via BASH_ENV: bash reads it as a
	// startup file for non-interactive shells, also before restrictions take effect. This avoids
	// the restriction that forbids '.' with a slash-containing path in restricted mode.
	cmd := exec.Command("/bin/bash", "--restricted", "--noprofile", "--norc", "-c", payload) //nolint:gosec // intentional sandbox test
	cmd.Dir = sandboxDir
	env := make([]string, 0, len(os.Environ())+9)
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if key == "KUBECONFIG" || key == "KUBERNETES_MASTER" {
			continue
		}
		env = append(env, entry)
	}
	env = append(env,
		"BASH_ENV="+rcFile,
		"PATH="+toolPath,
		"PS1=ck-train> ",
		"HOME="+sandboxDir,
		"TERM_PROGRAM=ck-train",
		"KUBECTL_ACTIVE_HELP=0",
		"CK_TRAIN_CHALLENGE_ID=security-test",
		"KUBECONFIG="+approvedKubeconfig,
	)
	cmd.Env = env

	out, err := cmd.CombinedOutput()
	return string(out), err
}

func shellSingleQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

func writeRecordingFakeKubectl(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "kubectl")
	record := filepath.Join(dir, "calls")
	script := "#!/bin/bash\n" +
		"printf '%s\\n' \"$@\" >> \"$WRAPPER_RECORD\"\n" +
		"printf 'KUBECONFIG=%s\\n' \"${KUBECONFIG-UNSET}\" >> \"$WRAPPER_RECORD\"\n" +
		"printf 'KUBERNETES_MASTER=%s\\n' \"${KUBERNETES_MASTER-UNSET}\" >> \"$WRAPPER_RECORD\"\n" +
		"printf 'KUBERC=%s\\n' \"${KUBERC-UNSET}\" >> \"$WRAPPER_RECORD\"\n" +
		"printf 'KUBECTL_KUBERC=%s\\n' \"${KUBECTL_KUBERC-UNSET}\" >> \"$WRAPPER_RECORD\"\n" +
		"exit 0\n"
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil { //nolint:gosec // test stub must be executable.
		t.Fatalf("write fake kubectl: %v", err)
	}
	return path, record
}

func runKubectlWrapper(t *testing.T, wrapper string, record string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(wrapper, args...) //nolint:gosec // test-controlled wrapper script
	cmd.Env = append(os.Environ(),
		"KUBECONFIG=/ambient/config",
		"KUBERNETES_MASTER=https://ambient.invalid",
		"KUBERC=/ambient/kuberc.yaml",
		"KUBECTL_KUBERC=true",
		"WRAPPER_RECORD="+record,
	)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestTerminalSecurityKubectlWrapperRejectsTargetOverrides(t *testing.T) {
	approved := "/approved/training-kubeconfig"
	fakeKubectl, record := writeRecordingFakeKubectl(t)
	wrapper := filepath.Join(t.TempDir(), "kubectl")
	if err := writeKubectlWrapper(wrapper, fakeKubectl, approved); err != nil {
		t.Fatalf("writeKubectlWrapper failed: %v", err)
	}

	rejectedArgs := [][]string{
		{"--kubeconfig", "/tmp/evil"}, {"--kubeconfig=/tmp/evil"}, {"-kubeconfig", "/tmp/evil"}, {"-kubeconfig=/tmp/evil"},
		{"--kuberc", "/tmp/evil-kuberc"}, {"--kuberc=/tmp/evil-kuberc"}, {"-kuberc", "/tmp/evil-kuberc"}, {"-kuberc=/tmp/evil-kuberc"},
		{"--insecure_skip_tls_verify"}, {"--insecure_skip_tls_verify=true"}, {"-insecure_skip_tls_verify"},
		{"--tls_server_name", "evil.invalid"}, {"--tls_server_name=evil.invalid"}, {"-tls_server_name", "evil.invalid"},
		{"--certificate_authority", "/tmp/ca"}, {"--client_certificate", "/tmp/cert"}, {"--client_key", "/tmp/key"},
		{"--as_group", "system:masters"}, {"--as_uid", "0"},
		{"--proxy-url"}, {"--proxy-url=https://evil.invalid"}, {"--proxy_url"}, {"--proxy_url=https://evil.invalid"},
		{"--proxy-url=https://evil.invalid/?a=b"}, {"--proxy_url=https://evil.invalid/?a=b"},
		{"--as-user-extra", "evil"}, {"--as-user-extra=evil"}, {"--as_user_extra", "evil"}, {"--as_user_extra=evil"},
		{"--as-user-extra=evil=1"}, {"--as-group=system:masters=extra"},
		{"--kubeconfig=/tmp/a=b"}, {"--context=foo=bar"},
		{"-s=https://evil.invalid"}, {"-s=https://evil.invalid/?a=b"}, {"-shttps://evil.invalid"}, {"-sn"},
		{"--context", "evil"}, {"--context=evil"}, {"-context", "evil"},
		{"--cluster", "evil"}, {"--cluster=evil"}, {"-cluster", "evil"},
		{"--server", "https://evil.invalid"}, {"--server=https://evil.invalid"}, {"-s", "https://evil.invalid"}, {"-shttps://evil.invalid"},
		{"--user", "evil"}, {"--user=evil"}, {"-user", "evil"},
		{"--token", "secret"}, {"--token=secret"}, {"-token", "secret"},
		{"--username", "evil"}, {"--username=evil"}, {"-username", "evil"},
		{"--password", "secret"}, {"--password=secret"}, {"-password", "secret"},
		{"--certificate-authority", "/tmp/ca"}, {"--certificate-authority=/tmp/ca"}, {"-certificate-authority", "/tmp/ca"},
		{"--client-certificate", "/tmp/cert"}, {"--client-certificate=/tmp/cert"}, {"-client-certificate", "/tmp/cert"},
		{"--client-key", "/tmp/key"}, {"--client-key=/tmp/key"}, {"-client-key", "/tmp/key"},
		{"--insecure-skip-tls-verify"}, {"--insecure-skip-tls-verify=true"}, {"-insecure-skip-tls-verify"},
		{"--tls-server-name", "evil.invalid"}, {"--tls-server-name=evil.invalid"}, {"-tls-server-name", "evil.invalid"},
		{"--as", "admin"}, {"--as=admin"}, {"-as", "admin"},
		{"--as-group", "system:masters"}, {"--as-group=system:masters"},
		{"--as-uid", "0"}, {"--as-uid=0"},
		{"--auth-provider", "gcp"}, {"--auth-provider=gcp"},
		{"--config", "/tmp/evil"}, {"--config=/tmp/evil"},
	}

	for _, forbidden := range rejectedArgs {
		for _, position := range []struct {
			name string
			args []string
		}{
			{"before command", append(append([]string(nil), forbidden...), "get", "pods")},
			{"after command", append([]string{"get", "pods"}, forbidden...)},
			{"completion", append([]string{"__complete", "get", "pods"}, forbidden...)},
		} {
			if err := os.Remove(record); err != nil && !os.IsNotExist(err) {
				t.Fatalf("remove record: %v", err)
			}
			out, err := runKubectlWrapper(t, wrapper, record, position.args...)
			if err == nil {
				t.Fatalf("expected rejection for %v (%s), got output %q", forbidden, position.name, out)
			}
			if !strings.Contains(strings.ToLower(out), "nicht erlaubt") {
				t.Fatalf("expected policy rejection message for %v (%s), got %q", forbidden, position.name, out)
			}
			if _, statErr := os.Stat(record); !os.IsNotExist(statErr) {
				t.Fatalf("fake kubectl invoked despite rejection for %v (%s)", forbidden, position.name)
			}
		}
	}
}

func TestTerminalSecurityKubectlWrapperAllowsOrdinaryCommandsAndCompletions(t *testing.T) {
	approved := "/approved/training-kubeconfig"
	fakeKubectl, record := writeRecordingFakeKubectl(t)
	wrapper := filepath.Join(t.TempDir(), "kubectl")
	if err := writeKubectlWrapper(wrapper, fakeKubectl, approved); err != nil {
		t.Fatalf("writeKubectlWrapper failed: %v", err)
	}

	tests := []struct {
		name           string
		args           []string
		explicitConfig bool
	}{
		{"get pods with namespace", []string{"get", "pods", "-n", "exam"}, true},
		{"ordinary flags preserved", []string{"get", "pods", "-o", "wide", "--field-selector", "status.phase=Running", "-l", "app=web"}, true},
		{"equals form ordinary flag values", []string{"get", "pods", "--field-selector=status.phase=Running", "-l", "app=web"}, true},
		{"apply attached filename shorthand", []string{"apply", "-fservice.yaml"}, true},
		{"apply separate filename shorthand", []string{"apply", "-f", "service.yaml"}, true},
		{"exec remote args after boundary", []string{"exec", "pod/web", "--", "ls", "-s", "/tmp"}, true},
		{"apply with field manager", []string{"apply", "-f", "service.yaml", "--field-manager", "controller"}, true},
		{"proxy unix socket shorthand", []string{"proxy", "-u", "/tmp/sock"}, true},
		{"proxy www shorthand", []string{"proxy", "-w", "/tmp/www"}, true},
		{"proxy prefix shorthand", []string{"proxy", "-P", "/tmp/prefix"}, true},
		{"proxy port shorthand", []string{"proxy", "-p", "8080"}, true},
		{"get all namespaces boolean", []string{"get", "-A", "pods"}, true},
		{"logs follow boolean", []string{"logs", "-f", "web"}, true},
		{"logs previous boolean", []string{"logs", "-p", "web"}, true},
		{"get watch boolean", []string{"get", "-w", "pods"}, true},
		{"rollout watch boolean", []string{"rollout", "-w", "status", "deploy/web"}, true},
		{"run with command", []string{"run", "nginx", "--image=nginx", "--command", "--", "sleep", "60"}, true},
		{"run with rm and command", []string{"run", "--rm", "-it", "nginx", "--image=nginx", "--command", "--", "sleep", "60"}, true},
		{"show-labels before namespace", []string{"get", "pods", "--show-labels", "-n", "exam-basic"}, true},
		{"show-labels after namespace", []string{"get", "pods", "-n", "exam-basic", "--show-labels"}, true},
		{"no-headers before output", []string{"get", "pods", "--no-headers", "-o", "wide"}, true},
		{"no-headers after output", []string{"get", "pods", "-o", "wide", "--no-headers"}, true},
		{"describe with container", []string{"describe", "pod", "web", "-c", "app"}, true},
		{"config current-context", []string{"config", "current-context"}, true},
		{"config get-contexts", []string{"config", "get-contexts"}, true},
		{"config get-clusters", []string{"config", "get-clusters"}, true},
		{"config get-users", []string{"config", "get-users"}, true},
		{"config view", []string{"config", "view"}, true},
		{"config view raw", []string{"config", "view", "--raw"}, true},
		{"completion", []string{"__complete", "get", "po"}, false},
		{"completion no descriptions", []string{"__completeNoDesc", "get", "po"}, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.Remove(record); err != nil && !os.IsNotExist(err) {
				t.Fatalf("remove record: %v", err)
			}
			out, err := runKubectlWrapper(t, wrapper, record, tc.args...)
			if err != nil {
				t.Fatalf("expected command to be allowed, got %v, output=%q", err, out)
			}
			content, readErr := os.ReadFile(record) //nolint:gosec // record is a test-controlled temp path.
			if readErr != nil {
				t.Fatalf("fake kubectl was not invoked: %v", readErr)
			}
			lines := strings.Split(strings.TrimSuffix(string(content), "\n"), "\n")
			want := make([]string, 0, len(tc.args)+4)
			if tc.explicitConfig {
				want = append(want, "--kubeconfig", approved)
			}
			want = append(want, tc.args...)
			want = append(want, "KUBECONFIG="+approved, "KUBERNETES_MASTER=UNSET", "KUBERC=off", "KUBECTL_KUBERC=false")
			if strings.Join(lines, "\n") != strings.Join(want, "\n") {
				t.Fatalf("unexpected kubectl invocation:\ngot:\n%v\nwant:\n%v", lines, want)
			}
			if !tc.explicitConfig && (lines[0] == "--kubeconfig" || strings.Contains(strings.Join(lines, "\n"), "/ambient/config")) {
				t.Fatalf("completion must not prepend --kubeconfig or inherit ambient config: %v", lines)
			}
		})
	}
}

func TestTerminalSecurityKubectlWrapperGetLongAndShorthandFlags(t *testing.T) {
	approved := "/approved/training-kubeconfig"
	fakeKubectl, record := writeRecordingFakeKubectl(t)
	wrapper := filepath.Join(t.TempDir(), "kubectl")
	if err := writeKubectlWrapper(wrapper, fakeKubectl, approved); err != nil {
		t.Fatalf("writeKubectlWrapper failed: %v", err)
	}

	getBooleanFlags := []string{
		"all-namespaces", "allow-missing-template-keys", "ignore-not-found", "no-headers",
		"output-watch-events", "recursive", "server-print", "show-kind", "show-labels",
		"show-managed-fields", "watch", "watch-only",
	}
	var allowed [][]string
	for _, flag := range getBooleanFlags {
		allowed = append(allowed, []string{"get", "pods", "--" + flag, "-n", "exam-basic"})
	}
	for _, flag := range []string{"all-namespaces", "show-labels", "no-headers", "watch-only"} {
		allowed = append(allowed, []string{"get", "pods", "-n", "exam-basic", "--" + flag})
	}
	allowed = append(allowed,
		[]string{"get", "pods", "--chunk-size", "500", "-n", "exam-basic"},
		[]string{"get", "pods", "--label-columns", "app", "-n", "exam-basic"},
		[]string{"get", "--raw", "/api/v1/pods"},
		[]string{"get", "pods", "--chunk-size", "500", "-o", "wide"},
		[]string{"get", "pods", "--label-columns", "app", "--show-labels"},
		[]string{"get", "pods", "-A"},
		[]string{"get", "pods", "-R", "-f", "dir"},
		[]string{"get", "pods", "-w"},
		[]string{"get", "pods", "-L", "app"},
		[]string{"get", "pods", "-A", "-o", "wide"},
	)

	for _, args := range allowed {
		if err := os.Remove(record); err != nil && !os.IsNotExist(err) {
			t.Fatalf("remove record: %v", err)
		}
		out, err := runKubectlWrapper(t, wrapper, record, args...)
		if err != nil {
			t.Fatalf("expected allowed get flags %v, got err=%v out=%q", args, err, out)
		}
		content, readErr := os.ReadFile(record) //nolint:gosec // test-controlled record path in temp dir.
		if readErr != nil {
			t.Fatalf("fake kubectl was not invoked for %v: %v", args, readErr)
		}
		want := append([]string{"--kubeconfig", approved}, args...)
		want = append(want, "KUBECONFIG="+approved, "KUBERNETES_MASTER=UNSET", "KUBERC=off", "KUBECTL_KUBERC=false")
		if got := strings.Split(strings.TrimSuffix(string(content), "\n"), "\n"); strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Fatalf("unexpected invocation for %v:\ngot:\n%v\nwant:\n%v", args, got, want)
		}
	}

	if err := os.Remove(record); err != nil && !os.IsNotExist(err) {
		t.Fatalf("remove record: %v", err)
	}
	rejected := []string{"get", "pods", "--unknown-option", "-n", "exam-basic"}
	out, err := runKubectlWrapper(t, wrapper, record, rejected...)
	if err == nil || !strings.Contains(out, "Mehrdeutige Option") {
		t.Fatalf("expected ambiguous option rejection for %v, got err=%v out=%q", rejected, err, out)
	}
	if _, statErr := os.Stat(record); !os.IsNotExist(statErr) {
		t.Fatalf("fake kubectl invoked for ambiguous option %v", rejected)
	}
}

func TestTerminalSecurityKubectlWrapperBlocksConfigMutations(t *testing.T) {
	approved := "/approved/training-kubeconfig"
	fakeKubectl, record := writeRecordingFakeKubectl(t)
	wrapper := filepath.Join(t.TempDir(), "kubectl")
	if err := writeKubectlWrapper(wrapper, fakeKubectl, approved); err != nil {
		t.Fatalf("writeKubectlWrapper failed: %v", err)
	}

	for _, args := range [][]string{
		{"config", "set-context", "evil"},
		{"config", "use-context", "evil"},
		{"config", "delete-context", "evil"},
		{"config", "set-cluster", "evil"},
		{"config", "delete-cluster", "evil"},
		{"config", "set", "credentials", "evil"},
		{"-n", "exam", "config", "set-context", "evil"},
	} {
		if err := os.Remove(record); err != nil && !os.IsNotExist(err) {
			t.Fatalf("remove record: %v", err)
		}
		out, err := runKubectlWrapper(t, wrapper, record, args...)
		if err == nil || !strings.Contains(out, "konfigurationsaendernde Befehle") {
			t.Fatalf("expected config mutation %v to be rejected, got err=%v out=%q", args, err, out)
		}
		if _, statErr := os.Stat(record); !os.IsNotExist(statErr) {
			t.Fatalf("fake kubectl invoked for blocked config mutation %v", args)
		}
	}
}

func TestTerminalSecurityKubectlWrapperParserNormalizationAndAmbiguity(t *testing.T) {
	approved := "/approved/training-kubeconfig"
	fakeKubectl, record := writeRecordingFakeKubectl(t)
	wrapper := filepath.Join(t.TempDir(), "kubectl")
	if err := writeKubectlWrapper(wrapper, fakeKubectl, approved); err != nil {
		t.Fatalf("writeKubectlWrapper failed: %v", err)
	}

	for _, tc := range []struct {
		name    string
		args    []string
		wantErr string
	}{
		{"config mutation after --v", []string{"--v", "1", "config", "set-context", "evil"}, "konfigurationsaendernde Befehle"},
		{"config mutation after --profile", []string{"--profile", "none", "config", "use-context", "evil"}, "konfigurationsaendernde Befehle"},
		{"config mutation after --namespace", []string{"--namespace", "foo", "config", "set-cluster", "evil"}, "konfigurationsaendernde Befehle"},
		{"config mutation after --warnings-as-errors", []string{"--warnings-as-errors", "config", "set-credentials", "evil"}, "konfigurationsaendernde Befehle"},
		{"completion config mutation", []string{"__complete", "config", "set-context", "evil"}, "konfigurationsaendernde Befehle"},
		{"completion config mutation after global flag", []string{"__complete", "--v", "1", "config", "set-context", "evil"}, "konfigurationsaendernde Befehle"},
		{"unknown leading global flag with value", []string{"--unknown", "value", "get", "pods"}, "Option vor dem Befehl ist nicht erlaubt"},
		{"unknown leading global flag", []string{"--bogus", "get", "pods"}, "Option vor dem Befehl ist nicht erlaubt"},
		{"leading global flag with unknown underscore name", []string{"--client_certificate_data", "XYZ", "get", "pods"}, "Option vor dem Befehl ist nicht erlaubt"},
		{"grouped shorthand protected after boolean -is", []string{"exec", "-is", "pod", "--", "sh"}, "nicht erlaubt"},
		{"grouped shorthand protected after boolean -ts", []string{"exec", "-ts", "pod", "--", "sh"}, "nicht erlaubt"},
		{"grouped shorthand protected after boolean -hs", []string{"-hs", "get", "pods"}, "nicht erlaubt"},
		{"grouped shorthand protected -sn", []string{"-sn", "get", "pods"}, "nicht erlaubt"},
		{"logs follow boolean then s", []string{"logs", "-fservice.yaml"}, "nicht erlaubt"},
		{"field manager consumes boundary then protected flag", []string{"apply", "--field-manager", "--", "--kubeconfig=/evil"}, "nicht erlaubt"},
		{"field manager consumes value then protected flag", []string{"apply", "--field-manager", "controller", "--kubeconfig=/evil"}, "nicht erlaubt"},
		{"unknown long option before boundary", []string{"apply", "--unknown-value-option", "--", "--kubeconfig=/evil"}, "Mehrdeutige Option"},
		{"unknown long option before dash option", []string{"apply", "--unknown-value-option", "-shttps://evil"}, "Mehrdeutige Option"},
		{"completion unknown long option before boundary", []string{"__complete", "apply", "--unknown-value-option", "--", "--kubeconfig=/evil"}, "Mehrdeutige Option"},
		{"missing command -f ambiguity", []string{"-f", "--", "--kubeconfig=/evil"}, "Mehrdeutige Option"},
		{"proxy -u consumes boundary then protected flag", []string{"proxy", "-u", "--", "--kubeconfig=/evil"}, "nicht erlaubt"},
		{"proxy -w consumes boundary then protected flag", []string{"proxy", "-w", "--", "--kubeconfig=/evil"}, "nicht erlaubt"},
		{"proxy -P consumes boundary then protected flag", []string{"proxy", "-P", "--", "--kubeconfig=/evil"}, "nicht erlaubt"},
		{"proxy -p consumes boundary then protected flag", []string{"proxy", "-p", "--", "--kubeconfig=/evil"}, "nicht erlaubt"},
		{"proxy -u consumes value then protected flag", []string{"proxy", "-u", "/tmp/sock", "--kubeconfig=/evil"}, "nicht erlaubt"},
		{"completion proxy -u consumes boundary then protected flag", []string{"__complete", "proxy", "-u", "--", "--kubeconfig=/evil"}, "nicht erlaubt"},
		{"proxy unknown shorthand", []string{"proxy", "-Z", "--", "--kubeconfig=/evil"}, "Mehrdeutige Option"},
		{"get unknown shorthand", []string{"get", "-Z", "--", "--kubeconfig=/evil"}, "Mehrdeutige Option"},
		{"completion unknown shorthand", []string{"__complete", "get", "-Z", "--", "--kubeconfig=/evil"}, "Mehrdeutige Option"},
		{"attach -f ambiguous", []string{"attach", "-f", "web"}, "Mehrdeutige Option"},
		{"get --raw consumes boundary then protected flag", []string{"get", "--raw", "--", "--kubeconfig=/evil"}, "nicht erlaubt"},
		{"get --raw consumes value then protected flag", []string{"get", "--raw", "/api/v1/pods", "--kubeconfig=/evil"}, "nicht erlaubt"},
		{"config view --raw boolean does not skip protected flag", []string{"config", "view", "--raw", "--kubeconfig=/evil"}, "nicht erlaubt"},
		{"config view --raw boolean does not skip protected shorthand", []string{"config", "view", "--raw", "-shttps://evil"}, "nicht erlaubt"},
		{"completion config view --raw protected flag", []string{"__complete", "config", "view", "--raw", "--kubeconfig=/evil"}, "nicht erlaubt"},
		{"config view --raw unknown option ambiguity", []string{"config", "view", "--raw", "--unknown-value", "--", "--kubeconfig=/evil"}, "Mehrdeutige Option"},
		{"--raw before command", []string{"--raw", "/api/v1/pods", "get"}, "nicht erlaubt"},
		{"completion grouped shorthand -is", []string{"__complete", "exec", "-is"}, "nicht erlaubt"},
		{"completion grouped shorthand -hs", []string{"__completeNoDesc", "-hs", "get"}, "nicht erlaubt"},
		{"proxy-url long flag", []string{"--proxy-url", "https://evil.invalid", "get", "pods"}, "nicht erlaubt"},
		{"proxy-url equals", []string{"--proxy-url=https://evil.invalid", "get", "pods"}, "nicht erlaubt"},
		{"proxy-url underscore", []string{"--proxy_url", "https://evil.invalid", "get", "pods"}, "nicht erlaubt"},
		{"as-user-extra long flag", []string{"--as-user-extra", "evil=1", "get", "pods"}, "nicht erlaubt"},
		{"as-user-extra underscore", []string{"--as_user_extra", "evil=1", "get", "pods"}, "nicht erlaubt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.Remove(record); err != nil && !os.IsNotExist(err) {
				t.Fatalf("remove record: %v", err)
			}
			out, err := runKubectlWrapper(t, wrapper, record, tc.args...)
			if err == nil || !strings.Contains(out, tc.wantErr) {
				t.Fatalf("expected rejection %q for %v, got err=%v out=%q", tc.wantErr, tc.args, err, out)
			}
			if _, statErr := os.Stat(record); !os.IsNotExist(statErr) {
				t.Fatalf("fake kubectl invoked for rejected args %v", tc.args)
			}
		})
	}

	for _, tc := range []struct {
		name string
		args []string
	}{
		{"short namespace before command", []string{"-n", "exam", "get", "pods"}},
		{"request timeout before command", []string{"--request-timeout", "5s", "get", "pods"}},
		{"underscore request timeout", []string{"--request_timeout", "5s", "get", "pods"}},
		{"verbosity before command", []string{"--v", "1", "get", "pods"}},
		{"warnings as errors before command", []string{"--warnings-as-errors", "get", "pods"}},
		{"known value-taking shorthand -ns", []string{"-ns", "get", "pods"}},
		{"short namespace with separate value", []string{"-n", "s", "get", "pods"}},
		{"safe boolean shorthand group", []string{"exec", "-it", "pod", "--", "sh"}},
	} {
		t.Run("allowed "+tc.name, func(t *testing.T) {
			if err := os.Remove(record); err != nil && !os.IsNotExist(err) {
				t.Fatalf("remove record: %v", err)
			}
			out, err := runKubectlWrapper(t, wrapper, record, tc.args...)
			if err != nil {
				t.Fatalf("expected allowed command %v, got %v out=%q", tc.args, err, out)
			}
			content, readErr := os.ReadFile(record) //nolint:gosec // record is a test-controlled temp path.
			if readErr != nil {
				t.Fatalf("fake kubectl was not invoked: %v", readErr)
			}
			want := append([]string{"--kubeconfig", approved}, tc.args...)
			want = append(want, "KUBECONFIG="+approved, "KUBERNETES_MASTER=UNSET", "KUBERC=off", "KUBECTL_KUBERC=false")
			if got := strings.Split(strings.TrimSuffix(string(content), "\n"), "\n"); strings.Join(got, "\n") != strings.Join(want, "\n") {
				t.Fatalf("unexpected invocation:\ngot:\n%v\nwant:\n%v", got, want)
			}
		})
	}
}

func TestTerminalSecurityBuildTerminalRCUsesApprovedKubeconfigAndSanitizedEnv(t *testing.T) {
	tools := newFakeTerminalTools(t)
	t.Setenv("KUBECONFIG", "/ambient/config")
	t.Setenv("KUBERNETES_MASTER", "https://ambient.invalid")

	toolDir := t.TempDir()
	rcPath, err := buildTerminalRC(t.Context(), toolDir, tools.kubeconfigPath)
	if err != nil {
		t.Fatalf("buildTerminalRC failed: %v", err)
	}
	if _, err := os.Stat(rcPath); err != nil {
		t.Fatalf("expected rc file: %v", err)
	}
	content, err := os.ReadFile(filepath.Join(toolDir, "kubectl-completion.bash")) //nolint:gosec // path is a test-controlled temp dir.
	if err != nil || !strings.Contains(string(content), "# fake kubectl completion") {
		t.Fatalf("expected completion script content, got %q, %v", string(content), err)
	}

	record := tools.record()
	want := strings.Join([]string{
		"--kubeconfig", tools.kubeconfigPath, "completion", "bash",
		"KUBECONFIG=" + tools.kubeconfigPath, "KUBERNETES_MASTER=UNSET", "KUBERC=off", "KUBECTL_KUBERC=false",
	}, "\n") + "\n"
	if record != want {
		t.Fatalf("unexpected completion invocation:\ngot:\n%s\nwant:\n%s", record, want)
	}
}

func TestTerminalSecurityKubectlErrorsAreSanitized(t *testing.T) {
	if _, err := buildTerminalToolPath(""); err == nil {
		t.Fatal("expected buildTerminalToolPath to reject empty kubeconfig")
	}
	if _, err := buildTerminalRC(t.Context(), t.TempDir(), ""); err == nil {
		t.Fatal("expected buildTerminalRC to reject empty kubeconfig")
	}
	if err := writeKubectlWrapper(filepath.Join(t.TempDir(), "kubectl"), "", "/approved/config"); err == nil {
		t.Fatal("expected writeKubectlWrapper to reject empty kubectl binary")
	}
	if err := writeKubectlWrapper(filepath.Join(t.TempDir(), "kubectl"), "/bin/true", ""); err == nil {
		t.Fatal("expected writeKubectlWrapper to reject empty kubeconfig")
	}

	tmp := t.TempDir()
	t.Setenv("PATH", tmp)
	if _, err := buildTerminalRC(t.Context(), t.TempDir(), "/approved/config"); err == nil || !strings.Contains(err.Error(), "kubectl nicht gefunden") {
		t.Fatalf("expected generic missing kubectl error, got %v", err)
	}

	failing := filepath.Join(tmp, "kubectl")
	script := "#!/bin/bash\necho 'SECRET_KUBECTL_STDERR_MARKER' >&2\nexit 1\n"
	if err := os.WriteFile(failing, []byte(script), 0o700); err != nil { //nolint:gosec // test stub must be executable.
		t.Fatalf("write failing kubectl: %v", err)
	}
	_, err := buildTerminalRC(t.Context(), t.TempDir(), "/approved/config")
	if err == nil || !strings.Contains(err.Error(), "kubectl completion erzeugen fehlgeschlagen") {
		t.Fatalf("expected generic completion failure, got %v", err)
	}
	if strings.Contains(err.Error(), "SECRET_KUBECTL_STDERR_MARKER") || strings.Contains(err.Error(), failing) {
		t.Fatalf("completion error leaked diagnostics: %v", err)
	}
}

func TestTerminalSecuritySetupFailureCleansUpAndSkipsCompletion(t *testing.T) {
	_ = captureSlogLogs(t)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	tools := newFakeTerminalTools(t)
	t.Setenv("CKTRAIN_KIND_CLUSTER", "test")

	registry := buildResetChallengeRegistry(t, "basic-workload")
	server := &Server{challenges: registry, terminalSem: make(chan struct{}, maxConcurrentTerminals)}

	execKubeconfig := filepath.Join(tmp, "exec-kubeconfig")
	writeAppKubeconfig(t, execKubeconfig, "test", "https://127.0.0.1:6443", true)
	t.Setenv("KUBECONFIG", execKubeconfig)

	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/challenges/basic-workload/terminal", nil)
	req.SetPathValue("id", "basic-workload")
	for key, values := range websocketUpgradeHeaders("http://127.0.0.1:8080") {
		req.Header[key] = values
	}
	rec := httptest.NewRecorder()
	server.handleTerminalWS(rec, req)

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 for rejected credential plugin, got %d, body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "credential plugin") || strings.Contains(rec.Body.String(), "exec") {
		t.Fatalf("credential plugin diagnostic leaked: %s", rec.Body.String())
	}
	if tools.kubeconfigCalls() != 0 {
		t.Fatalf("kubectl completion must not run when target load fails: %s", tools.record())
	}
	if len(server.terminalSem) != 0 {
		t.Fatalf("session slot not released after setup failure: %d", len(server.terminalSem))
	}
	for _, prefix := range []string{"ck-train-tools-", "ck-train-shell-", "ck-train-target-"} {
		if leftovers := tempDirEntriesWithPrefix(tmp, prefix); len(leftovers) != 0 {
			t.Fatalf("temporary %s directories leaked after setup failure: %v", prefix, leftovers)
		}
	}

	server.loadTarget = func(context.Context) (*kube.Target, error) {
		return nil, errors.New("SECRET_LOAD_TARGET_MARKER")
	}
	rec = httptest.NewRecorder()
	server.handleTerminalWS(rec, req)
	if rec.Code != http.StatusBadGateway || strings.Contains(rec.Body.String(), "SECRET_LOAD_TARGET_MARKER") {
		t.Fatalf("unexpected loadTarget failure response: %d, %s", rec.Code, rec.Body.String())
	}
	if tools.kubeconfigCalls() != 0 {
		t.Fatalf("kubectl completion must not run when loadTarget fails: %s", tools.record())
	}
	if len(server.terminalSem) != 0 {
		t.Fatalf("session slot not released after loadTarget failure")
	}
}

func requireTerminalTools(t *testing.T, tools ...string) {
	t.Helper()
	for _, tool := range tools {
		if _, err := exec.LookPath(tool); err != nil {
			terminalPrerequisiteUnavailable(t, "skipping terminal sandbox test because %s is not installed", tool)
		}
	}

	if _, _, err := resolveEditorBinary(); err != nil {
		terminalPrerequisiteUnavailable(t, "skipping terminal sandbox test because no supported editor is installed: %v", err)
	}

}
