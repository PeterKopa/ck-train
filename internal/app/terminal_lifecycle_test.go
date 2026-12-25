package app

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PeterKopa/ck-train/internal/kube"
	"github.com/gorilla/websocket"
)

type terminalLifecycleFixture struct {
	tmp        string
	tools      *fakeTerminalTools
	server     *Server
	httpServer *httptest.Server
}

func newTerminalLifecycleFixture(t *testing.T) *terminalLifecycleFixture {
	t.Helper()
	if _, err := os.Stat("/bin/bash"); err != nil {
		terminalPrerequisiteUnavailable(t, "skipping terminal lifecycle test because /bin/bash is not available: %v", err)
	}
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	tools := newFakeTerminalTools(t)
	t.Setenv("KUBECONFIG", "/ambient/kubeconfig")
	t.Setenv("KUBERNETES_MASTER", "https://ambient.invalid")

	server := &Server{
		challenges:  buildResetChallengeRegistry(t, "basic-workload"),
		progress:    &fakeProgressStore{},
		terminalSem: make(chan struct{}, maxConcurrentTerminals),
		loadTarget: func(context.Context) (*kube.Target, error) {
			return newFakeTargetWithServer("https://127.0.0.1:6443", tools.kubeconfigPath), nil
		},
	}
	httpServer := httptest.NewServer(server.Routes())
	t.Cleanup(httpServer.Close)
	return &terminalLifecycleFixture{tmp: tmp, tools: tools, server: server, httpServer: httpServer}
}

func (f *terminalLifecycleFixture) dial(t *testing.T, extraHeaders ...http.Header) (*websocket.Conn, *http.Response) {
	t.Helper()
	port := strings.TrimPrefix(f.httpServer.URL, "http://")
	headers := http.Header{"Origin": []string{"http://" + port}}
	for _, extra := range extraHeaders {
		for key, values := range extra {
			headers[key] = append([]string(nil), values...)
		}
	}
	wsURL := "ws://" + port + "/api/challenges/basic-workload/terminal"
	conn, resp, err := (&websocket.Dialer{HandshakeTimeout: 3 * time.Second}).Dial(wsURL, headers)
	if err != nil {
		t.Fatalf("dial terminal websocket: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn, resp
}

func (f *terminalLifecycleFixture) waitSlotReleased(t *testing.T, description string) {
	t.Helper()
	pollUntil(t, 5*time.Second, func() bool { return len(f.server.terminalSem) == 0 }, description)
}

func (f *terminalLifecycleFixture) assertNoLeftovers(t *testing.T) {
	t.Helper()
	for _, prefix := range []string{"ck-train-tools-", "ck-train-shell-", "ck-train-target-"} {
		if leftovers := tempDirEntriesWithPrefix(f.tmp, prefix); len(leftovers) != 0 {
			t.Fatalf("temporary %s directories leaked: %v", prefix, leftovers)
		}
	}
}

func startMessageDrain(conn *websocket.Conn) <-chan error {
	errCh := make(chan error, 1)
	go func() {
		for {
			_, _, err := conn.ReadMessage()
			if err != nil {
				errCh <- err
				return
			}
		}
	}()
	return errCh
}

func waitForDrainError(t *testing.T, errCh <-chan error, description string) {
	t.Helper()
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatalf("expected a drain error for %s", description)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", description)
	}
}

func TestTerminalLifecycleUpgradeResponseIncludesRequestID(t *testing.T) {
	logs := captureSlogLogs(t)
	fixture := newTerminalLifecycleFixture(t)
	conn, resp := fixture.dial(t, http.Header{"X-Request-ID": []string{"client-supplied-id"}})
	errCh := startMessageDrain(conn)

	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("expected 101 upgrade response, got %d", resp.StatusCode)
	}
	upgradeID := resp.Header.Get(requestIDHeader)
	if upgradeID == "" || upgradeID == "client-supplied-id" {
		t.Fatalf("expected server-generated X-Request-ID on 101 upgrade, got %q", upgradeID)
	}

	var loggedID string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		scanner := bufio.NewScanner(strings.NewReader(logs.String()))
		for scanner.Scan() {
			var record slogRecord
			if err := json.Unmarshal(scanner.Bytes(), &record); err != nil {
				continue
			}
			if record.Msg == "terminal session started" && record.RequestID != "" {
				loggedID = record.RequestID
			}
		}
		if loggedID != "" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if loggedID != upgradeID {
		t.Fatalf("upgrade X-Request-ID %q does not match session log requestId %q; logs:\n%s", upgradeID, loggedID, logs.String())
	}

	_ = conn.Close()
	waitForDrainError(t, errCh, "websocket close after upgrade id check")
	fixture.waitSlotReleased(t, "slot release after upgrade id check")
	fixture.assertNoLeftovers(t)
}

