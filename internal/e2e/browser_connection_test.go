package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/gorilla/websocket"
)

type fakeCDPRequest struct {
	ID        int64           `json:"id"`
	Method    string          `json:"method"`
	Params    json.RawMessage `json:"params"`
	SessionID string          `json:"sessionId,omitempty"`
}

type fakeCDPError struct {
	Code    int64  `json:"code"`
	Message string `json:"message"`
}

type fakeCDPResponse struct {
	ID        int64         `json:"id"`
	Result    any           `json:"result,omitempty"`
	Error     *fakeCDPError `json:"error,omitempty"`
	SessionID string        `json:"sessionId,omitempty"`
}

type fakeCDPServer struct {
	server       *httptest.Server
	broken       bool
	mu           sync.Mutex
	connections  int
	active       int
	contexts     map[string]bool
	targets      map[string]string
	nextContext  int
	nextTarget   int
	nextSession  int
	methodCounts map[string]int
	failMethods  map[string]string
}

func newFakeCDPServer(t *testing.T, broken bool) *fakeCDPServer {
	t.Helper()
	fake := &fakeCDPServer{
		broken:       broken,
		contexts:     make(map[string]bool),
		targets:      make(map[string]string),
		methodCounts: make(map[string]int),
	}
	upgrader := websocket.Upgrader{}
	fake.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		fake.mu.Lock()
		fake.connections++
		fake.active++
		fake.mu.Unlock()
		defer func() {
			fake.mu.Lock()
			fake.active--
			fake.mu.Unlock()
		}()
		for {
			_, payload, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if fake.broken {
				continue
			}
			var request fakeCDPRequest
			if err := json.Unmarshal(payload, &request); err != nil {
				continue
			}
			result, cdpErr := fake.handle(request)
			response := fakeCDPResponse{ID: request.ID, Result: result, Error: cdpErr, SessionID: request.SessionID}
			if cdpErr != nil {
				response.Result = nil
			}
			encoded, err := json.Marshal(response)
			if err != nil {
				return
			}
			if err := conn.WriteMessage(websocket.TextMessage, encoded); err != nil {
				return
			}
		}
	}))
	t.Cleanup(fake.server.Close)
	return fake
}

func (f *fakeCDPServer) wsURL() string {
	return "ws" + strings.TrimPrefix(f.server.URL, "http") + "/devtools/browser/" + testBrowserUUID
}

func (f *fakeCDPServer) rejectMethod(method, message string) {
	f.mu.Lock()
	if f.failMethods == nil {
		f.failMethods = make(map[string]string)
	}
	f.failMethods[method] = message
	f.mu.Unlock()
}

func (f *fakeCDPServer) handle(request fakeCDPRequest) (any, *fakeCDPError) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.methodCounts[request.Method]++
	if message, rejected := f.failMethods[request.Method]; rejected {
		return nil, &fakeCDPError{Code: -32000, Message: message}
	}
	switch request.Method {
	case "Target.createBrowserContext":
		f.nextContext++
		id := fmt.Sprintf("context-%d", f.nextContext)
		f.contexts[id] = true
		return map[string]any{"browserContextId": id}, nil
	case "Target.createTarget":
		var params struct {
			BrowserContextID string `json:"browserContextId"`
		}
		_ = json.Unmarshal(request.Params, &params)
		f.nextTarget++
		id := fmt.Sprintf("target-%d", f.nextTarget)
		f.targets[id] = params.BrowserContextID
		return map[string]any{"targetId": id}, nil
	case "Target.attachToTarget":
		f.nextSession++
		return map[string]any{"sessionId": fmt.Sprintf("session-%d", f.nextSession)}, nil
	case "Target.closeTarget":
		var params struct {
			TargetID string `json:"targetId"`
		}
		_ = json.Unmarshal(request.Params, &params)
		delete(f.targets, params.TargetID)
		return map[string]any{}, nil
	case "Target.disposeBrowserContext":
		var params struct {
			BrowserContextID string `json:"browserContextId"`
		}
		_ = json.Unmarshal(request.Params, &params)
		delete(f.contexts, params.BrowserContextID)
		for id, contextID := range f.targets {
			if contextID == params.BrowserContextID {
				delete(f.targets, id)
			}
		}
		return map[string]any{}, nil
	case "Target.getTargets":
		infos := make([]map[string]any, 0, len(f.targets))
		for id, contextID := range f.targets {
			info := map[string]any{
				"targetId": id,
				"type":     "page",
				"title":    "",
				"url":      "about:blank",
				"attached": false,
			}
			if contextID != "" {
				info["browserContextId"] = contextID
			}
			infos = append(infos, info)
		}
		return map[string]any{"targetInfos": infos}, nil
	case "Runtime.evaluate":
		return map[string]any{"result": map[string]any{"type": "boolean", "value": true}}, nil
	default:
		return map[string]any{}, nil
	}
}

