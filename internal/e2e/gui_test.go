package main

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PeterKopa/ck-train/internal/challenges"
	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/cdproto/network"
)

func observerTestEvents(observer *guiObserver, requestID network.RequestID) {
	observer.HandleEvent(&network.EventWebSocketCreated{RequestID: requestID, URL: observer.expectedWSURL})
	observer.HandleEvent(&network.EventWebSocketHandshakeResponseReceived{
		RequestID: requestID,
		Response:  &network.WebSocketResponse{Status: 101},
	})
}

func observerInputFrame(t *testing.T, observer *guiObserver, requestID network.RequestID, data string) {
	t.Helper()
	payload, err := json.Marshal(map[string]string{"type": "input", "data": data})
	if err != nil {
		t.Fatal(err)
	}
	observer.HandleEvent(&network.EventWebSocketFrameSent{
		RequestID: requestID,
		Response:  &network.WebSocketFrame{Opcode: 1, PayloadData: payload},
	})
}

func TestGUIObserverSocketsReadinessAndStaleFrames(t *testing.T) {
	expectedURL := "http://127.0.0.1:8080/challenges/demo"
	expectedWS := "ws://127.0.0.1:8080/api/challenges/demo/terminal"
	guard := newMediaGuard(expectedURL, []string{"allowed line", "ck-train>"}, nil)
	observer := newGUIObserver(expectedURL, expectedWS, guard)

	observer.HandleEvent(&network.EventWebSocketCreated{RequestID: "wrong", URL: "ws://127.0.0.1:8080/api/challenges/other/terminal"})
	if observer.CurrentSocketConnected() {
		t.Fatal("wrong socket URL counted as connected")
	}
	if guard.Reason() != "wrong_socket" {
		t.Fatalf("wrong socket not disqualified for media: %q", guard.Reason())
	}

	guard2 := newMediaGuard(expectedURL, []string{"allowed line", "ck-train>"}, nil)
	observer2 := newGUIObserver(expectedURL, expectedWS, guard2)
	observer2.HandleEvent(&network.EventWebSocketCreated{RequestID: "socket-1", URL: expectedWS})
	if observer2.CurrentSocketConnected() {
		t.Fatal("socket without handshake counted as connected")
	}
	observerTestEvents(observer2, "socket-1")
	if !observer2.CurrentSocketConnected() {
		t.Fatal("handshaken socket not connected")
	}
	observerInputFrame(t, observer2, "socket-1", "a")
	if observer2.SentInputLen() != 1 {
		t.Fatalf("input len=%d", observer2.SentInputLen())
	}
	// New expected socket becomes current; stale socket frames must not count.
	observer2.HandleEvent(&network.EventWebSocketCreated{RequestID: "socket-2", URL: expectedWS})
	observerTestEvents(observer2, "socket-2")
	observerInputFrame(t, observer2, "socket-1", "stale")
	if observer2.CurrentSocketID() != "socket-2" || observer2.SentInputLen() != 0 {
		t.Fatalf("stale socket input counted: id=%s len=%d", observer2.CurrentSocketID(), observer2.SentInputLen())
	}
	if guard2.Reason() != "stale_socket" {
		t.Fatalf("stale socket frame not disqualified: %q", guard2.Reason())
	}
	observerInputFrame(t, observer2, "socket-2", "new")
	if input, frames := observer2.SentInputSince(0); input != "new" || len(frames) != 1 || frames[0] != "new" {
		t.Fatalf("current socket input mismatch: %q %v", input, frames)
	}
	// Resize frames are ignored for input tracking.
	resizePayload, _ := json.Marshal(map[string]any{"type": "resize", "cols": 80, "rows": 24})
	observer2.HandleEvent(&network.EventWebSocketFrameSent{
		RequestID: "socket-2",
		Response:  &network.WebSocketFrame{Opcode: 1, PayloadData: resizePayload},
	})
	if observer2.SentInputLen() != 3 {
		t.Fatalf("resize frame changed input length: %d", observer2.SentInputLen())
	}
	observer2.HandleEvent(&network.EventWebSocketClosed{RequestID: "socket-2"})
	if observer2.CurrentSocketConnected() {
		t.Fatal("closed socket still connected")
	}
}

func TestGUIObserverSplitBinaryPTYFramesAndNavigation(t *testing.T) {
	expectedURL := "http://127.0.0.1:8080/challenges/demo"
	expectedWS := "ws://127.0.0.1:8080/api/challenges/demo/terminal"
	allowed := []string{"allowed line", "ck-train>", "kubectl create deployment demo --image=busybox:1.36 -n demo"}
	patterns := []*regexp.Regexp{
		regexp.MustCompile(`^deployment\.apps/[a-z0-9-]+ created$`),
		regexp.MustCompile(`^CKTRAIN_STATUS_[a-z0-9]+=[0-9]+$`),
	}
	t.Run("allowed split frames", func(t *testing.T) {
		guard := newMediaGuard(expectedURL, allowed, patterns)
		observer := newGUIObserver(expectedURL, expectedWS, guard)
		observer.HandleEvent(&network.EventResponseReceived{
			RequestID: "doc",
			Type:      network.ResourceTypeDocument,
			Response:  &network.Response{URL: expectedURL, Status: 200},
		})
		if guard.Reason() != "missing_visible_observation" {
			t.Fatalf("guard reason=%q", guard.Reason())
		}
		observerTestEvents(observer, "socket")
		for _, piece := range [][]byte{
			[]byte("kubectl create deployment demo "),
			[]byte("--image=busybox:1.36 -n demo\r\n"),
			[]byte("\x1b[32mdeployment.apps/demo created\x1b[0m\r\n"),
		} {
			observer.HandleEvent(&network.EventWebSocketFrameReceived{
				RequestID: "socket",
				Response:  &network.WebSocketFrame{Opcode: 2, PayloadData: piece},
			})
		}
		if !guard.Eligible() {
			t.Fatalf("allowed split frames ineligible: %s", guard.Reason())
		}
	})
	t.Run("sentinel split across frames disqualifies", func(t *testing.T) {
		guard := newMediaGuard(expectedURL, allowed, patterns)
		observer := newGUIObserver(expectedURL, expectedWS, guard)
		observer.HandleEvent(&network.EventResponseReceived{
			RequestID: "doc",
			Type:      network.ResourceTypeDocument,
			Response:  &network.Response{URL: expectedURL, Status: 200},
		})
		observerTestEvents(observer, "socket")
		observer.HandleEvent(&network.EventWebSocketFrameReceived{
			RequestID: "socket",
			Response:  &network.WebSocketFrame{Opcode: 2, PayloadData: []byte("SEN")},
		})
		observer.HandleEvent(&network.EventWebSocketFrameReceived{
			RequestID: "socket",
			Response:  &network.WebSocketFrame{Opcode: 2, PayloadData: []byte("TINEL\r\n")},
		})
		observer.HandleEvent(&network.EventWebSocketFrameReceived{
			RequestID: "socket",
			Response:  &network.WebSocketFrame{Opcode: 2, PayloadData: []byte("allowed line\r\n")},
		})
		if guard.Eligible() {
			t.Fatal("split sentinel did not invalidate media eligibility")
		}
	})
	t.Run("unexpected document navigation disqualifies", func(t *testing.T) {
		guard := newMediaGuard(expectedURL, allowed, patterns)
		observer := newGUIObserver(expectedURL, expectedWS, guard)
		observer.HandleEvent(&network.EventResponseReceived{
			RequestID: "doc",
			Type:      network.ResourceTypeDocument,
			Response:  &network.Response{URL: "http://127.0.0.1:8080/challenges/other", Status: 200},
		})
		if guard.Reason() != "unexpected_navigation" {
			t.Fatalf("reason=%q", guard.Reason())
		}
	})
}

func TestGUITerminalReplacementCheckedBeforeTypingAndPromptWait(t *testing.T) {
	expectedURL := "http://127.0.0.1:8080/challenges/demo"
	expectedWS := "ws://127.0.0.1:8080/api/challenges/demo/terminal"
	guard := newMediaGuard(expectedURL, []string{"allowed line"}, nil)
	observer := newGUIObserver(expectedURL, expectedWS, guard)
	observerTestEvents(observer, "socket-1")
	observer.HandleEvent(&network.EventWebSocketCreated{RequestID: "socket-2", URL: expectedWS})
	observerTestEvents(observer, "socket-2")
	if err := observer.TerminalIntegrityError(); err == nil || err.Error() != "terminal_replaced" {
		t.Fatalf("replacement not detected: %v", err)
	}
	channel := &guiChannel{observer: observer, guard: guard}
	err := channel.typeCommandWithProbe(context.Background(), "kubectl get pods")
	if err == nil || err.Error() != "terminal_replaced" {
		t.Fatalf("replacement before typing not rejected: %v", err)
	}
	_, err = channel.waitFreshPrompt(context.Background(), terminalSnapshot{}, time.Second)
	if err == nil || err.Error() != "terminal_replaced" {
		t.Fatalf("replacement during prompt wait not rejected: %v", err)
	}
}

func TestGUIObserverStopFinalizesPTYAndIgnoresLateFrames(t *testing.T) {
	expectedURL := "http://127.0.0.1:8080/challenges/demo"
	expectedWS := "ws://127.0.0.1:8080/api/challenges/demo/terminal"
	t.Run("pending sensitive fragment finalized on stop", func(t *testing.T) {
		guard := approvedMediaGuard()
		observer := newGUIObserver(expectedURL, expectedWS, guard)
		observerTestEvents(observer, "socket-1")
		observer.HandleEvent(&network.EventWebSocketFrameReceived{
			RequestID: "socket-1",
			Response:  &network.WebSocketFrame{Opcode: 2, PayloadData: []byte("SENTINEL")},
		})
		observer.Stop()
		guard.FinishPTY()
		if guard.Eligible() || guard.Reason() != "sensitive_content" {
			t.Fatalf("observer stop did not finalize pending PTY: eligible=%v reason=%q", guard.Eligible(), guard.Reason())
		}
	})
	t.Run("late frame is ignored and cannot alter eligible guard", func(t *testing.T) {
		guard := approvedMediaGuard()
		observer := newGUIObserver(expectedURL, expectedWS, guard)
		observerTestEvents(observer, "socket-1")
		observer.HandleEvent(&network.EventWebSocketFrameReceived{
			RequestID: "socket-1",
			Response:  &network.WebSocketFrame{Opcode: 2, PayloadData: []byte("allowed line\r\n")},
		})
		if !guard.Eligible() {
			t.Fatalf("allowed frame made guard ineligible: %s", guard.Reason())
		}
		observer.Stop()
		observer.mu.Lock()
		before := observer.sockets["socket-1"].receivedFrames
		observer.mu.Unlock()
		observer.HandleEvent(&network.EventWebSocketFrameReceived{
			RequestID: "socket-1",
			Response:  &network.WebSocketFrame{Opcode: 2, PayloadData: []byte("SENTINEL\r\n")},
		})
		observer.mu.Lock()
		after := observer.sockets["socket-1"].receivedFrames
		observer.mu.Unlock()
		if after != before {
			t.Fatalf("late frame changed received-frame count: %d -> %d", before, after)
		}
		if !guard.Eligible() {
			t.Fatalf("late sensitive frame altered stopped guard: %s", guard.Reason())
		}
	})
}

