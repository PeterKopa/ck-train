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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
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

func TestGUIObserverGETCorrelationForHint(t *testing.T) {
	const (
		expectedURL = "http://127.0.0.1:8080/challenges/broken-image"
		expectedWS  = "ws://127.0.0.1:8080/api/challenges/broken-image/terminal"
		endpoint    = "http://127.0.0.1:8080/api/challenges/broken-image/hints/1"
	)
	emitRequest := func(observer *guiObserver, id network.RequestID, method, requestURL string) {
		observer.HandleEvent(&network.EventRequestWillBeSent{
			RequestID: id,
			Request:   &network.Request{Method: method, URL: requestURL},
		})
	}
	emitResponse := func(observer *guiObserver, id network.RequestID, responseURL string, status int64) {
		observer.HandleEvent(&network.EventResponseReceived{
			RequestID: id,
			Type:      network.ResourceTypeXHR,
			Response:  &network.Response{URL: responseURL, Status: status},
		})
	}
	emitFinished := func(observer *guiObserver, id network.RequestID) {
		observer.HandleEvent(&network.EventLoadingFinished{RequestID: id})
	}

	t.Run("successful GET at or after boundary", func(t *testing.T) {
		observer := newGUIObserver(expectedURL, expectedWS, nil)
		boundary := observer.NextRequestOrder()
		emitRequest(observer, "hint", "GET", endpoint)
		emitResponse(observer, "hint", endpoint, 200)
		emitFinished(observer, "hint")
		id, status, ok := observer.FindFinishedGETExact(endpoint, boundary)
		if !ok || id != "hint" || status != 200 {
			t.Fatalf("GET correlation = id=%q status=%d ok=%v", id, status, ok)
		}
	})

	t.Run("pre-boundary request is rejected", func(t *testing.T) {
		observer := newGUIObserver(expectedURL, expectedWS, nil)
		emitRequest(observer, "before", "GET", endpoint)
		emitResponse(observer, "before", endpoint, 200)
		emitFinished(observer, "before")
		boundary := observer.NextRequestOrder()
		if _, _, ok := observer.FindFinishedGETExact(endpoint, boundary); ok {
			t.Fatal("pre-boundary GET accepted")
		}
	})

	t.Run("incomplete request is rejected", func(t *testing.T) {
		observer := newGUIObserver(expectedURL, expectedWS, nil)
		boundary := observer.NextRequestOrder()
		emitRequest(observer, "incomplete", "GET", endpoint)
		emitResponse(observer, "incomplete", endpoint, 200)
		if _, _, ok := observer.FindFinishedGETExact(endpoint, boundary); ok {
			t.Fatal("unfinished GET accepted")
		}
	})

	t.Run("failed request is rejected", func(t *testing.T) {
		observer := newGUIObserver(expectedURL, expectedWS, nil)
		boundary := observer.NextRequestOrder()
		emitRequest(observer, "failed", "GET", endpoint)
		emitResponse(observer, "failed", endpoint, 200)
		emitFinished(observer, "failed")
		observer.HandleEvent(&network.EventLoadingFailed{RequestID: "failed"})
		if _, _, ok := observer.FindFinishedGETExact(endpoint, boundary); ok {
			t.Fatal("failed GET accepted")
		}
	})

	t.Run("wrong method origin path level and query are rejected", func(t *testing.T) {
		cases := []struct {
			name   string
			method string
			url    string
		}{
			{name: "POST method", method: "POST", url: endpoint},
			{name: "wrong origin", method: "GET", url: "http://127.0.0.1:9090/api/challenges/broken-image/hints/1"},
			{name: "wrong challenge", method: "GET", url: "http://127.0.0.1:8080/api/challenges/other/hints/1"},
			{name: "wrong level", method: "GET", url: "http://127.0.0.1:8080/api/challenges/broken-image/hints/2"},
			{name: "query string", method: "GET", url: endpoint + "?debug=1"},
			{name: "bare query marker", method: "GET", url: endpoint + "?"},
			{name: "trailing slash", method: "GET", url: endpoint + "/"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				observer := newGUIObserver(expectedURL, expectedWS, nil)
				boundary := observer.NextRequestOrder()
				emitRequest(observer, "request", tc.method, tc.url)
				emitResponse(observer, "request", tc.url, 200)
				emitFinished(observer, "request")
				if _, _, ok := observer.FindFinishedGETExact(endpoint, boundary); ok {
					t.Fatalf("request %s %q accepted", tc.method, tc.url)
				}
			})
		}
	})

	t.Run("redirect into endpoint is rejected", func(t *testing.T) {
		observer := newGUIObserver(expectedURL, expectedWS, nil)
		boundary := observer.NextRequestOrder()
		redirectSource := "http://127.0.0.1:8080/redirect-to-hint"
		emitRequest(observer, "redirect-in", "GET", redirectSource)
		emitResponse(observer, "redirect-in", redirectSource, 302)
		observer.HandleEvent(&network.EventRequestWillBeSent{
			RequestID:        "redirect-in",
			Request:          &network.Request{Method: "GET", URL: endpoint},
			RedirectResponse: &network.Response{URL: redirectSource, Status: 302},
		})
		emitResponse(observer, "redirect-in", endpoint, 200)
		emitFinished(observer, "redirect-in")
		if _, _, ok := observer.FindFinishedGETExact(endpoint, boundary); ok {
			t.Fatal("redirect into endpoint accepted")
		}
	})

	t.Run("redirect away from endpoint is rejected", func(t *testing.T) {
		observer := newGUIObserver(expectedURL, expectedWS, nil)
		boundary := observer.NextRequestOrder()
		target := "http://127.0.0.1:8080/challenges/broken-image/solution"
		emitRequest(observer, "redirect-out", "GET", endpoint)
		emitResponse(observer, "redirect-out", endpoint, 302)
		observer.HandleEvent(&network.EventRequestWillBeSent{
			RequestID:        "redirect-out",
			Request:          &network.Request{Method: "GET", URL: target},
			RedirectResponse: &network.Response{URL: endpoint, Status: 302},
		})
		emitResponse(observer, "redirect-out", target, 200)
		emitFinished(observer, "redirect-out")
		if _, _, ok := observer.FindFinishedGETExact(endpoint, boundary); ok {
			t.Fatal("redirect away from endpoint accepted")
		}
	})

	t.Run("response URL mismatch is rejected", func(t *testing.T) {
		observer := newGUIObserver(expectedURL, expectedWS, nil)
		boundary := observer.NextRequestOrder()
		emitRequest(observer, "mismatch", "GET", endpoint)
		emitResponse(observer, "mismatch", "http://127.0.0.1:8080/api/challenges/broken-image/hints/2", 200)
		emitFinished(observer, "mismatch")
		if _, _, ok := observer.FindFinishedGETExact(endpoint, boundary); ok {
			t.Fatal("response URL mismatch accepted")
		}
	})

	t.Run("asset and document GETs are rejected", func(t *testing.T) {
		for _, url := range []string{
			expectedURL,
			"http://127.0.0.1:8080/static/style.css",
			"http://127.0.0.1:8080/static/vendor/xterm/xterm.js",
		} {
			observer := newGUIObserver(expectedURL, expectedWS, nil)
			boundary := observer.NextRequestOrder()
			emitRequest(observer, "asset", "GET", url)
			emitResponse(observer, "asset", url, 200)
			emitFinished(observer, "asset")
			if _, _, ok := observer.FindFinishedGETExact(endpoint, boundary); ok {
				t.Fatalf("asset GET %q accepted", url)
			}
		}
	})

	t.Run("POST matcher also rejects bare query marker", func(t *testing.T) {
		postEndpoint := "http://127.0.0.1:8080/api/challenges/broken-image/verify"
		observer := newGUIObserver(expectedURL, expectedWS, nil)
		boundary := observer.NextRequestOrder()
		emitRequest(observer, "post-query", "POST", postEndpoint+"?")
		emitResponse(observer, "post-query", postEndpoint+"?", 200)
		emitFinished(observer, "post-query")
		if _, _, ok := observer.FindFinishedPOSTExact(postEndpoint, boundary); ok {
			t.Fatal("POST with bare query marker accepted")
		}
	})
}

