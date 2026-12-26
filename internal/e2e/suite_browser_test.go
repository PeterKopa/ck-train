package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PeterKopa/ck-train/internal/challenges"
	"github.com/chromedp/chromedp"
)

type suiteOrderedEvents struct {
	mu     sync.Mutex
	events []string
}

func (o *suiteOrderedEvents) add(event string) {
	o.mu.Lock()
	o.events = append(o.events, event)
	o.mu.Unlock()
}

func (o *suiteOrderedEvents) snapshot() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.events...)
}

type suiteFakeBrowserContext struct {
	id     int
	cancel context.CancelFunc
	closed bool
}

type suiteFakeSharedBrowser struct {
	mu          sync.Mutex
	createCalls int
	closeCalls  int
	cancelCalls int
	active      int
	maxActive   int
	peerRemains bool
	contexts    map[int]*suiteFakeBrowserContext
	closeErr    error
	onClose     func()
	nextID      int
}

func newSuiteFakeSharedBrowser() *suiteFakeSharedBrowser {
	return &suiteFakeSharedBrowser{contexts: make(map[int]*suiteFakeBrowserContext)}
}

func (b *suiteFakeSharedBrowser) NewExampleContext(parent context.Context) (context.Context, context.CancelFunc, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	_ = parent
	b.nextID++
	b.createCalls++
	b.active++
	if b.active > b.maxActive {
		b.maxActive = b.active
	}
	id := b.nextID
	ctx, cancel := context.WithCancel(context.Background())
	entry := &suiteFakeBrowserContext{id: id}
	b.contexts[id] = entry
	wrapped := func() {
		cancel()
		b.mu.Lock()
		defer b.mu.Unlock()
		if entry.closed {
			return
		}
		entry.closed = true
		b.cancelCalls++
		b.active--
		if b.active > 0 {
			b.peerRemains = true
		}
	}
	entry.cancel = wrapped
	return ctx, wrapped, nil
}

func (b *suiteFakeSharedBrowser) Close() error {
	b.mu.Lock()
	b.closeCalls++
	onClose := b.onClose
	err := b.closeErr
	b.mu.Unlock()
	if onClose != nil {
		onClose()
	}
	return err
}

func (b *suiteFakeSharedBrowser) snapshot() (create, cancel, close, max int, peer bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.createCalls, b.cancelCalls, b.closeCalls, b.maxActive, b.peerRemains
}

type suiteBrowserChannelBarrier struct {
	ch      chan struct{}
	started atomic.Int32
	once    sync.Once
}

func newSuiteBrowserChannelBarrier() *suiteBrowserChannelBarrier {
	return &suiteBrowserChannelBarrier{ch: make(chan struct{})}
}

func (b *suiteBrowserChannelBarrier) wait(ctx context.Context) error {
	if b == nil {
		return nil
	}
	if b.started.Add(1) == 2 {
		b.once.Do(func() { close(b.ch) })
	}
	select {
	case <-b.ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(2 * time.Second):
		return errors.New("browser context overlap barrier timeout")
	}
}

type suiteFakeBrowserGUIChannel struct {
	rec          *suiteRecorder
	env          channelEnv
	mu           sync.Mutex
	cancel       context.CancelFunc
	verifyCalls  int
	closeOnce    sync.Once
	verifyFail   bool
	onCloseHook  func()
	startBarrier *suiteBrowserChannelBarrier
}

func (c *suiteFakeBrowserGUIChannel) Start(ctx context.Context, env channelEnv) error {
	c.env = env
	c.rec.record("browser-gui-start", "GUI", env.Namespace, "")
	if env.Browser == nil {
		return errors.New("missing shared browser")
	}
	_, cancel, err := env.Browser.NewExampleContext(context.Background())
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.cancel = cancel
	c.mu.Unlock()
	if err := c.startBarrier.wait(ctx); err != nil {
		cancel()
		return err
	}
	return nil
}