func (f *fakeCDPServer) snapshot() (connections, active int, contexts, targets int, methods map[string]int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	methods = make(map[string]int, len(f.methodCounts))
	for key, value := range f.methodCounts {
		methods[key] = value
	}
	return f.connections, f.active, len(f.contexts), len(f.targets), methods
}

func waitForFakeCDP(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("fake CDP state did not reach expected condition")
}

func testCDPSession(manager *browserManager, wsURL string) *browserSession {
	return &browserSession{
		manager:     manager,
		containerID: testBrowserContainerID,
		name:        testBrowserContainerNm,
		imageID:     testBrowserImageSHA(),
		wsURL:       wsURL,
		version:     productionBrowserMetadata().BaseVersion,
		releaseLock: func() {},
	}
}

func newFakeCDPManager(t *testing.T) (*browserManager, *int) {
	t.Helper()
	manager := newTestBrowserManager(t)
	cleanupCalls := 0
	manager.ops.runCommand = func(_ context.Context, command browserCommand) browserCommandResult {
		if command.Name == "docker" && len(command.Args) >= 2 && command.Args[0] == "container" && command.Args[1] == "inspect" {
			cleanupCalls++
			return browserCommandResult{ExitCode: 1, Stderr: []byte("Error: No such object: " + command.Args[2])}
		}
		return browserCommandResult{ExitCode: 1}
	}
	return manager, &cleanupCalls
}

func TestBrowserConnectSharedBrowserUsesRealChromedpInitialization(t *testing.T) {
	fake := newFakeCDPServer(t, false)
	manager, _ := newFakeCDPManager(t)
	session := testCDPSession(manager, fake.wsURL())
	shared, err := manager.connectSharedBrowser(context.Background(), session)
	if err != nil {
		t.Fatalf("connectSharedBrowser real chromedp initialization failed: %v", err)
	}
	_, _, _, _, methods := fake.snapshot()
	if methods["Target.createBrowserContext"] == 0 || methods["Target.createTarget"] == 0 || methods["Runtime.evaluate"] == 0 {
		t.Fatalf("real chromedp initialization did not reach the CDP endpoint: %v", methods)
	}
	if err := shared.Close(); err != nil {
		t.Fatalf("Close shared browser: %v", err)
	}
	waitForFakeCDP(t, func() bool {
		_, active, contexts, targets, _ := fake.snapshot()
		return active == 0 && contexts == 0 && targets == 0
	})
}