func TestGUIHintResponseValidation(t *testing.T) {
	expected := firstHintExpectation{
		Title: "Pod-Status prüfen",
		Body:  "Sieh dir die Pods an.\n",
	}
	valid := []byte(`{"ok":true,"level":1,"title":"Pod-Status prüfen","content":"Sieh dir die Pods an.\n"}`)
	if err := validateHintAPIResponse(200, valid, expected); err != nil {
		t.Fatalf("valid hint response rejected: %v", err)
	}

	rejected := []struct {
		name   string
		status int64
		body   string
	}{
		{name: "non-200 status", status: 500, body: string(valid)},
		{name: "204 status", status: 204, body: string(valid)},
		{name: "malformed JSON", status: 200, body: `{"ok":true`},
		{name: "empty body", status: 200, body: ``},
		{name: "ok false", status: 200, body: `{"ok":false,"level":1,"title":"Pod-Status prüfen","content":"Sieh dir die Pods an.\n"}`},
		{name: "missing ok", status: 200, body: `{"level":1,"title":"Pod-Status prüfen","content":"Sieh dir die Pods an.\n"}`},
		{name: "wrong ok type", status: 200, body: `{"ok":"true","level":1,"title":"Pod-Status prüfen","content":"Sieh dir die Pods an.\n"}`},
		{name: "wrong level zero", status: 200, body: `{"ok":true,"level":0,"title":"Pod-Status prüfen","content":"Sieh dir die Pods an.\n"}`},
		{name: "wrong level two", status: 200, body: `{"ok":true,"level":2,"title":"Pod-Status prüfen","content":"Sieh dir die Pods an.\n"}`},
		{name: "wrong level type", status: 200, body: `{"ok":true,"level":"1","title":"Pod-Status prüfen","content":"Sieh dir die Pods an.\n"}`},
		{name: "missing level", status: 200, body: `{"ok":true,"title":"Pod-Status prüfen","content":"Sieh dir die Pods an.\n"}`},
		{name: "wrong title", status: 200, body: `{"ok":true,"level":1,"title":"Anderer Hinweis","content":"Sieh dir die Pods an.\n"}`},
		{name: "missing title", status: 200, body: `{"ok":true,"level":1,"content":"Sieh dir die Pods an.\n"}`},
		{name: "wrong body", status: 200, body: `{"ok":true,"level":1,"title":"Pod-Status prüfen","content":"Sieh dir die Pods an."}`},
		{name: "missing body", status: 200, body: `{"ok":true,"level":1,"title":"Pod-Status prüfen"}`},
		{name: "extra field", status: 200, body: `{"ok":true,"level":1,"title":"Pod-Status prüfen","content":"Sieh dir die Pods an.\n","extra":true}`},
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateHintAPIResponse(tc.status, []byte(tc.body), expected); err == nil {
				t.Fatalf("invalid hint response accepted: status=%d body=%s", tc.status, tc.body)
			}
		})
	}
}

func hintTestPlaceholderContent() renderedContentState {
	return renderedContentState{
		Present:              true,
		Visible:              true,
		PlaceholderPresent:   true,
		PlaceholderVisible:   true,
		PlaceholderPlainText: true,
		PlaceholderText:      guiContentPlaceholder,
	}
}

func hintTestRenderedContent(expected firstHintExpectation) renderedContentState {
	return renderedContentState{
		Present:          true,
		Visible:          true,
		HeadingPresent:   true,
		HeadingVisible:   true,
		HeadingPlainText: true,
		HeadingText:      expectedHintHeading(expected),
		BodyPresent:      true,
		BodyVisible:      true,
		BodyPlainText:    true,
		BodyText:         expected.Body,
	}
}

func TestGUIHintPlaceholderAndRenderedValidation(t *testing.T) {
	expected := firstHintExpectation{
		Title: "Pod-Status prüfen",
		Body:  "Sieh dir die Pods an.\n\n```sh\nkubectl get pods -n exam-image\n```\n",
	}

	t.Run("placeholder state accepted before click", func(t *testing.T) {
		state := renderedDOMState{Content: hintTestPlaceholderContent()}
		if err := validateHintPlaceholderState(state); err != nil {
			t.Fatalf("placeholder state rejected: %v", err)
		}
	})

	t.Run("stale or pre-rendered hint rejected before click", func(t *testing.T) {
		rendered := hintTestRenderedContent(expected)
		if err := validateHintPlaceholderState(renderedDOMState{Content: rendered}); err == nil || !strings.Contains(err.Error(), "stale") {
			t.Fatalf("pre-rendered hint accepted before click: %v", err)
		}
		mixed := hintTestPlaceholderContent()
		mixed.HeadingPresent = true
		mixed.HeadingVisible = true
		mixed.HeadingText = expectedHintHeading(expected)
		if err := validateHintPlaceholderState(renderedDOMState{Content: mixed}); err == nil || !strings.Contains(err.Error(), "stale") {
			t.Fatalf("mixed stale content accepted before click: %v", err)
		}
	})

	t.Run("missing hidden or wrong placeholder rejected", func(t *testing.T) {
		missing := hintTestPlaceholderContent()
		missing.Present = false
		if err := validateHintPlaceholderState(renderedDOMState{Content: missing}); err == nil {
			t.Fatal("missing content box accepted")
		}
		hidden := hintTestPlaceholderContent()
		hidden.Visible = false
		if err := validateHintPlaceholderState(renderedDOMState{Content: hidden}); err == nil {
			t.Fatal("hidden content box accepted")
		}
		hiddenPlaceholder := hintTestPlaceholderContent()
		hiddenPlaceholder.PlaceholderVisible = false
		if err := validateHintPlaceholderState(renderedDOMState{Content: hiddenPlaceholder}); err == nil {
			t.Fatal("hidden placeholder accepted")
		}
		opacityHidden := hintTestPlaceholderContent()
		opacityHidden.Visible = false
		if err := validateHintPlaceholderState(renderedDOMState{Content: opacityHidden}); err == nil {
			t.Fatal("opacity-hidden content box accepted")
		}
		transparentPlaceholder := hintTestPlaceholderContent()
		transparentPlaceholder.PlaceholderVisible = false
		if err := validateHintPlaceholderState(renderedDOMState{Content: transparentPlaceholder}); err == nil {
			t.Fatal("transparent-ancestor placeholder accepted")
		}
		wrongText := hintTestPlaceholderContent()
		wrongText.PlaceholderText = "Anderer Platzhalter"
		if err := validateHintPlaceholderState(renderedDOMState{Content: wrongText}); err == nil {
			t.Fatal("wrong placeholder text accepted")
		}
		wrongStructure := hintTestPlaceholderContent()
		wrongStructure.PlaceholderPlainText = false
		if err := validateHintPlaceholderState(renderedDOMState{Content: wrongStructure}); err == nil {
			t.Fatal("placeholder with descendant markup accepted")
		}
		withExtra := hintTestPlaceholderContent()
		withExtra.ExtraVisible = true
		withExtra.ExtraText = "extra"
		if err := validateHintPlaceholderState(renderedDOMState{Content: withExtra}); err == nil {
			t.Fatal("placeholder with extra visible content accepted")
		}
	})

	t.Run("rendered hint success and trailing whitespace normalization", func(t *testing.T) {
		content := hintTestRenderedContent(expected)
		if err := validateRenderedHint(content, expected); err != nil {
			t.Fatalf("valid rendered hint rejected: %v", err)
		}
		content.BodyText = expected.Body + " \n"
		if err := validateRenderedHint(content, expected); err != nil {
			t.Fatalf("trailing whitespace rendered hint rejected: %v", err)
		}
	})

	t.Run("rendered hint failures", func(t *testing.T) {
		cases := []struct {
			name   string
			mutate func(*renderedContentState)
		}{
			{name: "missing content box", mutate: func(c *renderedContentState) { c.Present = false }},
			{name: "hidden content box", mutate: func(c *renderedContentState) { c.Visible = false }},
			{name: "hidden by opacity", mutate: func(c *renderedContentState) { c.Visible = false }},
			{name: "transparent ancestor", mutate: func(c *renderedContentState) { c.HeadingVisible = false }},
			{name: "stale placeholder present", mutate: func(c *renderedContentState) { c.PlaceholderPresent = true }},
			{name: "missing heading", mutate: func(c *renderedContentState) { c.HeadingPresent = false }},
			{name: "hidden heading", mutate: func(c *renderedContentState) { c.HeadingVisible = false }},
			{name: "wrong heading", mutate: func(c *renderedContentState) { c.HeadingText = "Hinweis 2: Falsch" }},
			{name: "heading descendant markup", mutate: func(c *renderedContentState) { c.HeadingPlainText = false }},
			{name: "missing body", mutate: func(c *renderedContentState) { c.BodyPresent = false }},
			{name: "hidden body", mutate: func(c *renderedContentState) { c.BodyVisible = false }},
			{name: "wrong body", mutate: func(c *renderedContentState) { c.BodyText = "Anderer Inhalt" }},
			{name: "body descendant markup", mutate: func(c *renderedContentState) { c.BodyPlainText = false }},
			{name: "display contents extra text", mutate: func(c *renderedContentState) {
				c.ExtraVisible = true
				c.ExtraText = "Zusatztext"
			}},
			{name: "zero-height overflow wrapper extra text", mutate: func(c *renderedContentState) {
				c.ExtraVisible = true
				c.ExtraText = "Sichtbarer Zusatz"
			}},
			{name: "extra visible content", mutate: func(c *renderedContentState) {
				c.ExtraVisible = true
				c.ExtraText = "extra"
			}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				content := hintTestRenderedContent(expected)
				tc.mutate(&content)
				if err := validateRenderedHint(content, expected); err == nil {
					t.Fatalf("invalid rendered hint accepted: %+v", content)
				}
			})
		}
	})
}

