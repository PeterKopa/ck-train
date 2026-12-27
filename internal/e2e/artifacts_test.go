package main

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PeterKopa/ck-train/internal/challenges"
)

type fakeScreenshotResult struct {
	data      []byte
	mediaType string
	err       error
}

type fakeCaptureBackend struct {
	mu             sync.Mutex
	onFrame        func(captureFrame)
	startSignal    chan struct{}
	startSignaled  bool
	startErr       error
	stopErr        error
	screenshotHook func(string)
	screenshots    map[string]fakeScreenshotResult
	screenshotCall []string
	acks           int
	framesEmitted  int
	startCalls     int
	stopCalls      int
	limitsSeen     CaptureLimits
}

func newFakeCaptureBackend() *fakeCaptureBackend {
	return &fakeCaptureBackend{
		screenshots: make(map[string]fakeScreenshotResult),
		startSignal: make(chan struct{}),
	}
}

func (b *fakeCaptureBackend) StartScreencast(_ context.Context, limits CaptureLimits, onFrame func(captureFrame)) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.startCalls++
	b.limitsSeen = limits
	if !b.startSignaled {
		b.startSignaled = true
		close(b.startSignal)
	}
	if b.startErr != nil {
		return b.startErr
	}
	b.onFrame = onFrame
	return nil
}

func (b *fakeCaptureBackend) StopScreencast(context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.stopCalls++
	return b.stopErr
}

func (b *fakeCaptureBackend) CaptureScreenshot(_ context.Context, selector string) ([]byte, string, error) {
	b.mu.Lock()
	b.screenshotCall = append(b.screenshotCall, selector)
	hook := b.screenshotHook
	result, ok := b.screenshots[selector]
	b.mu.Unlock()
	if hook != nil {
		hook(selector)
	}
	if !ok {
		return nil, "", errors.New("screenshot not configured")
	}
	return append([]byte(nil), result.data...), result.mediaType, result.err
}

func (b *fakeCaptureBackend) setScreenshotHook(hook func(string)) {
	b.mu.Lock()
	b.screenshotHook = hook
	b.mu.Unlock()
}

func (b *fakeCaptureBackend) Emit(data []byte, timestamp time.Time) {
	b.mu.Lock()
	callback := b.onFrame
	startSignal := b.startSignal
	b.framesEmitted++
	b.mu.Unlock()
	if callback == nil {
		timer := time.NewTimer(50 * time.Millisecond)
		select {
		case <-startSignal:
		case <-timer.C:
		}
		timer.Stop()
		b.mu.Lock()
		callback = b.onFrame
		b.mu.Unlock()
	}
	if callback == nil {
		return
	}
	callback(captureFrame{
		Data:      append([]byte(nil), data...),
		Timestamp: timestamp,
		Ack: func() {
			b.mu.Lock()
			b.acks++
			b.mu.Unlock()
		},
	})
}

func (b *fakeCaptureBackend) StartCalls() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.startCalls
}

func (b *fakeCaptureBackend) Acks() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.acks
}

func (b *fakeCaptureBackend) ScreenshotCalls() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.screenshotCall...)
}

func (b *fakeCaptureBackend) setStartError(err error) {
	b.mu.Lock()
	b.startErr = err
	b.mu.Unlock()
}

func (b *fakeCaptureBackend) setStopError(err error) {
	b.mu.Lock()
	b.stopErr = err
	b.mu.Unlock()
}

func (b *fakeCaptureBackend) setScreenshot(selector string, result fakeScreenshotResult) {
	b.mu.Lock()
	b.screenshots[selector] = result
	b.mu.Unlock()
}

func (b *fakeCaptureBackend) configureDefaultScreenshots() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.screenshots["#terminal"] = fakeScreenshotResult{data: []byte("terminal-png"), mediaType: "image/png"}
	b.screenshots["#status-box"] = fakeScreenshotResult{data: []byte("status-png"), mediaType: "image/png"}
	b.screenshots["#results-list"] = fakeScreenshotResult{data: []byte("results-png"), mediaType: "image/png"}
	b.screenshots[""] = fakeScreenshotResult{data: []byte("viewport-png"), mediaType: "image/png"}
}

func approvedMediaGuard() *mediaGuard {
	guard := newMediaGuard("http://127.0.0.1:8080/challenges/demo", []string{
		"ck-train>",
		"allowed line",
		"kubectl create deployment demo --image=busybox:1.36 -n demo",
	}, []*regexp.Regexp{
		regexp.MustCompile(`^deployment\.apps/[a-z0-9-]+ created$`),
		regexp.MustCompile(`^CKTRAIN_STATUS_[a-z0-9]+=[0-9]+$`),
	})
	guard.ObserveNavigation("http://127.0.0.1:8080/challenges/demo", 200)
	guard.ObserveVisibleLine("allowed line")
	return guard
}

func newTestCaptureSession(t *testing.T, options CaptureOptions, backend *fakeCaptureBackend, guard *mediaGuard, budget *suiteMediaBudget) *captureSession {
	t.Helper()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	session, err := newCaptureSession(captureSessionConfig{
		Options:       options,
		Backend:       backend,
		Guard:         guard,
		StagingParent: t.TempDir(),
		ArtifactRoot:  filepath.Join(t.TempDir(), "artifacts"),
		ExampleKey:    "ck-train-e2e-demo-gui",
		Budget:        budget,
		Now:           func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	return session
}

func collectFiles(t *testing.T, root string) map[string][]byte {
	t.Helper()
	files := make(map[string][]byte)
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		content, err := os.ReadFile(path) //nolint:gosec // test walks a controlled temporary artifact tree.
		if err != nil {
			return err
		}
		files[filepath.ToSlash(rel)] = content
		return nil
	})
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return files
}

func TestCaptureLimitsDefaultsAndNormalization(t *testing.T) {
	defaults := defaultCaptureLimits()
	if defaults.MaxWidth != 640 || defaults.MaxHeight != 480 || defaults.MaxFPS != 10 || defaults.MaxDuration != 60*time.Second ||
		defaults.MaxFrames != 300 || defaults.MaxBytes != 20<<20 || defaults.QueueDepth != 64 || defaults.SuiteMediaBudget != 200<<20 {
		t.Fatalf("defaults=%+v", defaults)
	}
	normalized := normalizeCaptureLimits(CaptureLimits{})
	if normalized != defaults {
		t.Fatalf("normalized=%+v want=%+v", normalized, defaults)
	}
}