func TestBrowserGatePreemptsDelayedCaptureForAutomationDeadline(t *testing.T) {
	t.Run("cooperative capture is canceled", func(t *testing.T) {
		gate := newBrowserGate()
		sharedCtx := withGUIBrowserLock(context.Background(), gate)
		captureStarted := make(chan struct{})
		captureDone := make(chan error, 1)
		go func() {
			captureDone <- withCaptureBrowser(sharedCtx, func(actionCtx context.Context) error {
				close(captureStarted)
				<-actionCtx.Done()
				return actionCtx.Err()
			})
		}()
		select {
		case <-captureStarted:
		case <-time.After(time.Second):
			t.Fatal("capture action did not start")
		}
		automationCtx, cancel := context.WithTimeout(sharedCtx, 200*time.Millisecond)
		defer cancel()
		start := time.Now()
		automationPassed := false
		err := withAutomationBrowser(automationCtx, func(context.Context) error {
			automationPassed = true
			return nil
		})
		if err != nil || !automationPassed {
			t.Fatalf("automation delayed or failed under capture contention: err=%v passed=%v", err, automationPassed)
		}
		if elapsed := time.Since(start); elapsed >= 200*time.Millisecond {
			t.Fatalf("automation consumed its deadline: %s", elapsed)
		}
		select {
		case captureErr := <-captureDone:
			if !errors.Is(captureErr, context.Canceled) {
				t.Fatalf("capture action was not preempted by automation: %v", captureErr)
			}
		case <-time.After(time.Second):
			t.Fatal("preempted capture action did not finish")
		}
	})
	t.Run("automation avoids capture that ignores cancellation", func(t *testing.T) {
		gate := newBrowserGate()
		sharedCtx := withGUIBrowserLock(context.Background(), gate)
		captureStarted := make(chan struct{})
		releaseCapture := make(chan struct{})
		captureDone := make(chan error, 1)
		go func() {
			captureDone <- withCaptureBrowser(sharedCtx, func(context.Context) error {
				close(captureStarted)
				<-releaseCapture
				return nil
			})
		}()
		select {
		case <-captureStarted:
		case <-time.After(time.Second):
			t.Fatal("capture action did not start")
		}
		automationCtx, cancel := context.WithTimeout(sharedCtx, 200*time.Millisecond)
		defer cancel()
		start := time.Now()
		automationPassed := false
		err := withAutomationBrowser(automationCtx, func(context.Context) error {
			automationPassed = true
			return nil
		})
		close(releaseCapture)
		if err != nil || !automationPassed {
			t.Fatalf("automation delayed by uncooperative capture: err=%v passed=%v", err, automationPassed)
		}
		if elapsed := time.Since(start); elapsed >= 200*time.Millisecond {
			t.Fatalf("automation consumed its deadline avoiding capture: %s", elapsed)
		}
		select {
		case captureErr := <-captureDone:
			_ = captureErr
		case <-time.After(time.Second):
			t.Fatal("abandoned capture action did not finish after release")
		}
	})
}

func TestGUIOperationContextRespectsParentDeadlineUnderCaptureContention(t *testing.T) {
	gate := newBrowserGate()
	channel := &guiChannel{}
	channel.mu.Lock()
	channel.channelCtx = withGUIBrowserLock(context.Background(), gate)
	channel.mu.Unlock()

	runAutomation := func(parent context.Context) (string, time.Duration, error) {
		opCtx, cancel := channel.operationContext(parent, guiVerifyTimeout)
		defer cancel()
		if browserGateFromContext(opCtx) != gate {
			return "", 0, errors.New("browser gate context value missing")
		}
		if deadline, ok := parent.Deadline(); ok {
			opDeadline, hasDeadline := opCtx.Deadline()
			if !hasDeadline || !opDeadline.Equal(deadline) {
				return "", 0, errors.New("operation context did not inherit parent deadline")
			}
		}
		result := ""
		start := time.Now()
		err := withAutomationBrowser(opCtx, func(context.Context) error {
			result = "verified"
			return nil
		})
		return result, time.Since(start), err
	}

	baselineParent, cancelBaseline := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancelBaseline()
	baselineOutcome, _, baselineErr := runAutomation(baselineParent)
	if baselineErr != nil || baselineOutcome != "verified" {
		t.Fatalf("baseline automation failed: outcome=%q err=%v", baselineOutcome, baselineErr)
	}

	captureStarted := make(chan struct{})
	captureDone := make(chan error, 1)
	go func() {
		captureDone <- withCaptureBrowser(channel.channelCtx, func(actionCtx context.Context) error {
			close(captureStarted)
			<-actionCtx.Done()
			return actionCtx.Err()
		})
	}()
	select {
	case <-captureStarted:
	case <-time.After(time.Second):
		t.Fatal("capture action did not start")
	}

	contendedParent, cancelContended := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancelContended()
	contendedOutcome, contendedElapsed, contendedErr := runAutomation(contendedParent)
	if contendedErr != nil || contendedOutcome != baselineOutcome {
		t.Fatalf("automation outcome changed under capture contention: err=%v outcome=%q baseline=%q", contendedErr, contendedOutcome, baselineOutcome)
	}
	if contendedElapsed >= 80*time.Millisecond {
		t.Fatalf("automation consumed parent deadline under contention: %s", contendedElapsed)
	}
	select {
	case captureErr := <-captureDone:
		if !errors.Is(captureErr, context.Canceled) {
			t.Fatalf("capture action was not preempted by automation: %v", captureErr)
		}
	case <-time.After(time.Second):
		t.Fatal("preempted capture action did not finish")
	}

	cancelParent, cancelParentFunc := context.WithCancel(context.Background())
	opCtx, cancelOp := channel.operationContext(cancelParent, guiVerifyTimeout)
	defer cancelOp()
	cancelParentFunc()
	select {
	case <-opCtx.Done():
		if !errors.Is(opCtx.Err(), context.Canceled) {
			t.Fatalf("parent cancellation not forwarded: %v", opCtx.Err())
		}
	case <-time.After(time.Second):
		t.Fatal("parent cancellation was not forwarded to operation context")
	}
}

func TestGUIConcurrentCaptureSetupAndVerificationSnapshot(t *testing.T) {
	backend := newFakeCaptureBackend()
	guard := approvedMediaGuard()
	session := newTestCaptureSession(t, CaptureOptions{Screenshots: captureOff, Video: captureOff, Limits: defaultCaptureLimits()}, backend, guard, newSuiteMediaBudget(1<<20))
	channel := &guiChannel{}
	env := channelEnv{ExpectedChecks: []challenges.Check{{ID: "ns", Type: "resource_exists", Message: "ok"}}}
	decoded := verifyResponse{
		OK:      true,
		Results: []verifyResult{{ID: "ns", Type: "resource_exists", Message: "ok", Passed: true}},
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		channel.mu.Lock()
		channel.capture = session
		channel.mu.Unlock()
	}()
	go func() {
		defer wg.Done()
		<-start
		for i := 0; i < 200; i++ {
			channel.stageVerifiedCapture(env, decoded, "123.456")
		}
	}()
	close(start)
	wg.Wait()
	if channel.snapshotCapture() != session {
		t.Fatal("capture setup was not visible to verification snapshot")
	}
}

func TestGUIDispatchStopsRemainingKeysAfterReplacement(t *testing.T) {
	expectedURL := "http://127.0.0.1:8080/challenges/demo"
	expectedWS := "ws://127.0.0.1:8080/api/challenges/demo/terminal"
	t.Run("mid-command replacement stops remaining input", func(t *testing.T) {
		guard := newMediaGuard(expectedURL, []string{"allowed line"}, nil)
		observer := newGUIObserver(expectedURL, expectedWS, guard)
		observerTestEvents(observer, "socket-1")
		check := keyDispatchGuard(observer, observer.CurrentSocketID())
		dispatched := make([]string, 0, 2)
		err := dispatchTypeKeys(context.Background(), "kubectl\r", check, func(_ context.Context, params input.DispatchKeyEventParams) error {
			if params.Type == input.DispatchKeyEventTypeKeyDown && params.Text != "" {
				dispatched = append(dispatched, params.Text)
			}
			if len(dispatched) == 1 {
				observer.HandleEvent(&network.EventWebSocketCreated{RequestID: "socket-2", URL: expectedWS})
				observerTestEvents(observer, "socket-2")
			}
			return nil
		})
		if err == nil || err.Error() != "terminal_replaced" {
			t.Fatalf("mid-command replacement not rejected: %v", err)
		}
		if len(dispatched) != 1 || dispatched[0] != "k" {
			t.Fatalf("remaining input dispatched after replacement: %q", dispatched)
		}
	})
	t.Run("replacement before Enter prevents Enter dispatch", func(t *testing.T) {
		guard := newMediaGuard(expectedURL, []string{"allowed line"}, nil)
		observer := newGUIObserver(expectedURL, expectedWS, guard)
		observerTestEvents(observer, "socket-1")
		check := keyDispatchGuard(observer, observer.CurrentSocketID())
		events := 0
		enterDispatched := false
		err := dispatchTypeKeys(context.Background(), "ab\r", check, func(_ context.Context, params input.DispatchKeyEventParams) error {
			events++
			if params.Type == input.DispatchKeyEventTypeKeyDown && params.Text == "\r" {
				enterDispatched = true
			}
			if events == 4 {
				observer.HandleEvent(&network.EventWebSocketCreated{RequestID: "socket-2", URL: expectedWS})
				observerTestEvents(observer, "socket-2")
			}
			return nil
		})
		if err == nil || err.Error() != "terminal_replaced" {
			t.Fatalf("pre-Enter replacement not rejected: %v", err)
		}
		if enterDispatched {
			t.Fatal("Enter was dispatched after socket replacement")
		}
	})
}

func TestRetryCapturePreemptedRetriesUntilSuccessOrDeadline(t *testing.T) {
	attempts := 0
	if err := retryCapturePreempted(context.Background(), func(context.Context) error {
		attempts++
		if attempts < 3 {
			return errCapturePreempted
		}
		return nil
	}); err != nil || attempts != 3 {
		t.Fatalf("retry result err=%v attempts=%d", err, attempts)
	}
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	err := retryCapturePreempted(ctx, func(context.Context) error {
		calls++
		if calls == 2 {
			cancel()
		}
		return errCapturePreempted
	})
	if !errors.Is(err, context.Canceled) || calls != 2 {
		t.Fatalf("bounded retry err=%v calls=%d", err, calls)
	}
}

func TestCallChromedpBoundedReturnsOnWedgedCall(t *testing.T) {
	release := make(chan struct{})
	start := time.Now()
	err := callChromedpBounded(context.Background(), 20*time.Millisecond, func(context.Context) error {
		<-release
		return nil
	})
	close(release)
	if err == nil {
		t.Fatal("wedged chromedp call did not time out")
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("bounded chromedp call took %s", elapsed)
	}
}

func TestRunBoundedBrowserInitWatchdog(t *testing.T) {
	release := make(chan struct{})
	start := time.Now()
	err := runBoundedBrowserInit(context.Background(), 20*time.Millisecond, func() error {
		<-release
		return nil
	})
	close(release)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("slow browser init not bounded: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("browser startup watchdog not bounded: %s", elapsed)
	}
	sentinel := errors.New("init failed")
	if err := runBoundedBrowserInit(context.Background(), time.Second, func() error { return sentinel }); !errors.Is(err, sentinel) {
		t.Fatalf("fast init error not preserved: %v", err)
	}
}