func brokenImageHintsAbsentFiles(id string) func(namespace string) map[string]string {
	return func(namespace string) map[string]string {
		challengeYAML := `apiVersion: cktrain.dev/v1alpha1
kind: Challenge
metadata:
  id: ` + id + `
  titleI18n:
    de: Titel ` + namespace + `
    en: Title ` + namespace + `
  difficulty: beginner
  tags:
    - synthetic
spec:
  cluster: kind
  summaryI18n:
    de: Zusammenfassung ` + namespace + `.
    en: Summary ` + namespace + `.
  instructionsI18n:
    de:
      - Anweisung ` + namespace + `.
    en:
      - Instruction ` + namespace + `.
  setup:
    apply:
      - setup/namespace.yaml
  reset:
    delete:
      - solution/solution.yaml
      - setup/namespace.yaml
  hints: []
  solution:
    file: solution/solution.yaml
  checks:
    - id: namespace-exists
      type: resource_exists
      messageI18n:
        de: Namespace ` + namespace + ` existiert.
        en: The ` + namespace + ` namespace exists.
      resource:
        apiVersion: v1
        kind: Namespace
        name: ` + namespace + `
`
		return map[string]string{
			"challenge.yaml":         challengeYAML,
			"setup/namespace.yaml":   "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: " + namespace + "\n",
			"solution/solution.yaml": syntheticSolution,
		}
	}
}

func TestGUIFirstHintExpectationSelection(t *testing.T) {
	const newNamespace = "ck-train-e2e-hint-selection"
	prepared := materializedGUITestChallenge(t, "broken-image", newNamespace, multilingualGUITestFiles("broken-image"))
	expectation, required, err := firstHintExpectationForCase("broken-image", "GUI", prepared.Challenge)
	if err != nil || !required {
		t.Fatalf("broken-image GUI expectation required=%v err=%v", required, err)
	}
	wantTitle := "Tipp eins " + newNamespace
	wantBody := "Hinweis eins im Namespace " + newNamespace + "."
	if expectation.Title != wantTitle || expectation.Body != wantBody {
		t.Fatalf("expectation = %+v, want title=%q body=%q", expectation, wantTitle, wantBody)
	}

	for _, tc := range []struct {
		name      string
		challenge string
		channel   string
	}{
		{name: "broken-image CLI", challenge: "broken-image", channel: "CLI"},
		{name: "other challenge GUI", challenge: "inline-hints", channel: "GUI"},
		{name: "other challenge CLI", challenge: "inline-hints", channel: "CLI"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			other, otherRequired, otherErr := firstHintExpectationForCase(tc.challenge, tc.channel, prepared.Challenge)
			if otherErr != nil || otherRequired || other.Present() {
				t.Fatalf("unexpected expectation required=%v value=%+v err=%v", otherRequired, other, otherErr)
			}
		})
	}

	t.Run("materialized fixture without hints fails for broken-image GUI", func(t *testing.T) {
		absent := materializedGUITestChallenge(t, "broken-image", newNamespace, brokenImageHintsAbsentFiles("broken-image"))
		if len(absent.Challenge.Spec.Hints) != 0 {
			t.Fatalf("fixture unexpectedly has hints: %+v", absent.Challenge.Spec.Hints)
		}
		if _, required, err := firstHintExpectationForCase("broken-image", "GUI", absent.Challenge); !required || err == nil {
			t.Fatalf("missing first hint accepted: required=%v err=%v", required, err)
		}
	})

	t.Run("blank selected hint fails", func(t *testing.T) {
		cases := []struct {
			name  string
			hints []challenges.Hint
		}{
			{name: "no hints"},
			{name: "blank title", hints: []challenges.Hint{{
				TitleI18n: challenges.LocalizedText{"de": "  ", "en": ""},
				TextI18n:  challenges.LocalizedText{"de": "Body", "en": "Body"},
			}}},
			{name: "blank body", hints: []challenges.Hint{{
				TitleI18n: challenges.LocalizedText{"de": "Titel", "en": "Title"},
				TextI18n:  challenges.LocalizedText{"de": "", "en": ""},
			}}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				challenge := challenges.Challenge{Spec: challenges.Spec{Hints: tc.hints}}
				if _, required, err := firstHintExpectationForCase("broken-image", "GUI", challenge); !required || err == nil {
					t.Fatalf("invalid selected hint accepted: required=%v err=%v", required, err)
				}
			})
		}
	})
}

type guiHintTestChannel struct{}

func (guiHintTestChannel) Start(context.Context, channelEnv) error { return nil }
func (guiHintTestChannel) Execute(context.Context, channelEnv, command) error {
	return nil
}
func (guiHintTestChannel) Verify(context.Context, channelEnv) (channelVerifyResponse, error) {
	return channelVerifyResponse{}, nil
}
func (guiHintTestChannel) Close(context.Context) error { return nil }

type guiHintFailingStartChannel struct{ err error }

func (c guiHintFailingStartChannel) Start(context.Context, channelEnv) error { return c.err }
func (guiHintFailingStartChannel) Execute(context.Context, channelEnv, command) error {
	return nil
}
func (guiHintFailingStartChannel) Verify(context.Context, channelEnv) (channelVerifyResponse, error) {
	return channelVerifyResponse{}, nil
}
func (guiHintFailingStartChannel) Close(context.Context) error { return nil }