func (c *suiteFakeBrowserGUIChannel) Execute(context.Context, channelEnv, command) error {
	return nil
}

func (c *suiteFakeBrowserGUIChannel) Verify(_ context.Context, env channelEnv) (channelVerifyResponse, error) {
	c.mu.Lock()
	c.verifyCalls++
	call := c.verifyCalls
	fail := c.verifyFail
	c.mu.Unlock()
	if fail {
		return channelVerifyResponse{}, errors.New("verify failed")
	}
	return c.rec.defaultVerify("GUI", env, call)
}

func (c *suiteFakeBrowserGUIChannel) Close(context.Context) error {
	c.closeOnce.Do(func() {
		c.rec.record("browser-gui-close", "GUI", c.env.Namespace, "")
		if c.onCloseHook != nil {
			c.onCloseHook()
		}
		c.mu.Lock()
		cancel := c.cancel
		c.mu.Unlock()
		if cancel != nil {
			cancel()
		}
	})
	return nil
}

func suiteBrowserGUIOnlyFeatures(t *testing.T) string {
	t.Helper()
	const feature = `Feature: GUI baseline %s

  Scenario Outline: Baseline through <channel>
    Given I started challenge "basic-workload" through "<channel>"
    Then only these checks pass after Start:
      | check ID |
      | namespace-exists |

    Examples:
      | channel |
      | GUI     |
`
	return writeFeatureTree(t, map[string]string{
		"a/one.feature": fmt.Sprintf(feature, "one"),
		"b/two.feature": fmt.Sprintf(feature, "two"),
	})
}

func newSuiteDefaultBrowserDeps(t *testing.T, rec *suiteRecorder, backend *scriptedNamespaceBackend, env *memoryEnv) (suiteDeps, *suiteOrderedEvents) {
	t.Helper()
	events := &suiteOrderedEvents{}
	deps := suiteTestDeps(t, rec, backend, env)
	deps.channels = nil
	originalOpen := deps.openTarget
	deps.openTarget = func(ctx context.Context, opts targetOptions) (*suiteTarget, error) {
		events.add("target-open")
		return originalOpen(ctx, opts)
	}
	originalDrain := deps.fixtureDrain
	deps.fixtureDrain = func(fixture *exampleFixture) error {
		events.add("fixture-drain")
		if originalDrain != nil {
			return originalDrain(fixture)
		}
		return fixture.DrainHTTP()
	}
	return deps, events
}