func TestBrowserSharedConnectionLifecycleSurvivesContextDisposal(t *testing.T) {
	fake := newFakeCDPServer(t, false)
	manager, cleanupCalls := newFakeCDPManager(t)
	session := testCDPSession(manager, fake.wsURL())
	shared, err := manager.connectSharedBrowser(context.Background(), session)
	if err != nil {
		t.Fatalf("connectSharedBrowser: %v", err)
	}
	ctx1, cancel1, err := shared.NewExampleContext(context.Background())
	if err != nil {
		t.Fatalf("NewExampleContext 1: %v", err)
	}
	if value, err := chromedp.Run(ctx1, chromedp.Evaluate[bool]("true")); err != nil || !value {
		t.Fatalf("first example initialization failed: value=%v err=%v", value, err)
	}
	ctx2, cancel2, err := shared.NewExampleContext(context.Background())
	if err != nil {
		t.Fatalf("NewExampleContext 2: %v", err)
	}
	if value, err := chromedp.Run(ctx2, chromedp.Evaluate[bool]("true")); err != nil || !value {
		t.Fatalf("second example initialization failed: value=%v err=%v", value, err)
	}
	first := chromedp.FromContext(ctx1)
	second := chromedp.FromContext(ctx2)
	if first == nil || second == nil || first.Target == nil || second.Target == nil {
		t.Fatal("example chromedp contexts are incomplete")
	}
	if first.BrowserContextID == "" || second.BrowserContextID == "" || first.Target.TargetID == "" || second.Target.TargetID == "" {
		t.Fatalf("example identities incomplete: first=%q/%q second=%q/%q", first.BrowserContextID, first.Target.TargetID, second.BrowserContextID, second.Target.TargetID)
	}
	if first.BrowserContextID == second.BrowserContextID || first.Target.TargetID == second.Target.TargetID {
		t.Fatalf("example contexts/targets not isolated: first=%q/%q second=%q/%q", first.BrowserContextID, first.Target.TargetID, second.BrowserContextID, second.Target.TargetID)
	}
	waitForFakeCDP(t, func() bool {
		_, active, contexts, targets, _ := fake.snapshot()
		return active == 2 && contexts == 2 && targets == 2
	})

	cancel1()
	waitForFakeCDP(t, func() bool {
		_, active, contexts, targets, _ := fake.snapshot()
		return active == 1 && contexts == 1 && targets == 1
	})
	if value, err := chromedp.Run(ctx2, chromedp.Evaluate[bool]("true")); err != nil || !value {
		t.Fatalf("peer example context did not survive first disposal: value=%v err=%v", value, err)
	}
	ctx3, cancel3, err := shared.NewExampleContext(context.Background())
	if err != nil {
		t.Fatalf("NewExampleContext 3 after disposal: %v", err)
	}
	if value, err := chromedp.Run(ctx3, chromedp.Evaluate[bool]("true")); err != nil || !value {
		t.Fatalf("later example initialization failed after disposal: value=%v err=%v", value, err)
	}
	cancel2()
	cancel3()
	if err := shared.Close(); err != nil {
		t.Fatalf("Close shared browser: %v", err)
	}
	waitForFakeCDP(t, func() bool {
		_, active, contexts, targets, _ := fake.snapshot()
		return active == 0 && contexts == 0 && targets == 0
	})
	if *cleanupCalls == 0 {
		t.Fatal("shared Close did not clean up the owned browser container")
	}
}

func TestBrowserConnectSharedBrowserStartupTimeoutIsBoundedAndCleansUp(t *testing.T) {
	fake := newFakeCDPServer(t, true)
	manager, cleanupCalls := newFakeCDPManager(t)
	manager.timeouts.startup = 60 * time.Millisecond
	manager.timeouts.perRequest = 150 * time.Millisecond
	session := testCDPSession(manager, fake.wsURL())
	start := time.Now()
	shared, err := manager.connectSharedBrowser(context.Background(), session)
	if shared != nil || err == nil || !strings.Contains(err.Error(), "browser CDP connection failed") || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("startup timeout shared=%v err=%v", shared, err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("startup timeout was not bounded: %s", elapsed)
	}
	if *cleanupCalls == 0 {
		t.Fatal("startup timeout did not clean up the owned browser container")
	}
	waitForFakeCDP(t, func() bool {
		_, active, _, _, _ := fake.snapshot()
		return active == 0
	})
}

func TestBrowserConnectSharedBrowserStartupParentCancellationCleansUp(t *testing.T) {
	fake := newFakeCDPServer(t, true)
	manager, cleanupCalls := newFakeCDPManager(t)
	manager.timeouts.startup = time.Second
	manager.timeouts.perRequest = 150 * time.Millisecond
	session := testCDPSession(manager, fake.wsURL())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	shared, err := manager.connectSharedBrowser(ctx, session)
	if shared != nil || err == nil || !strings.Contains(err.Error(), "canceled") {
		t.Fatalf("startup cancellation shared=%v err=%v", shared, err)
	}
	if *cleanupCalls == 0 {
		t.Fatal("startup cancellation did not clean up the owned browser container")
	}
	waitForFakeCDP(t, func() bool {
		_, active, _, _, _ := fake.snapshot()
		return active == 0
	})
}