func TestGUIFirstHintSuiteWiring(t *testing.T) {
	const newNamespace = "ck-train-e2e-hint-wiring"
	wantTitle := "Tipp eins " + newNamespace
	wantBody := "Hinweis eins im Namespace " + newNamespace + "."

	root := t.TempDir()
	writeFixtureChallenge(t, root, "broken-image", multilingualGUITestFiles("broken-image")("exam-basic"))
	plan, err := planFixture(fixtureOptions{ChallengesDir: root, ChallengeID: "broken-image", Namespace: newNamespace})
	if err != nil {
		t.Fatalf("planFixture: %v", err)
	}
	opts := Options{Screenshots: captureOff, Video: captureOff}

	for _, tc := range []struct {
		channel   string
		wantsHint bool
	}{
		{channel: "CLI", wantsHint: false},
		{channel: "GUI", wantsHint: true},
	} {
		t.Run(tc.channel, func(t *testing.T) {
			var captured channelEnv
			deps := suiteDeps{
				channels: map[string]channelFactory{
					tc.channel: func(env channelEnv) (channel, error) {
						captured = env
						return guiHintTestChannel{}, nil
					},
				},
			}
			report := executeExample(context.Background(), opts, deps, nil, &fakeNamespaceClient{}, nil, &caseSpec{
				Channel:     tc.channel,
				ChallengeID: "broken-image",
				Namespace:   newNamespace,
				Plan:        plan,
			})
			if report.Passed {
				t.Fatalf("expected stopped example report: %+v", report)
			}
			if tc.wantsHint {
				if captured.FirstHint.Title != wantTitle || captured.FirstHint.Body != wantBody {
					t.Fatalf("GUI FirstHint = %+v, want title=%q body=%q", captured.FirstHint, wantTitle, wantBody)
				}
			} else if captured.FirstHint.Present() {
				t.Fatalf("CLI FirstHint unexpectedly populated: %+v", captured.FirstHint)
			}
		})
	}

	noHintRoot := t.TempDir()
	writeFixtureChallenge(t, noHintRoot, "broken-image", brokenImageHintsAbsentFiles("broken-image")("exam-basic"))
	noHintPlan, err := planFixture(fixtureOptions{ChallengesDir: noHintRoot, ChallengeID: "broken-image", Namespace: newNamespace})
	if err != nil {
		t.Fatalf("planFixture without hints: %v", err)
	}

	t.Run("missing first hint fails broken-image GUI example", func(t *testing.T) {
		factoryCalled := false
		deps := suiteDeps{
			channels: map[string]channelFactory{
				"GUI": func(env channelEnv) (channel, error) {
					factoryCalled = true
					return guiHintTestChannel{}, nil
				},
			},
		}
		report := executeExample(context.Background(), opts, deps, nil, &fakeNamespaceClient{}, nil, &caseSpec{
			Channel:     "GUI",
			ChallengeID: "broken-image",
			Namespace:   newNamespace,
			Plan:        noHintPlan,
		})
		if report.Passed || !containsString(report.Errors, "gui_hint_expectation_missing") {
			t.Fatalf("missing hint example report=%+v", report)
		}
		if factoryCalled {
			t.Fatal("GUI channel was created without first hint expectation")
		}
	})

	t.Run("missing first hint does not affect broken-image CLI example", func(t *testing.T) {
		factoryCalled := false
		deps := suiteDeps{
			channels: map[string]channelFactory{
				"CLI": func(env channelEnv) (channel, error) {
					factoryCalled = true
					return guiHintTestChannel{}, nil
				},
			},
		}
		report := executeExample(context.Background(), opts, deps, nil, &fakeNamespaceClient{}, nil, &caseSpec{
			Channel:     "CLI",
			ChallengeID: "broken-image",
			Namespace:   newNamespace,
			Plan:        noHintPlan,
		})
		if !factoryCalled {
			t.Fatalf("CLI channel was not created: report=%+v", report)
		}
		if containsString(report.Errors, "gui_hint_expectation_missing") {
			t.Fatalf("CLI example rejected for missing hint: %+v", report.Errors)
		}
	})

	t.Run("approved hint start errors stay diagnosable", func(t *testing.T) {
		for _, issue := range []string{
			"gui_hint_state_unavailable",
			"gui_hint_click_failed",
			"gui_hint_response_invalid",
			"gui_hint_request_timeout",
			"gui_hint_render_incomplete",
			"gui_hint_render_mismatch",
			"gui_hint_render_timeout",
			"gui_hint_content_missing",
			"gui_hint_content_stale",
			"gui_hint_content_unexpected",
			"gui_hint_placeholder_missing",
			"gui_hint_content_extra",
			"gui_hint_heading_missing",
			"gui_hint_heading_mismatch",
			"gui_hint_body_missing",
			"gui_hint_body_mismatch",
		} {
			if got := channelStartFailureIssue(errors.New(issue)); got != issue {
				t.Fatalf("approved issue %q collapsed to %q", issue, got)
			}
		}
		for _, raw := range []string{"", "gui_hint_unknown_issue", "raw error with secret"} {
			if got := channelStartFailureIssue(errors.New(raw)); got != "channel_start_failed" {
				t.Fatalf("unapproved issue %q preserved as %q", raw, got)
			}
		}
		if got := channelStartFailureIssue(nil); got != "channel_start_failed" {
			t.Fatalf("nil error issue = %q", got)
		}
	})

	t.Run("start step reports approved hint issues and collapses raw errors", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			startErr error
			want     string
		}{
			{name: "approved hint issue", startErr: errors.New("gui_hint_render_incomplete"), want: "gui_hint_render_incomplete"},
			{name: "raw error", startErr: errors.New("raw error with secret"), want: "channel_start_failed"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				deps := suiteDeps{
					channels: map[string]channelFactory{
						"GUI": func(env channelEnv) (channel, error) {
							return guiHintFailingStartChannel{err: tc.startErr}, nil
						},
					},
				}
				nsClient := &fakeNamespaceClient{
					create: func(_ context.Context, object *unstructured.Unstructured, _ metav1.CreateOptions) (*unstructured.Unstructured, error) {
						created := object.DeepCopy()
						created.SetUID("uid-hint-start")
						return created, nil
					},
					get: func(_ context.Context, name string, _ metav1.GetOptions) (*unstructured.Unstructured, error) {
						current := namespaceObjectForTest(name)
						current.SetUID("uid-hint-start")
						return current, nil
					},
					delete: func(context.Context, string, metav1.DeleteOptions) error { return nil },
				}
				startStep := `I started challenge "broken-image" through "GUI"`
				report := executeExample(context.Background(), opts, deps, nil, nsClient, nil, &caseSpec{
					FeatureURI:  "playability/broken-image.feature",
					Content:     []byte("Feature: Hint start failure\n\n  Scenario: Start fails\n    Given " + startStep + "\n"),
					StepTexts:   []string{startStep},
					Channel:     "GUI",
					ChallengeID: "broken-image",
					Namespace:   newNamespace,
					Plan:        plan,
				})
				if report.Passed || !containsString(report.Errors, tc.want) {
					t.Fatalf("start failure report = %+v, want %q", report.Errors, tc.want)
				}
				if tc.want == "channel_start_failed" && containsString(report.Errors, tc.startErr.Error()) {
					t.Fatalf("raw start error leaked into report: %+v", report.Errors)
				}
			})
		}
	})
}