func TestSuiteStartsOneSharedBrowserForTwoGUIExamplesAndClosesAfterWorkers(t *testing.T) {
	repo := repoRootForTest(t)
	checks := loadChecksForSuiteTest(t, filepath.Join(repo, "challenges"), "basic-workload")
	rec := newSuiteRecorder(map[string][]challenges.Check{"basic-workload": checks}, map[string][]string{"basic-workload": {"namespace-exists"}})
	backend := newScriptedNamespaceBackend(rec)
	env := newMemoryEnv(nil)
	deps, events := newSuiteDefaultBrowserDeps(t, rec, backend, env)

	prepared := testBrowserPrepared()
	var prepareCalls, startCalls atomic.Int32
	deps.prepareBrowser = func(context.Context, Options) (*preparedBrowserImage, error) {
		prepareCalls.Add(1)
		events.add("browser-prepare")
		return prepared, nil
	}
	shared := newSuiteFakeSharedBrowser()
	shared.onClose = func() { events.add("shared-close") }
	deps.startBrowser = func(_ context.Context, image *preparedBrowserImage) (sharedBrowser, error) {
		startCalls.Add(1)
		if image != prepared {
			t.Errorf("startBrowser received different prepared image: %+v", image)
		}
		events.add("browser-start")
		return shared, nil
	}
	deps.guiChannelFactory = func(env channelEnv) (channel, error) {
		return &suiteFakeBrowserGUIChannel{rec: rec, env: env, onCloseHook: func() {
			events.add("context-closed")
		}}, nil
	}
	opts := repoSuiteOptions(t, "browser1")
	opts.FeaturesDir = suiteBrowserGUIOnlyFeatures(t)
	report, err := runSuite(context.Background(), opts, deps)
	if err != nil {
		t.Fatalf("runSuite: %v\nreport=%+v", err, report)
	}
	if !report.Passed || len(report.Examples) != 2 {
		t.Fatalf("report=%+v", report)
	}
	if prepareCalls.Load() != 1 || startCalls.Load() != 1 {
		t.Fatalf("prepare=%d start=%d want 1/1", prepareCalls.Load(), startCalls.Load())
	}
	create, cancel, closeCalls, maxActive, _ := shared.snapshot()
	if create != 2 || cancel != 2 || closeCalls != 1 || maxActive < 1 {
		t.Fatalf("shared browser lifecycle create=%d cancel=%d close=%d max=%d", create, cancel, closeCalls, maxActive)
	}
	order := events.snapshot()
	index := func(event string) int {
		for i, value := range order {
			if value == event {
				return i
			}
		}
		return -1
	}
	if index("browser-prepare") < 0 || index("browser-start") < 0 || index("target-open") < 0 || index("shared-close") < 0 {
		t.Fatalf("missing lifecycle events: %v", order)
	}
	if index("browser-prepare") >= index("browser-start") ||
		index("browser-start") >= index("target-open") ||
		index("target-open") >= index("shared-close") {
		t.Fatalf("browser gate/start/target/close order wrong: %v", order)
	}
	closeEvent := index("context-closed")
	drainEvent := index("fixture-drain")
	if closeEvent < 0 || drainEvent < 0 || closeEvent >= drainEvent {
		t.Fatalf("per-example context close did not precede terminal drain: %v", order)
	}
}

func TestSuiteUsesPreparedBrowserImageWithoutRescanning(t *testing.T) {
	repo := repoRootForTest(t)
	checks := loadChecksForSuiteTest(t, filepath.Join(repo, "challenges"), "basic-workload")
	rec := newSuiteRecorder(map[string][]challenges.Check{"basic-workload": checks}, map[string][]string{"basic-workload": {"namespace-exists"}})
	backend := newScriptedNamespaceBackend(rec)
	env := newMemoryEnv(nil)
	deps, _ := newSuiteDefaultBrowserDeps(t, rec, backend, env)
	prepared := testBrowserPrepared()
	shared := newSuiteFakeSharedBrowser()
	var prepareCalls, startCalls atomic.Int32
	deps.prepareBrowser = func(context.Context, Options) (*preparedBrowserImage, error) {
		prepareCalls.Add(1)
		return nil, errors.New("prepared image should skip rebuilding and scanning")
	}
	deps.startBrowser = func(_ context.Context, image *preparedBrowserImage) (sharedBrowser, error) {
		startCalls.Add(1)
		if image != prepared {
			t.Fatalf("start received image %+v, want prepared image", image)
		}
		return shared, nil
	}
	deps.guiChannelFactory = func(env channelEnv) (channel, error) {
		return &suiteFakeBrowserGUIChannel{rec: rec, env: env}, nil
	}
	opts := repoSuiteOptions(t, "prepared1")
	opts.FeaturesDir = writeFeatureTree(t, map[string]string{
		"gui.feature": `Feature: GUI baseline

  Scenario Outline: Baseline through <channel>
    Given I started challenge "basic-workload" through "<channel>"
    Then only these checks pass after Start:
      | check ID |
      | namespace-exists |

    Examples:
      | channel |
      | GUI     |
`,
	})
	opts.preparedBrowser = prepared
	report, err := runSuite(context.Background(), opts, deps)
	if err != nil || !report.Passed || len(report.Examples) != 1 {
		t.Fatalf("runSuite err=%v report=%+v", err, report)
	}
	if prepareCalls.Load() != 0 || startCalls.Load() != 1 {
		t.Fatalf("prepared gate prepare=%d start=%d want 0/1", prepareCalls.Load(), startCalls.Load())
	}
}