func TestTerminalInputLoggingOmitsMarker(t *testing.T) {
	logs := captureSlogLogs(t)
	fixture := newTerminalLifecycleFixture(t)
	conn, resp := fixture.dial(t, http.Header{"X-Request-ID": []string{"client-supplied-id"}})
	errCh := startMessageDrain(conn)

	marker := "TERMINAL_INPUT_SECRET_MARKER_a8f3\t\x1b[31m\n"
	payload, err := json.Marshal(terminalMessage{Type: "input", Data: marker})
	if err != nil {
		t.Fatalf("marshal input: %v", err)
	}
	if err := conn.WriteMessage(websocket.TextMessage, payload); err != nil {
		t.Fatalf("write input frame: %v", err)
	}

	var sessionID string
	var inputRecord slogRecord
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		scanner := bufio.NewScanner(strings.NewReader(logs.String()))
		for scanner.Scan() {
			var record slogRecord
			if err := json.Unmarshal(scanner.Bytes(), &record); err != nil {
				continue
			}
			if record.Msg == "terminal session started" && record.RequestID != "" {
				sessionID = record.RequestID
			}
			if record.Msg == "terminal input" {
				inputRecord = record
			}
		}
		if sessionID != "" && inputRecord.RequestID != "" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if sessionID == "" {
		t.Fatalf("missing terminal session started log:\n%s", logs.String())
	}
	if got := resp.Header.Get(requestIDHeader); got != sessionID {
		t.Fatalf("upgrade X-Request-ID %q does not match session log requestId %q", got, sessionID)
	}
	wantSubstrings := []string{
		`"msg":"terminal input"`,
		`"challenge":"basic-workload"`,
		`"bytes":` + jsonNumber(len(marker)),
		`"requestId":"` + sessionID + `"`,
	}
	for _, want := range wantSubstrings {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("missing %q in logs:\n%s", want, logs.String())
		}
	}
	if inputRecord.Challenge != "basic-workload" || inputRecord.Bytes != len(marker) || inputRecord.RequestID != sessionID {
		t.Fatalf("unexpected terminal input metadata: %+v", inputRecord)
	}
	if strings.Contains(logs.String(), "TERMINAL_INPUT_SECRET_MARKER_a8f3") {
		t.Fatalf("terminal input marker leaked into logs: %s", logs.String())
	}

	_ = conn.Close()
	waitForDrainError(t, errCh, "websocket close after disconnect")
	fixture.waitSlotReleased(t, "slot release after logging test")
	fixture.assertNoLeftovers(t)
}