func TestGUIObserverTerminalIdentityAndPOSTCorrelation(t *testing.T) {
	expectedURL := "http://127.0.0.1:8080/challenges/demo"
	expectedWS := "ws://127.0.0.1:8080/api/challenges/demo/terminal"
	endpoint := "http://127.0.0.1:8080/api/challenges/demo/verify"
	t.Run("disconnect during verify wait", func(t *testing.T) {
		guard := newMediaGuard(expectedURL, []string{"allowed line"}, nil)
		observer := newGUIObserver(expectedURL, expectedWS, guard)
		observerTestEvents(observer, "socket-1")
		if err := observer.TerminalIntegrityError(); err != nil {
			t.Fatalf("accepted socket unhealthy: %v", err)
		}
		result := make(chan error, 1)
		go func() {
			_, _, err := waitForFinishedPOST(context.Background(), observer, endpoint, observer.NextRequestOrder(), time.Second)
			result <- err
		}()
		time.Sleep(20 * time.Millisecond)
		observer.HandleEvent(&network.EventWebSocketClosed{RequestID: "socket-1"})
		select {
		case err := <-result:
			if err == nil || !strings.Contains(err.Error(), "terminal_disconnected") {
				t.Fatalf("disconnect during verify not rejected: %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("verify wait did not stop after disconnect")
		}
		if guard.Eligible() || guard.Reason() != "terminal_disconnected" {
			t.Fatalf("disconnect media guard reason=%q eligible=%v", guard.Reason(), guard.Eligible())
		}
	})
	t.Run("socket replacement detected", func(t *testing.T) {
		guard := newMediaGuard(expectedURL, []string{"allowed line"}, nil)
		observer := newGUIObserver(expectedURL, expectedWS, guard)
		observerTestEvents(observer, "socket-1")
		observer.HandleEvent(&network.EventWebSocketCreated{RequestID: "socket-2", URL: expectedWS})
		observerTestEvents(observer, "socket-2")
		err := observer.TerminalIntegrityError()
		if err == nil || err.Error() != "terminal_replaced" {
			t.Fatalf("socket replacement not detected: %v", err)
		}
		if guard.Eligible() {
			t.Fatal("socket replacement left media eligible")
		}
	})
	t.Run("already in-flight POST finishing after click is excluded", func(t *testing.T) {
		guard := newMediaGuard(expectedURL, []string{"allowed line"}, nil)
		observer := newGUIObserver(expectedURL, expectedWS, guard)
		observerTestEvents(observer, "socket-1")
		observer.HandleEvent(&network.EventRequestWillBeSent{
			RequestID: "in-flight",
			Request:   &network.Request{Method: "POST", URL: endpoint},
		})
		boundary := observer.NextRequestOrder()
		observer.HandleEvent(&network.EventLoadingFinished{RequestID: "in-flight"})
		if _, _, ok := observer.FindFinishedPOSTExact(endpoint, boundary); ok {
			t.Fatal("pre-click in-flight POST accepted")
		}
		observer.HandleEvent(&network.EventRequestWillBeSent{
			RequestID: "after-click",
			Request:   &network.Request{Method: "POST", URL: endpoint},
		})
		observer.HandleEvent(&network.EventResponseReceived{
			RequestID: "after-click",
			Response:  &network.Response{URL: endpoint, Status: 200},
		})
		observer.HandleEvent(&network.EventLoadingFinished{RequestID: "after-click"})
		id, status, ok := observer.FindFinishedPOSTExact(endpoint, boundary)
		if !ok || id != "after-click" || status != 200 {
			t.Fatalf("post-click POST not found: id=%q status=%d ok=%v", id, status, ok)
		}
	})
	t.Run("unrelated endpoint with same suffix rejected", func(t *testing.T) {
		guard := newMediaGuard(expectedURL, []string{"allowed line"}, nil)
		observer := newGUIObserver(expectedURL, expectedWS, guard)
		observerTestEvents(observer, "socket-1")
		boundary := observer.NextRequestOrder()
		observer.HandleEvent(&network.EventRequestWillBeSent{
			RequestID: "other",
			Request:   &network.Request{Method: "POST", URL: "http://127.0.0.1:8080/api/challenges/other/verify"},
		})
		observer.HandleEvent(&network.EventLoadingFinished{RequestID: "other"})
		if _, _, ok := observer.FindFinishedPOSTExact(endpoint, boundary); ok {
			t.Fatal("unrelated endpoint matched by suffix")
		}
	})
}

func TestScreencastAckLifecycleConcurrentStopAndLateFrames(t *testing.T) {
	t.Run("concurrent acks and stop use explicit barriers", func(t *testing.T) {
		state := newScreencastAckState(64)
		var acks atomic.Int64
		firstAck := make(chan struct{})
		var firstOnce sync.Once
		go state.run(context.Background(), func(context.Context, int64) {
			firstOnce.Do(func() { close(firstAck) })
			acks.Add(1)
		})
		startWorkers := make(chan struct{})
		var wg sync.WaitGroup
		for worker := 0; worker < 8; worker++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-startWorkers
				for i := 0; i < 200; i++ {
					state.Ack(int64(i))
				}
			}()
		}
		close(startWorkers)
		select {
		case <-firstAck:
		case <-time.After(time.Second):
			t.Fatal("ack loop did not process an acknowledgement")
		}
		stopDone := make(chan bool, 1)
		go func() { stopDone <- state.Stop(time.Second) }()
		select {
		case <-state.stopCh:
		case <-time.After(time.Second):
			t.Fatal("stop barrier was not signaled")
		}
		wg.Wait()
		select {
		case stopped := <-stopDone:
			if !stopped {
				t.Fatal("ack loop did not stop within bound")
			}
		case <-time.After(time.Second):
			t.Fatal("stop did not complete after workers finished")
		}
		afterStop := acks.Load()
		for i := 0; i < 100; i++ {
			state.Ack(int64(i))
		}
		if acks.Load() != afterStop {
			t.Fatalf("late acks processed after stop: before=%d after=%d", afterStop, acks.Load())
		}
	})

	t.Run("saturated queue and blocked callback shutdown are bounded", func(t *testing.T) {
		saturated := newScreencastAckState(1)
		entered := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		go saturated.run(context.Background(), func(context.Context, int64) {
			once.Do(func() { close(entered) })
			<-release
		})
		saturated.Ack(1)
		saturated.Ack(2)
		saturated.Ack(3)
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("ack callback did not start")
		}
		stopDone := make(chan bool, 1)
		go func() { stopDone <- saturated.Stop(time.Second) }()
		select {
		case <-saturated.stopCh:
		case <-time.After(time.Second):
			t.Fatal("stop barrier was not signaled")
		}
		select {
		case stopped := <-stopDone:
			t.Fatalf("stop returned before blocked callback was released: %v", stopped)
		default:
		}
		close(release)
		select {
		case stopped := <-stopDone:
			if !stopped {
				t.Fatal("ack loop did not finish after release")
			}
		case <-time.After(time.Second):
			t.Fatal("ack loop did not finish after release")
		}
	})
}

func TestGUIObserverInputValidationAndMarkers(t *testing.T) {
	if err := validateObservedInput("kubectl get pods\r", "kubectl get pods\r"); err != nil {
		t.Fatalf("exact input rejected: %v", err)
	}
	if err := validateObservedInput("kubectl get pods\r", "kubectl get"); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("missing input error=%v", err)
	}
	if err := validateObservedInput("kubectl get pods\r", "kubectl get pods\rkubectl get pods\r"); err == nil || !strings.Contains(err.Error(), "mismatch") {
		t.Fatalf("duplicate input error=%v", err)
	}
	if err := validateObservedInput("abc", "abcd"); err == nil {
		t.Fatal("extra duplicate input accepted")
	}

	marker := "CKTRAIN_STATUS_abc123="
	lines := []string{
		`printf 'CKT%s=%s\n' RAIN_STATUS_abc123 "$?"`,
		"",
		"CKTRAIN_STATUS_abc123=0",
		"ck-train>",
	}
	code, ok := findStatusProbeExit(lines, marker)
	if !ok || code != 0 {
		t.Fatalf("emitted marker not found: code=%d ok=%v", code, ok)
	}
	echoOnly := []string{`printf 'CKT%s=%s\n' RAIN_STATUS_abc123 "$?"`, "ck-train>"}
	if _, ok := findStatusProbeExit(echoOnly, marker); ok {
		t.Fatal("echoed input mistaken for emitted marker")
	}
	nonzero := []string{"CKTRAIN_STATUS_abc123=2"}
	if code, ok := findStatusProbeExit(nonzero, marker); !ok || code != 2 {
		t.Fatalf("nonzero status not parsed: code=%d ok=%v", code, ok)
	}
}

func TestTerminalSnapshotWrappedEchoAndFreshPrompt(t *testing.T) {
	previous := terminalSnapshot{
		Lines: []terminalLine{
			{Text: "[ck-train] Verbunden."},
			{Text: "ck-train>"},
		},
		PromptCount:     1,
		LastPromptIndex: 1,
	}
	if previous.FreshAfter(previous) {
		t.Fatal("unchanged snapshot considered fresh")
	}
	updated := terminalSnapshot{
		Lines: []terminalLine{
			{Text: "[ck-train] Verbunden."},
			{Text: "ck-train>"},
			{Text: "kubectl patch deployment demo --type=json -p=", Wrapped: false},
			{Text: `'[{"op":"replace"}]'`, Wrapped: true},
			{Text: "ck-train>"},
		},
		PromptCount:     2,
		LastPromptIndex: 4,
	}
	if !updated.FreshAfter(previous) {
		t.Fatal("new prompt not considered fresh")
	}
	logical := updated.LogicalLines()
	if len(logical) < 3 || !strings.Contains(logical[2], `'[{"op":"replace"}]'`) {
		t.Fatalf("wrapped echo not joined: %v", logical)
	}
	echoSnapshot := terminalSnapshot{Lines: []terminalLine{
		{Text: `printf 'CKT%s=%s\n' RAIN_STATUS_abc "$?"`},
		{Text: "ck-train>"},
	}}
	if echoSnapshot.HasExactMarker("CKTRAIN_STATUS_abc=0") {
		t.Fatal("echoed probe input matched emitted marker")
	}
	emitted := terminalSnapshot{Lines: []terminalLine{{Text: "CKTRAIN_STATUS_abc=0"}}}
	if !emitted.HasExactMarker("CKTRAIN_STATUS_abc=0") {
		t.Fatal("emitted marker not detected")
	}
	// LastNonEmpty must ignore trailing blank lines.
	trailing := terminalSnapshot{Lines: []terminalLine{{Text: "ck-train>"}, {Text: ""}}}
	if trailing.LastNonEmpty() != "ck-train>" {
		t.Fatalf("LastNonEmpty=%q", trailing.LastNonEmpty())
	}
}

func TestValidateRenderedVerificationGenericCountsAndFreshness(t *testing.T) {
	response := verifyResponse{
		OK:     true,
		Solved: false,
		Results: []verifyResult{
			{ID: "ns", Type: "resource_exists", Message: "Namespace da.", Passed: true},
			{ID: "deploy", Type: "resource_exists", Message: "Deployment fehlt.", Passed: false, Detail: "Deployment/demo fehlt"},
		},
	}
	state := renderedVerificationState{
		StatusClass: "status-warning",
		StatusText:  "Nicht alle Checks sind bestanden.",
		Rows: []renderedRow{
			{Class: "pass", Text: "Namespace da."},
			{Class: "fail", Text: "Deployment fehlt.Deployment/demo fehlt"},
		},
	}
	if err := validateRenderedVerification(state, response); err != nil {
		t.Fatalf("generic two-check render rejected: %v", err)
	}
	staleStatus := state
	staleStatus.OldStatusPresent = true
	if err := validateRenderedVerification(staleStatus, response); err == nil || !strings.Contains(err.Error(), "stale_status") {
		t.Fatalf("stale status node accepted: %v", err)
	}
	staleResult := state
	staleResult.OldResultPresent = true
	if err := validateRenderedVerification(staleResult, response); err == nil || !strings.Contains(err.Error(), "stale_result") {
		t.Fatalf("stale result node accepted: %v", err)
	}
	extraRow := state
	extraRow.Rows = append(append([]renderedRow(nil), state.Rows...), renderedRow{Class: "fail", Text: "extra"})
	if err := validateRenderedVerification(extraRow, response); err == nil {
		t.Fatal("row count mismatch accepted")
	}
	wrongClass := state
	wrongClass.Rows = append([]renderedRow(nil), state.Rows...)
	wrongClass.Rows[1].Class = "pass"
	if err := validateRenderedVerification(wrongClass, response); err == nil {
		t.Fatal("row class mismatch accepted")
	}
	wrongDetail := state
	wrongDetail.Rows = append([]renderedRow(nil), state.Rows...)
	wrongDetail.Rows[1].Text = "Deployment fehlt."
	if err := validateRenderedVerification(wrongDetail, response); err == nil {
		t.Fatal("missing detail accepted")
	}
	wrongStatus := state
	wrongStatus.StatusText = "Alle Checks bestanden."
	if err := validateRenderedVerification(wrongStatus, response); err == nil {
		t.Fatal("status text mismatch accepted")
	}
	solved := verifyResponse{
		OK:     true,
		Solved: true,
		Results: []verifyResult{
			{ID: "ns", Type: "resource_exists", Message: "Namespace da.", Passed: true},
		},
	}
	solvedState := renderedVerificationState{
		StatusClass: "status-success",
		StatusText:  "Alle Checks bestanden.",
		Rows:        []renderedRow{{Class: "pass", Text: "Namespace da."}},
	}
	if err := validateRenderedVerification(solvedState, solved); err != nil {
		t.Fatalf("generic one-check solved render rejected: %v", err)
	}
	failedSolved := solvedState
	failedSolved.Rows = []renderedRow{{Class: "fail", Text: "Namespace da."}}
	if err := validateRenderedVerification(failedSolved, solved); err == nil {
		t.Fatal("solved response with failing row accepted")
	}
}