func TestSuiteSkipsBrowserForCustomRecordingAdaptersAndCLIOnly(t *testing.T) {
	repo := repoRootForTest(t)
	checks := loadChecksForSuiteTest(t, filepath.Join(repo, "challenges"), "basic-workload")
	for _, tc := range []struct {
		name     string
		features map[string]string
	}{
		{
			name: "recording GUI adapter",
			features: map[string]string{
				"gui.feature": `Feature: GUI baseline

  Scenario Outline: Baseline through <channel>
    Given I started challenge "basic-workload" through "<channel>"
    Then only these checks pass after Start:
      | check ID |
      | namespace-exists |

    Examples:
      | channel |
      | GUI     |
`,
			},
		},
		{
			name: "CLI only",
			features: map[string]string{
				"cli.feature": `Feature: CLI baseline

  Scenario Outline: Baseline through <channel>
    Given I started challenge "basic-workload" through "<channel>"
    Then only these checks pass after Start:
      | check ID |
      | namespace-exists |

    Examples:
      | channel |
      | CLI     |
`,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := newSuiteRecorder(map[string][]challenges.Check{"basic-workload": checks}, map[string][]string{"basic-workload": {"namespace-exists"}})
			backend := newScriptedNamespaceBackend(rec)
			deps := suiteTestDeps(t, rec, backend, newMemoryEnv(nil))
			var browserCalls atomic.Int32
			deps.prepareBrowser = func(context.Context, Options) (*preparedBrowserImage, error) {
				browserCalls.Add(1)
				return nil, errors.New("browser gate must not run")
			}
			deps.startBrowser = func(context.Context, *preparedBrowserImage) (sharedBrowser, error) {
				browserCalls.Add(1)
				return nil, errors.New("browser start must not run")
			}
			opts := repoSuiteOptions(t, "custom1")
			opts.FeaturesDir = writeFeatureTree(t, tc.features)
			report, err := runSuite(context.Background(), opts, deps)
			if err != nil || !report.Passed || len(report.Examples) != 1 {
				t.Fatalf("runSuite report=%+v err=%v", report, err)
			}
			if browserCalls.Load() != 0 {
				t.Fatalf("browser lifecycle ran for %s", tc.name)
			}
		})
	}
}