func jsonNumber(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestTerminalLifecycleSetupFailureBeforePTY(t *testing.T) {
	_ = captureSlogLogs(t)
	fixture := newTerminalLifecycleFixture(t)

	failing := "#!/bin/bash\necho 'SECRET_COMPLETION_STDERR_MARKER' >&2\nexit 1\n"
	if err := os.WriteFile(fixture.tools.binDir+"/kubectl", []byte(failing), 0o700); err != nil { //nolint:gosec // test stub must be executable.
		t.Fatalf("write failing kubectl: %v", err)
	}

	port := strings.TrimPrefix(fixture.httpServer.URL, "http://")
	req := httptest.NewRequest(http.MethodGet, "http://"+port+"/api/challenges/basic-workload/terminal", nil)
	req.SetPathValue("id", "basic-workload")
	for key, values := range websocketUpgradeHeaders("http://" + port) {
		req.Header[key] = values
	}
	rec := httptest.NewRecorder()
	fixture.server.handleTerminalWS(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 when completion setup fails, got %d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "SECRET_COMPLETION_STDERR_MARKER") {
		t.Fatalf("completion failure leaked diagnostic: %s", rec.Body.String())
	}
	fixture.waitSlotReleased(t, "slot release after setup failure")
	fixture.assertNoLeftovers(t)
}

func TestTerminalLifecycleSetupTimeout(t *testing.T) {
	if os.Getenv("CKTRAIN_TEST_TERMINAL_MODE") != "setup-timeout" {
		// Run in a fresh test process with a short terminalSetupTimeout so the
		// timeout is deterministic without mutating package vars during tests.
		cmd := exec.Command(os.Args[0], "-test.run=^TestTerminalLifecycleSetupTimeout$", "-test.v") //nolint:gosec // test binary re-exec
		cmd.Env = append(os.Environ(), "CKTRAIN_TEST_TERMINAL_MODE=setup-timeout")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("setup-timeout subprocess failed: %v\n%s", err, out)
		}
		if !strings.Contains(string(out), "SETUP_TIMEOUT_OBSERVED") {
			t.Fatalf("missing setup timeout evidence in subprocess output:\n%s", out)
		}
		return
	}

	logs := captureSlogLogs(t)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	tools := newFakeTerminalTools(t)

	var loads atomic.Int64
	server := &Server{
		challenges:  buildResetChallengeRegistry(t, "basic-workload"),
		progress:    &fakeProgressStore{},
		terminalSem: make(chan struct{}, maxConcurrentTerminals),
		loadTarget: func(ctx context.Context) (*kube.Target, error) {
			loads.Add(1)
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}
	httpServer := httptest.NewServer(server.Routes())
	t.Cleanup(httpServer.Close)

	port := strings.TrimPrefix(httpServer.URL, "http://")
	req, err := http.NewRequest(http.MethodGet, "http://"+port+"/api/challenges/basic-workload/terminal", nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	for key, values := range websocketUpgradeHeaders("http://" + port) {
		req.Header[key] = values
	}
	start := time.Now()
	resp, doErr := http.DefaultClient.Do(req)
	if doErr != nil {
		t.Fatalf("setup timeout request failed: %v", doErr)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 502 from bounded setup timeout, got %d", resp.StatusCode)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("setup timeout took too long: %s", elapsed)
	}
	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read 502 body: %v", err)
	}
	_ = resp.Body.Close()
	var body apiErrorResponse
	if err := json.Unmarshal(bodyBytes, &body); err != nil {
		t.Fatalf("decode 502 body %q: %v", string(bodyBytes), err)
	}
	if body.Error != "terminal setup failed" || body.RequestID == "" || body.RequestID != resp.Header.Get(requestIDHeader) {
		t.Fatalf("unexpected setup timeout response: %+v header=%q", body, resp.Header.Get(requestIDHeader))
	}

	if loads.Load() != 1 {
		t.Fatalf("expected exactly one loadTarget call, got %d", loads.Load())
	}
	if len(server.terminalSem) != 0 {
		t.Fatalf("session slot not released after setup timeout: %d", len(server.terminalSem))
	}
	if tools.kubeconfigCalls() != 0 {
		t.Fatalf("kubectl completion must not run after target setup timeout: %s", tools.record())
	}
	for _, prefix := range []string{"ck-train-tools-", "ck-train-shell-", "ck-train-target-"} {
		if leftovers := tempDirEntriesWithPrefix(tmp, prefix); len(leftovers) != 0 {
			t.Fatalf("temporary %s dirs leaked after setup timeout: %v", prefix, leftovers)
		}
	}
	if !strings.Contains(logs.String(), `"errorCategory":"timeout"`) {
		t.Fatalf("expected safe timeout diagnostic metadata in logs:\n%s", logs.String())
	}
	t.Log("SETUP_TIMEOUT_OBSERVED")
}

func TestTerminalLifecycleDrainBudgetExhaustion(t *testing.T) {
	if os.Getenv("CKTRAIN_TEST_TERMINAL_MODE") != "drain-budget" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestTerminalLifecycleDrainBudgetExhaustion$", "-test.v") //nolint:gosec // test binary re-exec
		cmd.Env = append(os.Environ(), "CKTRAIN_TEST_TERMINAL_MODE=drain-budget")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("drain-budget subprocess failed: %v\n%s", err, out)
		}
		if !strings.Contains(string(out), "DRAIN_BUDGET_OBSERVED") {
			t.Fatalf("missing drain budget evidence in subprocess output:\n%s", out)
		}
		return
	}

	logs := captureSlogLogs(t)
	fixture := newTerminalLifecycleFixture(t)

	conn, _ := fixture.dial(t)
	errCh := startMessageDrain(conn)
	payload, _ := json.Marshal(terminalMessage{Type: "input", Data: "ls\nexit\n"})
	if err := conn.WriteMessage(websocket.TextMessage, payload); err != nil {
		t.Fatalf("write ls and exit: %v", err)
	}

	pollUntil(t, 3*time.Second, func() bool { return len(fixture.server.terminalSem) == 0 }, "slot release after drain timeout")
	var closeErr *websocket.CloseError
	select {
	case err := <-errCh:
		if errors.As(err, &closeErr) && closeErr.Code == websocket.CloseNormalClosure {
			t.Fatalf("drain timeout must suppress normal close code 1000, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for server close after drain timeout")
	}
	if !strings.Contains(logs.String(), `"msg":"terminal drain timeout"`) {
		t.Fatalf("expected terminal drain timeout log:\n%s", logs.String())
	}
	fixture.assertNoLeftovers(t)
	t.Log("DRAIN_BUDGET_OBSERVED")
}