func TestGUIHintMediaGuardAccounting(t *testing.T) {
	const expectedURL = "http://127.0.0.1:8080/challenges/broken-image"
	expected := firstHintExpectation{
		Title: "Pod-Status prüfen",
		Body:  "Sieh dir die Pods an.\n\n```sh\nkubectl get pods -n demo\nkubectl describe pod -l app=web -n demo\n```\n\nAchte auf Status.",
	}
	newGuard := func() *mediaGuard {
		guard := buildMediaGuard(expectedURL, channelEnv{FirstHint: expected})
		guard.ObserveNavigation(expectedURL, 200)
		return guard
	}

	t.Run("placeholder is trusted only for hint flow", func(t *testing.T) {
		guard := newGuard()
		guard.ObserveVisibleLine("ck-train>")
		guard.ObserveVisibleLine(guiContentPlaceholder)
		if !guard.Eligible() {
			t.Fatalf("placeholder not eligible: %s", guard.Reason())
		}
		if _, trusted := guard.trustedLines[guiContentPlaceholder]; !trusted {
			t.Fatal("placeholder not registered as trusted for hint flow")
		}
		plain := buildMediaGuard(expectedURL, channelEnv{})
		plain.ObserveNavigation(expectedURL, 200)
		plain.ObserveVisibleLine("ck-train>")
		plain.ObserveVisibleLine(guiContentPlaceholder)
		if plain.Eligible() || plain.Reason() != "unknown_visible_text" {
			t.Fatalf("placeholder admitted without hint flow: eligible=%v reason=%q", plain.Eligible(), plain.Reason())
		}
	})

	t.Run("placeholder DOM state stays eligible", func(t *testing.T) {
		guard := newGuard()
		channel := &guiChannel{guard: guard, expectedFirstHint: expected}
		channel.observeDOMState(renderedDOMState{Content: hintTestPlaceholderContent()})
		if !guard.Eligible() {
			t.Fatalf("placeholder DOM state rejected: %s", guard.Reason())
		}
	})

	t.Run("invalid placeholder snapshots disqualify captures", func(t *testing.T) {
		cases := []struct {
			name   string
			mutate func(*renderedContentState)
		}{
			{name: "hidden by opacity", mutate: func(c *renderedContentState) { c.Visible = false }},
			{name: "transparent ancestor", mutate: func(c *renderedContentState) { c.PlaceholderVisible = false }},
			{name: "hidden descendant markup", mutate: func(c *renderedContentState) { c.PlaceholderPlainText = false }},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				guard := newGuard()
				guard.ObserveVisibleLine("ck-train>")
				channel := &guiChannel{guard: guard, expectedFirstHint: expected}
				content := hintTestPlaceholderContent()
				tc.mutate(&content)
				channel.observeDOMState(renderedDOMState{Content: content})
				if guard.Eligible() || guard.Reason() != "rendered_unaccounted" {
					t.Fatalf("invalid placeholder snapshot not rejected: eligible=%v reason=%q", guard.Eligible(), guard.Reason())
				}
			})
		}
	})

	t.Run("successful hint heading and body lines pass", func(t *testing.T) {
		guard := newGuard()
		heading := expectedHintHeading(expected)
		guard.ObserveVisibleLine(heading)
		for _, line := range hintBodyLines(expected.Body) {
			guard.ObserveVisibleLine(line)
		}
		if !guard.Eligible() {
			t.Fatalf("expected hint lines rejected: %s", guard.Reason())
		}
		if _, ok := guard.allowedLines[heading]; !ok {
			t.Fatalf("heading missing from ordinary allowlist: %q", heading)
		}
		if _, trusted := guard.trustedLines[heading]; trusted {
			t.Fatalf("heading unexpectedly trusted: %q", heading)
		}
		for _, line := range hintBodyLines(expected.Body) {
			if _, ok := guard.allowedLines[line]; !ok {
				t.Fatalf("body line missing from ordinary allowlist: %q", line)
			}
			if _, trusted := guard.trustedLines[line]; trusted {
				t.Fatalf("body line unexpectedly trusted: %q", line)
			}
		}

		channel := &guiChannel{guard: guard, expectedFirstHint: expected}
		channel.observeDOMState(renderedDOMState{Content: hintTestRenderedContent(expected)})
		if !guard.Eligible() {
			t.Fatalf("rendered hint DOM state rejected: %s", guard.Reason())
		}
	})

	t.Run("guard approval alone does not satisfy structural validation", func(t *testing.T) {
		guard := newGuard()
		heading := expectedHintHeading(expected)
		guard.ObserveVisibleLine(heading)
		if !guard.Eligible() {
			t.Fatalf("heading line not guard-approved: %s", guard.Reason())
		}
		partial := renderedContentState{
			Present:        true,
			Visible:        true,
			HeadingPresent: true,
			HeadingVisible: true,
			HeadingText:    heading,
		}
		if err := validateRenderedHint(partial, expected); err == nil {
			t.Fatal("guard-approved partial DOM passed structural validation")
		}
	})

	t.Run("unexpected extra visible content disqualifies captures", func(t *testing.T) {
		cases := []struct {
			name       string
			extraText  string
			wantReason string
		}{
			{name: "allowlisted extra text", extraText: guiContentPlaceholder, wantReason: "rendered_unaccounted"},
			{name: "unknown extra text", extraText: "Unrelated visible text", wantReason: "unknown_visible_text"},
			{name: "sensitive extra text", extraText: "SENTINEL_TRANSIENT_OUTPUT", wantReason: "sensitive_content"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				guard := newGuard()
				guard.ObserveVisibleLine("ck-train>")
				channel := &guiChannel{guard: guard, expectedFirstHint: expected}
				content := hintTestRenderedContent(expected)
				content.ExtraVisible = true
				content.ExtraText = tc.extraText
				channel.observeDOMState(renderedDOMState{Content: content})
				if guard.Eligible() || guard.Reason() != tc.wantReason {
					t.Fatalf("extra content not rejected as %q: eligible=%v reason=%q", tc.wantReason, guard.Eligible(), guard.Reason())
				}
			})
		}
	})

	t.Run("inexact or wrong hint DOM content disqualifies captures", func(t *testing.T) {
		cases := []struct {
			name       string
			mutate     func(*renderedContentState)
			wantReason string
		}{
			{
				name: "truncated heading substring",
				mutate: func(c *renderedContentState) {
					c.HeadingText = "Hinweis 1: Pod"
				},
				wantReason: "rendered_unaccounted",
			},
			{
				name: "truncated body line substring",
				mutate: func(c *renderedContentState) {
					c.BodyText = "Sieh dir die Pods"
				},
				wantReason: "rendered_unaccounted",
			},
			{
				name: "swapped heading and body",
				mutate: func(c *renderedContentState) {
					c.HeadingText = expected.Body
					c.BodyText = expectedHintHeading(expected)
				},
				wantReason: "rendered_unaccounted",
			},
			{
				name: "wrong but allowlisted heading",
				mutate: func(c *renderedContentState) {
					c.HeadingText = expected.Title
				},
				wantReason: "rendered_unaccounted",
			},
			{
				name: "wrong but allowlisted body line",
				mutate: func(c *renderedContentState) {
					c.BodyText = "Achte auf Status."
				},
				wantReason: "rendered_unaccounted",
			},
			{
				name: "hidden by opacity",
				mutate: func(c *renderedContentState) {
					c.Visible = false
				},
				wantReason: "rendered_unaccounted",
			},
			{
				name: "transparent ancestor heading",
				mutate: func(c *renderedContentState) {
					c.HeadingVisible = false
				},
				wantReason: "rendered_unaccounted",
			},
			{
				name: "hidden descendant markup in heading",
				mutate: func(c *renderedContentState) {
					c.HeadingPlainText = false
				},
				wantReason: "rendered_unaccounted",
			},
			{
				name: "display contents extra text",
				mutate: func(c *renderedContentState) {
					c.ExtraVisible = true
					c.ExtraText = "Zusatztext"
				},
				wantReason: "unknown_visible_text",
			},
			{
				name: "zero-height overflow wrapper extra text",
				mutate: func(c *renderedContentState) {
					c.ExtraVisible = true
					c.ExtraText = "Sichtbarer Zusatz"
				},
				wantReason: "unknown_visible_text",
			},
			{
				name: "sensitive wrong heading",
				mutate: func(c *renderedContentState) {
					c.HeadingText = "SENTINEL_TRANSIENT_OUTPUT"
				},
				wantReason: "sensitive_content",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				guard := newGuard()
				guard.ObserveVisibleLine("ck-train>")
				channel := &guiChannel{guard: guard, expectedFirstHint: expected}
				content := hintTestRenderedContent(expected)
				tc.mutate(&content)
				channel.observeDOMState(renderedDOMState{Content: content})
				if guard.Eligible() || guard.Reason() != tc.wantReason {
					t.Fatalf("inexact hint content not rejected as %q: eligible=%v reason=%q", tc.wantReason, guard.Eligible(), guard.Reason())
				}
			})
		}
	})

	t.Run("sensitive fixture-derived hint lines remain screened", func(t *testing.T) {
		sensitive := firstHintExpectation{Title: "Titel", Body: "secret token"}
		guard := buildMediaGuard(expectedURL, channelEnv{FirstHint: sensitive})
		guard.ObserveNavigation(expectedURL, 200)
		if _, ok := guard.allowedLines["secret token"]; !ok {
			t.Fatal("sensitive body line missing from ordinary allowlist")
		}
		if _, trusted := guard.trustedLines["secret token"]; trusted {
			t.Fatal("sensitive body line registered as trusted")
		}
		guard.ObserveVisibleLine("secret token")
		if guard.Eligible() || guard.Reason() != "sensitive_content" {
			t.Fatalf("sensitive hint line not screened: eligible=%v reason=%q", guard.Eligible(), guard.Reason())
		}
	})

	t.Run("non-hint flows ignore content box observations", func(t *testing.T) {
		guard := buildMediaGuard(expectedURL, channelEnv{})
		guard.ObserveNavigation(expectedURL, 200)
		guard.ObserveVisibleLine("ck-train>")
		channel := &guiChannel{guard: guard}
		content := hintTestRenderedContent(expected)
		content.ExtraVisible = true
		content.ExtraText = "SENTINEL_TRANSIENT_OUTPUT"
		channel.observeDOMState(renderedDOMState{Content: content})
		if !guard.Eligible() {
			t.Fatalf("non-hint capture unexpectedly changed: %s", guard.Reason())
		}
	})
}