func TestGUIMediaGuardAllowsFixtureAndVerifierText(t *testing.T) {
	env := channelEnv{
		ChallengeTitle:   "Basis-Workload",
		ChallengeSummary: "Erstelle ein Deployment.",
		Instructions:     []string{"Verwende den Namespace demo."},
		ExpectedChecks: []challenges.Check{
			{ID: "ns", Type: "resource_exists", Message: "Namespace demo existiert.", Resource: challenges.ResourceRef{APIVersion: "v1", Kind: "Namespace", Name: "demo"}},
			{ID: "deploy", Type: "deployment_available", Message: "Alle Replikate sind verfuegbar.", MinAvailable: 3, Resource: challenges.ResourceRef{APIVersion: "apps/v1", Kind: "Deployment", Name: "demo"}},
		},
		Commands: []command{
			{ExpandedText: "kubectl create deployment demo --image=busybox:1.36 -n demo", Argv: []string{"create", "deployment", "demo", "--image=busybox:1.36", "-n", "demo"}},
			{ExpandedText: "kubectl expose deployment demo --name=demo --port=80 --target-port=80 -n demo", Argv: []string{"expose", "deployment", "demo", "--name=demo", "--port=80", "--target-port=80", "-n", "demo"}},
		},
	}
	guard := buildMediaGuard("http://127.0.0.1:8080/challenges/demo", env)
	guard.ObserveNavigation("http://127.0.0.1:8080/challenges/demo", 200)
	for _, line := range []string{
		"Basis-Workload",
		"Erstelle ein Deployment.",
		"Verwende den Namespace demo.",
		"Namespace demo existiert.",
		"Alle Replikate sind verfuegbar.",
		"verfuegbare Replikate: 1, erwartet mindestens 3",
		"Deployment/demo fehlt",
		"deployment.apps/demo created",
		"service/demo exposed",
		"CKTRAIN_STATUS_abc=0",
		"kubectl create deployment demo --image=busybox:1.36 -n demo",
	} {
		guard.ObserveVisibleLine(line)
	}
	if !guard.Eligible() {
		t.Fatalf("expected GUI visible fixture/verifier text eligible: %s", guard.Reason())
	}
	guard.ObserveVisibleLine("SENTINEL_TRANSIENT_OUTPUT")
	if guard.Eligible() || guard.Reason() != "sensitive_content" {
		t.Fatalf("sensitive output not rejected: eligible=%v reason=%q", guard.Eligible(), guard.Reason())
	}
}

func TestGUIMediaGuardAllowsGetDeploymentImageOutput(t *testing.T) {
	const (
		expectedURL = "http://127.0.0.1:8080/challenges/broken-image"
		namespace   = "ck-train-e2e-broken-image"
		imageLine   = "nginx:1.27-cktrain-missing"
	)
	validCommands, err := validateCommandTable([]string{
		"command",
		"kubectl get deployment web -n {{namespace}} --output='" + getDeploymentImageOutput + "'",
	}, namespace)
	if err != nil {
		t.Fatalf("valid get deployment command rejected: %v", err)
	}
	validCommand := validCommands[0]
	env := channelEnv{Commands: []command{validCommand}}

	t.Run("allowed command output lines admit only the IMAGE header", func(t *testing.T) {
		allowed, trusted := allowedCommandOutputLines([]command{validCommand})
		if !reflect.DeepEqual(allowed, []string{"IMAGE"}) {
			t.Fatalf("allowed=%#v", allowed)
		}
		if len(trusted) != 0 {
			t.Fatalf("trusted=%#v", trusted)
		}
	})

	t.Run("visible text admits only the IMAGE header", func(t *testing.T) {
		guard := buildMediaGuard(expectedURL, env)
		guard.ObserveNavigation(expectedURL, 200)
		guard.ObserveVisibleLine("ck-train>")
		guard.ObserveVisibleLine("IMAGE")
		if !guard.Eligible() {
			t.Fatalf("expected IMAGE header eligible: %s", guard.Reason())
		}
		for _, line := range []string{
			imageLine,
			"nginx:1.27",
			"registry.k8s.io/pause:3.9",
			"myimage:v1",
			"alice:example123",
			"alice:Example123",
			"localhost:8080",
		} {
			rejected := buildMediaGuard(expectedURL, env)
			rejected.ObserveNavigation(expectedURL, 200)
			rejected.ObserveVisibleLine("ck-train>")
			rejected.ObserveVisibleLine(line)
			if rejected.Eligible() || rejected.Reason() != "unknown_visible_text" {
				t.Fatalf("line %q admitted without fixture allowance: eligible=%v reason=%q", line, rejected.Eligible(), rejected.Reason())
			}
		}
	})

	t.Run("pty observer admits only CRLF IMAGE header", func(t *testing.T) {
		guard := buildMediaGuard(expectedURL, env)
		guard.ObserveNavigation(expectedURL, 200)
		guard.ObserveVisibleLine("ck-train>")
		guard.ObservePTYBinary([]byte("IMAGE\r\n"))
		guard.FinishPTY()
		if !guard.Eligible() {
			t.Fatalf("expected PTY IMAGE header eligible: %s", guard.Reason())
		}
		rejected := buildMediaGuard(expectedURL, env)
		rejected.ObserveNavigation(expectedURL, 200)
		rejected.ObserveVisibleLine("ck-train>")
		rejected.ObservePTYBinary([]byte("IMAGE\r\n" + imageLine + "\r\n"))
		rejected.FinishPTY()
		if rejected.Eligible() || rejected.Reason() != "unknown_visible_text" {
			t.Fatalf("PTY image line admitted: eligible=%v reason=%q", rejected.Eligible(), rejected.Reason())
		}
	})

	t.Run("container image check value is admitted exactly", func(t *testing.T) {
		fixtureEnv := channelEnv{ExpectedChecks: []challenges.Check{
			{ID: "image", Type: "container_image", Value: "nginx:123"},
		}}
		guard := buildMediaGuard(expectedURL, fixtureEnv)
		guard.ObserveNavigation(expectedURL, 200)
		guard.ObserveVisibleLine("ck-train>")
		guard.ObserveVisibleLine("nginx:123")
		if !guard.Eligible() {
			t.Fatalf("expected fixture image eligible: %s", guard.Reason())
		}
		rejected := buildMediaGuard(expectedURL, fixtureEnv)
		rejected.ObserveNavigation(expectedURL, 200)
		rejected.ObserveVisibleLine("ck-train>")
		rejected.ObserveVisibleLine("nginx:456")
		if rejected.Eligible() || rejected.Reason() != "unknown_visible_text" {
			t.Fatalf("other image admitted: eligible=%v reason=%q", rejected.Eligible(), rejected.Reason())
		}
	})

	t.Run("image text remains subject to sensitive content check", func(t *testing.T) {
		guard := buildMediaGuard(expectedURL, env)
		guard.ObserveNavigation(expectedURL, 200)
		guard.ObserveVisibleLine("ck-train>")
		guard.ObserveVisibleLine("secret:1.0")
		if guard.Eligible() || guard.Reason() != "sensitive_content" {
			t.Fatalf("sensitive image line admitted: eligible=%v reason=%q", guard.Eligible(), guard.Reason())
		}
	})

	t.Run("non-image text stays rejected", func(t *testing.T) {
		for _, line := range []string{
			"nginx",
			"broken image reference",
			"Image nginx:1.27",
			"alice:example123",
			"alice:Example123",
			"localhost:8080",
		} {
			guard := buildMediaGuard(expectedURL, env)
			guard.ObserveNavigation(expectedURL, 200)
			guard.ObserveVisibleLine("ck-train>")
			guard.ObserveVisibleLine(line)
			if guard.Eligible() || guard.Reason() != "unknown_visible_text" {
				t.Fatalf("line %q admitted: eligible=%v reason=%q", line, guard.Eligible(), guard.Reason())
			}
		}
	})

	t.Run("image lines stay rejected without a valid get deployment command", func(t *testing.T) {
		for _, line := range []string{imageLine, "alice:example123", "localhost:8080"} {
			guard := buildMediaGuard(expectedURL, channelEnv{})
			guard.ObserveNavigation(expectedURL, 200)
			guard.ObserveVisibleLine("ck-train>")
			guard.ObserveVisibleLine(line)
			if guard.Eligible() || guard.Reason() != "unknown_visible_text" {
				t.Fatalf("line %q admitted without command: eligible=%v reason=%q", line, guard.Eligible(), guard.Reason())
			}
		}
	})

	rejectedCommands := []struct {
		name string
		cmd  command
	}{
		{
			name: "missing output flag",
			cmd:  command{Argv: []string{"get", "deployment", "web", "-n", namespace}},
		},
		{
			name: "wrong output flag",
			cmd:  command{Argv: []string{"get", "deployment", "web", "-n", namespace, "--output=custom-columns=NAME:.metadata.name"}},
		},
		{
			name: "extra flag",
			cmd:  command{Argv: []string{"get", "deployment", "web", "-n", namespace, "--output=" + getDeploymentImageOutput, "--dry-run=client"}},
		},
		{
			name: "missing deployment name",
			cmd:  command{Argv: []string{"get", "deployment", "-n", namespace, "--output=" + getDeploymentImageOutput}},
		},
		{
			name: "extra positional",
			cmd:  command{Argv: []string{"get", "deployment", "web", "extra", "-n", namespace, "--output=" + getDeploymentImageOutput}},
		},
		{
			name: "unsafe deployment name",
			cmd:  command{Argv: []string{"get", "deployment", "bad;name", "-n", namespace, "--output=" + getDeploymentImageOutput}},
		},
		{
			name: "non-DNS deployment name",
			cmd:  command{Argv: []string{"get", "deployment", "Bad_Name", "-n", namespace, "--output=" + getDeploymentImageOutput}},
		},
		{
			name: "missing namespace flag",
			cmd:  command{Argv: []string{"get", "deployment", "web", "--output=" + getDeploymentImageOutput}},
		},
		{
			name: "invalid namespace flag",
			cmd:  command{Argv: []string{"get", "deployment", "web", "-n", "Bad_Namespace", "--output=" + getDeploymentImageOutput}},
		},
	}
	for _, tc := range rejectedCommands {
		t.Run(tc.name, func(t *testing.T) {
			allowed, trusted := allowedCommandOutputLines([]command{tc.cmd})
			if len(allowed) != 0 || len(trusted) != 0 {
				t.Fatalf("allowed=%#v trusted=%#v", allowed, trusted)
			}
			for _, line := range []string{"IMAGE", imageLine} {
				guard := buildMediaGuard(expectedURL, channelEnv{Commands: []command{tc.cmd}})
				guard.ObserveNavigation(expectedURL, 200)
				guard.ObserveVisibleLine("ck-train>")
				guard.ObserveVisibleLine(line)
				if guard.Eligible() || guard.Reason() != "unknown_visible_text" {
					t.Fatalf("line %q admitted: eligible=%v reason=%q", line, guard.Eligible(), guard.Reason())
				}
			}
		})
	}
}