func TestTerminalLifecycleSetupSubprocessWaitDelay(t *testing.T) {
	if os.Getenv("CKTRAIN_TEST_TERMINAL_MODE") != "setup-subprocess-timeout" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestTerminalLifecycleSetupSubprocessWaitDelay$", "-test.v") //nolint:gosec // test binary re-exec
		cmd.Env = append(os.Environ(), "CKTRAIN_TEST_TERMINAL_MODE=setup-subprocess-timeout")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("setup-subprocess-timeout subprocess failed: %v\n%s", err, out)
		}
		if !strings.Contains(string(out), "SETUP_COMPLETION_WAITDELAY_OBSERVED") || !strings.Contains(string(out), "SETUP_EDITOR_WAITDELAY_OBSERVED") {
			t.Fatalf("missing setup subprocess WaitDelay evidence:\n%s", out)
		}
		return
	}

	sleepBin, err := exec.LookPath("sleep")
	if err != nil {
		t.Skipf("skipping setup WaitDelay test because sleep is not installed: %v", err)
	}
	probe := func(name string, logMarker string, setupStub func(*fakeTerminalTools, string, string) error) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			_ = captureSlogLogs(t)
			tmp := t.TempDir()
			t.Setenv("TMPDIR", tmp)
			tools := newFakeTerminalTools(t)
			markerFile := filepath.Join(tmp, "stub-invoked")
			marker := "SETUP_STUB_EXECUTED_" + strings.ToUpper(strings.ReplaceAll(name, " ", "_"))
			if err := setupStub(tools, markerFile, marker); err != nil {
				t.Fatalf("setup hanging stub: %v", err)
			}

			var loads atomic.Int64
			server := &Server{
				challenges:  buildResetChallengeRegistry(t, "basic-workload"),
				progress:    &fakeProgressStore{},
				terminalSem: make(chan struct{}, maxConcurrentTerminals),
				loadTarget: func(context.Context) (*kube.Target, error) {
					loads.Add(1)
					return newFakeTarget("waitdelay"), nil
				},
			}
			httpServer := httptest.NewServer(server.Routes())
			t.Cleanup(httpServer.Close)

			port := strings.TrimPrefix(httpServer.URL, "http://")
			req, err := http.NewRequest(http.MethodGet, "http://"+port+"/api/challenges/basic-workload/terminal", nil)
			if err != nil {
				t.Fatalf("build request: %v", err)
			}
			for key, values := range websocketUpgradeHeaders("http://" + port) {
				req.Header[key] = values
			}
			start := time.Now()
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("setup request failed: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()
			bodyBytes, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatalf("read setup response: %v", err)
			}
			elapsed := time.Since(start)
			if resp.StatusCode != http.StatusInternalServerError {
				t.Fatalf("expected 500 terminal setup failed, got %d body=%q", resp.StatusCode, string(bodyBytes))
			}
			if elapsed >= 1400*time.Millisecond {
				t.Fatalf("setup subprocess WaitDelay did not bound response: %s", elapsed)
			}
			var body apiErrorResponse
			if err := json.Unmarshal(bodyBytes, &body); err != nil {
				t.Fatalf("decode 500 body %q: %v", string(bodyBytes), err)
			}
			if body.Error != "terminal setup failed" || body.RequestID == "" || body.RequestID != resp.Header.Get(requestIDHeader) {
				t.Fatalf("unexpected setup response: %+v", body)
			}
			if loads.Load() != 1 {
				t.Fatalf("expected one loadTarget call, got %d", loads.Load())
			}
			if len(server.terminalSem) != 0 {
				t.Fatalf("slot not released after setup failure: %d", len(server.terminalSem))
			}
			for _, prefix := range []string{"ck-train-tools-", "ck-train-shell-", "ck-train-target-"} {
				if leftovers := tempDirEntriesWithPrefix(tmp, prefix); len(leftovers) != 0 {
					t.Fatalf("temporary %s dirs leaked: %v", prefix, leftovers)
				}
			}
			invoked, err := os.ReadFile(markerFile) //nolint:gosec // test-controlled marker path in temp dir.
			if err != nil || !strings.Contains(string(invoked), marker) {
				t.Fatalf("expected hanging stub marker %q, got %q, err=%v", marker, string(invoked), err)
			}
			t.Log(logMarker)
		})
	}

	hangStub := func(markerFile string, marker string) []byte {
		return []byte("#!/bin/bash\n" +
			"printf '%s\\n' " + shellQuote(marker) + " >> " + shellQuote(markerFile) + "\n" +
			"( " + shellQuote(sleepBin) + " 5 ) & wait\n")
	}

	probe("hanging kubectl completion", "SETUP_COMPLETION_WAITDELAY_OBSERVED",
		func(tools *fakeTerminalTools, markerFile string, marker string) error {
			return os.WriteFile(filepath.Join(tools.binDir, "kubectl"), hangStub(markerFile, marker), 0o700) //nolint:gosec // test stub must be executable.
		})

	probe("hanging editor probe", "SETUP_EDITOR_WAITDELAY_OBSERVED",
		func(tools *fakeTerminalTools, markerFile string, marker string) error {
			// Restrict PATH to the fake tools dir without vim so vi --help is probed.
			t.Setenv("PATH", tools.binDir)
			if err := os.Remove(filepath.Join(tools.binDir, "vim")); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(tools.binDir, "vi"), hangStub(markerFile, marker), 0o700) //nolint:gosec // test stub must be executable.
		})
}