func TestSuiteBrowserGateAndStartFailuresPreventTargetMutation(t *testing.T) {
	repo := repoRootForTest(t)
	checks := loadChecksForSuiteTest(t, filepath.Join(repo, "challenges"), "basic-workload")
	for _, tc := range []struct {
		name      string
		wantError string
		setup     func(deps *suiteDeps) (prepareCalls, startCalls *atomic.Int32)
	}{
		{
			name:      "gate blocked",
			wantError: "browser_setup_failed",
			setup: func(deps *suiteDeps) (*atomic.Int32, *atomic.Int32) {
				prepareCalls := &atomic.Int32{}
				startCalls := &atomic.Int32{}
				deps.prepareBrowser = func(context.Context, Options) (*preparedBrowserImage, error) {
					prepareCalls.Add(1)
					return nil, errors.New("browser image scan blocked")
				}
				deps.startBrowser = func(context.Context, *preparedBrowserImage) (sharedBrowser, error) {
					startCalls.Add(1)
					return newSuiteFakeSharedBrowser(), nil
				}
				return prepareCalls, startCalls
			},
		},
		{
			name:      "shared start failed",
			wantError: "browser_start_failed",
			setup: func(deps *suiteDeps) (*atomic.Int32, *atomic.Int32) {
				prepareCalls := &atomic.Int32{}
				startCalls := &atomic.Int32{}
				deps.prepareBrowser = func(context.Context, Options) (*preparedBrowserImage, error) {
					prepareCalls.Add(1)
					return testBrowserPrepared(), nil
				}
				deps.startBrowser = func(context.Context, *preparedBrowserImage) (sharedBrowser, error) {
					startCalls.Add(1)
					return nil, errors.New("browser CDP startup failed")
				}
				return prepareCalls, startCalls
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := newSuiteRecorder(map[string][]challenges.Check{"basic-workload": checks}, map[string][]string{"basic-workload": {"namespace-exists"}})
			backend := newScriptedNamespaceBackend(rec)
			env := newMemoryEnv(nil)
			deps, _ := newSuiteDefaultBrowserDeps(t, rec, backend, env)
			var targetCalls atomic.Int32
			originalOpen := deps.openTarget
			deps.openTarget = func(ctx context.Context, opts targetOptions) (*suiteTarget, error) {
				targetCalls.Add(1)
				return originalOpen(ctx, opts)
			}
			deps.guiChannelFactory = func(env channelEnv) (channel, error) {
				return &suiteFakeBrowserGUIChannel{rec: rec, env: env}, nil
			}
			prepareCalls, startCalls := tc.setup(&deps)
			opts := repoSuiteOptions(t, "browserfail1")
			opts.FeaturesDir = writeFeatureTree(t, map[string]string{
				"gui.feature": `Feature: GUI baseline

  Scenario Outline: Baseline through <channel>
    Given I started challenge "basic-workload" through "<channel>"
    Then only these checks pass after Start:
      | check ID |
      | namespace-exists |

    Examples:
      | channel |
      | GUI     |
`,
			})
			report, err := runSuite(context.Background(), opts, deps)
			if err == nil || report.Passed {
				t.Fatalf("runSuite error=%v report=%+v", err, report)
			}
			if !containsString(report.Errors, tc.wantError) {
				t.Fatalf("report errors=%v missing %q", report.Errors, tc.wantError)
			}
			if targetCalls.Load() != 0 || rec.factoryCalls["GUI"] != 0 {
				t.Fatalf("target=%d GUI factory=%d after browser failure", targetCalls.Load(), rec.factoryCalls["GUI"])
			}
			if prepareCalls.Load() != 1 {
				t.Fatalf("prepare calls=%d want 1", prepareCalls.Load())
			}
			if tc.name == "shared start failed" && startCalls.Load() != 1 {
				t.Fatalf("start calls=%d want 1", startCalls.Load())
			}
		})
	}
}