func TestGUIMediaGuardAllowsRBACCommandOutputLines(t *testing.T) {
	const (
		expectedURL = "http://127.0.0.1:8080/challenges/rbac"
		namespace   = "ck-train-e2e-rbac"
		roleLine    = "role.rbac.authorization.k8s.io/deployment-reader created"
		bindingLine = "rolebinding.rbac.authorization.k8s.io/deployment-reader-binding created"
	)
	roleCommand := command{
		ExpandedText: "kubectl create role deployment-reader --verb=get,list,watch --resource=deployments.apps -n " + namespace,
		Argv:         []string{"create", "role", "deployment-reader", "--verb=get,list,watch", "--resource=deployments.apps", "-n", namespace},
	}
	bindingCommand := command{
		ExpandedText: "kubectl create rolebinding deployment-reader-binding --role=deployment-reader --serviceaccount=" + namespace + ":ci-runner -n " + namespace,
		Argv:         []string{"create", "rolebinding", "deployment-reader-binding", "--role=deployment-reader", "--serviceaccount=" + namespace + ":ci-runner", "-n", namespace},
	}
	env := channelEnv{Commands: []command{roleCommand, bindingCommand}}

	t.Run("visible text admits success lines", func(t *testing.T) {
		guard := buildMediaGuard(expectedURL, env)
		guard.ObserveNavigation(expectedURL, 200)
		guard.ObserveVisibleLine("ck-train>")
		guard.ObserveVisibleLine(roleLine)
		guard.ObserveVisibleLine(bindingLine)
		if !guard.Eligible() {
			t.Fatalf("expected RBAC success lines eligible: %s", guard.Reason())
		}
	})

	t.Run("pty observer admits CRLF success lines", func(t *testing.T) {
		guard := buildMediaGuard(expectedURL, env)
		guard.ObserveNavigation(expectedURL, 200)
		guard.ObserveVisibleLine("ck-train>")
		guard.ObservePTYBinary([]byte(roleLine + "\r\n"))
		guard.ObservePTYBinary([]byte(bindingLine + "\r\n"))
		guard.FinishPTY()
		if !guard.Eligible() {
			t.Fatalf("expected PTY RBAC success lines eligible: %s", guard.Reason())
		}
	})

	rejectedCases := []struct {
		name string
		env  channelEnv
		line string
	}{
		{
			name: "altered resource prefix",
			env:  env,
			line: "role.authorization.k8s.io/deployment-reader created",
		},
		{
			name: "cluster-scoped resource prefix",
			env:  env,
			line: "clusterrole.rbac.authorization.k8s.io/deployment-reader created",
		},
		{
			name: "unsafe role name",
			env: channelEnv{Commands: []command{{
				ExpandedText: "kubectl create role bad:name --verb=get --resource=pods -n " + namespace,
				Argv:         []string{"create", "role", "bad:name", "--verb=get", "--resource=pods", "-n", namespace},
			}}},
			line: "role.rbac.authorization.k8s.io/bad:name created",
		},
		{
			name: "unsafe rolebinding name",
			env: channelEnv{Commands: []command{{
				ExpandedText: "kubectl create rolebinding bad:name --role=deployment-reader --serviceaccount=" + namespace + ":ci-runner -n " + namespace,
				Argv:         []string{"create", "rolebinding", "bad:name", "--role=deployment-reader", "--serviceaccount=" + namespace + ":ci-runner", "-n", namespace},
			}}},
			line: "rolebinding.rbac.authorization.k8s.io/bad:name created",
		},
		{
			name: "unlisted RBAC command family",
			env: channelEnv{Commands: []command{{
				ExpandedText: "kubectl create clusterrole deployment-reader -n " + namespace,
				Argv:         []string{"create", "clusterrole", "deployment-reader", "-n", namespace},
			}}},
			line: "clusterrole.rbac.authorization.k8s.io/deployment-reader created",
		},
	}
	for _, tc := range rejectedCases {
		t.Run(tc.name, func(t *testing.T) {
			guard := buildMediaGuard(expectedURL, tc.env)
			guard.ObserveNavigation(expectedURL, 200)
			guard.ObserveVisibleLine("ck-train>")
			guard.ObserveVisibleLine(tc.line)
			if guard.Eligible() || guard.Reason() != "sensitive_content" {
				t.Fatalf("line %q not rejected: eligible=%v reason=%q", tc.line, guard.Eligible(), guard.Reason())
			}
		})
	}
}

func TestGUIMediaGuardAllowsRBACDenialDetails(t *testing.T) {
	const (
		expectedURL = "http://127.0.0.1:8080/challenges/rbac"
		namespace   = "ck-train-e2e-rbac"
	)
	detail := func(verb, target, resourceNamespace string) string {
		return "ServiceAccount " + namespace + "/ci-runner darf " + verb +
			" nicht auf " + target + " in Namespace " + resourceNamespace
	}
	canICheck := func(id, verb string) challenges.Check {
		return challenges.Check{
			ID:      id,
			Type:    "rbac_can_i",
			Message: "Zugriff " + id + " pruefen.",
			Verb:    verb,
			Subject: &challenges.SubjectRef{Kind: "ServiceAccount", Name: "ci-runner", Namespace: namespace},
			Resource: challenges.ResourceRef{
				APIVersion: "apps/v1",
				Kind:       "Deployment",
				Namespace:  namespace,
			},
		}
	}
	env := channelEnv{
		ExpectedChecks: []challenges.Check{
			canICheck("can-get", "get"),
			canICheck("can-list", "list"),
			canICheck("can-watch", "watch"),
		},
	}

	t.Run("expected denial details admitted", func(t *testing.T) {
		guard := buildMediaGuard(expectedURL, env)
		guard.ObserveNavigation(expectedURL, 200)
		guard.ObserveVisibleLine("ck-train>")
		for _, verb := range []string{"get", "list", "watch"} {
			guard.ObserveVisibleLine(detail(verb, "deployments.apps", namespace))
		}
		if !guard.Eligible() {
			t.Fatalf("expected RBAC denial details eligible: %s", guard.Reason())
		}
	})

	rejectedCases := []struct {
		name string
		env  channelEnv
		line string
	}{
		{
			name: "truncated detail",
			env:  env,
			line: "ServiceAccount " + namespace + "/ci-runner darf get nicht auf deployments.apps",
		},
		{
			name: "mismatched subject namespace",
			env:  env,
			line: "ServiceAccount other/ci-runner darf get nicht auf deployments.apps in Namespace " + namespace,
		},
		{
			name: "mismatched target namespace",
			env:  env,
			line: detail("get", "deployments.apps", "other"),
		},
		{
			name: "mismatched verb",
			env:  env,
			line: detail("delete", "deployments.apps", namespace),
		},
		{
			name: "reason suffix",
			env:  env,
			line: detail("get", "deployments.apps", namespace) + " (Forbidden)",
		},
		{
			name: "resource name suffix when unset",
			env:  env,
			line: detail("get", "deployments.apps/demo", namespace),
		},
	}
	for _, tc := range rejectedCases {
		t.Run(tc.name, func(t *testing.T) {
			guard := buildMediaGuard(expectedURL, tc.env)
			guard.ObserveNavigation(expectedURL, 200)
			guard.ObserveVisibleLine("ck-train>")
			guard.ObserveVisibleLine(tc.line)
			if guard.Eligible() || guard.Reason() != "unknown_visible_text" {
				t.Fatalf("detail %q not rejected: eligible=%v reason=%q", tc.line, guard.Eligible(), guard.Reason())
			}
		})
	}

	t.Run("named resource detail requires name form", func(t *testing.T) {
		named := canICheck("can-get-named", "get")
		named.Resource.Name = "demo"
		namedEnv := channelEnv{ExpectedChecks: []challenges.Check{named}}
		guard := buildMediaGuard(expectedURL, namedEnv)
		guard.ObserveNavigation(expectedURL, 200)
		guard.ObserveVisibleLine("ck-train>")
		guard.ObserveVisibleLine(detail("get", "deployments.apps/demo", namespace))
		if !guard.Eligible() {
			t.Fatalf("named RBAC denial detail rejected: %s", guard.Reason())
		}

		missingName := buildMediaGuard(expectedURL, namedEnv)
		missingName.ObserveNavigation(expectedURL, 200)
		missingName.ObserveVisibleLine("ck-train>")
		missingName.ObserveVisibleLine(detail("get", "deployments.apps", namespace))
		if missingName.Eligible() || missingName.Reason() != "unknown_visible_text" {
			t.Fatalf("unnamed form admitted for named check: eligible=%v reason=%q", missingName.Eligible(), missingName.Reason())
		}
	})

	t.Run("whitespace-only resource name yields unnamed form", func(t *testing.T) {
		whitespace := canICheck("can-get-whitespace", "get")
		whitespace.Resource.Name = "   "
		whitespaceEnv := channelEnv{ExpectedChecks: []challenges.Check{whitespace}}
		guard := buildMediaGuard(expectedURL, whitespaceEnv)
		guard.ObserveNavigation(expectedURL, 200)
		guard.ObserveVisibleLine("ck-train>")
		guard.ObserveVisibleLine(detail("get", "deployments.apps", namespace))
		if !guard.Eligible() {
			t.Fatalf("unnamed RBAC denial detail rejected for whitespace-only resource name: %s", guard.Reason())
		}

		namedWhitespace := buildMediaGuard(expectedURL, whitespaceEnv)
		namedWhitespace.ObserveNavigation(expectedURL, 200)
		namedWhitespace.ObserveVisibleLine("ck-train>")
		namedWhitespace.ObserveVisibleLine(detail("get", "deployments.apps/   ", namespace))
		if namedWhitespace.Eligible() || namedWhitespace.Reason() != "unknown_visible_text" {
			t.Fatalf("whitespace resource name form admitted: eligible=%v reason=%q", namedWhitespace.Eligible(), namedWhitespace.Reason())
		}
	})

	t.Run("other subject or target kinds have no pattern", func(t *testing.T) {
		otherEnv := channelEnv{ExpectedChecks: []challenges.Check{
			{
				ID:      "can-get-user",
				Type:    "rbac_can_i",
				Message: "Zugriff can-get-user pruefen.",
				Verb:    "get",
				Subject: &challenges.SubjectRef{Kind: "User", Name: "alice"},
				Resource: challenges.ResourceRef{
					APIVersion: "apps/v1",
					Kind:       "Deployment",
					Namespace:  namespace,
				},
			},
			{
				ID:      "can-get-configmap",
				Type:    "rbac_can_i",
				Message: "Zugriff can-get-configmap pruefen.",
				Verb:    "get",
				Subject: &challenges.SubjectRef{Kind: "ServiceAccount", Name: "ci-runner", Namespace: namespace},
				Resource: challenges.ResourceRef{
					APIVersion: "v1",
					Kind:       "ConfigMap",
					Namespace:  namespace,
				},
			},
		}}
		for _, line := range []string{
			"User alice darf get nicht auf deployments.apps in Namespace " + namespace,
			detail("get", "configmaps", namespace),
			detail("get", "deployments.apps", namespace),
		} {
			guard := buildMediaGuard(expectedURL, otherEnv)
			guard.ObserveNavigation(expectedURL, 200)
			guard.ObserveVisibleLine("ck-train>")
			guard.ObserveVisibleLine(line)
			if guard.Eligible() || guard.Reason() != "unknown_visible_text" {
				t.Fatalf("detail %q for unlisted shape admitted: eligible=%v reason=%q", line, guard.Eligible(), guard.Reason())
			}
		}
	})
}