func TestGUIHintObservationAfterValidationFailure(t *testing.T) {
	const expectedURL = "http://127.0.0.1:8080/challenges/broken-image"
	expected := firstHintExpectation{
		Title: "Pod-Status prüfen",
		Body:  "Sieh dir die Pods an.",
	}
	newGuard := func() *mediaGuard {
		guard := buildMediaGuard(expectedURL, channelEnv{FirstHint: expected})
		guard.ObserveNavigation(expectedURL, 200)
		guard.ObserveVisibleLine("ck-train>")
		return guard
	}
	completeState := func(content renderedContentState) renderedDOMState {
		return renderedDOMState{
			StatusPresent:   true,
			ResultsPresent:  true,
			TerminalPresent: true,
			Content:         content,
		}
	}

	t.Run("placeholder intermediate stays eligible and polling continues", func(t *testing.T) {
		guard := newGuard()
		channel := &guiChannel{guard: guard, expectedFirstHint: expected}
		outcome, err := channel.observePolledHintState(completeState(hintTestPlaceholderContent()), expected)
		if outcome != polledHintPending || err != nil {
			t.Fatalf("placeholder intermediate outcome=%v err=%v", outcome, err)
		}
		if !guard.Eligible() {
			t.Fatalf("placeholder intermediate disqualified guard: %s", guard.Reason())
		}
		outcome, err = channel.observePolledHintState(completeState(hintTestRenderedContent(expected)), expected)
		if outcome != polledHintAccepted || err != nil {
			t.Fatalf("exact render after placeholder outcome=%v err=%v", outcome, err)
		}
		if !guard.Eligible() {
			t.Fatalf("exact render after placeholder made capture ineligible: %s", guard.Reason())
		}
	})

	t.Run("same snapshot observation succeeds with complete DOM", func(t *testing.T) {
		guard := newGuard()
		channel := &guiChannel{guard: guard, expectedFirstHint: expected}
		outcome, err := channel.observePolledHintState(completeState(hintTestRenderedContent(expected)), expected)
		if outcome != polledHintAccepted || err != nil {
			t.Fatalf("valid observation outcome=%v err=%v", outcome, err)
		}
		if !guard.Eligible() {
			t.Fatalf("valid rendered hint observation made capture ineligible: %s", guard.Reason())
		}
	})

	t.Run("observation failure after validation fails the hint step", func(t *testing.T) {
		guard := newGuard()
		channel := &guiChannel{guard: guard, expectedFirstHint: expected}
		state := renderedDOMState{
			Content: hintTestRenderedContent(expected),
		}
		outcome, err := channel.observePolledHintState(state, expected)
		if outcome != polledHintFailed || err == nil || !strings.Contains(err.Error(), "gui_hint_render_incomplete") {
			t.Fatalf("incomplete rendered observation outcome=%v err=%v", outcome, err)
		}
		if guard.Eligible() || guard.Reason() != "rendered_unaccounted" {
			t.Fatalf("incomplete observation not disqualified: eligible=%v reason=%q", guard.Eligible(), guard.Reason())
		}
	})

	t.Run("evaluation failure disqualifies but later exact render succeeds", func(t *testing.T) {
		guard := newGuard()
		channel := &guiChannel{guard: guard, expectedFirstHint: expected}
		outcome := channel.observePolledHintReadError(errors.New("evaluation failed"))
		if outcome != polledHintPending {
			t.Fatalf("read error outcome = %v, want pending", outcome)
		}
		if guard.Eligible() || guard.Reason() != "rendered_unaccounted" {
			t.Fatalf("read error not disqualified: eligible=%v reason=%q", guard.Eligible(), guard.Reason())
		}
		outcome, err := channel.observePolledHintState(completeState(hintTestRenderedContent(expected)), expected)
		if outcome != polledHintAccepted || err != nil {
			t.Fatalf("exact render after read error outcome=%v err=%v", outcome, err)
		}
		if guard.Eligible() || guard.Reason() != "rendered_unaccounted" {
			t.Fatalf("read error disqualification not sticky: eligible=%v reason=%q", guard.Eligible(), guard.Reason())
		}
	})

	t.Run("repeated evaluation failures remain pending and disqualified", func(t *testing.T) {
		guard := newGuard()
		channel := &guiChannel{guard: guard, expectedFirstHint: expected}
		for attempt := 0; attempt < 3; attempt++ {
			outcome := channel.observePolledHintReadError(errors.New("evaluation failed"))
			if outcome != polledHintPending {
				t.Fatalf("attempt %d outcome = %v, want pending", attempt, outcome)
			}
		}
		if guard.Eligible() || guard.Reason() != "rendered_unaccounted" {
			t.Fatalf("repeated read errors not disqualified: eligible=%v reason=%q", guard.Eligible(), guard.Reason())
		}
	})

	t.Run("read error preserves existing sensitive reason", func(t *testing.T) {
		guard := newGuard()
		channel := &guiChannel{guard: guard, expectedFirstHint: expected}
		content := hintTestRenderedContent(expected)
		content.HeadingText = "SENTINEL_TRANSIENT_OUTPUT"
		outcome, err := channel.observePolledHintState(completeState(content), expected)
		if outcome != polledHintPending || err == nil {
			t.Fatalf("sensitive intermediate outcome=%v err=%v", outcome, err)
		}
		if guard.Eligible() || guard.Reason() != "sensitive_content" {
			t.Fatalf("sensitive intermediate reason changed: eligible=%v reason=%q", guard.Eligible(), guard.Reason())
		}
		outcome = channel.observePolledHintReadError(errors.New("evaluation failed"))
		if outcome != polledHintPending {
			t.Fatalf("read error outcome = %v, want pending", outcome)
		}
		if guard.Eligible() || guard.Reason() != "sensitive_content" {
			t.Fatalf("read error overwrote sensitive reason: eligible=%v reason=%q", guard.Eligible(), guard.Reason())
		}
	})

	t.Run("read error nil guard is safe", func(t *testing.T) {
		channel := &guiChannel{}
		if outcome := channel.observePolledHintReadError(errors.New("evaluation failed")); outcome != polledHintPending {
			t.Fatalf("nil guard read error outcome = %v, want pending", outcome)
		}
		var nilChannel *guiChannel
		if outcome := nilChannel.observePolledHintReadError(errors.New("evaluation failed")); outcome != polledHintPending {
			t.Fatalf("nil channel read error outcome = %v, want pending", outcome)
		}
	})

	t.Run("persistent read errors bounded by canceled context remain disqualified", func(t *testing.T) {
		guard := newGuard()
		channel := &guiChannel{guard: guard, expectedFirstHint: expected}
		if outcome := channel.observePolledHintReadError(errors.New("evaluation failed")); outcome != polledHintPending {
			t.Fatalf("read error outcome = %v, want pending", outcome)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := channel.waitRenderedFirstHint(ctx, expected); err == nil || err.Error() != "gui_hint_render_timeout" {
			t.Fatalf("canceled hint wait error = %v, want gui_hint_render_timeout", err)
		}
		if guard.Eligible() || guard.Reason() != "rendered_unaccounted" {
			t.Fatalf("disqualification not preserved on bounded failure: eligible=%v reason=%q", guard.Eligible(), guard.Reason())
		}
	})

	t.Run("truncated intermediate disqualifies but later exact render succeeds", func(t *testing.T) {
		guard := newGuard()
		channel := &guiChannel{guard: guard, expectedFirstHint: expected}
		content := hintTestRenderedContent(expected)
		content.BodyText = "Sieh dir die Pods"
		outcome, err := channel.observePolledHintState(completeState(content), expected)
		if outcome != polledHintPending || err == nil || !strings.Contains(err.Error(), "body_mismatch") {
			t.Fatalf("truncated intermediate outcome=%v err=%v", outcome, err)
		}
		if guard.Eligible() || guard.Reason() != "rendered_unaccounted" {
			t.Fatalf("truncated intermediate not disqualified: eligible=%v reason=%q", guard.Eligible(), guard.Reason())
		}
		outcome, err = channel.observePolledHintState(completeState(hintTestRenderedContent(expected)), expected)
		if outcome != polledHintAccepted || err != nil {
			t.Fatalf("exact render after truncated intermediate outcome=%v err=%v", outcome, err)
		}
		if guard.Eligible() || guard.Reason() != "rendered_unaccounted" {
			t.Fatalf("disqualification not sticky after exact render: eligible=%v reason=%q", guard.Eligible(), guard.Reason())
		}
	})

	t.Run("allowlisted-wrong intermediate disqualifies", func(t *testing.T) {
		guard := newGuard()
		channel := &guiChannel{guard: guard, expectedFirstHint: expected}
		content := hintTestRenderedContent(expected)
		content.HeadingText = expected.Title
		outcome, err := channel.observePolledHintState(completeState(content), expected)
		if outcome != polledHintPending || err == nil || !strings.Contains(err.Error(), "heading_mismatch") {
			t.Fatalf("allowlisted-wrong intermediate outcome=%v err=%v", outcome, err)
		}
		if guard.Eligible() || guard.Reason() != "rendered_unaccounted" {
			t.Fatalf("allowlisted-wrong intermediate not disqualified: eligible=%v reason=%q", guard.Eligible(), guard.Reason())
		}
	})

	t.Run("sensitive intermediate disqualifies with sensitive reason", func(t *testing.T) {
		guard := newGuard()
		channel := &guiChannel{guard: guard, expectedFirstHint: expected}
		content := hintTestRenderedContent(expected)
		content.HeadingText = "SENTINEL_TRANSIENT_OUTPUT"
		outcome, err := channel.observePolledHintState(completeState(content), expected)
		if outcome != polledHintPending || err == nil || !strings.Contains(err.Error(), "heading_mismatch") {
			t.Fatalf("sensitive intermediate outcome=%v err=%v", outcome, err)
		}
		if guard.Eligible() || guard.Reason() != "sensitive_content" {
			t.Fatalf("sensitive intermediate reason changed: eligible=%v reason=%q", guard.Eligible(), guard.Reason())
		}
		outcome, err = channel.observePolledHintState(completeState(hintTestRenderedContent(expected)), expected)
		if outcome != polledHintAccepted || err != nil {
			t.Fatalf("exact render after sensitive intermediate outcome=%v err=%v", outcome, err)
		}
		if guard.Eligible() || guard.Reason() != "sensitive_content" {
			t.Fatalf("sensitive disqualification not sticky: eligible=%v reason=%q", guard.Eligible(), guard.Reason())
		}
	})

	t.Run("extra text intermediate disqualifies during polling", func(t *testing.T) {
		guard := newGuard()
		channel := &guiChannel{guard: guard, expectedFirstHint: expected}
		content := hintTestRenderedContent(expected)
		content.ExtraVisible = true
		content.ExtraText = "Sichtbarer Zusatz"
		outcome, err := channel.observePolledHintState(completeState(content), expected)
		if outcome != polledHintPending || err == nil || !strings.Contains(err.Error(), "content_extra") {
			t.Fatalf("extra text intermediate outcome=%v err=%v", outcome, err)
		}
		if guard.Eligible() || guard.Reason() != "unknown_visible_text" {
			t.Fatalf("extra text intermediate not disqualified: eligible=%v reason=%q", guard.Eligible(), guard.Reason())
		}
		outcome, err = channel.observePolledHintState(completeState(hintTestRenderedContent(expected)), expected)
		if outcome != polledHintAccepted || err != nil {
			t.Fatalf("exact render after extra text intermediate outcome=%v err=%v", outcome, err)
		}
		if guard.Eligible() || guard.Reason() != "unknown_visible_text" {
			t.Fatalf("extra text disqualification not sticky: eligible=%v reason=%q", guard.Eligible(), guard.Reason())
		}
	})

	t.Run("invalid placeholder intermediate disqualifies during polling", func(t *testing.T) {
		guard := newGuard()
		channel := &guiChannel{guard: guard, expectedFirstHint: expected}
		content := hintTestPlaceholderContent()
		content.PlaceholderText = "Anderer Platzhalter"
		outcome, err := channel.observePolledHintState(completeState(content), expected)
		if outcome != polledHintPending || err == nil || !strings.Contains(err.Error(), "content_stale") {
			t.Fatalf("invalid placeholder intermediate outcome=%v err=%v", outcome, err)
		}
		if guard.Eligible() || guard.Reason() != "unknown_visible_text" {
			t.Fatalf("invalid placeholder intermediate not disqualified: eligible=%v reason=%q", guard.Eligible(), guard.Reason())
		}
	})
}

func TestGUIMediaGuardAllowsServiceSelectorRepair(t *testing.T) {
	const (
		expectedURL  = "http://127.0.0.1:8080/challenges/broken-service-selector"
		namespace    = "ck-train-e2e-selector"
		recipe       = `kubectl patch service web -n {{namespace}} --type=json -p='[{"op":"replace","path":"/spec/selector/app","value":"web"}]'`
		serviceLine  = "service/web patched"
		selectorLine = `spec.selector["app"]: erwartet "web", gefunden "web-typo"`
		exactLine    = "erwartet map[app:web], gefunden map[app:web-typo]"
	)
	commands, err := validateCommandTable([]string{"command", recipe}, namespace)
	if err != nil {
		t.Fatalf("validateCommandTable: %v", err)
	}
	serviceRef := challenges.ResourceRef{APIVersion: "v1", Kind: "Service", Namespace: namespace, Name: "web"}
	env := channelEnv{
		Commands: []command{commands[0]},
		ExpectedChecks: []challenges.Check{
			{
				ID:       "service-selector",
				Type:     "service_selector_matches",
				Message:  "Der Service-Selektor passt zu den Pod-Labels.",
				Resource: serviceRef,
				Labels:   map[string]string{"app": "web"},
			},
			{
				ID:       "service-selector-exact",
				Type:     "field_equals",
				Message:  "Der Service-Selektor besteht genau aus app=web.",
				Resource: serviceRef,
				Field:    "spec.selector",
				Value:    map[string]string{"app": "web"},
			},
		},
	}
	lines := []string{serviceLine, selectorLine, exactLine}

	t.Run("command output and baseline details stay eligible without trusted status", func(t *testing.T) {
		guard := buildMediaGuard(expectedURL, env)
		if _, ok := guard.allowedLines[serviceLine]; !ok {
			t.Fatalf("service command output missing from ordinary allowlist: %q", serviceLine)
		}
		for _, line := range lines {
			if _, trusted := guard.trustedLines[line]; trusted {
				t.Fatalf("service repair line unexpectedly trusted: %q", line)
			}
		}
		guard.ObserveNavigation(expectedURL, 200)
		guard.ObserveVisibleLine("ck-train>")
		for _, line := range lines {
			guard.ObserveVisibleLine(line)
		}
		if !guard.Eligible() {
			t.Fatalf("expected service selector repair lines eligible: %s", guard.Reason())
		}
	})

	t.Run("pty observer admits CRLF service lines as ordinary lines", func(t *testing.T) {
		guard := buildMediaGuard(expectedURL, env)
		guard.ObserveNavigation(expectedURL, 200)
		guard.ObserveVisibleLine("ck-train>")
		for _, line := range lines {
			guard.ObservePTYBinary([]byte(line + "\r\n"))
		}
		guard.FinishPTY()
		if !guard.Eligible() {
			t.Fatalf("expected PTY service selector repair lines eligible: %s", guard.Reason())
		}
		for _, line := range lines {
			if _, trusted := guard.trustedLines[line]; trusted {
				t.Fatalf("PTY service repair line unexpectedly trusted: %q", line)
			}
		}
	})

	t.Run("map[string]any expected selector value admits exact detail", func(t *testing.T) {
		anyEnv := env
		anyEnv.ExpectedChecks = append([]challenges.Check(nil), env.ExpectedChecks...)
		anyEnv.ExpectedChecks[1].Value = map[string]any{"app": "web"}
		guard := buildMediaGuard(expectedURL, anyEnv)
		guard.ObserveNavigation(expectedURL, 200)
		guard.ObserveVisibleLine("ck-train>")
		guard.ObserveVisibleLine(exactLine)
		if !guard.Eligible() {
			t.Fatalf("exact detail with map[string]any expected value rejected: %s", guard.Reason())
		}
	})

	otherCommands, err := validateCommandTable([]string{
		"command",
		`kubectl patch service other -n {{namespace}} --type=json -p='[{"op":"replace","path":"/spec/selector/app","value":"web"}]'`,
	}, namespace)
	if err != nil {
		t.Fatalf("validateCommandTable for other service: %v", err)
	}
	deploymentRef := challenges.ResourceRef{APIVersion: "apps/v1", Kind: "Deployment", Namespace: namespace, Name: "web"}
	wrongKindEnv := channelEnv{
		Commands: []command{commands[0]},
		ExpectedChecks: []challenges.Check{
			{ID: "deployment-selector", Type: "service_selector_matches", Message: "Selector pruefen.", Resource: deploymentRef, Labels: map[string]string{"app": "web"}},
			{ID: "deployment-selector-exact", Type: "field_equals", Message: "Genauer Selector pruefen.", Resource: deploymentRef, Field: "spec.selector", Value: map[string]string{"app": "web"}},
		},
	}
	multiEntryEnv := channelEnv{
		Commands: []command{commands[0]},
		ExpectedChecks: []challenges.Check{
			env.ExpectedChecks[0],
			{ID: "multi-entry", Type: "field_equals", Message: "Mehrere Eintraege.", Resource: serviceRef, Field: "spec.selector", Value: map[string]string{"app": "web", "tier": "frontend"}},
		},
	}
	otherServiceCheckRef := challenges.ResourceRef{APIVersion: "v1", Kind: "Service", Namespace: namespace, Name: "other"}
	mismatchedResourceEnv := channelEnv{
		Commands: []command{commands[0]},
		ExpectedChecks: []challenges.Check{
			{ID: "other-selector", Type: "service_selector_matches", Message: "Anderer Service.", Resource: otherServiceCheckRef, Labels: map[string]string{"app": "web"}},
			{ID: "web-selector-exact", Type: "field_equals", Message: "Genauer Selector.", Resource: serviceRef, Field: "spec.selector", Value: map[string]string{"app": "web"}},
		},
	}

	rejectedCases := []struct {
		name       string
		env        channelEnv
		line       string
		wantReason string
	}{
		{
			name:       "wrong expected selector value",
			env:        env,
			line:       `spec.selector["app"]: erwartet "api", gefunden "web-typo"`,
			wantReason: "unknown_visible_text",
		},
		{
			name:       "wrong expected map value",
			env:        env,
			line:       "erwartet map[app:api], gefunden map[app:web-typo]",
			wantReason: "unknown_visible_text",
		},
		{
			name:       "unconfigured selector key",
			env:        env,
			line:       `spec.selector["tier"]: erwartet "web", gefunden "web-typo"`,
			wantReason: "unknown_visible_text",
		},
		{
			name:       "unconfigured map key",
			env:        env,
			line:       "erwartet map[tier:web], gefunden map[tier:web-typo]",
			wantReason: "unknown_visible_text",
		},
		{
			name:       "overlength observed selector value",
			env:        env,
			line:       `spec.selector["app"]: erwartet "web", gefunden "` + strings.Repeat("a", 64) + `"`,
			wantReason: "unknown_visible_text",
		},
		{
			name:       "overlength observed map value",
			env:        env,
			line:       "erwartet map[app:web], gefunden map[app:" + strings.Repeat("a", 64) + "]",
			wantReason: "unknown_visible_text",
		},
		{
			name:       "extra map entry",
			env:        env,
			line:       "erwartet map[app:web], gefunden map[app:web-typo tier:frontend]",
			wantReason: "unknown_visible_text",
		},
		{
			name:       "multi-entry expected map",
			env:        multiEntryEnv,
			line:       exactLine,
			wantReason: "unknown_visible_text",
		},
		{
			name:       "selector check on different Service resource",
			env:        mismatchedResourceEnv,
			line:       exactLine,
			wantReason: "unknown_visible_text",
		},
		{
			name:       "selector detail with trailing text",
			env:        env,
			line:       selectorLine + " (extra)",
			wantReason: "unknown_visible_text",
		},
		{
			name:       "map detail with trailing text",
			env:        env,
			line:       exactLine + " (extra)",
			wantReason: "unknown_visible_text",
		},
		{
			name:       "sensitive observed selector value",
			env:        env,
			line:       `spec.selector["app"]: erwartet "web", gefunden "secret"`,
			wantReason: "sensitive_content",
		},
		{
			name:       "sensitive observed map value",
			env:        env,
			line:       "erwartet map[app:web], gefunden map[app:token]",
			wantReason: "sensitive_content",
		},
		{
			name: "sensitive service name in command output",
			env: channelEnv{Commands: []command{{
				ExpandedText: "kubectl patch service secret -n " + namespace + ` --type=json -p='[{"op":"replace","path":"/spec/selector/app","value":"web"}]'`,
				Argv:         []string{"patch", "service", "secret", "-n", namespace, "--type=json", `-p=[{"op":"replace","path":"/spec/selector/app","value":"web"}]`},
			}}},
			line:       "service/secret patched",
			wantReason: "sensitive_content",
		},
		{
			name:       "wrong resource kind for selector detail",
			env:        wrongKindEnv,
			line:       selectorLine,
			wantReason: "unknown_visible_text",
		},
		{
			name:       "wrong resource kind for exact map detail",
			env:        wrongKindEnv,
			line:       exactLine,
			wantReason: "unknown_visible_text",
		},
		{
			name:       "different Service command output",
			env:        channelEnv{Commands: []command{otherCommands[0]}},
			line:       serviceLine,
			wantReason: "unknown_visible_text",
		},
	}
	for _, tc := range rejectedCases {
		t.Run(tc.name, func(t *testing.T) {
			guard := buildMediaGuard(expectedURL, tc.env)
			if _, trusted := guard.trustedLines[tc.line]; trusted {
				t.Fatalf("rejected line unexpectedly trusted: %q", tc.line)
			}
			guard.ObserveNavigation(expectedURL, 200)
			guard.ObserveVisibleLine("ck-train>")
			guard.ObserveVisibleLine(tc.line)
			if guard.Eligible() || guard.Reason() != tc.wantReason {
				t.Fatalf("line %q not rejected as %q: eligible=%v reason=%q", tc.line, tc.wantReason, guard.Eligible(), guard.Reason())
			}
		})
	}
}