func TestSuiteBrowserCleanupErrorsSurfaceWithoutMaskingPrimaryError(t *testing.T) {
	repo := repoRootForTest(t)
	checks := loadChecksForSuiteTest(t, filepath.Join(repo, "challenges"), "basic-workload")
	feature := map[string]string{
		"gui.feature": `Feature: GUI baseline

  Scenario Outline: Baseline through <channel>
    Given I started challenge "basic-workload" through "<channel>"
    Then only these checks pass after Start:
      | check ID |
      | namespace-exists |

    Examples:
      | channel |
      | GUI     |
`,
	}
	t.Run("cleanup failure fails successful suite", func(t *testing.T) {
		rec := newSuiteRecorder(map[string][]challenges.Check{"basic-workload": checks}, map[string][]string{"basic-workload": {"namespace-exists"}})
		backend := newScriptedNamespaceBackend(rec)
		env := newMemoryEnv(nil)
		deps, _ := newSuiteDefaultBrowserDeps(t, rec, backend, env)
		shared := newSuiteFakeSharedBrowser()
		shared.closeErr = errors.New("browser container cleanup unconfirmed: ck-train-e2e-browser-0123456789abcdef")
		deps.prepareBrowser = func(context.Context, Options) (*preparedBrowserImage, error) { return testBrowserPrepared(), nil }
		deps.startBrowser = func(context.Context, *preparedBrowserImage) (sharedBrowser, error) { return shared, nil }
		deps.guiChannelFactory = func(env channelEnv) (channel, error) {
			return &suiteFakeBrowserGUIChannel{rec: rec, env: env}, nil
		}
		opts := repoSuiteOptions(t, "cleanup1")
		opts.FeaturesDir = writeFeatureTree(t, feature)
		report, err := runSuite(context.Background(), opts, deps)
		if err == nil || report.Passed {
			t.Fatalf("cleanup failure did not fail suite: err=%v report=%+v", err, report)
		}
		if !containsString(report.Errors, "browser_cleanup_failed") {
			t.Fatalf("report errors=%v", report.Errors)
		}
		if !strings.Contains(err.Error(), "ck-train-e2e-browser-0123456789abcdef") {
			t.Fatalf("cleanup error did not surface owned name: %v", err)
		}
		if len(report.Examples) != 1 || !report.Examples[0].Passed {
			t.Fatalf("cleanup error masked example outcome: %+v", report.Examples)
		}
	})
	t.Run("cleanup failure does not mask primary failure", func(t *testing.T) {
		rec := newSuiteRecorder(map[string][]challenges.Check{"basic-workload": checks}, map[string][]string{"basic-workload": {"namespace-exists"}})
		backend := newScriptedNamespaceBackend(rec)
		env := newMemoryEnv(nil)
		deps, _ := newSuiteDefaultBrowserDeps(t, rec, backend, env)
		shared := newSuiteFakeSharedBrowser()
		shared.closeErr = errors.New("browser container cleanup unconfirmed: ck-train-e2e-browser-0123456789abcdef")
		deps.prepareBrowser = func(context.Context, Options) (*preparedBrowserImage, error) { return testBrowserPrepared(), nil }
		deps.startBrowser = func(context.Context, *preparedBrowserImage) (sharedBrowser, error) { return shared, nil }
		deps.guiChannelFactory = func(env channelEnv) (channel, error) {
			ch := &suiteFakeBrowserGUIChannel{rec: rec, env: env}
			ch.verifyFail = true
			return ch, nil
		}
		opts := repoSuiteOptions(t, "cleanup2")
		opts.FeaturesDir = writeFeatureTree(t, feature)
		report, err := runSuite(context.Background(), opts, deps)
		if err == nil || report.Passed {
			t.Fatalf("expected primary and cleanup failure: err=%v report=%+v", err, report)
		}
		if !containsString(report.Errors, "browser_cleanup_failed") {
			t.Fatalf("cleanup error missing from report: %v", report.Errors)
		}
		if len(report.Examples) != 1 || report.Examples[0].Passed || !containsString(report.Examples[0].Errors, "channel_verify_failed") {
			t.Fatalf("primary failure missing from examples: %+v", report.Examples)
		}
		if !strings.Contains(err.Error(), "examples failed") || !strings.Contains(err.Error(), "cleanup unconfirmed") {
			t.Fatalf("joined error masked primary or cleanup: %v", err)
		}
	})
	t.Run("target failure still closes owned browser without masking target error", func(t *testing.T) {
		rec := newSuiteRecorder(map[string][]challenges.Check{"basic-workload": checks}, map[string][]string{"basic-workload": {"namespace-exists"}})
		backend := newScriptedNamespaceBackend(rec)
		env := newMemoryEnv(nil)
		deps, _ := newSuiteDefaultBrowserDeps(t, rec, backend, env)
		shared := newSuiteFakeSharedBrowser()
		shared.closeErr = errors.New("browser container cleanup unconfirmed: ck-train-e2e-browser-0123456789abcdef")
		deps.prepareBrowser = func(context.Context, Options) (*preparedBrowserImage, error) { return testBrowserPrepared(), nil }
		deps.startBrowser = func(context.Context, *preparedBrowserImage) (sharedBrowser, error) { return shared, nil }
		deps.guiChannelFactory = func(env channelEnv) (channel, error) {
			return &suiteFakeBrowserGUIChannel{rec: rec, env: env}, nil
		}
		deps.openTarget = func(context.Context, targetOptions) (*suiteTarget, error) {
			return nil, &targetFailure{ClusterName: "ck-train-kind", Context: "kind-ck-train-kind", Ownership: ownershipNotAcquired, ManualDeleteHint: "kind delete cluster --name ck-train-kind", Err: errors.New("target failed")}
		}
		opts := repoSuiteOptions(t, "targetfail1")
		opts.FeaturesDir = writeFeatureTree(t, feature)
		report, err := runSuite(context.Background(), opts, deps)
		if err == nil || report.Passed {
			t.Fatalf("expected target failure: err=%v report=%+v", err, report)
		}
		if _, _, closeCalls, _, _ := shared.snapshot(); closeCalls != 1 {
			t.Fatalf("shared browser close calls=%d want 1", closeCalls)
		}
		if !containsString(report.Errors, "target_acquisition_failed") || !containsString(report.Errors, "browser_cleanup_failed") {
			t.Fatalf("report errors=%v", report.Errors)
		}
		if !strings.Contains(err.Error(), "target acquisition failed") || !strings.Contains(err.Error(), "cleanup unconfirmed") {
			t.Fatalf("target failure or cleanup masked: %v", err)
		}
	})
}