func TestBrowserSharedBrowserCloseRejectsNewContexts(t *testing.T) {
	fake := newFakeCDPServer(t, false)
	manager, _ := newFakeCDPManager(t)
	session := testCDPSession(manager, fake.wsURL())
	shared, err := manager.connectSharedBrowser(context.Background(), session)
	if err != nil {
		t.Fatal(err)
	}
	if err := shared.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := shared.NewExampleContext(context.Background()); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("closed shared browser accepted new context: %v", err)
	}
	var nilShared *defaultSharedBrowser
	if _, _, err := nilShared.NewExampleContext(context.Background()); err == nil {
		t.Fatal("nil shared browser accepted new context")
	}
	if err := nilShared.Close(); err != nil {
		t.Fatalf("nil shared browser Close=%v", err)
	}
}

type fakeCDPContainerLifecycle struct {
	mu           sync.Mutex
	present      bool
	cleanupCalls int
}

func (f *fakeCDPContainerLifecycle) snapshot() (present bool, cleanupCalls int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.present, f.cleanupCalls
}

func newFakeCDPContainerManager(t *testing.T) (*browserManager, *fakeCDPContainerLifecycle) {
	t.Helper()
	manager := newTestBrowserManager(t)
	lifecycle := &fakeCDPContainerLifecycle{present: true}
	manager.ops.runCommand = func(_ context.Context, command browserCommand) browserCommandResult {
		if command.Name != "docker" || len(command.Args) < 2 {
			return browserCommandResult{ExitCode: 1}
		}
		switch command.Args[0] {
		case "container":
			if command.Args[1] != "inspect" || len(command.Args) < 3 {
				return browserCommandResult{ExitCode: 1}
			}
			lifecycle.mu.Lock()
			lifecycle.cleanupCalls++
			present := lifecycle.present
			lifecycle.mu.Unlock()
			if !present {
				return browserCommandResult{ExitCode: 1, Stderr: []byte("Error: No such object: " + command.Args[2])}
			}
			return browserCommandResult{Stdout: testContainerInfo(testBrowserContainerID, testBrowserContainerNm, testBrowserImageSHA(), nil), ExitCode: 0}
		case "rm":
			lifecycle.mu.Lock()
			lifecycle.present = false
			lifecycle.mu.Unlock()
			return browserCommandResult{Stdout: []byte(testBrowserContainerID), ExitCode: 0}
		}
		return browserCommandResult{ExitCode: 1}
	}
	return manager, lifecycle
}

func TestBrowserConnectSharedBrowserSurfacesProbeDisposalAndProtocolErrors(t *testing.T) {
	t.Run("probe disposal error", func(t *testing.T) {
		fake := newFakeCDPServer(t, false)
		fake.rejectMethod("Target.disposeBrowserContext", "probe disposal rejected")
		manager, lifecycle := newFakeCDPContainerManager(t)
		session := testCDPSession(manager, fake.wsURL())
		shared, err := manager.connectSharedBrowser(context.Background(), session)
		if shared != nil || err == nil {
			t.Fatalf("shared=%v err=%v want probe disposal failure", shared, err)
		}
		for _, wanted := range []string{"browser CDP connection failed", "disposal", "probe disposal rejected"} {
			if !strings.Contains(err.Error(), wanted) {
				t.Fatalf("probe disposal error missing %q: %v", wanted, err)
			}
		}
		present, cleanupCalls := lifecycle.snapshot()
		if present || cleanupCalls == 0 {
			t.Fatalf("container not cleaned after probe disposal error: present=%t cleanupCalls=%d", present, cleanupCalls)
		}
	})
	t.Run("startup protocol error", func(t *testing.T) {
		fake := newFakeCDPServer(t, false)
		fake.rejectMethod("Target.createTarget", "target create rejected")
		manager, lifecycle := newFakeCDPContainerManager(t)
		session := testCDPSession(manager, fake.wsURL())
		shared, err := manager.connectSharedBrowser(context.Background(), session)
		if shared != nil || err == nil {
			t.Fatalf("shared=%v err=%v want startup protocol failure", shared, err)
		}
		for _, wanted := range []string{"browser CDP connection failed", "startup failed", "target create rejected"} {
			if !strings.Contains(err.Error(), wanted) {
				t.Fatalf("startup protocol error missing %q: %v", wanted, err)
			}
		}
		present, cleanupCalls := lifecycle.snapshot()
		if present || cleanupCalls == 0 {
			t.Fatalf("container not cleaned after startup protocol error: present=%t cleanupCalls=%d", present, cleanupCalls)
		}
	})
}