func TestGUIMediaGuardRBACTrustBoundary(t *testing.T) {
	const (
		expectedURL = "http://127.0.0.1:8080/challenges/rbac"
		namespace   = "ck-train-e2e-rbac"
		roleLine    = "role.rbac.authorization.k8s.io/deployment-reader created"
	)
	for _, raw := range []string{
		"kubectl create role rbac.authorization.k8s.io/evil --verb=get --resource=pods -n {{namespace}}",
		"kubectl create deployment rbac.authorization.k8s.io/evil --image=busybox:1.36 -n {{namespace}}",
	} {
		if _, err := validateCommandTable([]string{"command", raw}, namespace); err == nil {
			t.Fatalf("command with embedded rbac.authorization.k8s.io/ name unexpectedly accepted: %q", raw)
		}
	}
	env := channelEnv{Commands: []command{{
		ExpandedText: "kubectl create role deployment-reader --verb=get --resource=pods -n " + namespace,
		Argv:         []string{"create", "role", "deployment-reader", "--verb=get", "--resource=pods", "-n", namespace},
	}}}
	for _, line := range []string{
		"rbac.authorization.k8s.io/deployment-reader",
		"role.rbac.authorization.k8s.io/other created",
		"role.rbac.authorization.k8s.io/deployment-reader created (extra)",
	} {
		guard := buildMediaGuard(expectedURL, env)
		guard.ObserveNavigation(expectedURL, 200)
		guard.ObserveVisibleLine("ck-train>")
		guard.ObserveVisibleLine(line)
		if guard.Eligible() || guard.Reason() != "sensitive_content" {
			t.Fatalf("line %q not rejected as sensitive: eligible=%v reason=%q", line, guard.Eligible(), guard.Reason())
		}
	}
	guard := buildMediaGuard(expectedURL, env)
	guard.ObserveNavigation(expectedURL, 200)
	guard.ObserveVisibleLine("ck-train>")
	guard.ObserveVisibleLine(roleLine)
	if !guard.Eligible() {
		t.Fatalf("exact trusted RBAC success line rejected: %s", guard.Reason())
	}
	if _, ok := guard.trustedLines[roleLine]; !ok {
		t.Fatal("exact RBAC success line not registered as trusted")
	}
}

func TestGUIMediaGuardRBACTrustDerivedByCommandFamily(t *testing.T) {
	const (
		expectedURL = "http://127.0.0.1:8080/challenges/rbac"
		namespace   = "ck-train-e2e-rbac"
		markerName  = "rbac.authorization.k8s.io/evil"
	)
	longName := strings.Repeat("a", 50) + "." + strings.Repeat("b", 40)

	t.Run("embedded marker in create deployment stays ordinary", func(t *testing.T) {
		line := "deployment.apps/" + markerName + " created"
		env := channelEnv{Commands: []command{{
			ExpandedText: "kubectl create deployment " + markerName + " --image=busybox:1.36 -n " + namespace,
			Argv:         []string{"create", "deployment", markerName, "--image=busybox:1.36", "-n", namespace},
		}}}
		guard := buildMediaGuard(expectedURL, env)
		if _, trusted := guard.trustedLines[line]; trusted {
			t.Fatalf("deployment output line with embedded marker was trusted: %q", line)
		}
		if _, ok := guard.allowedLines[line]; !ok {
			t.Fatalf("deployment output line missing from ordinary allowlist: %q", line)
		}
		guard.ObserveNavigation(expectedURL, 200)
		guard.ObserveVisibleLine("ck-train>")
		guard.ObserveVisibleLine(line)
		if guard.Eligible() || guard.Reason() != "sensitive_content" {
			t.Fatalf("ordinary deployment line bypassed sensitive check: eligible=%v reason=%q", guard.Eligible(), guard.Reason())
		}
	})

	for _, tc := range []struct {
		name string
		argv []string
		line string
	}{
		{
			name: "embedded marker in create role name",
			argv: []string{"create", "role", markerName, "--verb=get", "--resource=pods", "-n", namespace},
			line: "role.rbac.authorization.k8s.io/" + markerName + " created",
		},
		{
			name: "embedded marker in create rolebinding name",
			argv: []string{"create", "rolebinding", markerName, "--role=deployment-reader", "--serviceaccount=" + namespace + ":ci-runner", "-n", namespace},
			line: "rolebinding.rbac.authorization.k8s.io/" + markerName + " created",
		},
		{
			name: "overlong create role name",
			argv: []string{"create", "role", longName, "--verb=get", "--resource=pods", "-n", namespace},
			line: "role.rbac.authorization.k8s.io/" + longName + " created",
		},
		{
			name: "overlong create rolebinding name",
			argv: []string{"create", "rolebinding", longName, "--role=deployment-reader", "--serviceaccount=" + namespace + ":ci-runner", "-n", namespace},
			line: "rolebinding.rbac.authorization.k8s.io/" + longName + " created",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			guard := buildMediaGuard(expectedURL, channelEnv{Commands: []command{{Argv: tc.argv}}})
			if _, trusted := guard.trustedLines[tc.line]; trusted {
				t.Fatalf("unscreened RBAC output line was trusted: %q", tc.line)
			}
			if _, ok := guard.allowedLines[tc.line]; ok {
				t.Fatalf("unscreened RBAC output line was allowed: %q", tc.line)
			}
			guard.ObserveNavigation(expectedURL, 200)
			guard.ObserveVisibleLine("ck-train>")
			guard.ObserveVisibleLine(tc.line)
			if guard.Eligible() || guard.Reason() != "sensitive_content" {
				t.Fatalf("unscreened RBAC line bypassed sensitive check: eligible=%v reason=%q", guard.Eligible(), guard.Reason())
			}
		})
	}

	t.Run("legitimate RBAC success lines stay trusted", func(t *testing.T) {
		env := channelEnv{Commands: []command{
			{
				ExpandedText: "kubectl create role deployment-reader --verb=get,list,watch --resource=deployments.apps -n " + namespace,
				Argv:         []string{"create", "role", "deployment-reader", "--verb=get,list,watch", "--resource=deployments.apps", "-n", namespace},
			},
			{
				ExpandedText: "kubectl create rolebinding deployment-reader-binding --role=deployment-reader --serviceaccount=" + namespace + ":ci-runner -n " + namespace,
				Argv:         []string{"create", "rolebinding", "deployment-reader-binding", "--role=deployment-reader", "--serviceaccount=" + namespace + ":ci-runner", "-n", namespace},
			},
		}}
		guard := buildMediaGuard(expectedURL, env)
		for _, line := range []string{
			"role.rbac.authorization.k8s.io/deployment-reader created",
			"rolebinding.rbac.authorization.k8s.io/deployment-reader-binding created",
		} {
			if _, ok := guard.trustedLines[line]; !ok {
				t.Fatalf("legitimate RBAC success line not trusted: %q", line)
			}
		}
	})
}

func TestGUIMediaGuardRBACDenialDetailWhitespaceAndNamespaces(t *testing.T) {
	const (
		expectedURL = "http://127.0.0.1:8080/challenges/rbac"
		namespace   = "ck-train-e2e-rbac"
	)
	detail := func(subjectNamespace, resourceNamespace, target string) string {
		return "ServiceAccount " + subjectNamespace + "/ci-runner darf get nicht auf " +
			target + " in Namespace " + resourceNamespace
	}
	canGet := challenges.Check{
		ID:       "can-get",
		Type:     "rbac_can_i",
		Message:  "Zugriff can-get pruefen.",
		Verb:     "get",
		Subject:  &challenges.SubjectRef{Kind: "ServiceAccount", Name: "ci-runner", Namespace: namespace},
		Resource: challenges.ResourceRef{APIVersion: "apps/v1", Kind: "Deployment", Namespace: namespace},
	}
	env := channelEnv{ExpectedChecks: []challenges.Check{canGet}}

	t.Run("surrounding whitespace admitted by line normalization", func(t *testing.T) {
		guard := buildMediaGuard(expectedURL, env)
		guard.ObserveNavigation(expectedURL, 200)
		guard.ObserveVisibleLine("ck-train>")
		guard.ObserveVisibleLine("  " + detail(namespace, namespace, "deployments.apps") + "  ")
		if !guard.Eligible() {
			t.Fatalf("surrounding whitespace rejected: %s", guard.Reason())
		}
	})

	rejectedCases := []struct {
		name string
		env  channelEnv
		line string
	}{
		{
			name: "internal extra whitespace",
			env:  env,
			line: "ServiceAccount " + namespace + "/ci-runner darf  get nicht auf deployments.apps in Namespace " + namespace,
		},
		{
			name: "embedded newline",
			env:  env,
			line: "ServiceAccount " + namespace + "/ci-runner darf get nicht auf\n deployments.apps in Namespace " + namespace,
		},
		{
			name: "subject and target namespaces both differ",
			env:  env,
			line: detail("other-subject", "other-resource", "deployments.apps"),
		},
	}
	for _, tc := range rejectedCases {
		t.Run(tc.name, func(t *testing.T) {
			guard := buildMediaGuard(expectedURL, tc.env)
			guard.ObserveNavigation(expectedURL, 200)
			guard.ObserveVisibleLine("ck-train>")
			guard.ObserveVisibleLine(tc.line)
			if guard.Eligible() || guard.Reason() != "unknown_visible_text" {
				t.Fatalf("detail %q not rejected: eligible=%v reason=%q", tc.line, guard.Eligible(), guard.Reason())
			}
		})
	}

	t.Run("check with differing namespaces requires exact pair", func(t *testing.T) {
		different := canGet
		different.Resource.Namespace = "other-resource"
		differentEnv := channelEnv{ExpectedChecks: []challenges.Check{different}}
		for _, line := range []string{
			detail(namespace, namespace, "deployments.apps"),
			detail("other-subject", "other-resource", "deployments.apps"),
		} {
			guard := buildMediaGuard(expectedURL, differentEnv)
			guard.ObserveNavigation(expectedURL, 200)
			guard.ObserveVisibleLine("ck-train>")
			guard.ObserveVisibleLine(line)
			if guard.Eligible() || guard.Reason() != "unknown_visible_text" {
				t.Fatalf("mismatched detail %q admitted: eligible=%v reason=%q", line, guard.Eligible(), guard.Reason())
			}
		}
		guard := buildMediaGuard(expectedURL, differentEnv)
		guard.ObserveNavigation(expectedURL, 200)
		guard.ObserveVisibleLine("ck-train>")
		guard.ObserveVisibleLine(detail(namespace, "other-resource", "deployments.apps"))
		if !guard.Eligible() {
			t.Fatalf("exact differing-namespace detail rejected: %s", guard.Reason())
		}
	})

	t.Run("resource name is escaped in the pattern", func(t *testing.T) {
		named := canGet
		named.Resource.Name = "demo.v1"
		namedEnv := channelEnv{ExpectedChecks: []challenges.Check{named}}
		guard := buildMediaGuard(expectedURL, namedEnv)
		guard.ObserveNavigation(expectedURL, 200)
		guard.ObserveVisibleLine("ck-train>")
		guard.ObserveVisibleLine(detail(namespace, namespace, "deployments.apps/demo.v1"))
		if !guard.Eligible() {
			t.Fatalf("escaped resource name detail rejected: %s", guard.Reason())
		}
		guard = buildMediaGuard(expectedURL, namedEnv)
		guard.ObserveNavigation(expectedURL, 200)
		guard.ObserveVisibleLine("ck-train>")
		guard.ObserveVisibleLine(detail(namespace, namespace, "deployments.apps/demoXv1"))
		if guard.Eligible() || guard.Reason() != "unknown_visible_text" {
			t.Fatalf("unescaped dot matched: eligible=%v reason=%q", guard.Eligible(), guard.Reason())
		}
	})
}

