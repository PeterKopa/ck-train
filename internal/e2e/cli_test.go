package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type recordedHTTPRequest struct {
	method string
	path   string
	origin string
	body   string
}

func TestCLIAdapterPostsStartAndVerifyWithMatchingOrigin(t *testing.T) {
	var mu sync.Mutex
	var requests []recordedHTTPRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		requests = append(requests, recordedHTTPRequest{
			method: r.Method,
			path:   r.URL.Path,
			origin: r.Header.Get("Origin"),
			body:   string(body),
		})
		mu.Unlock()
		switch r.URL.Path {
		case "/api/challenges/basic-workload/start":
			_, _ = io.WriteString(w, `{"ok":true}`)
		case "/api/challenges/basic-workload/verify":
			_, _ = io.WriteString(w, `{"ok":true,"solved":false,"results":[]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	adapter := newCLIChannel(cliChannelOptions{})
	env := channelEnv{
		BaseURL:     server.URL,
		Origin:      server.URL,
		ChallengeID: "basic-workload",
	}
	if err := adapter.Start(context.Background(), env); err != nil {
		t.Fatalf("start: %v", err)
	}
	response, err := adapter.Verify(context.Background(), env)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if response.StatusCode != http.StatusOK || !json.Valid(response.Body) {
		t.Fatalf("verify response=%+v", response)
	}
	if err := adapter.Close(context.Background()); err != nil {
		t.Fatalf("close: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 2 {
		t.Fatalf("requests=%d", len(requests))
	}
	wantPaths := []string{"/api/challenges/basic-workload/start", "/api/challenges/basic-workload/verify"}
	for index, request := range requests {
		if request.method != http.MethodPost || request.path != wantPaths[index] || request.origin != server.URL || request.body != "" {
			t.Fatalf("request %d=%+v", index, request)
		}
	}
}

func TestDecodeChannelStartResponseRejectsNoncanonicalMembers(t *testing.T) {
	if err := decodeChannelStartResponse([]byte(`{"ok":true}`)); err != nil {
		t.Fatalf("valid start response rejected: %v", err)
	}
	for _, body := range []string{
		`{"ok":true,"ok":true}`,
		`{"OK":true}`,
		`{"Ok":true}`,
		`{"ok":true,"extra":true}`,
		`{"\u006fk":true}`,
		`{"ok":1}`,
		`{"ok":null}`,
		`{"ok":false}`,
		`{}`,
		`{"ok":true} trailing`,
	} {
		if err := decodeChannelStartResponse([]byte(body)); err == nil {
			t.Fatalf("expected start response rejection for %s", body)
		}
	}
}

func TestCLIAdapterRejectsProtocolAndTransportErrors(t *testing.T) {
	t.Run("start malformed JSON", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"ok":`)
		}))
		defer server.Close()
		err := newCLIChannel(cliChannelOptions{}).Start(context.Background(), channelEnv{BaseURL: server.URL, Origin: server.URL, ChallengeID: "basic-workload"})
		if err == nil {
			t.Fatal("expected malformed JSON error")
		}
	})
	t.Run("start ok false and extra field", func(t *testing.T) {
		for _, body := range []string{`{"ok":false}`, `{"ok":true,"extra":1}`, `{}`, `{"ok":true} trailing`} {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, body)
			}))
			err := newCLIChannel(cliChannelOptions{}).Start(context.Background(), channelEnv{BaseURL: server.URL, Origin: server.URL, ChallengeID: "basic-workload"})
			server.Close()
			if err == nil {
				t.Fatalf("expected error for start body %s", body)
			}
		}
	})
	t.Run("verify malformed JSON", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"ok":`)
		}))
		defer server.Close()
		_, err := newCLIChannel(cliChannelOptions{}).Verify(context.Background(), channelEnv{BaseURL: server.URL, Origin: server.URL, ChallengeID: "basic-workload"})
		if err == nil {
			t.Fatal("expected malformed JSON error")
		}
	})
	t.Run("http 500", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"ok":false,"error":"boom"}`)
		}))
		defer server.Close()
		_, err := newCLIChannel(cliChannelOptions{}).Verify(context.Background(), channelEnv{BaseURL: server.URL, Origin: server.URL, ChallengeID: "basic-workload"})
		if err == nil || !strings.Contains(err.Error(), "500") {
			t.Fatalf("expected status error, got %v", err)
		}
	})
	t.Run("redirect is not followed", func(t *testing.T) {
		redirected := 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/verify") {
				http.Redirect(w, r, "/redirected", http.StatusFound)
				return
			}
			if r.URL.Path == "/redirected" {
				redirected++
				_, _ = io.WriteString(w, `{"ok":true,"solved":false,"results":[]}`)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer server.Close()
		_, err := newCLIChannel(cliChannelOptions{}).Verify(context.Background(), channelEnv{BaseURL: server.URL, Origin: server.URL, ChallengeID: "basic-workload"})
		if err == nil || !strings.Contains(err.Error(), "302") {
			t.Fatalf("expected redirect rejection, got %v", err)
		}
		if redirected != 0 {
			t.Fatalf("redirect was followed %d times", redirected)
		}
	})
	t.Run("oversized response", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"ok":true,"solved":false,"results":[]}`+"     ")
		}))
		defer server.Close()
		_, err := newCLIChannel(cliChannelOptions{MaxResponseBytes: 16}).Verify(context.Background(), channelEnv{BaseURL: server.URL, Origin: server.URL, ChallengeID: "basic-workload"})
		if err == nil || !strings.Contains(err.Error(), "bound") {
			t.Fatalf("expected size bound error, got %v", err)
		}
	})
	t.Run("transport error", func(t *testing.T) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		address := listener.Addr().String()
		_ = listener.Close()
		baseURL := "http://" + address
		_, err = newCLIChannel(cliChannelOptions{}).Verify(context.Background(), channelEnv{BaseURL: baseURL, Origin: baseURL, ChallengeID: "basic-workload"})
		if err == nil {
			t.Fatal("expected transport error")
		}
	})
	t.Run("origin mismatch", func(t *testing.T) {
		_, err := newCLIChannel(cliChannelOptions{}).Verify(context.Background(), channelEnv{BaseURL: "http://127.0.0.1:1", Origin: "http://127.0.0.1:2", ChallengeID: "basic-workload"})
		if err == nil {
			t.Fatal("expected origin mismatch error")
		}
	})
}

func writeFakeKubectl(t *testing.T, exitCode int) (string, string) {
	t.Helper()
	dir := t.TempDir()
	recordPath := filepath.Join(dir, "record.txt")
	scriptPath := filepath.Join(dir, "kubectl")
	script := fmt.Sprintf(`#!/bin/sh
{
  printf 'argc=%%s\n' "$#"
  i=0
  for arg in "$@"; do
    printf 'arg%%s=%%s\n' "$i" "$arg"
    i=$((i+1))
  done
  printf 'KUBECONFIG=%%s\n' "${KUBECONFIG-UNSET}"
  printf 'KUBERC=%%s\n' "${KUBERC-UNSET}"
  printf 'KUBECTL_KUBERC=%%s\n' "${KUBECTL_KUBERC-UNSET}"
  printf 'KUBERNETES_MASTER=%%s\n' "${KUBERNETES_MASTER-UNSET}"
} > %q
printf 'SUPER_SECRET_STDERR_SENTINEL' >&2
exit %d
`, recordPath, exitCode)
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil { //nolint:gosec // test stub must be executable.
		t.Fatal(err)
	}
	return scriptPath, recordPath
}

func parseKubectlRecord(t *testing.T, path string) map[string]string {
	t.Helper()
	content, err := os.ReadFile(path) //nolint:gosec // path is a test-controlled temp recording.
	if err != nil {
		t.Fatal(err)
	}
	record := make(map[string]string)
	for _, line := range strings.Split(strings.TrimSpace(string(content)), "\n") {
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		record[key] = value
	}
	return record
}

func TestCLIAdapterExecutesKubectlAgainstSnapshotWithSanitizedEnv(t *testing.T) {
	scriptPath, recordPath := writeFakeKubectl(t, 0)
	snapshotPath := filepath.Join(t.TempDir(), "snapshot-kubeconfig")
	if err := os.WriteFile(snapshotPath, []byte("apiVersion: v1\nkind: Config\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBECONFIG", "/ambient/developer-config")
	t.Setenv("KUBERNETES_MASTER", "http://ambient-master")
	t.Setenv("KUBERC", "on")
	t.Setenv("KUBECTL_KUBERC", "true")

	commands, err := validateCommandTable(syntheticCommandRows(), testCommandNamespace)
	if err != nil {
		t.Fatal(err)
	}
	adapter := newCLIChannel(cliChannelOptions{KubectlPath: scriptPath})
	env := channelEnv{KubeconfigPath: snapshotPath}
	if err := adapter.Execute(context.Background(), env, commands[1]); err != nil {
		t.Fatalf("execute: %v", err)
	}
	record := parseKubectlRecord(t, recordPath)
	patchJSON := `[{"op":"replace","path":"/spec/template/spec/containers/0/name","value":"demo"}]`
	wantArgs := append([]string{"--kubeconfig", snapshotPath}, commands[1].Argv...)
	if record["argc"] != fmt.Sprint(len(wantArgs)) {
		t.Fatalf("argc=%q want %d (%v)", record["argc"], len(wantArgs), record)
	}
	for index, want := range wantArgs {
		key := fmt.Sprintf("arg%d", index)
		if record[key] != want {
			t.Fatalf("arg%d=%q want %q", index, record[key], want)
		}
	}
	if record[fmt.Sprintf("arg%d", len(wantArgs)-1)] != "-p="+patchJSON {
		t.Fatalf("patch argument not a single argv entry: %v", record)
	}
	for _, arg := range wantArgs {
		if strings.Contains(arg, "'") {
			t.Fatalf("argv contains shell quote: %q", arg)
		}
	}
	if record["KUBECONFIG"] != snapshotPath {
		t.Fatalf("KUBECONFIG=%q", record["KUBECONFIG"])
	}
	if record["KUBERC"] != "off" || record["KUBECTL_KUBERC"] != "false" || record["KUBERNETES_MASTER"] != "UNSET" {
		t.Fatalf("ambient env leaked: %v", record)
	}
}

func TestCLIAdapterExecuteFailureSanitizesStderr(t *testing.T) {
	scriptPath, _ := writeFakeKubectl(t, 3)
	commands, err := validateCommandTable(syntheticCommandRows(), testCommandNamespace)
	if err != nil {
		t.Fatal(err)
	}
	adapter := newCLIChannel(cliChannelOptions{KubectlPath: scriptPath})
	err = adapter.Execute(context.Background(), channelEnv{KubeconfigPath: filepath.Join(t.TempDir(), "snapshot")}, commands[0])
	if err == nil {
		t.Fatal("expected non-zero exit error")
	}
	if strings.Contains(err.Error(), "SUPER_SECRET_STDERR_SENTINEL") {
		t.Fatalf("stderr leaked into error: %v", err)
	}
	if !strings.Contains(err.Error(), "exit code 3") {
		t.Fatalf("exit code missing from error: %v", err)
	}
}

func TestCLIAdapterExecuteErrorsAndCancellation(t *testing.T) {
	commands, err := validateCommandTable(syntheticCommandRows(), testCommandNamespace)
	if err != nil {
		t.Fatal(err)
	}
	t.Run("missing kubeconfig", func(t *testing.T) {
		err := newCLIChannel(cliChannelOptions{KubectlPath: "/bin/true"}).Execute(context.Background(), channelEnv{}, commands[0])
		if err == nil {
			t.Fatal("expected missing kubeconfig error")
		}
	})
	t.Run("missing binary", func(t *testing.T) {
		err := newCLIChannel(cliChannelOptions{KubectlPath: filepath.Join(t.TempDir(), "missing")}).Execute(context.Background(), channelEnv{KubeconfigPath: "/tmp/snapshot"}, commands[0])
		if err == nil || strings.Contains(err.Error(), "missing") {
			t.Fatalf("expected sanitized start error, got %v", err)
		}
	})
	t.Run("canceled context", func(t *testing.T) {
		scriptPath := filepath.Join(t.TempDir(), "slow-kubectl")
		script := "#!/bin/sh\nsleep 5\nexit 0\n"
		if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil { //nolint:gosec // test stub must be executable.
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		start := time.Now()
		err := newCLIChannel(cliChannelOptions{KubectlPath: scriptPath}).Execute(ctx, channelEnv{KubeconfigPath: "/tmp/snapshot"}, commands[0])
		if err == nil {
			t.Fatal("expected cancellation error")
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("canceled command was not bounded: %s", elapsed)
		}
	})
}

func TestCLIAdapterExecuteUsesExplicitKubeconfigArgument(t *testing.T) {
	scriptPath, recordPath := writeFakeKubectl(t, 0)
	commands, err := validateCommandTable(syntheticCommandRows(), testCommandNamespace)
	if err != nil {
		t.Fatal(err)
	}
	env := channelEnv{KubeconfigPath: "/suite/snapshot", KubectlPath: scriptPath}
	if err := newCLIChannel(cliChannelOptions{}).Execute(context.Background(), env, commands[0]); err != nil {
		t.Fatalf("execute with env kubectl path: %v", err)
	}
	record := parseKubectlRecord(t, recordPath)
	if record["arg0"] != "--kubeconfig" || record["arg1"] != "/suite/snapshot" {
		t.Fatalf("record=%v", record)
	}
}