func TestChallengeTemplateBrowserConnectTimeoutCoversServerSetupBudget(t *testing.T) {
	t.Parallel()

	content, err := embeddedFiles.ReadFile("templates/challenge.html")
	if err != nil {
		t.Fatalf("read challenge template: %v", err)
	}
	if !strings.Contains(string(content), "}, 12000);") {
		t.Fatal("expected browser WebSocket connect timeout of 12000 ms")
	}
	if browserTimeoutMs := 12000; float64(browserTimeoutMs) <= terminalSetupTimeout.Seconds()*1000 {
		t.Fatalf("browser connect timeout %d ms must exceed server setup timeout %s", browserTimeoutMs, terminalSetupTimeout)
	}
}

func TestTerminalLifecycleNormalShellExitWithoutPeerCloseReply(t *testing.T) {
	fixture := newTerminalLifecycleFixture(t)

	marker := "FINAL_OUTPUT_MARKER_53"
	fakeLS := "#!/bin/bash\necho '" + marker + "'\n"
	if err := os.WriteFile(filepath.Join(fixture.tools.binDir, "ls"), []byte(fakeLS), 0o700); err != nil { //nolint:gosec // test stub must be executable.
		t.Fatalf("write fake ls stub: %v", err)
	}

	conn, _ := fixture.dial(t)
	payload, _ := json.Marshal(terminalMessage{Type: "input", Data: "ls\nexit\n"})
	if err := conn.WriteMessage(websocket.TextMessage, payload); err != nil {
		t.Fatalf("write ls and exit input: %v", err)
	}

	// Slow reader: let the shell produce final output and exit before draining.
	time.Sleep(150 * time.Millisecond)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var output strings.Builder
	var readErr error
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			readErr = err
			break
		}
		output.Write(data)
	}
	if !strings.Contains(output.String(), marker) {
		t.Fatalf("expected final output marker %q to be drained before close, got %q", marker, output.String())
	}
	var closeErr *websocket.CloseError
	if !errors.As(readErr, &closeErr) || closeErr.Code != websocket.CloseNormalClosure {
		t.Fatalf("expected normal close code 1000 after drained output, got %v", readErr)
	}

	fixture.waitSlotReleased(t, "slot release after shell exit")
	fixture.assertNoLeftovers(t)
}

func TestTerminalLifecycleClientDisconnect(t *testing.T) {
	fixture := newTerminalLifecycleFixture(t)
	conn, _ := fixture.dial(t)
	_, _, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read greeting: %v", err)
	}
	_ = conn.Close()

	fixture.waitSlotReleased(t, "slot release after client disconnect")
	fixture.assertNoLeftovers(t)
}