func TestGUIMediaGuardMixedBasicWorkloadAndRBACOutputLines(t *testing.T) {
	const (
		expectedURL = "http://127.0.0.1:8080/challenges/mixed"
		namespace   = "ck-train-e2e-mixed"
	)
	rows := append(syntheticCommandRows(),
		"kubectl create role deployment-reader --verb=get,list,watch --resource=deployments.apps -n {{namespace}}",
		"kubectl create rolebinding deployment-reader-binding --role=deployment-reader --serviceaccount={{namespace}}:ci-runner -n {{namespace}}",
	)
	commands, err := validateCommandTable(rows, namespace)
	if err != nil {
		t.Fatalf("validateCommandTable: %v", err)
	}
	guard := buildMediaGuard(expectedURL, channelEnv{Commands: commands})
	guard.ObserveNavigation(expectedURL, 200)
	guard.ObserveVisibleLine("ck-train>")
	lines := []string{
		"deployment.apps/demo created",
		"deployment.apps/demo patched",
		"service/demo exposed",
		"role.rbac.authorization.k8s.io/deployment-reader created",
		"rolebinding.rbac.authorization.k8s.io/deployment-reader-binding created",
	}
	for _, line := range lines {
		guard.ObserveVisibleLine(line)
	}
	if !guard.Eligible() {
		t.Fatalf("expected mixed basic-workload and RBAC output eligible: %s", guard.Reason())
	}
	for _, line := range lines[3:] {
		if _, ok := guard.trustedLines[line]; !ok {
			t.Fatalf("RBAC success line not trusted: %q", line)
		}
	}
	for _, line := range lines[:3] {
		if _, trusted := guard.trustedLines[line]; trusted {
			t.Fatalf("basic-workload line unexpectedly trusted: %q", line)
		}
		if _, ok := guard.allowedLines[line]; !ok {
			t.Fatalf("ordinary allowlist line missing: %q", line)
		}
	}
}

func materializedGUITestChallenge(t *testing.T, id, newNamespace string, files func(namespace string) map[string]string) *preparedFixture {
	t.Helper()
	root := t.TempDir()
	writeFixtureChallenge(t, root, id, files("exam-basic"))
	plan, err := planFixture(fixtureOptions{ChallengesDir: root, ChallengeID: id, Namespace: newNamespace})
	if err != nil {
		t.Fatalf("planFixture: %v", err)
	}
	prepared, err := plan.materialize(filepath.Join(t.TempDir(), "challenges"))
	if err != nil {
		t.Fatalf("materialize: %v", err)
	}
	return prepared
}

func multilingualGUITestFiles(id string) func(namespace string) map[string]string {
	return func(namespace string) map[string]string {
		return map[string]string{
			"challenge.yaml":         syntheticInlineMultilingualChallengeYAML(id, namespace),
			"setup/namespace.yaml":   "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: " + namespace + "\n",
			"solution/solution.yaml": syntheticSolution,
		}
	}
}

func singleLanguageGUITestFiles(id string) func(namespace string) map[string]string {
	return func(namespace string) map[string]string {
		hintsYAML := "    - title: Hinweis eins\n      file: hints/one.md\n"
		return map[string]string{
			"challenge.yaml":         syntheticHintChallengeYAML(id, namespace, hintsYAML),
			"setup/namespace.yaml":   "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: " + namespace + "\n",
			"solution/solution.yaml": syntheticSolution,
			"hints/one.md":           "Nutze den Namespace " + namespace + ".\n",
		}
	}
}

func untranslatedGUIChallengeFixture() guiLocalizedChallenge {
	return localizedGUIChallenge(challenges.Challenge{
		Metadata: challenges.Metadata{Title: "Titel Basis", TitleI18n: challenges.LocalizedText{"de": "   "}},
		Spec: challenges.Spec{
			Summary:          "Zusammenfassung Basis",
			SummaryI18n:      challenges.LocalizedText{"de": "", "en": " "},
			Instructions:     []string{"Schritt Basis"},
			InstructionsI18n: map[string][]string{"de": {}, "en": {}},
			Hints:            []challenges.Hint{{Title: "Hinweis Basis", TitleI18n: challenges.LocalizedText{"de": " "}}},
			Checks: []challenges.Check{{
				ID:          "check",
				Message:     "Meldung Basis",
				MessageI18n: challenges.LocalizedText{"de": "", "en": "   "},
			}},
		},
	}, guiLocale)
}

func TestLocalizedGUIChallengeSelectsGermanOrEnglishMapText(t *testing.T) {
	const newNamespace = "ck-train-e2e-gui-de"
	multilingual := materializedGUITestChallenge(t, "inline-hints", newNamespace, multilingualGUITestFiles("inline-hints"))
	canonicalChecks := append([]challenges.Check(nil), multilingual.Challenge.Spec.Checks...)
	localized := localizedGUIChallenge(multilingual.Challenge, guiLocale)
	if localized.Title != "Titel "+newNamespace {
		t.Fatalf("localized title = %q", localized.Title)
	}
	if localized.Summary != "Zusammenfassung "+newNamespace+"." {
		t.Fatalf("localized summary = %q", localized.Summary)
	}
	if !reflect.DeepEqual(localized.Instructions, []string{"Anweisung " + newNamespace + "."}) {
		t.Fatalf("localized instructions = %#v", localized.Instructions)
	}
	if !reflect.DeepEqual(localized.HintTitles, []string{"Tipp eins " + newNamespace, "Tipp zwei " + newNamespace}) {
		t.Fatalf("localized hint titles = %#v", localized.HintTitles)
	}
	if len(localized.Checks) != len(canonicalChecks) {
		t.Fatalf("localized checks = %d, want %d", len(localized.Checks), len(canonicalChecks))
	}
	for index, check := range localized.Checks {
		canonical := multilingual.Challenge.Spec.Checks[index]
		if check.Message != canonical.MessageI18n[guiLocale] {
			t.Errorf("localized check %d message = %q, want %q", index, check.Message, canonical.MessageI18n[guiLocale])
		}
		if check.Message == canonical.Message {
			t.Errorf("localized check %d message did not change from English base %q", index, check.Message)
		}
		if check.Resource != canonical.Resource {
			t.Errorf("localized check %d resource = %+v, want materialized %+v", index, check.Resource, canonical.Resource)
		}
	}
	localized.Checks[0].Message = "mutated"
	if !reflect.DeepEqual(multilingual.Challenge.Spec.Checks, canonicalChecks) {
		t.Fatalf("canonical materialized checks were modified: %#v", multilingual.Challenge.Spec.Checks)
	}
	if multilingual.Challenge.Metadata.Title != "Title "+newNamespace {
		t.Fatalf("canonical title = %q, want English base", multilingual.Challenge.Metadata.Title)
	}

	single := materializedGUITestChallenge(t, "single-hints", newNamespace, singleLanguageGUITestFiles("single-hints"))
	singleCanonicalChecks := append([]challenges.Check(nil), single.Challenge.Spec.Checks...)
	singleLocalized := localizedGUIChallenge(single.Challenge, guiLocale)
	if singleLocalized.Title != "Synthetic" {
		t.Fatalf("single-language title = %q", singleLocalized.Title)
	}
	if singleLocalized.Summary != "Work in the "+newNamespace+" namespace." {
		t.Fatalf("single-language summary = %q", singleLocalized.Summary)
	}
	if !reflect.DeepEqual(singleLocalized.Instructions, []string{"Use namespace " + newNamespace + "."}) {
		t.Fatalf("single-language instructions = %#v", singleLocalized.Instructions)
	}
	if !reflect.DeepEqual(singleLocalized.HintTitles, []string{"Hinweis eins"}) {
		t.Fatalf("single-language hint titles = %#v", singleLocalized.HintTitles)
	}
	if len(singleLocalized.Checks) != 1 || singleLocalized.Checks[0].Message != "Namespace "+newNamespace+" existiert." {
		t.Fatalf("single-language checks = %#v", singleLocalized.Checks)
	}
	if !reflect.DeepEqual(single.Challenge.Spec.Checks, singleCanonicalChecks) {
		t.Fatalf("single-language canonical checks were modified: %#v", single.Challenge.Spec.Checks)
	}

	fallback := localizedGUIChallenge(challenges.Challenge{
		Metadata: challenges.Metadata{Title: "Titel Basis", TitleI18n: challenges.LocalizedText{"en": "English title", "de": "   "}},
		Spec: challenges.Spec{
			Summary:          "Zusammenfassung Basis",
			SummaryI18n:      challenges.LocalizedText{"en": "English summary", "de": ""},
			Instructions:     []string{"Schritt Basis"},
			InstructionsI18n: map[string][]string{"de": {}, "en": {"English step"}},
			Hints: []challenges.Hint{{
				Title:     "Hinweis Basis",
				TitleI18n: challenges.LocalizedText{"en": "English hint", "de": " "},
			}},
			Checks: []challenges.Check{{
				ID:          "check",
				Message:     "Meldung Basis",
				MessageI18n: challenges.LocalizedText{"en": "English message", "de": ""},
			}},
		},
	}, guiLocale)
	if fallback.Title != "English title" || fallback.Summary != "English summary" ||
		!reflect.DeepEqual(fallback.Instructions, []string{"English step"}) ||
		!reflect.DeepEqual(fallback.HintTitles, []string{"English hint"}) ||
		len(fallback.Checks) != 1 || fallback.Checks[0].Message != "English message" {
		t.Fatalf("English fallback = %#v", fallback)
	}

	untranslated := untranslatedGUIChallengeFixture()
	if untranslated.Title != "" || untranslated.Summary != "" ||
		len(untranslated.Instructions) != 0 ||
		!reflect.DeepEqual(untranslated.HintTitles, []string{""}) ||
		len(untranslated.Checks) != 1 || untranslated.Checks[0].Message != "" {
		t.Fatalf("untranslated fallback = %#v", untranslated)
	}
}

func TestGUIEmptyLocalizedEnvMediaGuardHasNoFalsePositives(t *testing.T) {
	const expectedURL = "http://127.0.0.1:8080/challenges/empty"
	untranslated := untranslatedGUIChallengeFixture()
	env := channelEnv{
		ChallengeTitle:   untranslated.Title,
		ChallengeSummary: untranslated.Summary,
		Instructions:     untranslated.Instructions,
		HintTitles:       untranslated.HintTitles,
		ExpectedChecks:   untranslated.Checks,
	}
	if env.ChallengeTitle != "" || env.ChallengeSummary != "" || len(env.Instructions) != 0 ||
		!reflect.DeepEqual(env.HintTitles, []string{""}) ||
		len(env.ExpectedChecks) != 1 || env.ExpectedChecks[0].Message != "" {
		t.Fatalf("empty localized env = %#v", env)
	}
	guard := buildMediaGuard(expectedURL, env)
	guard.ObserveNavigation(expectedURL, 200)
	guard.ObserveVisibleLine("ck-train>")
	if !guard.Eligible() {
		t.Fatalf("empty localized env rejected trusted line: %s", guard.Reason())
	}
	guard.ObserveVisibleLine("unrelated output line")
	if guard.Eligible() || guard.Reason() != "unknown_visible_text" {
		t.Fatalf("unexpected line accepted: eligible=%v reason=%q", guard.Eligible(), guard.Reason())
	}
}