func TestBrowserSharedBrowserDisposalErrorsAreRetainedAndContainerRemoved(t *testing.T) {
	t.Run("per-example disposal error retained through shared Close", func(t *testing.T) {
		fake := newFakeCDPServer(t, false)
		manager, lifecycle := newFakeCDPContainerManager(t)
		session := testCDPSession(manager, fake.wsURL())
		shared, err := manager.connectSharedBrowser(context.Background(), session)
		if err != nil {
			t.Fatalf("connectSharedBrowser: %v", err)
		}
		disposalBrowser, ok := shared.(sharedBrowserWithDisposal)
		if !ok {
			t.Fatal("shared browser does not support error-returning disposal")
		}
		exampleCtx, cancel, err := disposalBrowser.NewExampleContextWithDisposal(context.Background())
		if err != nil {
			t.Fatalf("NewExampleContextWithDisposal: %v", err)
		}
		if _, err := chromedp.Run(exampleCtx, chromedp.Evaluate[bool]("true")); err != nil {
			t.Fatalf("initialize example context: %v", err)
		}
		fake.rejectMethod("Target.disposeBrowserContext", "example disposal rejected")
		if err := cancel(); err == nil || !strings.Contains(err.Error(), "example disposal rejected") {
			t.Fatalf("example cancel error=%v want disposal rejection", err)
		}
		if err := shared.Close(); err == nil || !strings.Contains(err.Error(), "example disposal rejected") {
			t.Fatalf("shared Close error=%v want retained disposal rejection", err)
		}
		present, cleanupCalls := lifecycle.snapshot()
		if present || cleanupCalls == 0 {
			t.Fatalf("container not removed after disposal error: present=%t cleanupCalls=%d", present, cleanupCalls)
		}
	})
	t.Run("active handle disposal error aggregated on Close", func(t *testing.T) {
		fake := newFakeCDPServer(t, false)
		manager, lifecycle := newFakeCDPContainerManager(t)
		session := testCDPSession(manager, fake.wsURL())
		shared, err := manager.connectSharedBrowser(context.Background(), session)
		if err != nil {
			t.Fatalf("connectSharedBrowser: %v", err)
		}
		disposalBrowser, ok := shared.(sharedBrowserWithDisposal)
		if !ok {
			t.Fatal("shared browser does not support error-returning disposal")
		}
		exampleCtx, _, err := disposalBrowser.NewExampleContextWithDisposal(context.Background())
		if err != nil {
			t.Fatalf("NewExampleContextWithDisposal: %v", err)
		}
		if _, err := chromedp.Run(exampleCtx, chromedp.Evaluate[bool]("true")); err != nil {
			t.Fatalf("initialize example context: %v", err)
		}
		fake.rejectMethod("Target.disposeBrowserContext", "active handle disposal rejected")
		if err := shared.Close(); err == nil || !strings.Contains(err.Error(), "active handle disposal rejected") {
			t.Fatalf("shared Close error=%v want active handle disposal rejection", err)
		}
		present, cleanupCalls := lifecycle.snapshot()
		if present || cleanupCalls == 0 {
			t.Fatalf("container not removed after active disposal error: present=%t cleanupCalls=%d", present, cleanupCalls)
		}
	})
}