type suiteDisposalFailureGUIChannel struct {
	rec         *suiteRecorder
	env         channelEnv
	mu          sync.Mutex
	cancel      func() error
	verifyCalls int
}

func (c *suiteDisposalFailureGUIChannel) Start(_ context.Context, env channelEnv) error {
	c.env = env
	disposal, ok := env.Browser.(sharedBrowserWithDisposal)
	if !ok {
		return errors.New("browser does not expose error-returning disposal")
	}
	exampleCtx, cancel, err := disposal.NewExampleContextWithDisposal(context.Background())
	if err != nil {
		return err
	}
	if _, err := chromedp.Run(exampleCtx, chromedp.Evaluate[bool]("true")); err != nil {
		_ = cancel()
		return err
	}
	c.mu.Lock()
	c.cancel = cancel
	c.mu.Unlock()
	return nil
}

func (c *suiteDisposalFailureGUIChannel) Execute(context.Context, channelEnv, command) error {
	return nil
}

func (c *suiteDisposalFailureGUIChannel) Verify(_ context.Context, env channelEnv) (channelVerifyResponse, error) {
	c.mu.Lock()
	c.verifyCalls++
	call := c.verifyCalls
	c.mu.Unlock()
	return c.rec.defaultVerify("GUI", env, call)
}

func (c *suiteDisposalFailureGUIChannel) Close(context.Context) error {
	c.mu.Lock()
	cancel := c.cancel
	c.mu.Unlock()
	if cancel == nil {
		return nil
	}
	return cancel()
}