func TestGUIMediaGuardAllowsLocalizedMultilingualFixtureText(t *testing.T) {
	const (
		id           = "inline-hints"
		newNamespace = "ck-train-e2e-guard-de"
		expectedURL  = "http://127.0.0.1:8080/challenges/" + id
	)
	prepared := materializedGUITestChallenge(t, id, newNamespace, multilingualGUITestFiles(id))
	localized := localizedGUIChallenge(prepared.Challenge, guiLocale)
	env := channelEnv{
		ChallengeTitle:   localized.Title,
		ChallengeSummary: localized.Summary,
		Instructions:     localized.Instructions,
		HintTitles:       localized.HintTitles,
		ExpectedChecks:   localized.Checks,
	}
	guard := buildMediaGuard(expectedURL, env)
	guard.ObserveNavigation(expectedURL, 200)
	for _, line := range []string{
		"Titel " + newNamespace,
		"Zusammenfassung " + newNamespace + ".",
		"Anweisung " + newNamespace + ".",
		"Tipp eins " + newNamespace,
		"Namespace " + newNamespace + " existiert.",
		"Deployment api existiert in " + newNamespace + ".",
		"Namespace/" + newNamespace + " fehlt",
		"Deployment/api fehlt",
	} {
		guard.ObserveVisibleLine(line)
	}
	if !guard.Eligible() {
		t.Fatalf("expected localized German fixture text eligible: %s", guard.Reason())
	}
	for _, testCase := range []struct {
		name string
		line string
	}{
		{name: "unrelated text", line: "Unrelated visible text"},
		{name: "stale namespace wording", line: "Titel exam-basic"},
		{name: "stale namespace diagnostic", line: "Namespace/exam-basic fehlt"},
		{name: "English-only title", line: "Title " + newNamespace},
		{name: "English-only check message", line: "The " + newNamespace + " namespace exists."},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			rejected := buildMediaGuard(expectedURL, env)
			rejected.ObserveNavigation(expectedURL, 200)
			rejected.ObserveVisibleLine(localized.Title)
			rejected.ObserveVisibleLine(testCase.line)
			if rejected.Eligible() || rejected.Reason() != "unknown_visible_text" {
				t.Fatalf("line %q not rejected: eligible=%v reason=%q", testCase.line, rejected.Eligible(), rejected.Reason())
			}
		})
	}
}

func TestGUIMediaGuardAllowsSingleLanguageFixtureText(t *testing.T) {
	const (
		id           = "single-hints"
		newNamespace = "ck-train-e2e-guard-single"
		expectedURL  = "http://127.0.0.1:8080/challenges/" + id
	)
	prepared := materializedGUITestChallenge(t, id, newNamespace, singleLanguageGUITestFiles(id))
	localized := localizedGUIChallenge(prepared.Challenge, guiLocale)
	env := channelEnv{
		ChallengeTitle:   localized.Title,
		ChallengeSummary: localized.Summary,
		Instructions:     localized.Instructions,
		HintTitles:       localized.HintTitles,
		ExpectedChecks:   localized.Checks,
	}
	guard := buildMediaGuard(expectedURL, env)
	guard.ObserveNavigation(expectedURL, 200)
	for _, line := range []string{
		"Synthetic",
		"Work in the " + newNamespace + " namespace.",
		"Use namespace " + newNamespace + ".",
		"Hinweis eins",
		"Namespace " + newNamespace + " existiert.",
		"Namespace/" + newNamespace + " fehlt",
	} {
		guard.ObserveVisibleLine(line)
	}
	if !guard.Eligible() {
		t.Fatalf("expected single-language fixture text eligible: %s", guard.Reason())
	}
	rejected := buildMediaGuard(expectedURL, env)
	rejected.ObserveNavigation(expectedURL, 200)
	rejected.ObserveVisibleLine(localized.Title)
	rejected.ObserveVisibleLine("Unrelated visible text")
	if rejected.Eligible() || rejected.Reason() != "unknown_visible_text" {
		t.Fatalf("unrelated line not rejected: eligible=%v reason=%q", rejected.Eligible(), rejected.Reason())
	}
}

func TestGUIMediaGuardAllowlistBoundaryLocalizedOnly(t *testing.T) {
	const (
		id           = "inline-hints"
		newNamespace = "ck-train-e2e-allowlist-de"
		expectedURL  = "http://127.0.0.1:8080/challenges/" + id
	)
	prepared := materializedGUITestChallenge(t, id, newNamespace, multilingualGUITestFiles(id))
	canonical := prepared.Challenge
	localized := localizedGUIChallenge(canonical, guiLocale)
	canonicalEnv := channelEnv{
		ChallengeTitle:   canonical.Metadata.Title,
		ChallengeSummary: canonical.Spec.Summary,
		Instructions:     append([]string(nil), canonical.Spec.Instructions...),
		HintTitles:       hintTitles(canonical),
		ExpectedChecks:   append([]challenges.Check(nil), canonical.Spec.Checks...),
	}
	localizedEnv := channelEnv{
		ChallengeTitle:   localized.Title,
		ChallengeSummary: localized.Summary,
		Instructions:     localized.Instructions,
		HintTitles:       localized.HintTitles,
		ExpectedChecks:   localized.Checks,
	}
	canonicalGuard := buildMediaGuard(expectedURL, canonicalEnv)
	localizedGuard := buildMediaGuard(expectedURL, localizedEnv)
	if len(canonicalGuard.allowedLines) != len(localizedGuard.allowedLines) {
		t.Fatalf("allowlist size changed: canonical=%d localized=%d", len(canonicalGuard.allowedLines), len(localizedGuard.allowedLines))
	}
	if len(canonicalGuard.allowedPatterns) != len(localizedGuard.allowedPatterns) {
		t.Fatalf("allowlist pattern count changed: canonical=%d localized=%d", len(canonicalGuard.allowedPatterns), len(localizedGuard.allowedPatterns))
	}
	localeOnly := make(map[string]bool)
	canonicalOnly := make(map[string]bool)
	for line := range localizedGuard.allowedLines {
		if _, ok := canonicalGuard.allowedLines[line]; !ok {
			localeOnly[line] = true
		}
	}
	for line := range canonicalGuard.allowedLines {
		if _, ok := localizedGuard.allowedLines[line]; !ok {
			canonicalOnly[line] = true
		}
	}
	wantLocaleOnly := []string{
		localized.Title,
		localized.Summary,
		localized.Instructions[0],
		localized.HintTitles[0],
		localized.HintTitles[1],
		localized.Checks[0].Message,
		localized.Checks[1].Message,
	}
	wantCanonicalOnly := []string{
		canonicalEnv.ChallengeTitle,
		canonicalEnv.ChallengeSummary,
		canonicalEnv.Instructions[0],
		canonicalEnv.HintTitles[0],
		canonicalEnv.HintTitles[1],
		canonicalEnv.ExpectedChecks[0].Message,
		canonicalEnv.ExpectedChecks[1].Message,
	}
	if len(localeOnly) != len(wantLocaleOnly) || len(canonicalOnly) != len(wantCanonicalOnly) {
		t.Fatalf("allowlist diff counts: localeOnly=%v canonicalOnly=%v", localeOnly, canonicalOnly)
	}
	for _, line := range wantLocaleOnly {
		if _, ok := localizedGuard.allowedLines[line]; !localeOnly[line] || !ok {
			t.Errorf("missing localized allowlist entry %q", line)
		}
		if _, ok := canonicalGuard.allowedLines[line]; ok {
			t.Errorf("canonical allowlist unexpectedly contains localized entry %q", line)
		}
	}
	for _, line := range wantCanonicalOnly {
		if _, ok := canonicalGuard.allowedLines[line]; !canonicalOnly[line] || !ok {
			t.Errorf("missing canonical allowlist entry %q", line)
		}
		if _, ok := localizedGuard.allowedLines[line]; ok {
			t.Errorf("localized allowlist unexpectedly contains canonical entry %q", line)
		}
	}
	for _, line := range []string{
		"Namespace/" + newNamespace + " fehlt",
		"Deployment/api fehlt",
	} {
		if _, ok := canonicalGuard.allowedLines[line]; !ok {
			t.Errorf("diagnostic %q missing from canonical allowlist", line)
		}
		if _, ok := localizedGuard.allowedLines[line]; !ok {
			t.Errorf("diagnostic %q missing from localized allowlist", line)
		}
	}
	localizedGuard.ObserveNavigation(expectedURL, 200)
	localizedGuard.ObserveVisibleLine(localized.Title)
	localizedGuard.ObserveVisibleLine("SENTINEL_TRANSIENT_OUTPUT")
	if localizedGuard.Eligible() || localizedGuard.Reason() != "sensitive_content" {
		t.Fatalf("sensitive output not rejected by localized guard: eligible=%v reason=%q", localizedGuard.Eligible(), localizedGuard.Reason())
	}
}

func TestLocalizedGUIChallengeBlankGermanCheckMessageFallsBackToEnglish(t *testing.T) {
	const newNamespace = "ck-train-e2e-fallback-de"
	challenge := challenges.Challenge{
		Metadata: challenges.Metadata{Title: "Basis Titel", TitleI18n: challenges.LocalizedText{"en": "English title"}},
		Spec: challenges.Spec{
			Summary:          "Basis Zusammenfassung.",
			SummaryI18n:      challenges.LocalizedText{"en": "English summary."},
			Instructions:     []string{"Basis Anweisung."},
			InstructionsI18n: map[string][]string{"en": {"English instruction."}},
			Checks: []challenges.Check{{
				ID:          "ns",
				Type:        "resource_exists",
				Message:     "Basis Meldung.",
				MessageI18n: challenges.LocalizedText{"de": "   ", "en": "English check message."},
				Resource:    challenges.ResourceRef{APIVersion: "v1", Kind: "Namespace", Name: newNamespace},
			}},
		},
	}
	localized := localizedGUIChallenge(challenge, guiLocale)
	if localized.Checks[0].Message != "English check message." {
		t.Fatalf("blank German check message = %q, want English fallback", localized.Checks[0].Message)
	}
	if challenge.Spec.Checks[0].Message != "Basis Meldung." {
		t.Fatalf("canonical check message modified: %q", challenge.Spec.Checks[0].Message)
	}
	env := channelEnv{
		ChallengeTitle:   localized.Title,
		ChallengeSummary: localized.Summary,
		Instructions:     localized.Instructions,
		HintTitles:       localized.HintTitles,
		ExpectedChecks:   localized.Checks,
	}
	expectedURL := "http://127.0.0.1:8080/challenges/fallback"
	guard := buildMediaGuard(expectedURL, env)
	guard.ObserveNavigation(expectedURL, 200)
	for _, line := range []string{localized.Title, localized.Summary, localized.Instructions[0], localized.Checks[0].Message, "Namespace/" + newNamespace + " fehlt"} {
		guard.ObserveVisibleLine(line)
	}
	if !guard.Eligible() {
		t.Fatalf("expected English fallback check message eligible: %s", guard.Reason())
	}
	rejected := buildMediaGuard(expectedURL, env)
	rejected.ObserveNavigation(expectedURL, 200)
	rejected.ObserveVisibleLine(localized.Title)
	rejected.ObserveVisibleLine(challenge.Spec.Checks[0].Message)
	if rejected.Eligible() || rejected.Reason() != "unknown_visible_text" {
		t.Fatalf("base check message not rejected: eligible=%v reason=%q", rejected.Eligible(), rejected.Reason())
	}
	localized.Instructions[0] = "mutated instruction"
	if challenge.Spec.Instructions[0] != "Basis Anweisung." {
		t.Fatalf("canonical instructions mutated through localized copy: %#v", challenge.Spec.Instructions)
	}
	if challenge.Spec.InstructionsI18n["en"][0] != "English instruction." {
		t.Fatalf("canonical English instruction translation mutated through localized copy: %#v", challenge.Spec.InstructionsI18n["en"])
	}
}

func TestGUIChannelCapturePublishErrorsSafe(t *testing.T) {
	channel := &guiChannel{}
	result := channel.PublishCapture(captureOutcome{Passed: false})
	if len(result.Artifacts) != 0 || len(result.Errors) != 0 {
		t.Fatalf("empty gui channel publish=%+v", result)
	}
	channel.captureSetup = "capture_staging_failed"
	result = channel.PublishCapture(captureOutcome{Passed: false})
	if len(result.Errors) != 1 || result.Errors[0] != "capture_staging_failed" {
		t.Fatalf("capture setup error not surfaced separately: %+v", result)
	}
	if err := channel.Close(t.Context()); err != nil {
		t.Fatalf("close: %v", err)
	}
}