func TestTerminalLifecycleMissingPong(t *testing.T) {
	logs := captureSlogLogs(t)
	fixture := newTerminalLifecycleFixture(t)
	conn, _ := fixture.dial(t)
	conn.SetPingHandler(func(string) error { return nil })
	errCh := startMessageDrain(conn)

	fixture.waitSlotReleased(t, "slot release after missing pong")
	waitForDrainError(t, errCh, "close after missing pong")
	if strings.Contains(logs.String(), `"msg":"terminal ws write failed"`) ||
		strings.Contains(logs.String(), `"msg":"terminal ws write deadline failed"`) {
		t.Fatalf("missing-pong test was confounded by stalled writes:\n%s", logs.String())
	}
	fixture.assertNoLeftovers(t)
}

func TestTerminalLifecycleResponsiveIdlePeerStaysAlive(t *testing.T) {
	fixture := newTerminalLifecycleFixture(t)
	conn, _ := fixture.dial(t)
	var pings atomic.Int64
	conn.SetPingHandler(func(string) error {
		pings.Add(1)
		return conn.WriteControl(websocket.PongMessage, nil, time.Now().Add(200*time.Millisecond))
	})
	errCh := startMessageDrain(conn)

	select {
	case err := <-errCh:
		t.Fatalf("responsive peer was closed prematurely: %v", err)
	case <-time.After(750 * time.Millisecond):
	}
	if pings.Load() < 2 {
		t.Fatalf("expected heartbeat pings, got %d", pings.Load())
	}
	if len(fixture.server.terminalSem) != 1 {
		t.Fatalf("expected session slot to remain held, got %d", len(fixture.server.terminalSem))
	}

	_ = conn.Close()
	fixture.waitSlotReleased(t, "slot release after graceful close")
	fixture.assertNoLeftovers(t)
}

func TestTerminalLifecycleStalledWebSocketWrite(t *testing.T) {
	if os.Getenv("CKTRAIN_TEST_TERMINAL_MODE") != "stalled-write" {
		// Run in a fresh test process with heartbeats disabled so the write
		// deadline is the only possible teardown trigger, without mutating
		// package timeout variables while other sessions' goroutines run.
		cmd := exec.Command(os.Args[0], "-test.run=^TestTerminalLifecycleStalledWebSocketWrite$", "-test.v") //nolint:gosec // test binary re-exec
		cmd.Env = append(os.Environ(), "CKTRAIN_TEST_TERMINAL_MODE=stalled-write")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("stalled-write subprocess failed: %v\n%s", err, out)
		}
		if !strings.Contains(string(out), `"msg":"terminal ws write`) {
			t.Fatalf("expected write-deadline teardown evidence in subprocess output:\n%s", out)
		}
		return
	}

	logs := captureSlogLogs(t)
	fixture := newTerminalLifecycleFixture(t)
	conn, _ := fixture.dial(t)

	// Do not read from conn: flood PTY output until the bounded write deadline fires.
	payload, _ := json.Marshal(terminalMessage{Type: "input", Data: "ls --flood\n"})
	if err := conn.WriteMessage(websocket.TextMessage, payload); err != nil {
		t.Fatalf("write flood command: %v", err)
	}

	fixture.waitSlotReleased(t, "slot release after stalled websocket write")
	t.Logf("stalled-write logs:\n%s", logs.String())
	if !strings.Contains(logs.String(), `"msg":"terminal ws write`) {
		t.Fatalf("expected write-deadline teardown log:\n%s", logs.String())
	}
	if strings.Contains(logs.String(), `"msg":"terminal input queue overflow"`) {
		t.Fatalf("input overflow must not trigger stalled-write teardown:\n%s", logs.String())
	}
	fixture.assertNoLeftovers(t)
}