func TestCaptureSessionModesCheckpointsAndPublish(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	t.Run("off publishes nothing", func(t *testing.T) {
		backend := newFakeCaptureBackend()
		backend.configureDefaultScreenshots()
		budget := newSuiteMediaBudget(1 << 20)
		session := newTestCaptureSession(t, CaptureOptions{Screenshots: captureOff, Video: captureOff, Limits: defaultCaptureLimits()}, backend, approvedMediaGuard(), budget)
		if err := session.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := session.Checkpoint(context.Background(), "ready"); err != nil {
			t.Fatal(err)
		}
		backend.Emit([]byte("frame"), now)
		if err := session.Stop(context.Background(), captureOutcome{Passed: true}); err != nil {
			t.Fatal(err)
		}
		result := session.Publish(captureOutcome{Passed: true})
		if len(result.Artifacts) != 0 || len(result.Errors) != 0 {
			t.Fatalf("off mode produced artifacts/errors: %+v", result)
		}
		if backend.StartCalls() != 0 || len(backend.ScreenshotCalls()) != 0 {
			t.Fatalf("off mode invoked backend: start=%d screenshots=%v", backend.StartCalls(), backend.ScreenshotCalls())
		}
		if _, err := os.Stat(session.StagingDir()); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("staging not removed: %v", err)
		}
	})

	t.Run("always publishes checkpoints video and diagnostics", func(t *testing.T) {
		backend := newFakeCaptureBackend()
		backend.configureDefaultScreenshots()
		budget := newSuiteMediaBudget(1 << 20)
		guard := approvedMediaGuard()
		session := newTestCaptureSession(t, CaptureOptions{Screenshots: captureAlways, Video: captureAlways, Limits: defaultCaptureLimits()}, backend, guard, budget)
		if err := session.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := session.Checkpoint(context.Background(), "ready"); err != nil {
			t.Fatal(err)
		}
		for index := 0; index < 3; index++ {
			backend.Emit([]byte{byte(index), 1, 2, 3}, now.Add(time.Duration(index)*200*time.Millisecond))
		}
		if err := session.StageVerificationResults([]challenges.Check{{ID: "ns", Type: "resource_exists", Message: "ok"}}, []verifyResult{{ID: "ns", Type: "resource_exists", Passed: true}}); err != nil {
			t.Fatal(err)
		}
		if err := session.Stop(context.Background(), captureOutcome{Passed: true}); err != nil {
			t.Fatal(err)
		}
		result := session.Publish(captureOutcome{Passed: true})
		if len(result.Errors) != 0 {
			t.Fatalf("publish errors: %+v", result.Errors)
		}
		if len(result.Artifacts) < 5 {
			t.Fatalf("expected screenshots, video, transcript, verification; got %v", result.Artifacts)
		}
		root := filepath.Dir(result.Artifacts[0])
		files := collectFiles(t, root)
		foundVideo := false
		for name, content := range files {
			lower := strings.ToLower(name)
			if strings.Contains(lower, "kubeconfig") || strings.Contains(lower, "profile") {
				t.Fatalf("credential-like file published: %s", name)
			}
			switch {
			case strings.HasSuffix(lower, ".png"), strings.HasSuffix(lower, ".jpg"), strings.HasSuffix(lower, ".zip"), strings.HasSuffix(lower, ".txt"), strings.HasSuffix(lower, ".json"):
			default:
				t.Fatalf("unexpected artifact type: %s", name)
			}
			if strings.HasSuffix(lower, ".zip") {
				foundVideo = true
				reader, err := zip.NewReader(bytes.NewReader(content), int64(len(content)))
				if err != nil {
					t.Fatalf("invalid video archive: %v", err)
				}
				if len(reader.File) < 4 {
					t.Fatalf("video archive entries=%d", len(reader.File))
				}
			}
		}
		if !foundVideo {
			t.Fatalf("video archive missing: %v", files)
		}
		if _, err := os.Stat(session.StagingDir()); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("staging not removed: %v", err)
		}
		if budget.Used() == 0 {
			t.Fatal("media budget not accounted for published media")
		}
	})

	t.Run("on-failure discards successful media", func(t *testing.T) {
		backend := newFakeCaptureBackend()
		backend.configureDefaultScreenshots()
		budget := newSuiteMediaBudget(1 << 20)
		session := newTestCaptureSession(t, CaptureOptions{Screenshots: captureOnFailure, Video: captureOnFailure, Limits: defaultCaptureLimits()}, backend, approvedMediaGuard(), budget)
		if err := session.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := session.Checkpoint(context.Background(), "ready"); err != nil {
			t.Fatal(err)
		}
		if len(backend.ScreenshotCalls()) != 0 {
			t.Fatalf("on-failure checkpoint captured on success path: %v", backend.ScreenshotCalls())
		}
		backend.Emit([]byte("frame"), now)
		if err := session.Stop(context.Background(), captureOutcome{Passed: true}); err != nil {
			t.Fatal(err)
		}
		if len(backend.ScreenshotCalls()) != 0 {
			t.Fatalf("on-failure success captured screenshots: %v", backend.ScreenshotCalls())
		}
		result := session.Publish(captureOutcome{Passed: true})
		if len(result.Artifacts) != 0 {
			t.Fatalf("successful on-failure example retained media: %v", result.Artifacts)
		}
		if budget.Used() != 0 {
			t.Fatalf("budget not released on discard: %d", budget.Used())
		}
		if _, err := os.Stat(session.StagingDir()); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("staging not removed: %v", err)
		}
	})

	t.Run("on-failure retains failed media", func(t *testing.T) {
		backend := newFakeCaptureBackend()
		backend.configureDefaultScreenshots()
		budget := newSuiteMediaBudget(1 << 20)
		session := newTestCaptureSession(t, CaptureOptions{Screenshots: captureOnFailure, Video: captureOnFailure, Limits: defaultCaptureLimits()}, backend, approvedMediaGuard(), budget)
		if err := session.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		backend.Emit([]byte("frame"), now)
		if err := session.Stop(context.Background(), captureOutcome{Passed: false}); err != nil {
			t.Fatal(err)
		}
		result := session.Publish(captureOutcome{Passed: false})
		if len(result.Errors) != 0 || len(result.Artifacts) == 0 {
			t.Fatalf("failed on-failure example lost media: %+v", result)
		}
		root := filepath.Dir(result.Artifacts[0])
		files := collectFiles(t, root)
		foundFailureScreenshot := false
		foundVideo := false
		for name := range files {
			if strings.Contains(name, "failure-terminal") {
				foundFailureScreenshot = true
			}
			if strings.HasSuffix(name, ".zip") {
				foundVideo = true
			}
		}
		if !foundFailureScreenshot || !foundVideo {
			t.Fatalf("missing failure artifacts: %v", files)
		}
	})
}

func TestCaptureSessionScreenshotFallback(t *testing.T) {
	backend := newFakeCaptureBackend()
	backend.setScreenshot("", fakeScreenshotResult{data: []byte("viewport"), mediaType: "image/png"})
	backend.setScreenshot("#terminal", fakeScreenshotResult{err: errors.New("missing element")})
	backend.setScreenshot("#status-box", fakeScreenshotResult{err: errors.New("missing element")})
	backend.setScreenshot("#results-list", fakeScreenshotResult{err: errors.New("missing element")})
	session := newTestCaptureSession(t, CaptureOptions{Screenshots: captureAlways, Video: captureOff, Limits: defaultCaptureLimits()}, backend, approvedMediaGuard(), newSuiteMediaBudget(1<<20))
	if err := session.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := session.Checkpoint(context.Background(), "ready"); err != nil {
		t.Fatalf("fallback checkpoint failed: %v", err)
	}
	if err := session.Stop(context.Background(), captureOutcome{Passed: true}); err != nil {
		t.Fatal(err)
	}
	result := session.Publish(captureOutcome{Passed: true})
	found := false
	for _, artifact := range result.Artifacts {
		if strings.Contains(artifact, "ready-viewport.png") {
			found = true
		}
	}
	if !found {
		t.Fatalf("viewport fallback missing: %+v", result)
	}
}

func TestCaptureSessionCaptureErrorsAreSeparateAndNeutral(t *testing.T) {
	backend := newFakeCaptureBackend()
	backend.setStartError(errors.New("SENTINEL_BACKEND_START"))
	backend.setStopError(errors.New("SENTINEL_BACKEND_STOP"))
	backend.setScreenshot("#terminal", fakeScreenshotResult{err: errors.New("SENTINEL_SCREENSHOT")})
	session := newTestCaptureSession(t, CaptureOptions{Screenshots: captureOnFailure, Video: captureAlways, Limits: defaultCaptureLimits()}, backend, approvedMediaGuard(), newSuiteMediaBudget(1<<20))
	if err := session.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := session.Stop(context.Background(), captureOutcome{Passed: false}); err == nil {
		t.Fatal("expected capture stop/screenshot errors")
	}
	result := session.Publish(captureOutcome{Passed: false})
	for _, issue := range append(result.Errors, session.CaptureErrors()...) {
		if strings.Contains(issue, "SENTINEL") {
			t.Fatalf("capture error leaked raw backend error: %q", issue)
		}
	}
	if !containsSubstring(session.CaptureErrors(), "backend_start_failed") || !containsSubstring(session.CaptureErrors(), "backend_stop_failed") {
		t.Fatalf("capture start/stop errors not reported separately: %v", session.CaptureErrors())
	}
	if len(result.Errors) == 0 && len(session.CaptureErrors()) == 0 {
		t.Fatal("expected capture errors to be reported")
	}
}