func TestSuiteReportsSharedBrowserDisposalCleanupFailureAndRemovesContainer(t *testing.T) {
	repo := repoRootForTest(t)
	checks := loadChecksForSuiteTest(t, filepath.Join(repo, "challenges"), "basic-workload")
	rec := newSuiteRecorder(map[string][]challenges.Check{"basic-workload": checks}, map[string][]string{"basic-workload": {"namespace-exists"}})
	backend := newScriptedNamespaceBackend(rec)
	env := newMemoryEnv(nil)
	deps, _ := newSuiteDefaultBrowserDeps(t, rec, backend, env)

	fake := newFakeCDPServer(t, false)
	manager, lifecycle := newFakeCDPContainerManager(t)
	session := testCDPSession(manager, fake.wsURL())
	shared, err := manager.connectSharedBrowser(context.Background(), session)
	if err != nil {
		t.Fatalf("connectSharedBrowser: %v", err)
	}
	fake.rejectMethod("Target.disposeBrowserContext", "example disposal rejected")
	deps.prepareBrowser = func(context.Context, Options) (*preparedBrowserImage, error) {
		return testBrowserPrepared(), nil
	}
	deps.startBrowser = func(context.Context, *preparedBrowserImage) (sharedBrowser, error) {
		return shared, nil
	}
	deps.guiChannelFactory = func(env channelEnv) (channel, error) {
		return &suiteDisposalFailureGUIChannel{rec: rec, env: env}, nil
	}
	opts := repoSuiteOptions(t, "dispose1")
	opts.FeaturesDir = writeFeatureTree(t, map[string]string{
		"gui.feature": `Feature: GUI baseline

  Scenario Outline: Baseline through <channel>
    Given I started challenge "basic-workload" through "<channel>"
    Then only these checks pass after Start:
      | check ID |
      | namespace-exists |

    Examples:
      | channel |
      | GUI     |
`,
	})
	report, err := runSuite(context.Background(), opts, deps)
	if err == nil || report.Passed {
		t.Fatalf("disposal failure did not fail suite: err=%v report=%+v", err, report)
	}
	if !containsString(report.Errors, "browser_cleanup_failed") {
		t.Fatalf("report errors=%v missing browser_cleanup_failed", report.Errors)
	}
	if len(report.Examples) != 1 || report.Examples[0].Passed || !containsString(report.Examples[0].Errors, "channel_close_failed") {
		t.Fatalf("per-example disposal failure not reported: %+v", report.Examples)
	}
	for _, wanted := range []string{"example disposal rejected", "examples failed"} {
		if !strings.Contains(err.Error(), wanted) {
			t.Fatalf("suite error missing %q: %v", wanted, err)
		}
	}
	present, cleanupCalls := lifecycle.snapshot()
	if present || cleanupCalls == 0 {
		t.Fatalf("owned browser container not removed despite disposal error: present=%t cleanupCalls=%d", present, cleanupCalls)
	}
}

func TestSuiteSharedBrowserIsolationForConcurrentGUIExamples(t *testing.T) {
	repo := repoRootForTest(t)
	checks := loadChecksForSuiteTest(t, filepath.Join(repo, "challenges"), "basic-workload")
	rec := newSuiteRecorder(map[string][]challenges.Check{"basic-workload": checks}, map[string][]string{"basic-workload": {"namespace-exists"}})
	backend := newScriptedNamespaceBackend(rec)
	env := newMemoryEnv(nil)
	deps, _ := newSuiteDefaultBrowserDeps(t, rec, backend, env)
	barrier := newSuiteBrowserChannelBarrier()
	shared := newSuiteFakeSharedBrowser()
	deps.prepareBrowser = func(context.Context, Options) (*preparedBrowserImage, error) { return testBrowserPrepared(), nil }
	deps.startBrowser = func(context.Context, *preparedBrowserImage) (sharedBrowser, error) { return shared, nil }
	deps.guiChannelFactory = func(env channelEnv) (channel, error) {
		return &suiteFakeBrowserGUIChannel{rec: rec, env: env, startBarrier: barrier}, nil
	}
	opts := repoSuiteOptions(t, "iso1")
	opts.FeaturesDir = suiteBrowserGUIOnlyFeatures(t)
	opts.Concurrency = 2
	opts.BrowserConcurrency = 2
	report, err := runSuite(context.Background(), opts, deps)
	if err != nil || !report.Passed || len(report.Examples) != 2 {
		t.Fatalf("runSuite err=%v report=%+v", err, report)
	}
	create, cancel, _, maxActive, peer := shared.snapshot()
	if create != 2 || cancel != 2 || maxActive != 2 {
		t.Fatalf("contexts create=%d cancel=%d maxActive=%d", create, cancel, maxActive)
	}
	if !peer {
		t.Fatal("one browser context closed before its peer and peer remained active was not observed")
	}
}