func TestTerminalLifecycleRealTargetSnapshotCleanup(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	tools := newFakeTerminalTools(t)

	readyz := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/readyz") {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(readyz.Close)
	kubeconfigPath := filepath.Join(tmp, "ambient-kubeconfig")
	writeAppKubeconfig(t, kubeconfigPath, "test", readyz.URL, false)
	t.Setenv("KUBECONFIG", kubeconfigPath)
	t.Setenv("CKTRAIN_KIND_CLUSTER", "test")

	server := &Server{
		challenges:  buildResetChallengeRegistry(t, "basic-workload"),
		progress:    &fakeProgressStore{},
		terminalSem: make(chan struct{}, maxConcurrentTerminals),
	}
	httpServer := httptest.NewServer(server.Routes())
	t.Cleanup(httpServer.Close)

	port := strings.TrimPrefix(httpServer.URL, "http://")
	conn, resp, err := (&websocket.Dialer{HandshakeTimeout: 3 * time.Second}).
		Dial("ws://"+port+"/api/challenges/basic-workload/terminal", http.Header{"Origin": []string{"http://" + port}})
	if err != nil {
		t.Fatalf("dial terminal: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("expected 101 upgrade, got %d", resp.StatusCode)
	}
	errCh := startMessageDrain(conn)

	snapshots := tempDirEntriesWithPrefix(tmp, "ck-train-target-")
	if len(snapshots) != 1 {
		time.Sleep(100 * time.Millisecond)
		snapshots = tempDirEntriesWithPrefix(tmp, "ck-train-target-")
	}
	if len(snapshots) != 1 {
		t.Fatalf("expected one active real target snapshot directory, got %v", snapshots)
	}
	info, err := os.Stat(filepath.Join(tmp, snapshots[0], "kubeconfig"))
	if err != nil || info.Mode().Perm() != 0o400 {
		t.Fatalf("expected protected target snapshot kubeconfig, got %v, %v", info, err)
	}
	if tools.kubeconfigCalls() == 0 {
		t.Fatal("expected kubectl completion to run with target snapshot")
	}

	payload, _ := json.Marshal(terminalMessage{Type: "input", Data: "exit\n"})
	if err := conn.WriteMessage(websocket.TextMessage, payload); err != nil {
		t.Fatalf("write exit: %v", err)
	}
	waitForDrainError(t, errCh, "close after shell exit")
	pollUntil(t, 5*time.Second, func() bool { return len(server.terminalSem) == 0 }, "slot release after shell exit")
	for _, prefix := range []string{"ck-train-target-", "ck-train-tools-", "ck-train-shell-"} {
		if leftovers := tempDirEntriesWithPrefix(tmp, prefix); len(leftovers) != 0 {
			t.Fatalf("temporary %s directories leaked after teardown: %v", prefix, leftovers)
		}
	}
}

func TestTerminalLifecycleBlockedPTYInputAndOversizedMessage(t *testing.T) {
	t.Run("input flood during shell exit", func(t *testing.T) {
		fixture := newTerminalLifecycleFixture(t)
		conn, _ := fixture.dial(t)
		errCh := startMessageDrain(conn)

		exitPayload, _ := json.Marshal(terminalMessage{Type: "input", Data: "exit\n"})
		_ = conn.WriteMessage(websocket.TextMessage, exitPayload)
		inputPayload, _ := json.Marshal(terminalMessage{Type: "input", Data: strings.Repeat("x", 1024)})
		for i := 0; i < 200; i++ {
			if err := conn.WriteMessage(websocket.TextMessage, inputPayload); err != nil {
				break
			}
		}

		fixture.waitSlotReleased(t, "slot release after input flood")
		waitForDrainError(t, errCh, "close after input flood")
		fixture.assertNoLeftovers(t)
	})

	t.Run("oversized websocket message", func(t *testing.T) {
		fixture := newTerminalLifecycleFixture(t)
		conn, _ := fixture.dial(t)
		errCh := startMessageDrain(conn)

		if err := conn.WriteMessage(websocket.TextMessage, []byte(strings.Repeat("a", wsMaxMessageSize+1024))); err != nil {
			t.Fatalf("write oversized message: %v", err)
		}

		fixture.waitSlotReleased(t, "slot release after oversized message")
		waitForDrainError(t, errCh, "close after oversized message")
		fixture.assertNoLeftovers(t)
	})
}

func TestTerminalLifecycleInputQueueOverflowTerminatesSession(t *testing.T) {
	logs := captureSlogLogs(t)
	fixture := newTerminalLifecycleFixture(t)

	sleepBin, err := exec.LookPath("sleep")
	if err != nil {
		terminalPrerequisiteUnavailable(t, "skipping overflow test because sleep is not installed: %v", err)
	}
	// Completion setup succeeds; ordinary kubectl writes its readiness marker
	// using a literal shell-quoted path (the interactive restricted shell does
	// not export FAKE_KUBECTL_RECORD), then yields via an absolute sleep binary
	// so bash readline resumes and provides input backpressure under flooding.
	blockingKubectl := "#!/bin/bash\n" +
		"if [[ \"${1:-}\" == \"--kubeconfig\" ]]; then shift 2; fi\n" +
		"if [[ \"${1:-}\" == \"completion\" ]]; then printf '# fake kubectl completion\\n'; exit 0; fi\n" +
		"printf 'blocked\\n' >> " + shellQuote(fixture.tools.kubectlRecord) + "\n" +
		"exec " + shellQuote(sleepBin) + " 0.05\n"
	if err := os.WriteFile(filepath.Join(fixture.tools.binDir, "kubectl"), []byte(blockingKubectl), 0o700); err != nil { //nolint:gosec // test stub must be executable.
		t.Fatalf("write blocking kubectl: %v", err)
	}

	conn, _ := fixture.dial(t)
	errCh := startMessageDrain(conn)

	startPayload, _ := json.Marshal(terminalMessage{Type: "input", Data: "kubectl get pods\n"})
	if err := conn.WriteMessage(websocket.TextMessage, startPayload); err != nil {
		t.Fatalf("write kubectl command: %v", err)
	}
	pollUntil(t, 3*time.Second, func() bool { return strings.Contains(fixture.tools.record(), "blocked") }, "blocking kubectl invocation")

	payload, _ := json.Marshal(terminalMessage{Type: "input", Data: "OVERFLOW_INPUT_SECRET_MARKER_" + strings.Repeat("A", 60000)})
	for i := 0; i < 40 && len(fixture.server.terminalSem) > 0; i++ {
		if err := conn.WriteMessage(websocket.TextMessage, payload); err != nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	waitForDrainError(t, errCh, "server close after input queue overflow")
	fixture.waitSlotReleased(t, "slot release after input queue overflow")

	if !strings.Contains(logs.String(), `"msg":"terminal input queue overflow"`) {
		t.Fatalf("missing terminal input queue overflow log:\n%s", logs.String())
	}
	if !strings.Contains(logs.String(), `"queueCapacity":1`) {
		t.Fatalf("missing queue capacity metadata:\n%s", logs.String())
	}
	if strings.Contains(logs.String(), "OVERFLOW_INPUT_SECRET_MARKER_") {
		t.Fatalf("input marker leaked into logs:\n%s", logs.String())
	}
	fixture.assertNoLeftovers(t)
}

func TestTerminalLifecycleBoundedCleanupAndSlotReuse(t *testing.T) {
	fixture := newTerminalLifecycleFixture(t)

	var conns []*websocket.Conn
	var drains []<-chan error
	for i := 0; i < maxConcurrentTerminals; i++ {
		conn, _ := fixture.dial(t)
		errCh := startMessageDrain(conn)
		conns = append(conns, conn)
		drains = append(drains, errCh)
	}
	if len(fixture.server.terminalSem) != maxConcurrentTerminals {
		t.Fatalf("expected all slots occupied, got %d", len(fixture.server.terminalSem))
	}

	port := strings.TrimPrefix(fixture.httpServer.URL, "http://")
	req := httptest.NewRequest(http.MethodGet, "http://"+port+"/api/challenges/basic-workload/terminal", nil)
	for key, values := range websocketUpgradeHeaders("http://" + port) {
		req.Header[key] = values
	}
	rec := httptest.NewRecorder()
	fixture.server.Routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 for extra session, got %d body=%s", rec.Code, rec.Body.String())
	}
	body := decodeAPIError(t, rec)
	assertRequestIDMatches(t, rec, body)

	payload, _ := json.Marshal(terminalMessage{Type: "input", Data: "exit\n"})
	_ = conns[0].WriteMessage(websocket.TextMessage, payload)
	pollUntil(t, 5*time.Second, func() bool { return len(fixture.server.terminalSem) == maxConcurrentTerminals-1 }, "one free slot after shell exit")
	waitForDrainError(t, drains[0], "first session close")

	reused, _ := fixture.dial(t)
	reusedDrain := startMessageDrain(reused)
	conns[0] = reused
	drains[0] = reusedDrain
	for i := 1; i < len(conns); i++ {
		_ = conns[i].WriteMessage(websocket.TextMessage, payload)
	}
	_ = reused.WriteMessage(websocket.TextMessage, payload)
	for _, drain := range drains {
		waitForDrainError(t, drain, "session teardown")
	}
	fixture.waitSlotReleased(t, "all slots released")
	if len(tempDirEntriesWithPrefix(fixture.tmp, "ck-train-tools-")) != 0 ||
		len(tempDirEntriesWithPrefix(fixture.tmp, "ck-train-shell-")) != 0 {
		t.Fatalf("temporary directories leaked after all sessions ended")
	}
}