func TestCaptureSessionThrottleCapsQueueAndAcksAllFrames(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	gate := make(chan struct{})
	backend := newFakeCaptureBackend()
	budget := newSuiteMediaBudget(1 << 20)
	session, err := newCaptureSession(captureSessionConfig{
		Options: CaptureOptions{
			Screenshots: captureOff,
			Video:       captureAlways,
			Limits: CaptureLimits{
				MaxWidth:         640,
				MaxHeight:        480,
				MaxFPS:           10,
				MaxDuration:      time.Second,
				MaxFrames:        3,
				MaxBytes:         1000,
				QueueDepth:       2,
				SuiteMediaBudget: 1 << 20,
			},
		},
		Backend:       backend,
		Guard:         approvedMediaGuard(),
		StagingParent: t.TempDir(),
		ArtifactRoot:  filepath.Join(t.TempDir(), "artifacts"),
		ExampleKey:    "throttle-gui",
		Budget:        budget,
		Now:           func() time.Time { return now },
		ProcessorGate: gate,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := session.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Queue depth 2: two queued, the rest dropped at the queue but all acked.
	backend.Emit([]byte("1234"), now)
	backend.Emit([]byte("5678"), now.Add(100*time.Millisecond))
	backend.Emit([]byte("abcd"), now.Add(200*time.Millisecond))
	backend.Emit([]byte("efgh"), now.Add(300*time.Millisecond))
	backend.Emit([]byte("ijkl"), now.Add(400*time.Millisecond))
	if backend.Acks() != 5 {
		t.Fatalf("acks=%d want 5", backend.Acks())
	}
	close(gate)
	if err := session.Stop(context.Background(), captureOutcome{Passed: true}); err != nil {
		t.Fatal(err)
	}
	stats := session.Stats()
	if stats.StoredFrames != 2 {
		t.Fatalf("stored=%d want 2 (queue depth)", stats.StoredFrames)
	}
	if stats.DroppedFrames != 3 {
		t.Fatalf("dropped=%d want 3", stats.DroppedFrames)
	}

	// Throttle and duration/caps with a fresh session.
	gate2 := make(chan struct{})
	backend2 := newFakeCaptureBackend()
	session2, err := newCaptureSession(captureSessionConfig{
		Options: CaptureOptions{
			Screenshots: captureOff,
			Video:       captureAlways,
			Limits: CaptureLimits{
				MaxWidth:         640,
				MaxHeight:        480,
				MaxFPS:           10,
				MaxDuration:      time.Second,
				MaxFrames:        2,
				MaxBytes:         1000,
				QueueDepth:       16,
				SuiteMediaBudget: 1 << 20,
			},
		},
		Backend:       backend2,
		Guard:         approvedMediaGuard(),
		StagingParent: t.TempDir(),
		ArtifactRoot:  filepath.Join(t.TempDir(), "artifacts"),
		ExampleKey:    "throttle-gui-2",
		Budget:        budget,
		Now:           func() time.Time { return now },
		ProcessorGate: gate2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := session2.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	backend2.Emit([]byte("aaaa"), now)
	backend2.Emit([]byte("bbbb"), now.Add(50*time.Millisecond))   // throttled
	backend2.Emit([]byte("cccc"), now.Add(100*time.Millisecond))  // stored
	backend2.Emit([]byte("dddd"), now.Add(200*time.Millisecond))  // exceeds MaxFrames
	backend2.Emit([]byte("eeee"), now.Add(1500*time.Millisecond)) // exceeds duration
	close(gate2)
	if err := session2.Stop(context.Background(), captureOutcome{Passed: true}); err != nil {
		t.Fatal(err)
	}
	stats2 := session2.Stats()
	if stats2.StoredFrames != 2 {
		t.Fatalf("throttle stored=%d want 2", stats2.StoredFrames)
	}
	if backend2.Acks() != 5 {
		t.Fatalf("throttle acks=%d want 5", backend2.Acks())
	}
}

func TestCaptureSessionByteAndSuiteBudgetCaps(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	t.Run("per-example byte cap", func(t *testing.T) {
		backend := newFakeCaptureBackend()
		for _, selector := range []string{"#terminal", "#status-box", "#results-list", ""} {
			backend.setScreenshot(selector, fakeScreenshotResult{data: []byte("123456"), mediaType: "image/png"})
		}
		budget := newSuiteMediaBudget(1 << 20)
		session, err := newCaptureSession(captureSessionConfig{
			Options: CaptureOptions{
				Screenshots: captureAlways,
				Video:       captureOff,
				Limits:      CaptureLimits{MaxWidth: 640, MaxHeight: 480, MaxFPS: 10, MaxDuration: time.Minute, MaxFrames: 10, MaxBytes: 8, QueueDepth: 16, SuiteMediaBudget: 1 << 20},
			},
			Backend:       backend,
			Guard:         approvedMediaGuard(),
			StagingParent: t.TempDir(),
			ArtifactRoot:  filepath.Join(t.TempDir(), "artifacts"),
			ExampleKey:    "bytes-gui",
			Budget:        budget,
			Now:           func() time.Time { return now },
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := session.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		_ = session.Checkpoint(context.Background(), "ready")
		if err := session.Stop(context.Background(), captureOutcome{Passed: true}); err != nil {
			t.Fatal(err)
		}
		if stats := session.Stats(); stats.ReservedBytes > 8 {
			t.Fatalf("byte cap violated: %+v", stats)
		}
		result := session.Publish(captureOutcome{Passed: true})
		for _, artifact := range result.Artifacts {
			if strings.HasSuffix(strings.ToLower(artifact), ".png") {
				info, err := os.Stat(artifact)
				if err != nil || info.Size() > 8 {
					t.Fatalf("published screenshot exceeds cap: %v %v", info, err)
				}
			}
		}
		if budget.Used() > 8 {
			t.Fatalf("suite budget exceeded: %d", budget.Used())
		}
	})

	t.Run("suite budget shared across sessions", func(t *testing.T) {
		budget := newSuiteMediaBudget(8)
		backend := newFakeCaptureBackend()
		for _, selector := range []string{"#terminal", "#status-box", "#results-list", ""} {
			backend.setScreenshot(selector, fakeScreenshotResult{data: []byte("123456"), mediaType: "image/png"})
		}
		session, err := newCaptureSession(captureSessionConfig{
			Options: CaptureOptions{
				Screenshots: captureAlways,
				Video:       captureOff,
				Limits:      CaptureLimits{MaxWidth: 640, MaxHeight: 480, MaxFPS: 10, MaxDuration: time.Minute, MaxFrames: 10, MaxBytes: 100, QueueDepth: 16, SuiteMediaBudget: 8},
			},
			Backend:       backend,
			Guard:         approvedMediaGuard(),
			StagingParent: t.TempDir(),
			ArtifactRoot:  filepath.Join(t.TempDir(), "artifacts"),
			ExampleKey:    "budget-gui-1",
			Budget:        budget,
			Now:           func() time.Time { return now },
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := session.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		_ = session.Checkpoint(context.Background(), "ready")
		if err := session.Stop(context.Background(), captureOutcome{Passed: true}); err != nil {
			t.Fatal(err)
		}
		firstResult := session.Publish(captureOutcome{Passed: true})
		if budget.Used() != 6 {
			t.Fatalf("budget used=%d want 6", budget.Used())
		}
		foundScreenshot := false
		for _, artifact := range firstResult.Artifacts {
			if strings.HasSuffix(strings.ToLower(artifact), ".png") {
				foundScreenshot = true
			}
		}
		if !foundScreenshot {
			t.Fatalf("first session screenshot missing: %+v", firstResult)
		}

		backend2 := newFakeCaptureBackend()
		for _, selector := range []string{"#terminal", "#status-box", "#results-list", ""} {
			backend2.setScreenshot(selector, fakeScreenshotResult{data: []byte("123456"), mediaType: "image/png"})
		}
		session2, err := newCaptureSession(captureSessionConfig{
			Options: CaptureOptions{
				Screenshots: captureAlways,
				Video:       captureOff,
				Limits:      CaptureLimits{MaxWidth: 640, MaxHeight: 480, MaxFPS: 10, MaxDuration: time.Minute, MaxFrames: 10, MaxBytes: 100, QueueDepth: 16, SuiteMediaBudget: 8},
			},
			Backend:       backend2,
			Guard:         approvedMediaGuard(),
			StagingParent: t.TempDir(),
			ArtifactRoot:  filepath.Join(t.TempDir(), "artifacts"),
			ExampleKey:    "budget-gui-2",
			Budget:        budget,
			Now:           func() time.Time { return now },
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := session2.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		_ = session2.Checkpoint(context.Background(), "ready")
		if err := session2.Stop(context.Background(), captureOutcome{Passed: true}); err != nil {
			t.Fatal(err)
		}
		if stats := session2.Stats(); stats.ReservedBytes != 0 {
			t.Fatalf("second session exceeded shared suite budget: %+v", stats)
		}
		session2.Publish(captureOutcome{Passed: true})
		if budget.Used() != 6 {
			t.Fatalf("budget used after second session=%d want 6", budget.Used())
		}
	})
}

func TestCaptureSessionRepeatedCheckpointsReplaceStagedArtifacts(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	backend := newFakeCaptureBackend()
	backend.configureDefaultScreenshots()
	session := newTestCaptureSession(t, CaptureOptions{Screenshots: captureAlways, Video: captureAlways, Limits: defaultCaptureLimits()}, backend, approvedMediaGuard(), newSuiteMediaBudget(1<<20))
	if err := session.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := session.Checkpoint(context.Background(), "ready"); err != nil {
		t.Fatal(err)
	}
	backend.setScreenshot("#status-box", fakeScreenshotResult{data: []byte("first-verified-status"), mediaType: "image/png"})
	if err := session.Checkpoint(context.Background(), "verified"); err != nil {
		t.Fatal(err)
	}
	backend.setScreenshot("#status-box", fakeScreenshotResult{data: []byte("final-verified-status"), mediaType: "image/png"})
	if err := session.Checkpoint(context.Background(), "verified"); err != nil {
		t.Fatal(err)
	}
	checks := []challenges.Check{{ID: "ns", Type: "resource_exists", Message: "ok"}}
	if err := session.StageVerificationResults(checks, []verifyResult{{ID: "ns", Type: "resource_exists", Passed: false}}, "111.111"); err != nil {
		t.Fatal(err)
	}
	if err := session.StageVerificationResults(checks, []verifyResult{{ID: "ns", Type: "resource_exists", Passed: true}}, "222.222"); err != nil {
		t.Fatal(err)
	}
	backend.Emit([]byte("frame"), now)
	if err := session.Stop(context.Background(), captureOutcome{Passed: true}); err != nil {
		t.Fatal(err)
	}
	result := session.Publish(captureOutcome{Passed: true})
	if len(result.Errors) != 0 {
		t.Fatalf("repeated staging produced publish errors: %v", result.Errors)
	}
	if len(result.Artifacts) != 9 {
		t.Fatalf("repeated staging artifact count=%d want 9: %v", len(result.Artifacts), result.Artifacts)
	}
	root := filepath.Dir(result.Artifacts[0])
	files := collectFiles(t, root)
	status := files["verified-status.png"]
	if string(status) != "final-verified-status" {
		t.Fatalf("latest verified screenshot not published: %q", status)
	}
	verification := string(files["verification.json"])
	if !strings.Contains(verification, "222.222") || strings.Contains(verification, "111.111") {
		t.Fatalf("latest verification diagnostics not published: %s", verification)
	}
}

func TestCaptureSessionMediaEligibilityFailsClosed(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	t.Run("transient sentinel invalidates whole session", func(t *testing.T) {
		guard := approvedMediaGuard()
		guard.ObservePTYBinary([]byte("SENTINEL_LEAK\r\n"))
		guard.ObserveVisibleLine("allowed line")
		if guard.Eligible() {
			t.Fatal("guard remained eligible after transient sentinel")
		}
		backend := newFakeCaptureBackend()
		backend.configureDefaultScreenshots()
		session := newTestCaptureSession(t, CaptureOptions{Screenshots: captureOnFailure, Video: captureOnFailure, Limits: defaultCaptureLimits()}, backend, guard, newSuiteMediaBudget(1<<20))
		if err := session.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		backend.Emit([]byte("frame"), now)
		if err := session.Stop(context.Background(), captureOutcome{Passed: false}); err != nil && captureErrorIssue(err) != "capture_media_ineligible" {
			t.Fatalf("unexpected stop error: %v", err)
		}
		result := session.Publish(captureOutcome{Passed: false})
		for _, artifact := range result.Artifacts {
			lower := strings.ToLower(artifact)
			if strings.HasSuffix(lower, ".png") || strings.HasSuffix(lower, ".jpg") || strings.HasSuffix(lower, ".zip") {
				t.Fatalf("ineligible media was published: %v", result.Artifacts)
			}
		}
		if !containsSubstring(result.Errors, "media_ineligible") && !containsSubstring(session.CaptureErrors(), "capture_media_ineligible") {
			t.Fatalf("media ineligibility not reported separately: result=%+v capture=%+v", result.Errors, session.CaptureErrors())
		}
	})
	t.Run("split frames sentinel invalidates", func(t *testing.T) {
		guard := approvedMediaGuard()
		guard.ObservePTYBinary([]byte("SEN"))
		if !guard.Eligible() {
			t.Fatal("guard became ineligible before completed line")
		}
		guard.ObservePTYBinary([]byte("TINEL"))
		guard.ObservePTYBinary([]byte("_SPLIT\r\n"))
		if guard.Eligible() {
			t.Fatal("split sentinel frames were not detected")
		}
	})
	t.Run("carriage return overwritten sentinel invalidates", func(t *testing.T) {
		guard := approvedMediaGuard()
		guard.ObservePTYBinary([]byte("SENTINEL_TRANSIENT\r"))
		if guard.Eligible() {
			t.Fatal("carriage return overwritten sentinel was not detected")
		}
	})
	t.Run("incomplete pty observation invalidates", func(t *testing.T) {
		guard := approvedMediaGuard()
		guard.ObservePTYBinary([]byte{0xff, 0xfe})
		guard.FinishPTY()
		if guard.Eligible() {
			t.Fatal("incomplete pty observation remained eligible")
		}
	})
	t.Run("wrong navigation invalidates", func(t *testing.T) {
		guard := approvedMediaGuard()
		guard.ObserveNavigation("http://127.0.0.1:8080/challenges/other", 200)
		if guard.Eligible() {
			t.Fatal("wrong navigation remained eligible")
		}
	})
	t.Run("missing visible observation invalidates", func(t *testing.T) {
		guard := newMediaGuard("http://127.0.0.1:8080/challenges/demo", []string{"allowed line"}, nil)
		guard.ObserveNavigation("http://127.0.0.1:8080/challenges/demo", 200)
		if guard.Eligible() {
			t.Fatal("guard eligible without visible observation")
		}
	})
	t.Run("split allowed frames and wrapped echo remain eligible", func(t *testing.T) {
		guard := approvedMediaGuard()
		guard.ObservePTYBinary([]byte("kubectl create deployment demo "))
		guard.ObservePTYBinary([]byte("--image=busybox:1.36 -n demo\r\n"))
		guard.ObservePTYBinary([]byte("\x1b[32mdeployment.apps/demo created\x1b[0m\r\n"))
		guard.ObservePTYBinary([]byte("CKTRAIN_STATUS_abc123=0\r\n"))
		guard.FinishPTY()
		if !guard.Eligible() {
			t.Fatalf("allowed split/wrapped output was rejected: %s", guard.Reason())
		}
	})
	t.Run("readline horizontal scroll redraw remains eligible", func(t *testing.T) {
		guard := approvedMediaGuard()
		guard.AllowLine(`kubectl patch deployment demo --type=json -p='[{"op":"replace"}]' -n demo`)
		guard.ObservePTYBinary([]byte(`kubectl patch deployment demo --type=json -p='[{"op":"replace"}]' -n demo`))
		guard.ObservePTYBinary([]byte("\r<p='[{\"op\":\"replace\"}]' -n demo" + strings.Repeat(" ", 80) + "\b\b\b\r\n"))
		guard.ObservePTYBinary([]byte("deployment.apps/demo created\r\n"))
		guard.FinishPTY()
		if !guard.Eligible() {
			t.Fatalf("readline redraw was rejected: %s", guard.Reason())
		}
	})
}

func TestRenderedSentinelResourceDetailDisqualifiesMediaThroughDOMObservation(t *testing.T) {
	expectedURL := "http://127.0.0.1:8080/challenges/demo"
	env := channelEnv{
		ExpectedChecks: []challenges.Check{{
			ID:       "deploy",
			Type:     "deployment_available",
			Message:  "Deployment web existiert.",
			Resource: challenges.ResourceRef{APIVersion: "apps/v1", Kind: "Deployment", Name: "web"},
		}},
	}
	guard := buildMediaGuard(expectedURL, env)
	guard.ObserveNavigation(expectedURL, 200)
	guard.ObserveVisibleLine("Terminal verbunden")
	guard.ObserveVisibleLine("Deployment/web fehlt")
	if !guard.Eligible() {
		t.Fatalf("validated resource detail was rejected: %s", guard.Reason())
	}
	guard.ObserveVisibleLine("Deployment/unvalidated fehlt")
	if guard.Eligible() || guard.Reason() != "unknown_visible_text" {
		t.Fatalf("unvalidated resource name was not rejected: eligible=%v reason=%q", guard.Eligible(), guard.Reason())
	}

	guard = buildMediaGuard(expectedURL, env)
	guard.ObserveNavigation(expectedURL, 200)
	guard.ObserveVisibleLine("Nicht alle Checks sind bestanden.")
	guard.ObserveVisibleLine("Terminal verbunden")

	backend := newFakeCaptureBackend()
	backend.configureDefaultScreenshots()
	budget := newSuiteMediaBudget(1 << 20)
	session := newTestCaptureSession(t, CaptureOptions{Screenshots: captureAlways, Video: captureOff, Limits: defaultCaptureLimits()}, backend, guard, budget)
	if err := session.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := session.Checkpoint(context.Background(), "ready"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for len(backend.ScreenshotCalls()) < 3 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if len(backend.ScreenshotCalls()) < 3 {
		t.Fatalf("ready screenshots not staged before sentinel observation: %v", backend.ScreenshotCalls())
	}
	channel := &guiChannel{guard: guard, capture: session}
	channel.observeDOMState(renderedDOMState{
		StatusPresent:   true,
		ResultsPresent:  true,
		TerminalPresent: true,
		StatusText:      "Nicht alle Checks sind bestanden.",
		TerminalStatus:  "Terminal verbunden",
		Rows: []renderedDOMRow{{
			Class:   "fail",
			Text:    "Deployment web existiert.Deployment/SENTINEL_SECRET fehlt",
			Message: "Deployment web existiert.",
			Detail:  "Deployment/SENTINEL_SECRET fehlt",
		}},
	})
	if guard.Eligible() || guard.Reason() != "sensitive_content" {
		t.Fatalf("sentinel resource detail bypassed media guard: eligible=%v reason=%q", guard.Eligible(), guard.Reason())
	}
	if err := session.Stop(context.Background(), captureOutcome{Passed: true}); err != nil {
		t.Fatal(err)
	}
	result := session.Publish(captureOutcome{Passed: true})
	for _, artifact := range result.Artifacts {
		lower := strings.ToLower(artifact)
		if strings.HasSuffix(lower, ".png") || strings.HasSuffix(lower, ".jpg") || strings.HasSuffix(lower, ".jpeg") || strings.HasSuffix(lower, ".zip") {
			t.Fatalf("media published after sentinel DOM detail: %v", result.Artifacts)
		}
	}
	if len(result.Artifacts) == 0 {
		t.Fatal("sanitized diagnostics missing after media rejection")
	}
}

func TestRenderedErrorStateDropsMediaAndKeepsSanitizedDiagnostics(t *testing.T) {
	backend := newFakeCaptureBackend()
	backend.configureDefaultScreenshots()
	budget := newSuiteMediaBudget(1 << 20)
	guard := approvedMediaGuard()
	session := newTestCaptureSession(t, CaptureOptions{Screenshots: captureAlways, Video: captureOnFailure, Limits: defaultCaptureLimits()}, backend, guard, budget)
	if err := session.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := session.Checkpoint(context.Background(), "ready"); err != nil {
		t.Fatal(err)
	}
	checks := []challenges.Check{{ID: "ns", Type: "resource_exists", Message: "ok"}}
	if err := session.StageVerificationResults(checks, []verifyResult{{ID: "ns", Type: "resource_exists", Passed: true}}); err != nil {
		t.Fatal(err)
	}
	channel := &guiChannel{guard: guard, capture: session}
	channel.recordRenderedFailure(renderedDOMState{
		StatusPresent:   true,
		ResultsPresent:  true,
		TerminalPresent: true,
		StatusText:      "SENTINEL_SERVER_ERROR",
		StatusClass:     "status-error",
		TerminalStatus:  "Terminal verbunden",
	}, "rendered_error_state")
	if guard.Eligible() {
		t.Fatal("rendered error state left media eligible")
	}
	if err := session.Stop(context.Background(), captureOutcome{Passed: false}); err != nil {
		if captureErrorIssue(err) != "capture_media_ineligible" {
			t.Fatalf("unexpected stop error: %v", err)
		}
	}
	result := session.Publish(captureOutcome{Passed: false})
	if !containsSubstring(result.Errors, "media_ineligible") && !containsSubstring(session.CaptureErrors(), "media_ineligible") {
		t.Fatalf("media ineligibility not reported: result=%+v capture=%v", result.Errors, session.CaptureErrors())
	}
	artifactNames := make([]string, 0, len(result.Artifacts))
	for _, artifact := range result.Artifacts {
		lower := strings.ToLower(artifact)
		if strings.HasSuffix(lower, ".png") || strings.HasSuffix(lower, ".jpg") || strings.HasSuffix(lower, ".jpeg") || strings.HasSuffix(lower, ".zip") {
			t.Fatalf("media published after rendered error state: %v", result.Artifacts)
		}
		artifactNames = append(artifactNames, filepath.Base(artifact))
	}
	if !containsString(artifactNames, "transcript.txt") || !containsString(artifactNames, "verification.json") {
		t.Fatalf("sanitized diagnostics missing: %v", result.Artifacts)
	}
	for _, artifact := range result.Artifacts {
		content, err := os.ReadFile(artifact) //nolint:gosec // artifact path comes from test-controlled capture output.
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(content), "SENTINEL") {
			t.Fatalf("diagnostic leaked sentinel content: %s", artifact)
		}
	}
}

func TestCaptureSessionSanitizedDiagnosticsExcludeCredentialsAndSentinels(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	runtimeDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(runtimeDir, "kubeconfig"), []byte("SENTINEL_KUBECONFIG_TOKEN"), 0o600); err != nil {
		t.Fatal(err)
	}
	profileDir := filepath.Join(runtimeDir, "browser-profile")
	if err := os.MkdirAll(profileDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profileDir, "Cookies"), []byte("SENTINEL_PROFILE_COOKIE"), 0o600); err != nil {
		t.Fatal(err)
	}
	guard := approvedMediaGuard()
	guard.ObservePTYBinary([]byte("SENTINEL_PTY_LINE\r\n"))
	backend := newFakeCaptureBackend()
	backend.configureDefaultScreenshots()
	artifactRoot := filepath.Join(t.TempDir(), "artifacts")
	session, err := newCaptureSession(captureSessionConfig{
		Options:       CaptureOptions{Screenshots: captureOnFailure, Video: captureOnFailure, Limits: defaultCaptureLimits()},
		Backend:       backend,
		Guard:         guard,
		StagingParent: runtimeDir,
		ArtifactRoot:  artifactRoot,
		ExampleKey:    "ck-train-e2e-demo-gui",
		Budget:        newSuiteMediaBudget(1 << 20),
		Now:           func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := session.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	backend.Emit([]byte("frame"), now)
	if err := session.StageTranscript([]string{"allowed line", "SENTINEL_TRANSCRIPT_LINE"}); err != nil {
		t.Fatal(err)
	}
	checks := []challenges.Check{{ID: "deployment-available", Type: "deployment_available", Message: "ok", MinAvailable: 3}}
	if err := session.StageVerificationResults(checks, []verifyResult{{ID: "deployment-available", Type: "deployment_available", Passed: false, Detail: "SENTINEL_VERIFIER_DETAIL"}}, "123.456", "SENTINEL_REQUEST_ID"); err != nil {
		t.Fatal(err)
	}
	if err := session.Stop(context.Background(), captureOutcome{Passed: false}); err != nil && captureErrorIssue(err) != "capture_media_ineligible" {
		t.Fatalf("unexpected stop error: %v", err)
	}
	result := session.Publish(captureOutcome{Passed: false})
	if len(result.Artifacts) == 0 {
		t.Fatalf("sanitized diagnostics missing: %+v", result)
	}
	files := collectFiles(t, artifactRoot)
	if len(files) == 0 {
		t.Fatal("no published files")
	}
	for name, content := range files {
		if strings.Contains(string(content), "SENTINEL") {
			t.Fatalf("published file %s leaked sentinel content", name)
		}
		if strings.Contains(strings.ToLower(name), "kubeconfig") || strings.Contains(strings.ToLower(name), "cookie") || strings.Contains(strings.ToLower(name), "profile") {
			t.Fatalf("credential-bearing file published: %s", name)
		}
		if strings.HasSuffix(strings.ToLower(name), ".json") && !strings.Contains(string(content), "123.456") {
			t.Fatalf("sanitized request id missing from %s: %s", name, content)
		}
	}
	if _, err := os.Stat(session.StagingDir()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staging not removed: %v", err)
	}
}

func TestSuiteMediaBudgetParallelSessions(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	budget := newSuiteMediaBudget(12)
	const sessions = 4
	results := make(chan capturePublishResult, sessions)
	var wg sync.WaitGroup
	for index := 0; index < sessions; index++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			backend := newFakeCaptureBackend()
			for _, selector := range []string{"#terminal", "#status-box", "#results-list", ""} {
				backend.setScreenshot(selector, fakeScreenshotResult{data: []byte("123456"), mediaType: "image/png"})
			}
			session, err := newCaptureSession(captureSessionConfig{
				Options: CaptureOptions{
					Screenshots: captureAlways,
					Video:       captureOff,
					Limits:      CaptureLimits{MaxWidth: 640, MaxHeight: 480, MaxFPS: 10, MaxDuration: time.Minute, MaxFrames: 10, MaxBytes: 100, QueueDepth: 16, SuiteMediaBudget: 12},
				},
				Backend:       backend,
				Guard:         approvedMediaGuard(),
				StagingParent: t.TempDir(),
				ArtifactRoot:  filepath.Join(t.TempDir(), "artifacts"),
				ExampleKey:    fmt.Sprintf("parallel-%d", index),
				Budget:        budget,
				Now:           func() time.Time { return now },
			})
			if err != nil {
				results <- capturePublishResult{Errors: []string{"capture_staging_failed"}}
				return
			}
			_ = session.Start(context.Background())
			_ = session.Checkpoint(context.Background(), "ready")
			_ = session.Stop(context.Background(), captureOutcome{Passed: true})
			results <- session.Publish(captureOutcome{Passed: true})
		}(index)
	}
	wg.Wait()
	close(results)
	publishedBytes := int64(0)
	for result := range results {
		for _, artifact := range result.Artifacts {
			if strings.HasSuffix(strings.ToLower(artifact), ".png") {
				info, err := os.Stat(artifact)
				if err != nil {
					t.Fatal(err)
				}
				publishedBytes += info.Size()
			}
		}
	}
	if publishedBytes > 12 || budget.Used() > 12 {
		t.Fatalf("parallel suite budget exceeded: published=%d used=%d", publishedBytes, budget.Used())
	}
}

func TestCaptureRetentionMatrixByKindAndOutcome(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	modes := []string{captureOff, captureOnFailure, captureAlways}
	for _, screenshots := range modes {
		for _, video := range modes {
			for _, passed := range []bool{true, false} {
				name := fmt.Sprintf("screenshots=%s_video=%s_passed=%t", screenshots, video, passed)
				t.Run(name, func(t *testing.T) {
					backend := newFakeCaptureBackend()
					backend.configureDefaultScreenshots()
					budget := newSuiteMediaBudget(1 << 20)
					session := newTestCaptureSession(t, CaptureOptions{Screenshots: screenshots, Video: video, Limits: defaultCaptureLimits()}, backend, approvedMediaGuard(), budget)
					if err := session.Start(context.Background()); err != nil {
						t.Fatal(err)
					}
					if err := session.Checkpoint(context.Background(), "ready"); err != nil {
						t.Fatal(err)
					}
					backend.Emit([]byte("frame"), now)
					checks := []challenges.Check{{ID: "ns", Type: "resource_exists", Message: "ok"}}
					if err := session.StageVerificationResults(checks, []verifyResult{{ID: "ns", Type: "resource_exists", Passed: true}}); err != nil {
						t.Fatal(err)
					}
					if err := session.Stop(context.Background(), captureOutcome{Passed: passed}); err != nil {
						t.Fatal(err)
					}
					result := session.Publish(captureOutcome{Passed: passed})
					if len(result.Errors) != 0 {
						t.Fatalf("publish errors: %v", result.Errors)
					}
					retainScreenshots := screenshots == captureAlways || (screenshots == captureOnFailure && !passed)
					retainVideo := video == captureAlways || (video == captureOnFailure && !passed)
					retainDiagnostics := retainScreenshots || retainVideo
					foundScreenshot, foundVideo, foundTranscript, foundVerification := false, false, false, false
					publishedMediaBytes := int64(0)
					for _, artifact := range result.Artifacts {
						lower := strings.ToLower(artifact)
						base := filepath.Base(lower)
						info, err := os.Stat(artifact)
						if err != nil {
							t.Fatal(err)
						}
						switch {
						case strings.HasSuffix(lower, ".png") || strings.HasSuffix(lower, ".jpg") || strings.HasSuffix(lower, ".jpeg"):
							foundScreenshot = true
							publishedMediaBytes += info.Size()
						case strings.HasSuffix(lower, ".zip"):
							foundVideo = true
							publishedMediaBytes += info.Size()
						case base == "transcript.txt":
							foundTranscript = true
						case base == "verification.json":
							foundVerification = true
						default:
							t.Fatalf("unexpected artifact %q", artifact)
						}
					}
					if foundScreenshot != retainScreenshots {
						t.Fatalf("screenshots present=%v want=%v artifacts=%v", foundScreenshot, retainScreenshots, result.Artifacts)
					}
					if foundVideo != retainVideo {
						t.Fatalf("video present=%v want=%v artifacts=%v", foundVideo, retainVideo, result.Artifacts)
					}
					if foundTranscript != retainDiagnostics || foundVerification != retainDiagnostics {
						t.Fatalf("diagnostics transcript=%v verification=%v want=%v artifacts=%v", foundTranscript, foundVerification, retainDiagnostics, result.Artifacts)
					}
					if budget.Used() != publishedMediaBytes {
						t.Fatalf("budget used=%d published media bytes=%d", budget.Used(), publishedMediaBytes)
					}
				})
			}
		}
	}
}

type slowCaptureBackend struct {
	release chan struct{}
}

func (b *slowCaptureBackend) wait(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-b.release:
		return nil
	}
}

func (b *slowCaptureBackend) StartScreencast(ctx context.Context, _ CaptureLimits, _ func(captureFrame)) error {
	return b.wait(ctx)
}

func (b *slowCaptureBackend) StopScreencast(ctx context.Context) error {
	return b.wait(ctx)
}

func (b *slowCaptureBackend) CaptureScreenshot(ctx context.Context, _ string) ([]byte, string, error) {
	if err := b.wait(ctx); err != nil {
		return nil, "", err
	}
	return []byte("slow-png"), "image/png", nil
}

func TestSlowCaptureBackendDoesNotAffectAutomationDeadline(t *testing.T) {
	release := make(chan struct{})
	backend := &slowCaptureBackend{release: release}
	session, err := newCaptureSession(captureSessionConfig{
		Options:          CaptureOptions{Screenshots: captureAlways, Video: captureAlways, Limits: defaultCaptureLimits()},
		Backend:          backend,
		Guard:            approvedMediaGuard(),
		StagingParent:    t.TempDir(),
		ArtifactRoot:     filepath.Join(t.TempDir(), "artifacts"),
		ExampleKey:       "slow-gui",
		Budget:           newSuiteMediaBudget(1 << 20),
		OperationTimeout: 30 * time.Millisecond,
		StopTimeout:      60 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	runAutomation := func(withCapture bool) (bool, time.Duration) {
		autoCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		start := time.Now()
		if withCapture {
			if err := session.Start(autoCtx); err != nil {
				t.Fatalf("capture start blocked/failed automation: %v", err)
			}
			if elapsed := time.Since(start); elapsed > 15*time.Millisecond {
				t.Fatalf("capture startup consumed automation deadline: %s", elapsed)
			}
		}
		if withCapture {
			checkpointStart := time.Now()
			if err := session.Checkpoint(autoCtx, "ready"); err != nil {
				t.Fatalf("checkpoint failed: %v", err)
			}
			if elapsed := time.Since(checkpointStart); elapsed > 15*time.Millisecond {
				t.Fatalf("checkpoint blocked automation for %s", elapsed)
			}
		}
		time.Sleep(5 * time.Millisecond)
		passed := autoCtx.Err() == nil
		if withCapture {
			_ = session.Stop(context.Background(), captureOutcome{Passed: true})
			_ = session.Publish(captureOutcome{Passed: true})
		}
		return passed, time.Since(start)
	}
	enabledPassed, enabledDuration := runAutomation(true)
	disabledPassed, disabledDuration := runAutomation(false)
	close(release)
	if !enabledPassed || !disabledPassed {
		t.Fatalf("automation outcome changed: capture=%v disabled=%v", enabledPassed, disabledPassed)
	}
	if enabledDuration > 500*time.Millisecond {
		t.Fatalf("slow capture backend was not bounded: %s", enabledDuration)
	}
	if disabledDuration > 200*time.Millisecond {
		t.Fatalf("capture-disabled automation unexpectedly slow: %s", disabledDuration)
	}
}

func TestVerificationDiagnosticWriteIsIsolatedFromAutomationDeadline(t *testing.T) {
	writeEntered := make(chan struct{})
	writeRelease := make(chan struct{})
	var enteredOnce sync.Once
	budget := newSuiteMediaBudget(1 << 20)
	session, err := newCaptureSession(captureSessionConfig{
		Options:          CaptureOptions{Screenshots: captureAlways, Video: captureOff, Limits: defaultCaptureLimits()},
		Backend:          newFakeCaptureBackend(),
		Guard:            approvedMediaGuard(),
		StagingParent:    t.TempDir(),
		ArtifactRoot:     filepath.Join(t.TempDir(), "artifacts"),
		ExampleKey:       "slow-diagnostic",
		Budget:           budget,
		OperationTimeout: 30 * time.Millisecond,
		StopTimeout:      60 * time.Millisecond,
		WriteFile: func(path string, data []byte, perm os.FileMode) error {
			if filepath.Base(path) == "verification.json" {
				enteredOnce.Do(func() { close(writeEntered) })
				<-writeRelease
			}
			return os.WriteFile(path, data, perm)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := session.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	autoCtx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	checks := []challenges.Check{{ID: "ns", Type: "resource_exists", Message: "ok"}}
	start := time.Now()
	if err := session.StageVerificationResults(checks, []verifyResult{{ID: "ns", Type: "resource_exists", Passed: true}}); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 25*time.Millisecond {
		t.Fatalf("diagnostic staging blocked automation for %s", elapsed)
	}
	<-writeEntered
	if autoCtx.Err() != nil {
		t.Fatal("blocked diagnostic write consumed automation deadline")
	}
	stopStart := time.Now()
	stopErr := session.Stop(context.Background(), captureOutcome{Passed: true})
	if elapsed := time.Since(stopStart); elapsed > 500*time.Millisecond {
		t.Fatalf("stop not bounded while diagnostic write blocked: %s", elapsed)
	}
	if stopErr == nil {
		t.Fatal("expected bounded stop timeout while diagnostic write blocked")
	}
	close(writeRelease)
	<-session.workerDone
	_ = session.Publish(captureOutcome{Passed: true})
}

func TestFailedDiagnosticPublicationDoesNotConsumeSharedMediaBudget(t *testing.T) {
	budget := newSuiteMediaBudget(1 << 20)
	mediaBackend := newFakeCaptureBackend()
	mediaBackend.setScreenshot("#terminal", fakeScreenshotResult{data: []byte("123456789012"), mediaType: "image/png"})
	mediaBackend.setScreenshot("#status-box", fakeScreenshotResult{err: errors.New("missing")})
	mediaBackend.setScreenshot("#results-list", fakeScreenshotResult{err: errors.New("missing")})
	mediaBackend.setScreenshot("", fakeScreenshotResult{err: errors.New("missing")})
	mediaSession := newTestCaptureSession(t, CaptureOptions{Screenshots: captureAlways, Video: captureOff, Limits: defaultCaptureLimits()}, mediaBackend, approvedMediaGuard(), budget)
	if err := mediaSession.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := mediaSession.Checkpoint(context.Background(), "ready"); err != nil {
		t.Fatal(err)
	}
	if err := mediaSession.Stop(context.Background(), captureOutcome{Passed: true}); err != nil {
		t.Fatal(err)
	}
	mediaResult := mediaSession.Publish(captureOutcome{Passed: true})
	foundMedia := false
	for _, artifact := range mediaResult.Artifacts {
		if strings.HasSuffix(strings.ToLower(artifact), ".png") {
			foundMedia = true
		}
	}
	if !foundMedia {
		t.Fatalf("media session artifacts=%v", mediaResult.Artifacts)
	}
	usedAfterMedia := budget.Used()
	if usedAfterMedia != 12 {
		t.Fatalf("media budget used=%d want 12", usedAfterMedia)
	}

	diagSession := newTestCaptureSession(t, CaptureOptions{Screenshots: captureAlways, Video: captureOff, Limits: defaultCaptureLimits()}, newFakeCaptureBackend(), approvedMediaGuard(), budget)
	if diagSession.artifactDir == "" {
		t.Fatal("diagnostic upload dir missing")
	}
	if err := os.Symlink(filepath.Join(t.TempDir(), "target.json"), filepath.Join(diagSession.artifactDir, "verification.json")); err != nil {
		t.Fatal(err)
	}
	if err := diagSession.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	checks := []challenges.Check{{ID: "ns", Type: "resource_exists", Message: "ok"}}
	if err := diagSession.StageVerificationResults(checks, []verifyResult{{ID: "ns", Type: "resource_exists", Passed: true}}); err != nil {
		t.Fatal(err)
	}
	if err := diagSession.Stop(context.Background(), captureOutcome{Passed: true}); err != nil {
		t.Fatal(err)
	}
	diagResult := diagSession.Publish(captureOutcome{Passed: true})
	if !containsString(diagResult.Errors, "capture_publish_failed") {
		t.Fatalf("diagnostic publication failure missing: %+v", diagResult)
	}
	if budget.Used() != usedAfterMedia {
		t.Fatalf("diagnostic publication failure changed shared media budget: used=%d want=%d", budget.Used(), usedAfterMedia)
	}
}

func TestTransientPTYOverwrittenSentinelDropsMedia(t *testing.T) {
	guard := approvedMediaGuard()
	backend := newFakeCaptureBackend()
	backend.configureDefaultScreenshots()
	budget := newSuiteMediaBudget(1 << 20)
	session := newTestCaptureSession(t, CaptureOptions{Screenshots: captureAlways, Video: captureOff, Limits: defaultCaptureLimits()}, backend, guard, budget)
	if err := session.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := session.Checkpoint(context.Background(), "ready"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for len(backend.ScreenshotCalls()) < 3 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	guard.ObservePTYBinary([]byte("SENTINEL"))
	guard.ObservePTYBinary([]byte("\b\b\b\b\b\b\b\b"))
	if guard.Eligible() || guard.Reason() != "sensitive_content" {
		t.Fatalf("backspace-overwritten sentinel remained eligible: eligible=%v reason=%q", guard.Eligible(), guard.Reason())
	}
	guard.ObservePTYBinary([]byte("ck-train>\r\n"))
	if guard.Eligible() {
		t.Fatal("overwritten sentinel regained eligibility")
	}
	if err := session.Stop(context.Background(), captureOutcome{Passed: true}); err != nil {
		t.Fatal(err)
	}
	result := session.Publish(captureOutcome{Passed: true})
	for _, artifact := range result.Artifacts {
		lower := strings.ToLower(artifact)
		if strings.HasSuffix(lower, ".png") || strings.HasSuffix(lower, ".jpg") || strings.HasSuffix(lower, ".jpeg") || strings.HasSuffix(lower, ".zip") {
			t.Fatalf("media published after transient PTY sentinel: %v", result.Artifacts)
		}
		content, err := os.ReadFile(artifact) //nolint:gosec // test-controlled artifact path.
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(content), "SENTINEL") {
			t.Fatalf("diagnostic retained transient sentinel: %s", artifact)
		}
	}
}

func TestUnapprovedTransientPTYValueOverwrittenByApprovedLineDropsMedia(t *testing.T) {
	const opaqueValue = "OPAQUE_MARKER_FREE_VALUE_42"
	const approvedLine = "kubectl create deployment demo --image=busybox:1.36 -n demo"
	guard := approvedMediaGuard()
	backend := newFakeCaptureBackend()
	backend.configureDefaultScreenshots()
	budget := newSuiteMediaBudget(1 << 20)
	session := newTestCaptureSession(t, CaptureOptions{Screenshots: captureAlways, Video: captureOff, Limits: defaultCaptureLimits()}, backend, guard, budget)
	if err := session.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := session.Checkpoint(context.Background(), "ready"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for len(backend.ScreenshotCalls()) < 3 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	checks := []challenges.Check{{ID: "ns", Type: "resource_exists", Message: "ok"}}
	if err := session.StageVerificationResults(checks, []verifyResult{{ID: "ns", Type: "resource_exists", Passed: true}}); err != nil {
		t.Fatal(err)
	}
	guard.ObservePTYBinary([]byte(opaqueValue))
	guard.ObservePTYBinary([]byte("\r"))
	if guard.Eligible() || guard.Reason() != "unknown_visible_text" {
		t.Fatalf("unapproved marker-free transient value not rejected: eligible=%v reason=%q", guard.Eligible(), guard.Reason())
	}
	guard.ObservePTYBinary([]byte(approvedLine + "\r\n"))
	if guard.Eligible() {
		t.Fatal("approved overwrite restored media eligibility")
	}
	if err := session.Stop(context.Background(), captureOutcome{Passed: true}); err != nil {
		t.Fatal(err)
	}
	result := session.Publish(captureOutcome{Passed: true})
	foundDiagnostic := false
	for _, artifact := range result.Artifacts {
		lower := strings.ToLower(artifact)
		if strings.HasSuffix(lower, ".png") || strings.HasSuffix(lower, ".jpg") || strings.HasSuffix(lower, ".jpeg") || strings.HasSuffix(lower, ".zip") {
			t.Fatalf("media published after unapproved transient PTY value: %v", result.Artifacts)
		}
		content, err := os.ReadFile(artifact) //nolint:gosec // test-controlled artifact path.
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(content), opaqueValue) {
			t.Fatalf("sanitized diagnostics leaked transient opaque value: %s", artifact)
		}
		foundDiagnostic = true
	}
	if !foundDiagnostic {
		t.Fatal("sanitized diagnostics missing after transient media rejection")
	}

	backspaceGuard := approvedMediaGuard()
	backspaceGuard.ObservePTYBinary([]byte(opaqueValue))
	backspaceGuard.ObservePTYBinary([]byte("\b"))
	if backspaceGuard.Eligible() || backspaceGuard.Reason() != "unknown_visible_text" {
		t.Fatalf("backspace did not validate transient content before cursor move: eligible=%v reason=%q", backspaceGuard.Eligible(), backspaceGuard.Reason())
	}
}

func TestPTYCarriageReturnRejectsSensitiveEvenWhenLineMatchesAllowed(t *testing.T) {
	expectedURL := "http://127.0.0.1:8080/challenges/demo"
	pattern := regexp.MustCompile(`^SENTINEL_SECRET allowed line$`)
	guard := newMediaGuard(expectedURL, []string{"SENTINEL_SECRET allowed line"}, []*regexp.Regexp{pattern})
	guard.ObservePTYBinary([]byte("SENTINEL_SECRET allowed line\r"))
	if guard.Reason() != "sensitive_content" {
		t.Fatalf("carriage return sensitive allowed-match bypass reason=%q", guard.Reason())
	}
	trusted := newMediaGuard(expectedURL, []string{"allowed line"}, nil)
	trusted.AllowTrustedLine("trusted static kubeconfig line")
	trusted.ObserveNavigation(expectedURL, 200)
	trusted.ObserveVisibleLine("allowed line")
	trusted.ObservePTYBinary([]byte("trusted static kubeconfig line\r\n"))
	if !trusted.Eligible() {
		t.Fatalf("explicit trusted static line rejected: %s", trusted.Reason())
	}
}

func waitStoredFrames(t *testing.T, session *captureSession, want int) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for {
		session.mu.Lock()
		stored := session.storedFrames
		session.mu.Unlock()
		if stored >= want {
			return
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("stored frames=%d want %d", stored, want)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestUnterminatedSentinelDuringFailureScreenshotsDropsMedia(t *testing.T) {
	t.Run("sentinel injected during failure screenshot capture", func(t *testing.T) {
		guard := approvedMediaGuard()
		backend := newFakeCaptureBackend()
		backend.configureDefaultScreenshots()
		var once sync.Once
		backend.setScreenshotHook(func(string) {
			once.Do(func() {
				guard.ObservePTYBinary([]byte("SENTINEL"))
			})
		})
		budget := newSuiteMediaBudget(1 << 20)
		session := newTestCaptureSession(t, CaptureOptions{Screenshots: captureOnFailure, Video: captureOff, Limits: defaultCaptureLimits()}, backend, guard, budget)
		if err := session.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		checks := []challenges.Check{{ID: "ns", Type: "resource_exists", Message: "ok"}}
		if err := session.StageVerificationResults(checks, []verifyResult{{ID: "ns", Type: "resource_exists", Passed: true}}); err != nil {
			t.Fatal(err)
		}
		if err := session.Stop(context.Background(), captureOutcome{Passed: false}); err != nil {
			t.Fatal(err)
		}
		if guard.Eligible() || guard.Reason() != "sensitive_content" {
			t.Fatalf("unterminated sentinel not finalized after capture: eligible=%v reason=%q", guard.Eligible(), guard.Reason())
		}
		result := session.Publish(captureOutcome{Passed: false})
		if len(result.Artifacts) == 0 {
			t.Fatal("sanitized diagnostics missing after media rejection")
		}
		for _, artifact := range result.Artifacts {
			lower := strings.ToLower(artifact)
			if strings.HasSuffix(lower, ".png") || strings.HasSuffix(lower, ".jpg") || strings.HasSuffix(lower, ".jpeg") || strings.HasSuffix(lower, ".zip") {
				t.Fatalf("media published after unobserved PTY sentinel: %v", result.Artifacts)
			}
			content, err := os.ReadFile(artifact) //nolint:gosec // test-controlled artifact path.
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(content), "SENTINEL") {
				t.Fatalf("sanitized diagnostic leaked sentinel: %s", artifact)
			}
		}
	})
	t.Run("sentinel arriving after Stop is finalized by Publish", func(t *testing.T) {
		guard := approvedMediaGuard()
		backend := newFakeCaptureBackend()
		backend.configureDefaultScreenshots()
		session := newTestCaptureSession(t, CaptureOptions{Screenshots: captureAlways, Video: captureOff, Limits: defaultCaptureLimits()}, backend, guard, newSuiteMediaBudget(1<<20))
		if err := session.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := session.Checkpoint(context.Background(), "ready"); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(time.Second)
		for len(backend.ScreenshotCalls()) < 3 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if err := session.Stop(context.Background(), captureOutcome{Passed: true}); err != nil {
			t.Fatal(err)
		}
		guard.ObservePTYBinary([]byte("SENTINEL"))
		result := session.Publish(captureOutcome{Passed: true})
		if guard.Eligible() || guard.Reason() != "sensitive_content" {
			t.Fatalf("late unterminated sentinel not finalized by Publish: eligible=%v reason=%q", guard.Eligible(), guard.Reason())
		}
		for _, artifact := range result.Artifacts {
			lower := strings.ToLower(artifact)
			if strings.HasSuffix(lower, ".png") || strings.HasSuffix(lower, ".jpg") || strings.HasSuffix(lower, ".jpeg") || strings.HasSuffix(lower, ".zip") {
				t.Fatalf("media published after late unobserved PTY sentinel: %v", result.Artifacts)
			}
		}
		if len(result.Artifacts) == 0 {
			t.Fatal("diagnostics missing after late sentinel rejection")
		}
	})
}

func TestAbandonedVideoFramesReleaseSharedBudgetExactlyOnce(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	setupMedia := func(t *testing.T, budget *suiteMediaBudget) {
		t.Helper()
		backend := newFakeCaptureBackend()
		backend.setScreenshot("#terminal", fakeScreenshotResult{data: []byte("123456789012"), mediaType: "image/png"})
		backend.setScreenshot("#status-box", fakeScreenshotResult{err: errors.New("missing")})
		backend.setScreenshot("#results-list", fakeScreenshotResult{err: errors.New("missing")})
		backend.setScreenshot("", fakeScreenshotResult{err: errors.New("missing")})
		session := newTestCaptureSession(t, CaptureOptions{Screenshots: captureAlways, Video: captureOff, Limits: defaultCaptureLimits()}, backend, approvedMediaGuard(), budget)
		if err := session.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := session.Checkpoint(context.Background(), "ready"); err != nil {
			t.Fatal(err)
		}
		if err := session.Stop(context.Background(), captureOutcome{Passed: true}); err != nil {
			t.Fatal(err)
		}
		result := session.Publish(captureOutcome{Passed: true})
		found := false
		for _, artifact := range result.Artifacts {
			if strings.HasSuffix(strings.ToLower(artifact), ".png") {
				found = true
			}
		}
		if !found {
			t.Fatalf("retained media session published no screenshot: %v", result.Artifacts)
		}
	}
	newVideoSession := func(t *testing.T, budget *suiteMediaBudget, writeFile func(string, []byte, os.FileMode) error) *captureSession {
		t.Helper()
		backend := newFakeCaptureBackend()
		session, err := newCaptureSession(captureSessionConfig{
			Options:          CaptureOptions{Screenshots: captureOff, Video: captureAlways, Limits: defaultCaptureLimits()},
			Backend:          backend,
			Guard:            approvedMediaGuard(),
			StagingParent:    t.TempDir(),
			ArtifactRoot:     filepath.Join(t.TempDir(), "artifacts"),
			ExampleKey:       "video-budget",
			Budget:           budget,
			Now:              func() time.Time { return now },
			WriteFile:        writeFile,
			OperationTimeout: 40 * time.Millisecond,
			StopTimeout:      60 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := session.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		backend.Emit([]byte("12345"), now)
		backend.Emit([]byte("67890"), now.Add(200*time.Millisecond))
		waitStoredFrames(t, session, 2)
		return session
	}
	t.Run("abort releases frames and keeps another session media", func(t *testing.T) {
		budget := newSuiteMediaBudget(1000)
		setupMedia(t, budget)
		if budget.Used() != 12 {
			t.Fatalf("retained media budget=%d want 12", budget.Used())
		}
		session := newVideoSession(t, budget, nil)
		if budget.Used() != 22 {
			t.Fatalf("frame budget=%d want 22", budget.Used())
		}
		session.abortWork()
		if budget.Used() != 12 {
			t.Fatalf("abort did not release frame reservations: budget=%d want 12", budget.Used())
		}
		if err := session.Stop(context.Background(), captureOutcome{Passed: true}); err != nil {
			t.Fatal(err)
		}
		session.Publish(captureOutcome{Passed: true})
		if budget.Used() != 12 {
			t.Fatalf("abort release was not exactly once: budget=%d", budget.Used())
		}
	})
	t.Run("discard releases frames and keeps another session media", func(t *testing.T) {
		budget := newSuiteMediaBudget(1000)
		setupMedia(t, budget)
		session := newVideoSession(t, budget, nil)
		if budget.Used() != 22 {
			t.Fatalf("frame budget=%d want 22", budget.Used())
		}
		session.Discard()
		session.Discard()
		if budget.Used() != 12 {
			t.Fatalf("discard did not release frame reservations once: budget=%d want 12", budget.Used())
		}
	})
	t.Run("failed archive write releases frame and archive reservations", func(t *testing.T) {
		budget := newSuiteMediaBudget(1000)
		setupMedia(t, budget)
		writeFile := func(path string, data []byte, perm os.FileMode) error {
			if filepath.Base(path) == "video-frames.zip" {
				return errors.New("archive write failed")
			}
			return os.WriteFile(path, data, perm)
		}
		session := newVideoSession(t, budget, writeFile)
		if err := session.Stop(context.Background(), captureOutcome{Passed: true}); err != nil {
			t.Fatal(err)
		}
		session.Publish(captureOutcome{Passed: true})
		if budget.Used() != 12 {
			t.Fatalf("failed archive write leaked frame/archive reservations: budget=%d want 12", budget.Used())
		}
	})
}

func TestArtifactPublicationRejectsSymlinksAndUnlistedNames(t *testing.T) {
	t.Run("symlinked artifact root rejected", func(t *testing.T) {
		outside := t.TempDir()
		root := filepath.Join(t.TempDir(), "artifacts-link")
		if err := os.Symlink(outside, root); err != nil {
			t.Fatal(err)
		}
		_, err := newCaptureSession(captureSessionConfig{
			Options:       CaptureOptions{Screenshots: captureAlways, Video: captureOff, Limits: defaultCaptureLimits()},
			Backend:       newFakeCaptureBackend(),
			Guard:         approvedMediaGuard(),
			StagingParent: t.TempDir(),
			ArtifactRoot:  root,
			ExampleKey:    "demo",
			Budget:        newSuiteMediaBudget(1 << 20),
		})
		if err == nil {
			t.Fatal("symlinked artifact root was accepted")
		}
	})
	t.Run("fresh upload ignores symlinked destination directory", func(t *testing.T) {
		root := t.TempDir()
		outside := t.TempDir()
		if err := os.Symlink(outside, filepath.Join(root, "ck-train-e2e-demo-gui")); err != nil {
			t.Fatal(err)
		}
		backend := newFakeCaptureBackend()
		backend.configureDefaultScreenshots()
		session, err := newCaptureSession(captureSessionConfig{
			Options:       CaptureOptions{Screenshots: captureAlways, Video: captureOff, Limits: defaultCaptureLimits()},
			Backend:       backend,
			Guard:         approvedMediaGuard(),
			StagingParent: t.TempDir(),
			ArtifactRoot:  root,
			ExampleKey:    "ck-train-e2e-demo-gui",
			Budget:        newSuiteMediaBudget(1 << 20),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := session.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := session.Checkpoint(context.Background(), "ready"); err != nil {
			t.Fatal(err)
		}
		if err := session.Stop(context.Background(), captureOutcome{Passed: true}); err != nil {
			t.Fatal(err)
		}
		result := session.Publish(captureOutcome{Passed: true})
		if len(result.Artifacts) == 0 || len(result.Errors) != 0 {
			t.Fatalf("publish result=%+v", result)
		}
		for _, artifact := range result.Artifacts {
			rel, err := filepath.Rel(outside, artifact)
			if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				t.Fatalf("artifact followed symlinked destination dir: %q", artifact)
			}
		}
		entries, err := os.ReadDir(outside)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("outside symlink target was written: %v", entries)
		}
	})
	t.Run("symlinked artifact file is not followed", func(t *testing.T) {
		outsideFile := filepath.Join(t.TempDir(), "outside.txt")
		if err := os.WriteFile(outsideFile, []byte("outside"), 0o600); err != nil {
			t.Fatal(err)
		}
		session := newTestCaptureSession(t, CaptureOptions{Screenshots: captureAlways, Video: captureOff, Limits: defaultCaptureLimits()}, newFakeCaptureBackend(), approvedMediaGuard(), newSuiteMediaBudget(1<<20))
		if session.artifactDir == "" {
			t.Fatal("upload directory missing")
		}
		if err := os.Symlink(outsideFile, filepath.Join(session.artifactDir, "transcript.txt")); err != nil {
			t.Fatal(err)
		}
		if err := session.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := session.Stop(context.Background(), captureOutcome{Passed: true}); err != nil {
			t.Fatal(err)
		}
		result := session.Publish(captureOutcome{Passed: true})
		for _, artifact := range result.Artifacts {
			if filepath.Base(artifact) == "transcript.txt" {
				t.Fatalf("symlinked artifact was published: %v", result.Artifacts)
			}
		}
		if !containsString(result.Errors, "capture_publish_failed") {
			t.Fatalf("symlink publication failure not reported: %+v", result)
		}
		content, err := os.ReadFile(outsideFile) //nolint:gosec // path is a test-controlled temporary file.
		if err != nil {
			t.Fatal(err)
		}
		if string(content) != "outside" {
			t.Fatalf("symlink target overwritten: %q", content)
		}
	})
	t.Run("credential-like names rejected despite permitted extension", func(t *testing.T) {
		root := t.TempDir()
		path := filepath.Join(root, "kubeconfig.txt")
		if err := os.WriteFile(path, []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, ok := safePublishedArtifact(path, root, []string{"kubeconfig.txt"}); ok {
			t.Fatal("credential-like artifact name accepted through allowlist")
		}
		if generatedArtifactNameAllowed("kubeconfig.txt", artifactTranscript) {
			t.Fatal("credential-like filename passed generated allowlist")
		}
		if generatedArtifactNameAllowed("credentials.json", artifactVerification) {
			t.Fatal("credential-like json filename passed generated allowlist")
		}
	})
}

func TestCaptureSessionConcurrentFramesAndStopNoPanic(t *testing.T) {
	backend := newFakeCaptureBackend()
	backend.configureDefaultScreenshots()
	session := newTestCaptureSession(t, CaptureOptions{Screenshots: captureOff, Video: captureOff, Limits: defaultCaptureLimits()}, backend, approvedMediaGuard(), newSuiteMediaBudget(1<<20))
	if err := session.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{}, 4)
	release := make(chan struct{})
	var wg sync.WaitGroup
	for worker := 0; worker < 4; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			session.handleFrame(captureFrame{
				Data:      []byte("frame"),
				Timestamp: time.Now(),
				Ack: func() {
					entered <- struct{}{}
					<-release
				},
			})
		}()
	}
	for worker := 0; worker < 4; worker++ {
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("frame acknowledgement barrier was not reached")
		}
	}
	stopDone := make(chan error, 1)
	go func() { stopDone <- session.Stop(context.Background(), captureOutcome{Passed: true}) }()
	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("Stop waited for handleFrame blocked in Ack")
	}
	close(release)
	wg.Wait()
	// Late frames after shutdown must be dropped without touching a closed queue.
	session.handleFrame(captureFrame{Data: []byte("late"), Ack: func() {}})
	session.handleFrame(captureFrame{Data: []byte("late-2"), Ack: func() {}})
	_ = session.Publish(captureOutcome{Passed: true})
}

func TestArtifactAllowlistRejectsUnsafeNames(t *testing.T) {
	if _, ok := allowedArtifactMediaType("../escape.png", artifactScreenshot); ok {
		t.Fatal("path traversal accepted")
	}
	if _, ok := allowedArtifactMediaType("kubeconfig", artifactScreenshot); ok {
		t.Fatal("unknown extension accepted")
	}
	if _, ok := allowedArtifactMediaType("video.mp4", artifactVideoArchive); ok {
		t.Fatal("unexpected video format accepted")
	}
	if _, ok := allowedArtifactMediaType("results.json", artifactVerification); !ok {
		t.Fatal("verification JSON rejected")
	}
	if _, ok := allowedArtifactMediaType("terminal.png", artifactScreenshot); !ok {
		t.Fatal("screenshot rejected")
	}
}
