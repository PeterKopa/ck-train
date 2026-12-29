package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/PeterKopa/ck-train/internal/challenges"
	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/kb"
)

const (
	guiReadyTimeout          = 20 * time.Second
	guiStartTimeout          = 15 * time.Second
	guiCommandTimeout        = 25 * time.Second
	guiVerifyTimeout         = 20 * time.Second
	guiHintTimeout           = 20 * time.Second
	guiBrowserStartupTimeout = 15 * time.Second
	guiPollInterval          = 25 * time.Millisecond
	guiLocale                = "de"
	guiFirstHintLevel        = 1
	guiContentPlaceholder    = "Wähle einen Hinweis oder lass dir die Musterlösung anzeigen."
)

type guiChannelOptions struct{}

type guiBrowserLockKey struct{}

type browserGate struct {
	mu                sync.Mutex
	busy              bool
	capture           bool
	automationWaiters int
	captureCancel     context.CancelFunc
	captureToken      uint64
	nextToken         uint64
	waitCh            chan struct{}
}

func newBrowserGate() *browserGate {
	return &browserGate{waitCh: make(chan struct{})}
}

func (g *browserGate) broadcastLocked() {
	close(g.waitCh)
	g.waitCh = make(chan struct{})
}

func automationCaptureGrace(ctx context.Context) time.Duration {
	grace := 100 * time.Millisecond
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return time.Millisecond
		}
		if quarter := remaining / 4; quarter < grace {
			grace = quarter
		}
	}
	if grace < time.Millisecond {
		grace = time.Millisecond
	}
	return grace
}

func automationAbandonGrace(ctx context.Context) time.Duration {
	grace := 20 * time.Millisecond
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return time.Millisecond
		}
		if eighth := remaining / 8; eighth < grace {
			grace = eighth
		}
	}
	if grace < time.Millisecond {
		grace = time.Millisecond
	}
	return grace
}

func (g *browserGate) lockAutomation(ctx context.Context) error {
	g.mu.Lock()
	g.automationWaiters++
	cancelWaiter := func(err error) error {
		g.automationWaiters--
		if g.automationWaiters == 0 {
			g.broadcastLocked()
		}
		g.mu.Unlock()
		return err
	}
	for g.busy {
		if g.capture && g.captureCancel != nil {
			cancelCapture := g.captureCancel
			token := g.captureToken
			ch := g.waitCh
			g.mu.Unlock()
			timer := time.NewTimer(automationCaptureGrace(ctx))
			timedOut := false
			select {
			case <-ch:
				timer.Stop()
			case <-timer.C:
				timer.Stop()
				timedOut = true
				cancelCapture()
			case <-ctx.Done():
				timer.Stop()
				g.mu.Lock()
				return cancelWaiter(ctx.Err())
			}
			g.mu.Lock()
			if timedOut {
				abandonDeadline := time.Now().Add(automationAbandonGrace(ctx))
				for g.busy && g.capture && g.captureToken == token {
					remaining := time.Until(abandonDeadline)
					if remaining <= 0 {
						g.busy = false
						g.capture = false
						g.captureCancel = nil
						g.captureToken = 0
						g.broadcastLocked()
						break
					}
					ch = g.waitCh
					g.mu.Unlock()
					timer = time.NewTimer(remaining)
					select {
					case <-ch:
						timer.Stop()
					case <-timer.C:
						timer.Stop()
					case <-ctx.Done():
						timer.Stop()
						g.mu.Lock()
						return cancelWaiter(ctx.Err())
					}
					g.mu.Lock()
				}
			}
			continue
		}
		ch := g.waitCh
		g.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			g.mu.Lock()
			return cancelWaiter(ctx.Err())
		}
		g.mu.Lock()
	}
	g.busy = true
	g.capture = false
	g.captureCancel = nil
	g.captureToken = 0
	g.automationWaiters--
	g.mu.Unlock()
	return nil
}

func (g *browserGate) unlockAutomation() {
	g.mu.Lock()
	if g.busy && !g.capture {
		g.busy = false
		g.broadcastLocked()
	}
	g.mu.Unlock()
}

func (g *browserGate) lockCapture(ctx context.Context) (context.Context, func(), error) {
	g.mu.Lock()
	for g.busy || g.automationWaiters > 0 {
		if err := ctx.Err(); err != nil {
			g.mu.Unlock()
			return nil, nil, err
		}
		ch := g.waitCh
		g.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
		g.mu.Lock()
	}
	actionCtx, cancel := context.WithCancel(ctx)
	g.nextToken++
	token := g.nextToken
	g.busy = true
	g.capture = true
	g.captureCancel = cancel
	g.captureToken = token
	g.mu.Unlock()
	unlock := func() {
		cancel()
		g.mu.Lock()
		if g.busy && g.capture && g.captureToken == token {
			g.busy = false
			g.capture = false
			g.captureCancel = nil
			g.captureToken = 0
			g.broadcastLocked()
		}
		g.mu.Unlock()
	}
	return actionCtx, unlock, nil
}

func withGUIBrowserLock(ctx context.Context, gate *browserGate) context.Context {
	if ctx == nil || gate == nil {
		return ctx
	}
	return context.WithValue(ctx, guiBrowserLockKey{}, gate)
}

func browserGateFromContext(ctx context.Context) *browserGate {
	if ctx == nil {
		return nil
	}
	gate, _ := ctx.Value(guiBrowserLockKey{}).(*browserGate)
	return gate
}

func withAutomationBrowser(ctx context.Context, action func(context.Context) error) error {
	gate := browserGateFromContext(ctx)
	if gate == nil {
		return action(ctx)
	}
	if err := gate.lockAutomation(ctx); err != nil {
		return err
	}
	defer gate.unlockAutomation()
	return action(ctx)
}

func withCaptureBrowser(ctx context.Context, action func(context.Context) error) error {
	gate := browserGateFromContext(ctx)
	if gate == nil {
		return action(ctx)
	}
	actionCtx, unlock, err := gate.lockCapture(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	return action(actionCtx)
}

func browserDo(ctx context.Context, steps ...chromedp.Action[chromedp.Void]) error {
	return withAutomationBrowser(ctx, func(actionCtx context.Context) error {
		return chromedp.Do(actionCtx, steps...)
	})
}

func browserRun[T any](ctx context.Context, action chromedp.Action[T]) (T, error) {
	var result T
	err := withAutomationBrowser(ctx, func(actionCtx context.Context) error {
		var runErr error
		result, runErr = chromedp.Run(actionCtx, action)
		return runErr
	})
	return result, err
}

func browserCall[P, R any](ctx context.Context, cmd cdp.Command[P, R], params P) (R, error) {
	var result R
	err := withAutomationBrowser(ctx, func(actionCtx context.Context) error {
		var callErr error
		result, callErr = chromedp.Call(actionCtx, cmd, params)
		return callErr
	})
	return result, err
}

var errCapturePreempted = errors.New("capture browser action preempted")

func captureBrowserRun[T any](ctx context.Context, action chromedp.Action[T]) (T, error) {
	var result T
	err := withCaptureBrowser(ctx, func(actionCtx context.Context) error {
		var runErr error
		result, runErr = chromedp.Run(actionCtx, action)
		if runErr != nil && ctx.Err() == nil && actionCtx.Err() != nil {
			return errCapturePreempted
		}
		return runErr
	})
	return result, err
}

func captureBrowserCall[P, R any](ctx context.Context, cmd cdp.Command[P, R], params P) (R, error) {
	var result R
	err := withCaptureBrowser(ctx, func(actionCtx context.Context) error {
		var callErr error
		result, callErr = chromedp.Call(actionCtx, cmd, params)
		if callErr != nil && ctx.Err() == nil && actionCtx.Err() != nil {
			return errCapturePreempted
		}
		return callErr
	})
	return result, err
}

func retryCapturePreempted(ctx context.Context, action func(context.Context) error) error {
	for {
		err := action(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !errors.Is(err, errCapturePreempted) {
			return err
		}
		if err := sleepWithContext(ctx, time.Millisecond); err != nil {
			return err
		}
	}
}

func captureBrowserListen(ctx context.Context, listenCtx context.Context, register func() error) error {
	return withCaptureBrowser(ctx, func(context.Context) error {
		return register()
	})
}

func browserListen(ctx context.Context, listenCtx context.Context, register func() error) error {
	return withAutomationBrowser(ctx, func(context.Context) error {
		return register()
	})
}

type guiChannel struct {
	opts guiChannelOptions

	mu                  sync.Mutex
	browser             *browserGate
	channelCtx          context.Context
	cancelChannel       context.CancelFunc
	cancelBrowser       func() error
	observer            *guiObserver
	guard               *mediaGuard
	capture             *captureSession
	captureSetup        string
	captureSetupDone    chan struct{}
	pageReady           bool
	readyCheckpointSent bool
	started             bool
	closed              bool
	lastSnapshot        terminalSnapshot
	verifyCalls         int
	expectedChecks      []challenges.Check
	expectedURL         string
	expectedWSURL       string
	expectedFirstHint   firstHintExpectation
}

func newGUIChannel(options guiChannelOptions) *guiChannel {
	return &guiChannel{opts: options, browser: newBrowserGate()}
}

func runBoundedBrowserInit(ctx context.Context, timeout time.Duration, action func() error) error {
	done := make(chan error, 1)
	go func() {
		done <- action()
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return errors.New("browser initialization timed out")
	}
}

func (g *guiChannel) Start(parent context.Context, env channelEnv) error {
	g.mu.Lock()
	if g.started {
		g.mu.Unlock()
		return nil
	}
	g.started = true
	g.mu.Unlock()

	if env.Browser == nil {
		return errors.New("gui_browser_missing")
	}
	if env.RuntimeDir == "" || env.BaseURL == "" || env.Origin == "" || env.ChallengeID == "" {
		return errors.New("gui_environment_incomplete")
	}
	expectedURL := strings.TrimRight(env.BaseURL, "/") + "/challenges/" + url.PathEscape(env.ChallengeID)
	parsedBase, err := url.Parse(env.BaseURL)
	if err != nil || parsedBase.Host == "" {
		return errors.New("gui_environment_incomplete")
	}
	wsScheme := "ws"
	if strings.EqualFold(parsedBase.Scheme, "https") {
		wsScheme = "wss"
	}
	expectedWSURL := wsScheme + "://" + parsedBase.Host + "/api/challenges/" + url.PathEscape(env.ChallengeID) + "/terminal"
	g.expectedURL = expectedURL
	g.expectedWSURL = expectedWSURL
	g.expectedChecks = append([]challenges.Check(nil), env.ExpectedChecks...)
	g.guard = buildMediaGuard(expectedURL, env)
	g.mu.Lock()
	if env.FirstHint.Present() {
		g.expectedFirstHint = env.FirstHint
	} else {
		g.expectedFirstHint = firstHintExpectation{}
	}
	g.mu.Unlock()

	exampleCtx, cancelExample, err := newExampleBrowserContext(env.Browser)
	if err != nil || exampleCtx == nil {
		return errors.New("gui_browser_start_failed")
	}
	channelCtx, cancelChannel := context.WithCancel(withGUIBrowserLock(exampleCtx, g.browser))
	g.mu.Lock()
	g.cancelBrowser = cancelExample
	g.channelCtx = channelCtx
	g.cancelChannel = cancelChannel
	g.mu.Unlock()

	// Initialize the target before registering observers so no fixture
	// navigation happens before event registration. The browser lives for the
	// lifetime of channelCtx; the watchdog only bounds startup and does not
	// impose a timeout on channelCtx itself.
	if err := runBoundedBrowserInit(channelCtx, guiBrowserStartupTimeout, func() error {
		_, err := browserRun(channelCtx, chromedp.Evaluate[bool]("true"))
		return err
	}); err != nil {
		_ = g.Close(context.Background())
		return errors.New("gui_browser_start_failed")
	}
	if err := runBoundedBrowserInit(channelCtx, guiBrowserStartupTimeout, func() error {
		if _, err := browserCall(channelCtx, network.Enable, network.EnableParams{}); err != nil {
			return err
		}
		// Keep the playability assertions and media allowlist independent of host language.
		_, err := browserCall(channelCtx, network.SetCookie, network.SetCookieParams{URL: expectedURL, Path: "/", Name: "cktrain_lang", Value: guiLocale})
		return err
	}); err != nil {
		_ = g.Close(context.Background())
		return errors.New("gui_network_enable_failed")
	}
	if err := runBoundedBrowserInit(channelCtx, guiBrowserStartupTimeout, func() error {
		_, err := browserCall(channelCtx, page.Enable, page.EnableParams{})
		return err
	}); err != nil {
		_ = g.Close(context.Background())
		return errors.New("gui_page_enable_failed")
	}

	observer := newGUIObserver(expectedURL, expectedWSURL, g.guard)
	g.mu.Lock()
	g.observer = observer
	g.mu.Unlock()
	listenErr := browserListen(channelCtx, channelCtx, func() error {
		return chromedp.Listen(channelCtx, observer.HandleEvent)
	})
	if listenErr != nil {
		_ = g.Close(context.Background())
		return errors.New("gui_observer_failed")
	}

	g.startCaptureSetupAsync(env)

	opCtx, cancel := g.operationContext(parent, guiReadyTimeout)
	defer cancel()
	if err := browserDo(opCtx,
		chromedp.Navigate(expectedURL),
		chromedp.WaitReady(chromedp.CSS("body")),
	); err != nil {
		g.failClosedRendered(opCtx, "api_failure")
		return errors.New("gui_navigation_failed")
	}
	if err := g.waitReady(opCtx); err != nil {
		g.failClosedRendered(opCtx, "rendered_unaccounted")
		return err
	}
	g.markCapturePageReady()
	if err := g.clickActionAndWaitPOST(opCtx, "start", env, "/start", guiStartTimeout); err != nil {
		reason := "api_failure"
		if strings.HasPrefix(err.Error(), "terminal_") {
			reason = "terminal_disconnected"
		}
		g.failClosedRendered(opCtx, reason)
		return err
	}
	if err := g.waitStatusText(opCtx, "Challenge vorbereitet. Du kannst jetzt im Cluster arbeiten.", guiStartTimeout); err != nil {
		g.failClosedRendered(opCtx, "rendered_error_state")
		return err
	}
	if err := observer.TerminalIntegrityError(); err != nil {
		g.failClosedRendered(opCtx, "terminal_disconnected")
		return err
	}
	if env.FirstHint.Present() {
		if err := g.verifyFirstHint(parent, env, observer); err != nil {
			return err
		}
	}
	return nil
}

func (g *guiChannel) startCaptureSetupAsync(env channelEnv) {
	if env.Screenshots == captureOff && env.Video == captureOff {
		return
	}
	g.mu.Lock()
	channelCtx := g.channelCtx
	guard := g.guard
	done := make(chan struct{})
	g.captureSetupDone = done
	g.mu.Unlock()
	if channelCtx == nil || guard == nil {
		close(done)
		return
	}
	go func() {
		defer close(done)
		backend := newChromedpCaptureBackend(channelCtx)
		stagingParent := env.CaptureStagingParent
		if stagingParent == "" {
			stagingParent = env.RuntimeDir
		}
		session, err := newCaptureSession(captureSessionConfig{
			Options: CaptureOptions{
				Screenshots: env.Screenshots,
				Video:       env.Video,
				Limits:      env.CaptureLimits,
			},
			Backend:       backend,
			Guard:         guard,
			StagingParent: stagingParent,
			ArtifactRoot:  env.ArtifactDir,
			ExampleKey:    env.Namespace + "-" + strings.ToLower(env.Channel),
			Budget:        env.MediaBudget,
		})
		if err != nil {
			g.mu.Lock()
			if g.captureSetup == "" {
				g.captureSetup = captureErrorIssue(err)
			}
			g.mu.Unlock()
			return
		}
		if err := session.Start(context.Background()); err != nil {
			g.mu.Lock()
			if g.captureSetup == "" {
				g.captureSetup = captureErrorIssue(err)
			}
			g.mu.Unlock()
			session.Discard()
			return
		}
		g.mu.Lock()
		if g.closed || g.capture != nil {
			g.mu.Unlock()
			session.Discard()
			return
		}
		g.capture = session
		queueReady := g.pageReady && !g.readyCheckpointSent
		if queueReady {
			g.readyCheckpointSent = true
		}
		g.mu.Unlock()
		if queueReady {
			_ = session.Checkpoint(context.Background(), "ready")
		}
	}()
}

func (g *guiChannel) markCapturePageReady() {
	g.mu.Lock()
	g.pageReady = true
	capture := g.capture
	queueReady := capture != nil && !g.readyCheckpointSent
	if queueReady {
		g.readyCheckpointSent = true
	}
	g.mu.Unlock()
	if queueReady {
		_ = capture.Checkpoint(context.Background(), "ready")
	}
}

func newExampleBrowserContext(browser sharedBrowser) (context.Context, func() error, error) {
	if browser == nil {
		return nil, nil, errors.New("gui_browser_missing")
	}
	if disposal, ok := browser.(sharedBrowserWithDisposal); ok {
		return disposal.NewExampleContextWithDisposal(context.Background())
	}
	exampleCtx, cancel, err := browser.NewExampleContext(context.Background())
	if err != nil {
		return nil, nil, err
	}
	return exampleCtx, func() error {
		cancel()
		return nil
	}, nil
}

func (g *guiChannel) operationContext(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	g.mu.Lock()
	base := g.channelCtx
	g.mu.Unlock()
	if base == nil {
		base = context.Background()
	}
	deadline := time.Now().Add(timeout)
	if parentDeadline, ok := parent.Deadline(); ok && parentDeadline.Before(deadline) {
		deadline = parentDeadline
	}
	ctx, cancel := context.WithDeadline(base, deadline)
	stop := context.AfterFunc(parent, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

func allowedCommandOutputLines(commands []command) (allowed, trusted []string) {
	allowed = make([]string, 0, len(commands)*2)
	for _, cmd := range commands {
		positionals, flags := parseCommandArgv(cmd.Argv)
		if len(positionals) < 3 {
			continue
		}
		switch positionals[0] + " " + positionals[1] {
		case "create deployment":
			if safeIdentifier(positionals[2]) == positionals[2] {
				allowed = append(allowed, "deployment.apps/"+positionals[2]+" created")
			}
		case "patch deployment":
			if safeIdentifier(positionals[2]) == positionals[2] {
				allowed = append(allowed, "deployment.apps/"+positionals[2]+" patched")
			}
		case "patch service":
			if safeIdentifier(positionals[2]) == positionals[2] {
				allowed = append(allowed, "service/"+positionals[2]+" patched")
			}
		case "expose deployment":
			name := flags["name"]
			if name == "" {
				name = positionals[2]
			}
			if safeIdentifier(name) == name {
				allowed = append(allowed, "service/"+name+" exposed")
			}
		case "get deployment":
			namespace, ok := flags["namespace"]
			if len(positionals) != 3 ||
				validateDNSSubdomain(positionals[2], "deployment name") != nil ||
				!ok || validateFixtureNamespace(namespace) != nil ||
				requireAllowedFlags(flags, "namespace", "output") != nil ||
				flags["output"] != getDeploymentImageOutput {
				continue
			}
			allowed = append(allowed, "IMAGE")
		case "create role":
			if safeIdentifier(positionals[2]) == positionals[2] && validateDNSSubdomain(positionals[2], "role name") == nil {
				trusted = append(trusted, "role.rbac.authorization.k8s.io/"+positionals[2]+" created")
			}
		case "create rolebinding":
			if safeIdentifier(positionals[2]) == positionals[2] && validateDNSSubdomain(positionals[2], "rolebinding name") == nil {
				trusted = append(trusted, "rolebinding.rbac.authorization.k8s.io/"+positionals[2]+" created")
			}
		}
	}
	return allowed, trusted
}

const getDeploymentImageOutput = "custom-columns=IMAGE:.spec.template.spec.containers[0].image"

func parseCommandArgv(argv []string) ([]string, map[string]string) {
	positionals := make([]string, 0, len(argv))
	flags := make(map[string]string)
	for index := 0; index < len(argv); index++ {
		token := argv[index]
		switch {
		case token == "-n":
			if index+1 < len(argv) {
				index++
				flags["namespace"] = argv[index]
			}
		case strings.HasPrefix(token, "-n="):
			flags["namespace"] = token[3:]
		case token == "-p":
			if index+1 < len(argv) {
				index++
				flags["patch"] = argv[index]
			}
		case strings.HasPrefix(token, "-p="):
			flags["patch"] = token[3:]
		case strings.HasPrefix(token, "--"):
			nameValue := token[2:]
			name, value, hasValue := strings.Cut(nameValue, "=")
			if !hasValue && index+1 < len(argv) {
				index++
				value = argv[index]
			}
			if name != "" {
				flags[name] = value
			}
		default:
			positionals = append(positionals, token)
		}
	}
	return positionals, flags
}

type guiLocalizedChallenge struct {
	Title        string
	Summary      string
	Instructions []string
	HintTitles   []string
	Checks       []challenges.Check
}

func guiLocalizedText(locale string, translations challenges.LocalizedText) string {
	for _, key := range []string{locale, "en"} {
		if value := translations[key]; strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func localizedGUIChallenge(challenge challenges.Challenge, locale string) guiLocalizedChallenge {
	var instructions []string
	for _, key := range []string{locale, "en"} {
		if steps := challenge.Spec.InstructionsI18n[key]; len(steps) > 0 {
			instructions = append([]string(nil), steps...)
			break
		}
	}
	hintTitles := make([]string, 0, len(challenge.Spec.Hints))
	for _, hint := range challenge.Spec.Hints {
		hintTitles = append(hintTitles, guiLocalizedText(locale, hint.TitleI18n))
	}
	checks := append([]challenges.Check(nil), challenge.Spec.Checks...)
	for index := range checks {
		checks[index].Message = guiLocalizedText(locale, checks[index].MessageI18n)
	}
	return guiLocalizedChallenge{
		Title:        guiLocalizedText(locale, challenge.Metadata.TitleI18n),
		Summary:      guiLocalizedText(locale, challenge.Spec.SummaryI18n),
		Instructions: instructions,
		HintTitles:   hintTitles,
		Checks:       checks,
	}
}

func buildMediaGuard(expectedURL string, env channelEnv) *mediaGuard {
	trusted := []string{
		"ck-train>",
		"[ck-train] JavaScript gestartet. Verbindungsaufbau folgt.",
		"[ck-train] Verbunden.",
		"[ck-train] Session beendet.",
		"[ck-train] Terminal aktiv. Erlaubte Tools: kubectl, vim (oder vi als Fallback), ls (nur Sandbox).",
		"[ck-train] kubectl nutzt eine eigene Trainings-Kubeconfig fuer dieses Cluster; Kontext-, Endpunkt-, TLS- und Credential-Overrides sowie konfigurationsaendernde Befehle sind gesperrt.",
		"[ck-train] Tipp: Dateien speichern mit '... | tee datei.yaml' (Redirect > ist in rbash gesperrt).",
		"[ck-train] TAB-Completion fuer Kommandos und kubectl ist aktiviert.",
		"[ck-train] Die Shell-Funktionen (rbash, Wrapper, Vim-Restricted) sind Lernkontrollen und keine Betriebssystem-Isolation; die Session laeuft unter demselben Benutzer wie der Server.",
		"Challenge vorbereitet. Du kannst jetzt im Cluster arbeiten.",
		"Alle Checks bestanden.",
		"Nicht alle Checks sind bestanden.",
		"Noch keine erfolgreiche Verifikation gespeichert.",
		"Die Aufgabe wurde bereits erfolgreich verifiziert.",
		"Terminal verbunden",
		"Terminal getrennt",
	}
	allowed := []string{
		env.ChallengeTitle,
		env.ChallengeSummary,
	}
	allowed = append(allowed, env.Instructions...)
	allowed = append(allowed, env.HintTitles...)
	patterns := []*regexp.Regexp{
		regexp.MustCompile(`^\[ck-train\] Session startet in leerer Sandbox: /tmp/ck-train-shell-[0-9]+$`),
		regexp.MustCompile(`^CKTRAIN_STATUS_[a-z0-9]+=[0-9]+$`),
	}
	for _, check := range env.ExpectedChecks {
		allowed = append(allowed, check.Message)
		if check.Resource.Kind != "" && check.Resource.Name != "" {
			allowed = append(allowed, fmt.Sprintf("%s/%s fehlt", check.Resource.Kind, check.Resource.Name))
		}
		if check.Field != "" {
			allowed = append(allowed, fmt.Sprintf("Feld %s nicht gefunden", check.Field))
		}
		if check.Container != "" {
			allowed = append(allowed, fmt.Sprintf("Container %s nicht gefunden", check.Container))
		}
		if check.Port > 0 && check.TargetPort > 0 {
			allowed = append(allowed, fmt.Sprintf("kein passender Service-Port %d -> %d gefunden", check.Port, check.TargetPort))
		}
		if check.Type == "deployment_available" && check.MinAvailable > 0 {
			patterns = append(patterns, regexp.MustCompile(fmt.Sprintf(`^verfuegbare Replikate: [0-9]+, erwartet mindestens %d$`, check.MinAvailable)))
		}
		if check.Type == "container_image" {
			if image, ok := check.Value.(string); ok && image != "" {
				patterns = append(patterns, regexp.MustCompile("^"+regexp.QuoteMeta(image)+"$"))
			}
		}
		if check.Type == "rbac_can_i" && check.Subject != nil &&
			check.Subject.Kind == "ServiceAccount" &&
			check.Resource.APIVersion == apiVersionAppsV1 &&
			check.Resource.Kind == kindDeployment &&
			check.Subject.Namespace != "" && check.Subject.Name != "" &&
			check.Verb != "" && check.Resource.Namespace != "" {
			target := regexp.QuoteMeta("deployments.apps")
			if strings.TrimSpace(check.Resource.Name) != "" {
				target += "/" + regexp.QuoteMeta(check.Resource.Name)
			}
			patterns = append(patterns, regexp.MustCompile(fmt.Sprintf(
				`^ServiceAccount %s/%s darf %s nicht auf %s in Namespace %s$`,
				regexp.QuoteMeta(check.Subject.Namespace),
				regexp.QuoteMeta(check.Subject.Name),
				regexp.QuoteMeta(check.Verb),
				target,
				regexp.QuoteMeta(check.Resource.Namespace),
			)))
		}
		if check.Type == "service_selector_matches" &&
			check.Resource.APIVersion == apiVersionV1 &&
			check.Resource.Kind == kindService {
			for key, expected := range check.Labels {
				patterns = append(patterns, regexp.MustCompile(fmt.Sprintf(
					`^spec\.selector\[%s\]: erwartet %s, gefunden "%s"$`,
					regexp.QuoteMeta(fmt.Sprintf("%q", key)),
					regexp.QuoteMeta(fmt.Sprintf("%q", expected)),
					mediaGuardLabelValuePattern,
				)))
			}
		}
		if check.Type == "field_equals" &&
			check.Field == "spec.selector" &&
			check.Resource.APIVersion == apiVersionV1 &&
			check.Resource.Kind == kindService {
			if key, expected, ok := singleStringMapEntry(check.Value); ok &&
				configuredServiceSelectorExpectation(env.ExpectedChecks, check.Resource, key, expected) {
				patterns = append(patterns, regexp.MustCompile(fmt.Sprintf(
					`^erwartet %s, gefunden map\[%s:%s\]$`,
					regexp.QuoteMeta(fmt.Sprintf("map[%s:%s]", key, expected)),
					regexp.QuoteMeta(key),
					mediaGuardLabelValuePattern,
				)))
			}
		}
	}
	for _, cmd := range env.Commands {
		allowed = append(allowed, cmd.ExpandedText)
		_, flags := parseCommandArgv(cmd.Argv)
		if image := flags["image"]; image != "" && validateImage(image) == nil {
			patterns = append(patterns, regexp.MustCompile("^"+regexp.QuoteMeta(image)+"$"))
		}
	}
	allowedCommandLines, trustedCommandLines := allowedCommandOutputLines(env.Commands)
	allowed = append(allowed, allowedCommandLines...)
	trusted = append(trusted, trustedCommandLines...)
	if env.FirstHint.Present() {
		trusted = append(trusted, guiContentPlaceholder)
		allowed = append(allowed, expectedHintHeading(env.FirstHint))
		allowed = append(allowed, hintBodyLines(env.FirstHint.Body)...)
	}
	guard := newMediaGuard(expectedURL, allowed, patterns)
	for _, line := range trusted {
		guard.AllowTrustedLine(line)
	}
	return guard
}

const mediaGuardLabelValuePattern = `(?:[A-Za-z0-9]|[A-Za-z0-9][-A-Za-z0-9_.]{0,61}[A-Za-z0-9])`

func singleStringMapEntry(value any) (string, string, bool) {
	switch typed := value.(type) {
	case map[string]string:
		if len(typed) != 1 {
			return "", "", false
		}
		for key, text := range typed {
			return key, text, true
		}
	case map[string]any:
		if len(typed) != 1 {
			return "", "", false
		}
		for key, raw := range typed {
			text, ok := raw.(string)
			if !ok {
				return "", "", false
			}
			return key, text, true
		}
	}
	return "", "", false
}

func configuredServiceSelectorExpectation(checks []challenges.Check, resource challenges.ResourceRef, key, expected string) bool {
	for _, check := range checks {
		if check.Type != "service_selector_matches" || check.Resource != resource {
			continue
		}
		if value, ok := check.Labels[key]; ok && value == expected {
			return true
		}
	}
	return false
}

func expectedHintHeading(expected firstHintExpectation) string {
	return fmt.Sprintf("Hinweis %d: %s", guiFirstHintLevel, expected.Title)
}

func hintBodyLines(body string) []string {
	lines := make([]string, 0)
	for _, line := range strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			lines = append(lines, trimmed)
		}
	}
	return lines
}

func (g *guiChannel) waitReady(ctx context.Context) error {
	deadline := time.Now().Add(guiReadyTimeout)
	for {
		if err := ctx.Err(); err != nil {
			return errors.New("gui_ready_timeout")
		}
		g.mu.Lock()
		observer := g.observer
		g.mu.Unlock()
		if observer != nil && observer.CurrentSocketConnected() {
			ready, err := evalGUIValue[bool](ctx, `(() => {
				const root = document.getElementById('terminal');
				const status = document.getElementById('terminal-connection-status');
				const ta = root && root.querySelector('textarea.xterm-helper-textarea');
				const hasTerm = typeof term !== 'undefined' && !!term && !!term.buffer && !!term.buffer.active;
				return !!root && !!ta && hasTerm && !!status && status.textContent === 'Terminal verbunden' && status.classList.contains('status-success');
			})()`)
			if err == nil && ready {
				snapshot, err := readTerminalSnapshot(ctx)
				if err == nil && snapshot.PromptCount > 0 && snapshot.LastNonEmpty() == "ck-train>" && g.guard.PageApproved() {
					g.guard.ObserveVisibleLine("ck-train>")
					if _, domErr := g.observeRenderedDOM(ctx); domErr != nil {
						g.guard.Disqualify("rendered_unaccounted")
					}
					g.mu.Lock()
					g.lastSnapshot = snapshot
					g.mu.Unlock()
					return nil
				}
			}
		}
		if !time.Now().Before(deadline) {
			return errors.New("gui_ready_timeout")
		}
		if err := sleepWithContext(ctx, guiPollInterval); err != nil {
			return errors.New("gui_ready_timeout")
		}
	}
}

func channelAPIEndpoint(env channelEnv, suffix string) string {
	return strings.TrimRight(env.BaseURL, "/") + "/api/challenges/" + url.PathEscape(env.ChallengeID) + suffix
}

func (g *guiChannel) clickActionAndWaitPOST(ctx context.Context, action string, env channelEnv, suffix string, timeout time.Duration) error {
	g.mu.Lock()
	observer := g.observer
	g.mu.Unlock()
	if observer == nil {
		return errors.New("gui_observer_missing")
	}
	boundary := observer.NextRequestOrder()
	selector := fmt.Sprintf(`[data-action="%s"]`, action)
	if err := browserDo(ctx, chromedp.Click(chromedp.CSS(selector))); err != nil {
		return errors.New("gui_click_failed")
	}
	requestID, status, err := waitForFinishedPOST(ctx, observer, channelAPIEndpoint(env, suffix), boundary, timeout)
	if err != nil {
		return err
	}
	result, err := browserCall(ctx, network.GetResponseBody, network.GetResponseBodyParams{RequestID: requestID})
	if err != nil {
		return errors.New("gui_response_body_failed")
	}
	body := string(result.Body)
	if action == "start" {
		if status != 200 || strings.TrimSpace(body) != `{"ok":true}` {
			return errors.New("gui_start_failed")
		}
	}
	observer.recordAction(action, requestID, status, body)
	return nil
}

func waitForFinishedPOST(ctx context.Context, observer *guiObserver, endpoint string, boundary int64, timeout time.Duration) (network.RequestID, int64, error) {
	deadline := time.Now().Add(timeout)
	for {
		if err := ctx.Err(); err != nil {
			return "", 0, errors.New("gui_request_timeout")
		}
		if err := observer.TerminalIntegrityError(); err != nil {
			return "", 0, err
		}
		if id, code, ok := observer.FindFinishedPOSTExact(endpoint, boundary); ok {
			return id, code, nil
		}
		if !time.Now().Before(deadline) {
			return "", 0, errors.New("gui_request_timeout")
		}
		if err := sleepWithContext(ctx, guiPollInterval); err != nil {
			return "", 0, errors.New("gui_request_timeout")
		}
	}
}

func (g *guiChannel) retainedFirstHint() firstHintExpectation {
	if g == nil {
		return firstHintExpectation{}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.expectedFirstHint
}

func (g *guiChannel) expectsFirstHint() bool {
	return g.retainedFirstHint().Present()
}

func (g *guiChannel) verifyFirstHint(parent context.Context, env channelEnv, observer *guiObserver) error {
	opCtx, cancel := g.operationContext(parent, guiHintTimeout)
	defer cancel()
	if observer == nil {
		return errors.New("gui_observer_missing")
	}
	if err := observer.TerminalIntegrityError(); err != nil {
		g.failClosedRendered(opCtx, "terminal_disconnected")
		return err
	}
	state, err := readRenderedDOMState(opCtx)
	if err != nil {
		g.failClosedRendered(opCtx, "rendered_unaccounted")
		return errors.New("gui_hint_state_unavailable")
	}
	if err := validateHintPlaceholderState(state); err != nil {
		g.failClosedRendered(opCtx, "rendered_unaccounted")
		return err
	}
	boundary := observer.NextRequestOrder()
	selector := fmt.Sprintf(`[data-action="hint"][data-hint-level="%d"]`, guiFirstHintLevel-1)
	if err := browserDo(opCtx, chromedp.Click(chromedp.CSS(selector))); err != nil {
		g.failClosedRendered(opCtx, "api_failure")
		return errors.New("gui_hint_click_failed")
	}
	endpoint := channelAPIEndpoint(env, fmt.Sprintf("/hints/%d", guiFirstHintLevel))
	requestID, status, err := waitForFinishedGET(opCtx, observer, endpoint, boundary)
	if err != nil {
		reason := "api_failure"
		if strings.HasPrefix(err.Error(), "terminal_") {
			reason = "terminal_disconnected"
		}
		g.failClosedRendered(opCtx, reason)
		return err
	}
	result, err := browserCall(opCtx, network.GetResponseBody, network.GetResponseBodyParams{RequestID: requestID})
	if err != nil {
		g.failClosedRendered(opCtx, "api_failure")
		return errors.New("gui_response_body_failed")
	}
	if err := validateHintAPIResponse(status, result.Body, env.FirstHint); err != nil {
		reason := "malformed_response"
		if status != http.StatusOK {
			reason = "api_failure"
		}
		g.failClosedRendered(opCtx, reason)
		return errors.New("gui_hint_response_invalid")
	}
	observer.recordAction("hint", requestID, status, string(result.Body))
	if err := g.waitRenderedFirstHint(opCtx, env.FirstHint); err != nil {
		g.failClosedRendered(opCtx, "render_mismatch")
		return err
	}
	if err := observer.TerminalIntegrityError(); err != nil {
		g.failClosedRendered(opCtx, "terminal_disconnected")
		return err
	}
	return nil
}

func waitForFinishedGET(ctx context.Context, observer *guiObserver, endpoint string, boundary int64) (network.RequestID, int64, error) {
	for {
		if err := ctx.Err(); err != nil {
			return "", 0, errors.New("gui_hint_request_timeout")
		}
		if err := observer.TerminalIntegrityError(); err != nil {
			return "", 0, err
		}
		if id, code, ok := observer.FindFinishedGETExact(endpoint, boundary); ok {
			return id, code, nil
		}
		if err := sleepWithContext(ctx, guiPollInterval); err != nil {
			return "", 0, errors.New("gui_hint_request_timeout")
		}
	}
}

type polledHintOutcome int

const (
	polledHintPending polledHintOutcome = iota
	polledHintAccepted
	polledHintFailed
)

func (g *guiChannel) waitRenderedFirstHint(ctx context.Context, expected firstHintExpectation) error {
	var lastErr error
	for {
		if err := ctx.Err(); err != nil {
			return hintRenderError(lastErr)
		}
		state, err := readRenderedDOMState(ctx)
		if err == nil {
			outcome, pollErr := g.observePolledHintState(state, expected)
			switch outcome {
			case polledHintAccepted:
				return nil
			case polledHintFailed:
				return pollErr
			default:
				if pollErr != nil {
					lastErr = pollErr
				}
			}
		} else {
			_ = g.observePolledHintReadError(err)
		}
		if err := sleepWithContext(ctx, guiPollInterval); err != nil {
			return hintRenderError(lastErr)
		}
	}
}

// observePolledHintState accounts one snapshot observed while waiting for the
// first hint render. Only a validated placeholder is an eligible transitional
// snapshot; any other invalid snapshot is observed by the media guard before
// polling continues so capture disqualification is sticky. Exact content
// commits same-snapshot observation and succeeds.
func (g *guiChannel) observePolledHintState(state renderedDOMState, expected firstHintExpectation) (polledHintOutcome, error) {
	if validateHintPlaceholderState(state) == nil {
		return polledHintPending, nil
	}
	validationErr := validateRenderedHint(state.Content, expected)
	if validationErr != nil {
		_ = g.observeRenderedState(state)
		return polledHintPending, validationErr
	}
	if err := g.observeRenderedState(state); err != nil {
		if g.guard != nil {
			g.guard.Disqualify("rendered_unaccounted")
		}
		return polledHintFailed, errors.New("gui_hint_render_incomplete")
	}
	return polledHintAccepted, nil
}

// observePolledHintReadError accounts a failed DOM snapshot read during hint
// polling. Capture eligibility is disqualified immediately while polling stays
// bounded by the existing operation deadline.
func (g *guiChannel) observePolledHintReadError(err error) polledHintOutcome {
	_ = err
	if g != nil && g.guard != nil {
		g.guard.Disqualify("rendered_unaccounted")
	}
	return polledHintPending
}

func hintRenderError(lastErr error) error {
	if lastErr != nil && strings.Contains(lastErr.Error(), "mismatch") {
		return errors.New("gui_hint_render_mismatch")
	}
	return errors.New("gui_hint_render_timeout")
}

func validateHintAPIResponse(status int64, body []byte, expected firstHintExpectation) error {
	if status != http.StatusOK {
		return fmt.Errorf("hint response returned HTTP status %d", status)
	}
	fields, err := decodeStrictJSONObject(body, map[string]struct{}{
		"ok": {}, "level": {}, "title": {}, "content": {},
	})
	if err != nil {
		return errors.New("hint response is not valid JSON")
	}
	okValue, err := decodeRequiredBool(fields["ok"], "ok")
	if err != nil {
		return errors.New("hint response ok is invalid")
	}
	if !okValue {
		return errors.New("hint response ok is false")
	}
	if strings.TrimSpace(string(fields["level"])) != fmt.Sprintf("%d", guiFirstHintLevel) {
		return errors.New("hint response level does not match")
	}
	title, err := decodeOptionalString(fields["title"], "title")
	if err != nil || title != expected.Title {
		return errors.New("hint response title does not match fixture")
	}
	content, err := decodeOptionalString(fields["content"], "content")
	if err != nil || content != expected.Body {
		return errors.New("hint response content does not match fixture")
	}
	return nil
}

func validateHintPlaceholderState(state renderedDOMState) error {
	content := state.Content
	if !content.Present || !content.Visible {
		return errors.New("gui_hint_content_missing")
	}
	if content.HeadingPresent || content.BodyPresent {
		return errors.New("gui_hint_content_stale")
	}
	if content.ExtraVisible {
		return errors.New("gui_hint_content_unexpected")
	}
	if !content.PlaceholderPresent || !content.PlaceholderVisible || !content.PlaceholderPlainText ||
		strings.TrimSpace(content.PlaceholderText) != guiContentPlaceholder {
		return errors.New("gui_hint_placeholder_missing")
	}
	return nil
}

func validateRenderedHint(content renderedContentState, expected firstHintExpectation) error {
	if !content.Present || !content.Visible {
		return errors.New("gui_hint_content_missing")
	}
	if content.ExtraVisible {
		return errors.New("gui_hint_content_extra")
	}
	if content.PlaceholderPresent {
		return errors.New("gui_hint_content_stale")
	}
	if !content.HeadingPresent || !content.HeadingVisible || !content.HeadingPlainText {
		return errors.New("gui_hint_heading_missing")
	}
	if strings.TrimSpace(content.HeadingText) != expectedHintHeading(expected) {
		return errors.New("gui_hint_heading_mismatch")
	}
	if !content.BodyPresent || !content.BodyVisible || !content.BodyPlainText {
		return errors.New("gui_hint_body_missing")
	}
	if normalizeHintBodyText(content.BodyText) != normalizeHintBodyText(expected.Body) {
		return errors.New("gui_hint_body_mismatch")
	}
	return nil
}

func normalizeHintBodyText(value string) string {
	normalized := strings.ReplaceAll(value, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	return strings.TrimRight(normalized, " \t\n")
}

func (g *guiChannel) waitStatusText(ctx context.Context, expected string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if err := ctx.Err(); err != nil {
			return errors.New("gui_status_timeout")
		}
		state, err := readRenderedStatus(ctx, "")
		if err == nil {
			if state.StatusText == expected {
				if _, domErr := g.observeRenderedDOM(ctx); domErr != nil {
					g.guard.Disqualify("rendered_unaccounted")
				}
				return nil
			}
		}
		if !time.Now().Before(deadline) {
			return errors.New("gui_status_timeout")
		}
		if err := sleepWithContext(ctx, guiPollInterval); err != nil {
			return errors.New("gui_status_timeout")
		}
	}
}

func (g *guiChannel) Execute(ctx context.Context, env channelEnv, cmd command) error {
	opCtx, cancel := g.operationContext(ctx, guiCommandTimeout)
	defer cancel()
	g.mu.Lock()
	observer := g.observer
	g.mu.Unlock()
	if observer == nil {
		return errors.New("gui_observer_missing")
	}
	if err := observer.TerminalIntegrityError(); err != nil {
		g.failClosedRendered(opCtx, "terminal_disconnected")
		return err
	}
	if err := g.focusTerminal(opCtx); err != nil {
		g.failClosedRendered(opCtx, "terminal_disconnected")
		return err
	}
	if err := observer.TerminalIntegrityError(); err != nil {
		g.failClosedRendered(opCtx, "terminal_disconnected")
		return err
	}
	if g.guard != nil {
		g.guard.AllowLine(cmd.ExpandedText)
	}
	if err := g.typeCommandWithProbe(opCtx, cmd.ExpandedText); err != nil {
		reason := "rendered_error_state"
		if strings.HasPrefix(err.Error(), "terminal_") {
			reason = "terminal_disconnected"
		}
		g.failClosedRendered(opCtx, reason)
		return err
	}
	return nil
}

func (g *guiChannel) focusTerminal(ctx context.Context) error {
	if err := browserDo(ctx, chromedp.Click(chromedp.CSS("#terminal"))); err != nil {
		return errors.New("gui_terminal_focus_failed")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		focused, err := evalGUIValue[bool](ctx, `document.activeElement && document.activeElement.matches('textarea.xterm-helper-textarea')`)
		if err == nil && focused {
			return nil
		}
		if !time.Now().Before(deadline) {
			return errors.New("gui_terminal_focus_failed")
		}
		if err := sleepWithContext(ctx, guiPollInterval); err != nil {
			return errors.New("gui_terminal_focus_failed")
		}
	}
}

func (g *guiChannel) typeCommandWithProbe(ctx context.Context, commandText string) error {
	g.mu.Lock()
	previous := g.lastSnapshot
	observer := g.observer
	g.mu.Unlock()
	if observer == nil {
		return errors.New("gui_observer_missing")
	}
	if err := observer.TerminalIntegrityError(); err != nil {
		return err
	}
	if err := g.typeKeysAndWaitInput(ctx, observer, commandText+"\r", commandText+"\r"); err != nil {
		return err
	}
	snapshot, err := g.waitFreshPrompt(ctx, previous, guiCommandTimeout)
	if err != nil {
		return err
	}
	_ = snapshot

	nonce, err := randomHexToken(6)
	if err != nil {
		return errors.New("gui_probe_failed")
	}
	probeCommand := fmt.Sprintf(`printf 'CKT%%s=%%s\n' RAIN_STATUS_%s "$?"`, nonce)
	marker := "CKTRAIN_STATUS_" + nonce + "="
	if g.guard != nil {
		g.guard.AllowLine(probeCommand)
		g.guard.AllowPattern(regexp.MustCompile(`^` + regexp.QuoteMeta(marker) + `[0-9]+$`))
	}
	previous = snapshot
	if err := observer.TerminalIntegrityError(); err != nil {
		return err
	}
	if err := g.typeKeysAndWaitInput(ctx, observer, probeCommand+"\r", probeCommand+"\r"); err != nil {
		return err
	}
	if err := observer.TerminalIntegrityError(); err != nil {
		return err
	}
	snapshot, err = g.waitFreshPrompt(ctx, previous, guiCommandTimeout)
	if err != nil {
		return err
	}
	code, ok := findStatusProbeExit(snapshot.LogicalLines(), marker)
	if !ok {
		return errors.New("gui_status_probe_missing")
	}
	if code != 0 {
		return errors.New("gui_command_failed")
	}
	return nil
}

func validateObservedInput(expected, observed string) error {
	if observed == expected {
		return nil
	}
	if len(observed) < len(expected) {
		return errors.New("gui_input_missing")
	}
	return errors.New("gui_input_mismatch")
}

func findStatusProbeExit(lines []string, marker string) (int, bool) {
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, marker) {
			value := strings.TrimPrefix(trimmed, marker)
			code := 0
			for _, r := range value {
				if r < '0' || r > '9' {
					return 0, false
				}
				code = code*10 + int(r-'0')
			}
			if value == "" {
				return 0, false
			}
			return code, true
		}
	}
	return 0, false
}

func keyDispatchGuard(observer *guiObserver, acceptedSocket network.RequestID) func() error {
	return func() error {
		if err := observer.TerminalIntegrityError(); err != nil {
			return err
		}
		if observer.CurrentSocketID() != acceptedSocket {
			return errors.New("terminal_replaced")
		}
		return nil
	}
}

func (g *guiChannel) typeKeysAndWaitInput(ctx context.Context, observer *guiObserver, keys, expectedInput string) error {
	if err := observer.TerminalIntegrityError(); err != nil {
		return err
	}
	startSocket := observer.CurrentSocketID()
	beforeLen := observer.SentInputLen()
	if err := browserDo(ctx, typeKeysAction(keys, keyDispatchGuard(observer, startSocket))); err != nil {
		if strings.HasPrefix(err.Error(), "terminal_") {
			return err
		}
		return errors.New("gui_keyboard_failed")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if err := observer.TerminalIntegrityError(); err != nil {
			return err
		}
		if observer.CurrentSocketID() != startSocket {
			return errors.New("terminal_replaced")
		}
		input, frames := observer.SentInputSince(beforeLen)
		if len(input) >= len(expectedInput) {
			if err := validateObservedInput(expectedInput, input); err != nil {
				_ = frames
				return err
			}
			return nil
		}
		if !time.Now().Before(deadline) {
			return errors.New("gui_input_missing")
		}
		if err := sleepWithContext(ctx, guiPollInterval); err != nil {
			return errors.New("gui_input_missing")
		}
	}
}

func dispatchTypeKeys(ctx context.Context, keys string, beforeKey func() error, dispatch func(context.Context, input.DispatchKeyEventParams) error) error {
	if dispatch == nil {
		return errors.New("key dispatch is required")
	}
	for _, r := range keys {
		encoded := kb.Encode(r)
		text := ""
		for _, k := range encoded {
			if k.Type == kb.KeyChar {
				text = k.Text
			}
		}
		if r == '\r' || r == '\n' {
			text = "\r"
		}
		for _, k := range encoded {
			if k.Type == kb.KeyChar {
				continue
			}
			params := *k
			if params.Type == input.DispatchKeyEventTypeKeyDown && text != "" {
				params.Text = text
				params.UnmodifiedText = text
			}
			if params.Type == input.DispatchKeyEventTypeKeyUp {
				params.Text = ""
				params.UnmodifiedText = ""
			}
			if beforeKey != nil {
				if err := beforeKey(); err != nil {
					return err
				}
			}
			if (r == '\r' || r == '\n') && params.Type == input.DispatchKeyEventTypeKeyDown && beforeKey != nil {
				if err := beforeKey(); err != nil {
					return err
				}
			}
			if err := dispatch(ctx, params); err != nil {
				return err
			}
		}
	}
	return nil
}

func typeKeysAction(keys string, beforeKey func() error) chromedp.Action[chromedp.Void] {
	return chromedp.Func(func(ctx context.Context, _ *chromedp.Target) error {
		return dispatchTypeKeys(ctx, keys, beforeKey, func(callCtx context.Context, params input.DispatchKeyEventParams) error {
			_, err := chromedp.Call(callCtx, input.DispatchKeyEvent, params)
			return err
		})
	})
}

func (g *guiChannel) waitFreshPrompt(ctx context.Context, previous terminalSnapshot, timeout time.Duration) (terminalSnapshot, error) {
	deadline := time.Now().Add(timeout)
	for {
		if err := ctx.Err(); err != nil {
			return terminalSnapshot{}, errors.New("gui_prompt_timeout")
		}
		g.mu.Lock()
		observer := g.observer
		g.mu.Unlock()
		if observer != nil {
			if err := observer.TerminalIntegrityError(); err != nil {
				return terminalSnapshot{}, err
			}
		}
		snapshot, err := readTerminalSnapshot(ctx)
		if err == nil && snapshot.FreshAfter(previous) {
			g.mu.Lock()
			g.lastSnapshot = snapshot
			g.mu.Unlock()
			return snapshot, nil
		}
		if !time.Now().Before(deadline) {
			return terminalSnapshot{}, errors.New("gui_prompt_timeout")
		}
		if err := sleepWithContext(ctx, guiPollInterval); err != nil {
			return terminalSnapshot{}, errors.New("gui_prompt_timeout")
		}
	}
}

func (g *guiChannel) Verify(ctx context.Context, env channelEnv) (channelVerifyResponse, error) {
	opCtx, cancel := g.operationContext(ctx, guiVerifyTimeout)
	defer cancel()
	g.mu.Lock()
	observer := g.observer
	g.mu.Unlock()
	if observer == nil {
		return channelVerifyResponse{}, errors.New("gui_observer_missing")
	}
	if err := observer.TerminalIntegrityError(); err != nil {
		g.failClosedRendered(opCtx, "terminal_disconnected")
		return channelVerifyResponse{}, err
	}
	g.verifyCalls++
	token, err := randomHexToken(8)
	if err != nil {
		g.failClosedRendered(opCtx, "rendered_unaccounted")
		return channelVerifyResponse{}, errors.New("gui_verify_mark_failed")
	}
	marked, err := markOldVerificationNodes(opCtx, token)
	if err != nil || !marked.Status {
		g.failClosedRendered(opCtx, "rendered_unaccounted")
		return channelVerifyResponse{}, errors.New("gui_verify_mark_failed")
	}
	boundary := observer.NextRequestOrder()
	if err := browserDo(opCtx, chromedp.Click(chromedp.CSS(`[data-action="verify"]`))); err != nil {
		g.failClosedRendered(opCtx, "api_failure")
		return channelVerifyResponse{}, errors.New("gui_verify_click_failed")
	}
	requestID, status, err := waitForFinishedPOST(opCtx, observer, channelAPIEndpoint(env, "/verify"), boundary, guiVerifyTimeout)
	if err != nil {
		reason := "api_failure"
		if strings.HasPrefix(err.Error(), "terminal_") {
			reason = "terminal_disconnected"
		}
		g.failClosedRendered(opCtx, reason)
		if errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "timeout") {
			return channelVerifyResponse{}, errors.New("gui_verify_timeout")
		}
		return channelVerifyResponse{}, err
	}
	result, err := browserCall(opCtx, network.GetResponseBody, network.GetResponseBodyParams{RequestID: requestID})
	if err != nil {
		g.failClosedRendered(opCtx, "api_failure")
		return channelVerifyResponse{}, errors.New("gui_response_body_failed")
	}
	response := channelVerifyResponse{StatusCode: int(status), Body: append([]byte(nil), result.Body...)}
	observer.recordAction("verify", requestID, status, string(result.Body))
	if status != 200 {
		g.failClosedRendered(opCtx, "api_failure")
		return response, nil
	}
	decoded, err := decodeChannelVerifyResponse(response, env.ExpectedChecks)
	if err != nil {
		g.failClosedRendered(opCtx, "malformed_response")
		return response, nil
	}
	if err := waitRenderedVerification(opCtx, token, decoded, guiVerifyTimeout); err != nil {
		g.failClosedRendered(opCtx, "render_mismatch")
		return channelVerifyResponse{}, err
	}
	if err := observer.TerminalIntegrityError(); err != nil {
		g.failClosedRendered(opCtx, "terminal_disconnected")
		return channelVerifyResponse{}, err
	}
	if _, err := readRenderedStatus(opCtx, token); err != nil {
		g.failClosedRendered(opCtx, "rendered_unaccounted")
		return channelVerifyResponse{}, errors.New("verify_render_timeout")
	}
	if _, err := g.observeRenderedDOM(opCtx); err != nil {
		g.failClosedRendered(opCtx, "rendered_unaccounted")
		return channelVerifyResponse{}, errors.New("verify_render_timeout")
	}
	if err := observer.TerminalIntegrityError(); err != nil {
		g.failClosedRendered(opCtx, "terminal_disconnected")
		return channelVerifyResponse{}, err
	}
	g.stageVerifiedCapture(env, decoded, string(requestID))
	return response, nil
}

func (g *guiChannel) snapshotCapture() *captureSession {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.capture
}

func (g *guiChannel) stageVerifiedCapture(env channelEnv, decoded verifyResponse, requestID string) {
	capture := g.snapshotCapture()
	if capture == nil {
		return
	}
	_ = capture.StageVerificationResults(env.ExpectedChecks, decoded.Results, requestID)
	_ = capture.Checkpoint(context.Background(), "verified")
}

func (g *guiChannel) StopCapture(ctx context.Context, outcome captureOutcome) error {
	capture := g.snapshotCapture()
	if capture == nil {
		return nil
	}
	stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return capture.Stop(stopCtx, outcome)
}

func (g *guiChannel) PublishCapture(outcome captureOutcome) capturePublishResult {
	g.mu.Lock()
	setupDone := g.captureSetupDone
	g.mu.Unlock()
	if setupDone != nil {
		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-setupDone:
		case <-timer.C:
		}
		timer.Stop()
	}
	g.mu.Lock()
	capture := g.capture
	setupIssue := g.captureSetup
	observer := g.observer
	guard := g.guard
	g.mu.Unlock()
	if observer != nil {
		observer.Stop()
	}
	if guard != nil {
		guard.FinishPTY()
	}
	result := capturePublishResult{}
	if setupIssue != "" {
		result.Errors = append(result.Errors, setupIssue)
	}
	if capture == nil {
		return result
	}
	result = capture.Publish(outcome)
	for _, issue := range capture.CaptureErrors() {
		if !containsString(result.Errors, issue) {
			result.Errors = append(result.Errors, issue)
		}
	}
	return result
}

func (g *guiChannel) Close(ctx context.Context) error {
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return nil
	}
	g.closed = true
	capture := g.capture
	observer := g.observer
	guard := g.guard
	cancelChannel := g.cancelChannel
	cancelBrowser := g.cancelBrowser
	g.mu.Unlock()
	if capture != nil {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = capture.Stop(stopCtx, captureOutcome{Passed: false})
		cancel()
	}
	if observer != nil {
		observer.Stop()
	}
	if guard != nil {
		guard.FinishPTY()
	}
	if cancelChannel != nil {
		cancelChannel()
	}
	var closeErr error
	if cancelBrowser != nil {
		timeout := 5 * time.Second
		if ctx != nil {
			if deadline, ok := ctx.Deadline(); ok {
				if remaining := time.Until(deadline); remaining > 0 && remaining < timeout {
					timeout = remaining
				}
			}
		}
		if err := runBoundedCancel(cancelBrowser, timeout); err != nil {
			closeErr = fmt.Errorf("gui_context_close_failed: %w", err)
		}
	}
	return closeErr
}

func containsString(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}

func randomHexToken(bytesCount int) (string, error) {
	buffer := make([]byte, bytesCount)
	if _, err := rand.Read(buffer); err != nil {
		return "", err
	}
	return hex.EncodeToString(buffer), nil
}

func sleepWithContext(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func evalGUIValue[T any](ctx context.Context, expression string) (T, error) {
	return browserRun(ctx, chromedp.Evaluate[T](expression))
}

// Terminal snapshot helpers.
type terminalLine struct {
	Text    string `json:"text"`
	Wrapped bool   `json:"wrapped"`
}

type terminalSnapshotWire struct {
	Lines           []terminalLine `json:"lines"`
	PromptCount     int            `json:"promptCount"`
	LastPromptIndex int            `json:"lastPromptIndex"`
}

type terminalSnapshot struct {
	Lines           []terminalLine
	PromptCount     int
	LastPromptIndex int
}

func (s terminalSnapshot) LogicalLines() []string {
	logical := make([]string, 0, len(s.Lines))
	for _, line := range s.Lines {
		if line.Wrapped && len(logical) > 0 {
			logical[len(logical)-1] += line.Text
			continue
		}
		logical = append(logical, line.Text)
	}
	return logical
}

func (s terminalSnapshot) LastNonEmpty() string {
	for index := len(s.Lines) - 1; index >= 0; index-- {
		if trimmed := strings.TrimSpace(s.Lines[index].Text); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func (s terminalSnapshot) FreshAfter(previous terminalSnapshot) bool {
	return s.LastPromptIndex > previous.LastPromptIndex && s.LastNonEmpty() == "ck-train>"
}

func (s terminalSnapshot) HasExactMarker(marker string) bool {
	for _, line := range s.LogicalLines() {
		if strings.TrimSpace(line) == marker {
			return true
		}
	}
	return false
}

func readTerminalSnapshot(ctx context.Context) (terminalSnapshot, error) {
	wire, err := evalGUIValue[terminalSnapshotWire](ctx, `(() => {
		if (typeof term === 'undefined' || !term || !term.buffer || !term.buffer.active) {
			return {lines: [], promptCount: 0};
		}
		const b = term.buffer.active;
		const lines = [];
		let promptCount = 0;
		let lastPromptIndex = -1;
		for (let i = 0; i < b.length; i++) {
			const line = b.getLine(i);
			if (!line) continue;
			const text = line.translateToString(true) || '';
			lines.push({text: text, wrapped: !!line.isWrapped});
			if (text.trim() === 'ck-train>') {
				promptCount++;
				lastPromptIndex = i;
			}
		}
		return {lines: lines, promptCount: promptCount, lastPromptIndex: lastPromptIndex};
	})()`)
	if err != nil {
		return terminalSnapshot{}, err
	}
	return terminalSnapshot(wire), nil
}

// Rendered verification state helpers.
type renderedRow struct {
	Class string `json:"cls"`
	Text  string `json:"text"`
}

type renderedVerificationState struct {
	OldStatusPresent bool          `json:"oldStatusPresent"`
	OldResultPresent bool          `json:"oldResultPresent"`
	StatusText       string        `json:"statusText"`
	StatusClass      string        `json:"statusClass"`
	Rows             []renderedRow `json:"rows"`
}

type markNodesResult struct {
	Status bool `json:"status"`
	Result bool `json:"result"`
}

func markOldVerificationNodes(ctx context.Context, token string) (markNodesResult, error) {
	expression := fmt.Sprintf(`(() => {
		const s = document.querySelector('#status-box').firstElementChild;
		const r = document.querySelector('#results-list li');
		if (s) s.setAttribute('data-ck-old-status', %q);
		if (r) r.setAttribute('data-ck-old-result', %q);
		return {status: !!s, result: !!r};
	})()`, token, token)
	return evalGUIValue[markNodesResult](ctx, expression)
}

func readRenderedStatus(ctx context.Context, token string) (renderedVerificationState, error) {
	expression := fmt.Sprintf(`(() => {
		const s = document.querySelector('#status-box').firstElementChild;
		const rows = Array.from(document.querySelectorAll('#results-list li')).map((item) => ({
			cls: item.className,
			text: item.textContent || ''
		}));
		return {
			oldStatusPresent: !!document.querySelector('[data-ck-old-status=%q]'),
			oldResultPresent: !!document.querySelector('[data-ck-old-result=%q]'),
			statusText: s ? (s.textContent || '') : '',
			statusClass: s ? s.className : '',
			rows: rows
		};
	})()`, token, token)
	return evalGUIValue[renderedVerificationState](ctx, expression)
}

func validateRenderedVerification(state renderedVerificationState, response verifyResponse) error {
	if state.OldStatusPresent {
		return errors.New("stale_status_node")
	}
	if state.OldResultPresent {
		return errors.New("stale_result_node")
	}
	if len(state.Rows) != len(response.Results) {
		return errors.New("result_count_mismatch")
	}
	if response.Solved {
		if state.StatusClass != "status-success" || state.StatusText != "Alle Checks bestanden." {
			return errors.New("status_mismatch")
		}
	} else {
		if state.StatusClass != "status-warning" || state.StatusText != "Nicht alle Checks sind bestanden." {
			return errors.New("status_mismatch")
		}
	}
	passCount, failCount := 0, 0
	for index, result := range response.Results {
		row := state.Rows[index]
		expectedClass := "fail"
		if result.Passed {
			expectedClass = "pass"
			passCount++
		} else {
			failCount++
		}
		if row.Class != expectedClass {
			return errors.New("row_class_mismatch")
		}
		expectedText := result.Message
		if result.Detail != "" {
			expectedText += result.Detail
		}
		if strings.TrimSpace(row.Text) != strings.TrimSpace(expectedText) {
			return errors.New("row_text_mismatch")
		}
	}
	if response.Solved && (passCount != len(response.Results) || failCount != 0) {
		return errors.New("solved_state_mismatch")
	}
	return nil
}

func waitRenderedVerification(ctx context.Context, token string, response verifyResponse, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	lastErr := errors.New("verify_render_timeout")
	for {
		if err := ctx.Err(); err != nil {
			return errors.New("verify_render_timeout")
		}
		state, err := readRenderedStatus(ctx, token)
		if err == nil {
			lastErr = validateRenderedVerification(state, response)
			if lastErr == nil {
				return nil
			}
			if state.OldStatusPresent || state.OldResultPresent {
				// Render is still replacing nodes; keep polling until bounded timeout.
			} else if !strings.Contains(lastErr.Error(), "mismatch") && !strings.Contains(lastErr.Error(), "stale") {
				return lastErr
			}
		}
		if !time.Now().Before(deadline) {
			if lastErr != nil && strings.Contains(lastErr.Error(), "mismatch") {
				return errors.New("verify_render_mismatch")
			}
			return errors.New("verify_render_timeout")
		}
		if err := sleepWithContext(ctx, guiPollInterval); err != nil {
			return errors.New("verify_render_timeout")
		}
	}
}

type renderedDOMRow struct {
	Class   string `json:"cls"`
	Text    string `json:"text"`
	Message string `json:"message"`
	Detail  string `json:"detail"`
}

type renderedContentState struct {
	Present              bool   `json:"present"`
	Visible              bool   `json:"visible"`
	PlaceholderPresent   bool   `json:"placeholderPresent"`
	PlaceholderVisible   bool   `json:"placeholderVisible"`
	PlaceholderPlainText bool   `json:"placeholderPlainText"`
	PlaceholderText      string `json:"placeholderText"`
	HeadingPresent       bool   `json:"headingPresent"`
	HeadingVisible       bool   `json:"headingVisible"`
	HeadingPlainText     bool   `json:"headingPlainText"`
	HeadingText          string `json:"headingText"`
	BodyPresent          bool   `json:"bodyPresent"`
	BodyVisible          bool   `json:"bodyVisible"`
	BodyPlainText        bool   `json:"bodyPlainText"`
	BodyText             string `json:"bodyText"`
	ExtraVisible         bool   `json:"extraVisible"`
	ExtraText            string `json:"extraText"`
}

type renderedDOMState struct {
	StatusPresent   bool                 `json:"statusPresent"`
	ResultsPresent  bool                 `json:"resultsPresent"`
	TerminalPresent bool                 `json:"terminalPresent"`
	StatusText      string               `json:"statusText"`
	StatusClass     string               `json:"statusClass"`
	TerminalStatus  string               `json:"terminalStatus"`
	TerminalClass   string               `json:"terminalClass"`
	Rows            []renderedDOMRow     `json:"rows"`
	Content         renderedContentState `json:"content"`
}

func readRenderedDOMState(ctx context.Context) (renderedDOMState, error) {
	return evalGUIValue[renderedDOMState](ctx, `(() => {
		const colorTransparent = (value) => {
			if (!value) return false;
			const normalized = value.replace(/\s+/g, '').toLowerCase();
			if (normalized === 'transparent') return true;
			const match = normalized.match(/^rgba?\((.*)\)$/);
			if (!match) return false;
			const parts = match[1].split(',');
			if (parts.length < 4) return false;
			const alpha = parseFloat(parts[3]);
			return !Number.isNaN(alpha) && alpha <= 0;
		};
		const ancestorHidden = (el) => {
			let current = el;
			while (current && current.nodeType === Node.ELEMENT_NODE) {
				const style = window.getComputedStyle(current);
				if (!style) return true;
				if (style.display === 'none') return true;
				const opacity = parseFloat(style.opacity);
				if (!Number.isNaN(opacity) && opacity <= 0) return true;
				current = current.parentElement;
			}
			return false;
		};
		const textStyleVisible = (el) => {
			if (!el || el.nodeType !== Node.ELEMENT_NODE) return false;
			if (ancestorHidden(el)) return false;
			const style = window.getComputedStyle(el);
			if (!style) return false;
			if (style.visibility === 'hidden' || style.visibility === 'collapse') return false;
			return !colorTransparent(style.color);
		};
		const elementVisible = (el) => {
			if (!el || el.nodeType !== Node.ELEMENT_NODE) return false;
			if (ancestorHidden(el)) return false;
			const style = window.getComputedStyle(el);
			if (!style) return false;
			if (style.visibility === 'hidden' || style.visibility === 'collapse') return false;
			if (style.display === 'contents') return true;
			const rect = el.getBoundingClientRect();
			return rect.width > 0 && rect.height > 0;
		};
		const textVisible = (el) => elementVisible(el) && textStyleVisible(el);
		const textNodeVisible = (node, parent) => {
			if (!parent || !textStyleVisible(parent)) return false;
			const text = (node.textContent || '').trim();
			if (text === '') return false;
			if (typeof document.createRange === 'function') {
				const range = document.createRange();
				range.selectNodeContents(node);
				const rect = range.getBoundingClientRect();
				if (!(rect.width > 0 && rect.height > 0)) return false;
			}
			return true;
		};
		const collectVisibleText = (node, out) => {
			if (!node) return;
			if (node.nodeType === Node.TEXT_NODE) {
				if (textNodeVisible(node, node.parentElement)) {
					out.push((node.textContent || '').trim());
				}
				return;
			}
			if (node.nodeType !== Node.ELEMENT_NODE) return;
			if (ancestorHidden(node)) return;
			for (const child of Array.from(node.childNodes || [])) {
				collectVisibleText(child, out);
			}
		};
		const plainTextElement = (el) => {
			if (!el) return false;
			for (const node of Array.from(el.childNodes)) {
				if (node.nodeType === Node.ELEMENT_NODE) return false;
			}
			return true;
		};
		const directText = (el) => {
			if (!el) return '';
			let text = '';
			for (const node of Array.from(el.childNodes)) {
				if (node.nodeType === Node.TEXT_NODE) {
					text += node.textContent || '';
				}
			}
			return text;
		};
		const statusBox = document.getElementById('status-box');
		const resultsList = document.getElementById('results-list');
		const terminalStatus = document.getElementById('terminal-connection-status');
		const contentBox = document.getElementById('content-box');
		const status = statusBox ? statusBox.firstElementChild : null;
		const rows = resultsList ? Array.from(resultsList.querySelectorAll('li')).map((item) => {
			const strong = item.querySelector('strong');
			const span = item.querySelector('span');
			return {
				cls: item.className || '',
				text: item.textContent || '',
				message: strong ? (strong.textContent || '') : '',
				detail: span ? (span.textContent || '') : ''
			};
		}) : [];
		const content = {
			present: !!contentBox,
			visible: elementVisible(contentBox),
			placeholderPresent: false,
			placeholderVisible: false,
			placeholderPlainText: false,
			placeholderText: '',
			headingPresent: false,
			headingVisible: false,
			headingPlainText: false,
			headingText: '',
			bodyPresent: false,
			bodyVisible: false,
			bodyPlainText: false,
			bodyText: '',
			extraVisible: false,
			extraText: ''
		};
		if (contentBox) {
			const children = Array.from(contentBox.children);
			const heading = children.find((el) => el.tagName === 'H3') || null;
			const body = children.find((el) => el.tagName === 'PRE') || null;
			const placeholder = children.find((el) => el.tagName === 'P' && el.classList.contains('muted')) || null;
			content.placeholderPresent = !!placeholder;
			content.placeholderVisible = textVisible(placeholder);
			content.placeholderPlainText = plainTextElement(placeholder);
			content.placeholderText = directText(placeholder);
			content.headingPresent = !!heading;
			content.headingVisible = textVisible(heading);
			content.headingPlainText = plainTextElement(heading);
			content.headingText = directText(heading);
			content.bodyPresent = !!body;
			content.bodyVisible = textVisible(body);
			content.bodyPlainText = plainTextElement(body);
			content.bodyText = directText(body);
			const extra = [];
			for (const node of Array.from(contentBox.childNodes)) {
				if (node.nodeType === Node.ELEMENT_NODE && (node === heading || node === body || node === placeholder)) continue;
				collectVisibleText(node, extra);
			}
			content.extraVisible = extra.length > 0;
			content.extraText = extra.join('\n');
		}
		return {
			statusPresent: !!statusBox,
			resultsPresent: !!resultsList,
			terminalPresent: !!terminalStatus,
			statusText: statusBox ? (statusBox.textContent || '') : '',
			statusClass: status ? (status.className || '') : '',
			terminalStatus: terminalStatus ? (terminalStatus.textContent || '') : '',
			terminalClass: terminalStatus ? (terminalStatus.className || '') : '',
			rows: rows,
			content: content
		};
	})()`)
}

func normalizeDOMText(value string) string {
	return strings.Join(strings.Fields(value), " ")
}

func (g *guiChannel) observeRenderedDOM(ctx context.Context) (renderedDOMState, error) {
	state, err := readRenderedDOMState(ctx)
	if err != nil {
		return renderedDOMState{}, err
	}
	if err := g.observeRenderedState(state); err != nil {
		return state, err
	}
	return state, nil
}

func (g *guiChannel) observeRenderedState(state renderedDOMState) error {
	hintContentIncomplete := g.expectsFirstHint() && (!state.Content.Present || !state.Content.Visible)
	if !state.StatusPresent || !state.ResultsPresent || !state.TerminalPresent || hintContentIncomplete {
		if g.guard != nil {
			g.guard.Disqualify("rendered_unaccounted")
		}
		return errors.New("rendered_dom_incomplete")
	}
	g.observeDOMState(state)
	return nil
}

func (g *guiChannel) observeDOMState(state renderedDOMState) {
	if g.guard == nil {
		return
	}
	if rowText := strings.TrimSpace(state.StatusText); rowText != "" {
		g.guard.ObserveVisibleText(rowText)
	}
	if terminalText := strings.TrimSpace(state.TerminalStatus); terminalText != "" {
		g.guard.ObserveVisibleText(terminalText)
	}
	for _, row := range state.Rows {
		if normalizeDOMText(row.Text) != normalizeDOMText(row.Message+row.Detail) {
			g.guard.ObserveVisibleText(row.Text)
			g.guard.Disqualify("rendered_unaccounted")
			return
		}
		if row.Message != "" {
			g.guard.ObserveVisibleText(row.Message)
		}
		if row.Detail != "" {
			g.guard.ObserveVisibleText(row.Detail)
		}
	}
	if expected := g.retainedFirstHint(); expected.Present() {
		g.observeRenderedHintContent(state.Content, expected)
	}
}

func (g *guiChannel) observeRenderedHintContent(content renderedContentState, expected firstHintExpectation) {
	if g.guard == nil {
		return
	}
	if validateHintPlaceholderState(renderedDOMState{Content: content}) == nil {
		g.guard.ObserveVisibleLine(content.PlaceholderText)
		return
	}
	if validateRenderedHint(content, expected) == nil {
		g.guard.ObserveVisibleText(content.HeadingText)
		g.guard.ObserveVisibleText(content.BodyText)
		return
	}
	if content.PlaceholderVisible && strings.TrimSpace(content.PlaceholderText) != "" {
		g.guard.ObserveVisibleLine(content.PlaceholderText)
	}
	if content.HeadingVisible && strings.TrimSpace(content.HeadingText) != "" {
		g.guard.ObserveVisibleText(content.HeadingText)
	}
	if content.BodyVisible && strings.TrimSpace(content.BodyText) != "" {
		g.guard.ObserveVisibleText(content.BodyText)
	}
	if content.ExtraVisible && strings.TrimSpace(content.ExtraText) != "" {
		g.guard.ObserveVisibleText(content.ExtraText)
	}
	g.guard.Disqualify("rendered_unaccounted")
}

func (g *guiChannel) recordRenderedFailure(state renderedDOMState, reason string) {
	if g.guard == nil {
		return
	}
	g.observeDOMState(state)
	g.guard.Disqualify(reason)
}

func (g *guiChannel) failClosedRendered(ctx context.Context, reason string) {
	_ = ctx
	if g.guard == nil {
		return
	}
	base := g.channelCtx
	if base == nil {
		base = context.Background()
	}
	readCtx, cancel := context.WithTimeout(base, 750*time.Millisecond)
	state, err := readRenderedDOMState(readCtx)
	cancel()
	if err == nil {
		g.recordRenderedFailure(state, reason)
		return
	}
	g.guard.Disqualify(reason)
}

// guiObserver tracks CDP network/WebSocket state.
type guiSocketState struct {
	id              network.RequestID
	url             string
	handshakeStatus int64
	connected       bool
	closed          bool
	stale           bool
	sentInputs      []string
	receivedFrames  int
}

type guiRequestState struct {
	id          network.RequestID
	method      string
	url         string
	status      int64
	finished    bool
	failed      bool
	redirect    bool
	responseURL string
	order       int64
	action      string
	body        string
}

type guiObserver struct {
	mu             sync.Mutex
	expectedURL    string
	expectedWSURL  string
	guard          *mediaGuard
	closed         bool
	sockets        map[network.RequestID]*guiSocketState
	current        network.RequestID
	acceptedSocket network.RequestID
	accepted       bool
	disconnected   bool
	replaced       bool
	requests       map[network.RequestID]*guiRequestState
	nextOrder      int64
}

func newGUIObserver(expectedURL, expectedWSURL string, guard *mediaGuard) *guiObserver {
	return &guiObserver{
		expectedURL:   expectedURL,
		expectedWSURL: expectedWSURL,
		guard:         guard,
		sockets:       make(map[network.RequestID]*guiSocketState),
		requests:      make(map[network.RequestID]*guiRequestState),
	}
}

func (o *guiObserver) Stop() {
	if o == nil {
		return
	}
	o.mu.Lock()
	o.closed = true
	o.mu.Unlock()
}

func (o *guiObserver) HandleEvent(event any) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return
	}
	switch typed := event.(type) {
	case *network.EventWebSocketCreated:
		socket := &guiSocketState{id: typed.RequestID, url: typed.URL}
		o.sockets[typed.RequestID] = socket
		if typed.URL == o.expectedWSURL {
			if o.current != "" && o.current != typed.RequestID {
				if previous := o.sockets[o.current]; previous != nil && !previous.closed {
					previous.stale = true
				}
				if o.accepted {
					o.replaced = true
				}
			}
			o.current = typed.RequestID
		} else if o.guard != nil {
			o.guard.Disqualify("wrong_socket")
		}
	case *network.EventWebSocketHandshakeResponseReceived:
		socket := o.sockets[typed.RequestID]
		if socket == nil || typed.RequestID != o.current {
			return
		}
		if typed.Response != nil && typed.Response.Status == 101 {
			socket.handshakeStatus = 101
			socket.connected = true
			if !o.accepted {
				o.accepted = true
				o.acceptedSocket = typed.RequestID
			} else if o.acceptedSocket != typed.RequestID {
				o.replaced = true
				if o.guard != nil {
					o.guard.Disqualify("stale_socket")
				}
			}
		} else if o.guard != nil {
			o.guard.Disqualify("wrong_socket")
		}
	case *network.EventWebSocketFrameSent:
		socket := o.sockets[typed.RequestID]
		if socket == nil || typed.RequestID != o.current || !socket.connected || socket.closed {
			if o.guard != nil {
				o.guard.Disqualify("stale_socket")
			}
			return
		}
		if typed.Response == nil {
			return
		}
		var message struct {
			Type string `json:"type"`
			Data string `json:"data"`
		}
		if json.Unmarshal(typed.Response.PayloadData, &message) == nil && message.Type == "input" {
			socket.sentInputs = append(socket.sentInputs, message.Data)
		}
	case *network.EventWebSocketFrameReceived:
		socket := o.sockets[typed.RequestID]
		if socket == nil || typed.RequestID != o.current || !socket.connected || socket.closed {
			if o.guard != nil {
				o.guard.Disqualify("stale_socket")
			}
			return
		}
		if typed.Response == nil {
			return
		}
		socket.receivedFrames++
		if o.guard != nil && len(typed.Response.PayloadData) > 0 {
			o.guard.ObservePTYBinary(typed.Response.PayloadData)
		}
	case *network.EventWebSocketClosed:
		if socket := o.sockets[typed.RequestID]; socket != nil {
			socket.closed = true
			socket.connected = false
			if typed.RequestID == o.acceptedSocket || typed.RequestID == o.current {
				o.disconnected = true
				if o.guard != nil {
					o.guard.Disqualify("terminal_disconnected")
				}
			}
		}
	case *network.EventRequestWillBeSent:
		if typed.Request == nil {
			return
		}
		switch typed.Request.Method {
		case "POST":
			order := o.nextOrder
			o.nextOrder++
			o.requests[typed.RequestID] = &guiRequestState{
				id:     typed.RequestID,
				method: typed.Request.Method,
				url:    typed.Request.URL,
				order:  order,
			}
		case "GET":
			if existing := o.requests[typed.RequestID]; existing != nil {
				existing.redirect = existing.redirect || typed.RedirectResponse != nil
				return
			}
			order := o.nextOrder
			o.nextOrder++
			o.requests[typed.RequestID] = &guiRequestState{
				id:       typed.RequestID,
				method:   typed.Request.Method,
				url:      typed.Request.URL,
				order:    order,
				redirect: typed.RedirectResponse != nil,
			}
		}
	case *network.EventResponseReceived:
		if typed.Response == nil {
			return
		}
		if request := o.requests[typed.RequestID]; request != nil {
			request.status = typed.Response.Status
			request.responseURL = typed.Response.URL
			if request.method == "GET" && isRedirectStatus(typed.Response.Status) {
				request.redirect = true
			}
		}
		if typed.Type == network.ResourceTypeDocument {
			requestURL := typed.Response.URL
			if requestURL == "" {
				if request := o.requests[typed.RequestID]; request != nil {
					requestURL = request.url
				}
			}
			if o.guard != nil {
				o.guard.ObserveNavigation(requestURL, int(typed.Response.Status))
			}
		}
	case *network.EventLoadingFinished:
		if request := o.requests[typed.RequestID]; request != nil {
			request.finished = true
		}
	case *network.EventLoadingFailed:
		if request := o.requests[typed.RequestID]; request != nil {
			request.failed = true
		}
	}
}

func (o *guiObserver) recordAction(action string, id network.RequestID, status int64, body string) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if request := o.requests[id]; request != nil {
		request.action = action
		request.status = status
		request.body = body
	}
}

func (o *guiObserver) CurrentSocketID() network.RequestID {
	if o == nil {
		return ""
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.current
}

func (o *guiObserver) CurrentSocketConnected() bool {
	if o == nil {
		return false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	socket := o.sockets[o.current]
	return socket != nil && socket.connected && !socket.closed && !socket.stale
}

func (o *guiObserver) SentInputLen() int {
	if o == nil {
		return 0
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	socket := o.sockets[o.current]
	if socket == nil {
		return 0
	}
	total := 0
	for _, item := range socket.sentInputs {
		total += len(item)
	}
	return total
}

func (o *guiObserver) SentInputSince(index int) (string, []string) {
	if o == nil {
		return "", nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	socket := o.sockets[o.current]
	if socket == nil {
		return "", nil
	}
	frames := make([]string, 0, len(socket.sentInputs))
	consumed := 0
	var builder strings.Builder
	for _, item := range socket.sentInputs {
		if consumed+len(item) <= index {
			consumed += len(item)
			continue
		}
		part := item
		if consumed < index {
			part = item[index-consumed:]
		}
		frames = append(frames, part)
		builder.WriteString(part)
		consumed += len(item)
	}
	return builder.String(), frames
}

func (o *guiObserver) TerminalIntegrityError() error {
	if o == nil {
		return errors.New("gui_observer_missing")
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.replaced {
		return errors.New("terminal_replaced")
	}
	if !o.accepted {
		return errors.New("terminal_not_connected")
	}
	socket := o.sockets[o.acceptedSocket]
	if o.disconnected || socket == nil || !socket.connected || socket.closed || socket.stale || o.current != o.acceptedSocket {
		return errors.New("terminal_disconnected")
	}
	return nil
}

func (o *guiObserver) NextRequestOrder() int64 {
	if o == nil {
		return 0
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.nextOrder
}

func (o *guiObserver) FindFinishedPOSTExact(endpoint string, minOrder int64) (network.RequestID, int64, bool) {
	if o == nil {
		return "", 0, false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	var chosen *guiRequestState
	for _, request := range o.requests {
		if !request.finished || request.method != "POST" || request.order < minOrder {
			continue
		}
		if !sameEndpointURL(request.url, endpoint) {
			continue
		}
		if chosen == nil || request.order < chosen.order {
			chosen = request
		}
	}
	if chosen == nil {
		return "", 0, false
	}
	return chosen.id, chosen.status, true
}

func (o *guiObserver) FindFinishedGETExact(endpoint string, minOrder int64) (network.RequestID, int64, bool) {
	if o == nil {
		return "", 0, false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	var chosen *guiRequestState
	for _, request := range o.requests {
		if request.method != "GET" || !request.finished || request.failed || request.redirect || request.order < minOrder {
			continue
		}
		if !sameEndpointURL(request.url, endpoint) {
			continue
		}
		if request.responseURL == "" || !sameEndpointURL(request.responseURL, endpoint) {
			continue
		}
		if chosen == nil || request.order < chosen.order {
			chosen = request
		}
	}
	if chosen == nil {
		return "", 0, false
	}
	return chosen.id, chosen.status, true
}

func isRedirectStatus(status int64) bool {
	switch status {
	case 301, 302, 303, 307, 308:
		return true
	default:
		return false
	}
}

func sameEndpointURL(raw, expected string) bool {
	parsedRaw, err := url.Parse(raw)
	if err != nil {
		return false
	}
	parsedExpected, err := url.Parse(expected)
	if err != nil {
		return false
	}
	return parsedRaw.Scheme == parsedExpected.Scheme &&
		strings.EqualFold(parsedRaw.Host, parsedExpected.Host) &&
		parsedRaw.EscapedPath() == parsedExpected.EscapedPath() &&
		parsedRaw.RawQuery == "" && !parsedRaw.ForceQuery &&
		parsedExpected.RawQuery == "" && !parsedExpected.ForceQuery
}

// Screencast acknowledgement lifecycle shared by the chromedp backend and
// cluster-free concurrency tests.
type screencastAckState struct {
	mu       sync.Mutex
	active   bool
	ackCh    chan int64
	stopCh   chan struct{}
	doneCh   chan struct{}
	stopOnce sync.Once
}

func newScreencastAckState(queueDepth int) *screencastAckState {
	if queueDepth <= 0 {
		queueDepth = 1
	}
	return &screencastAckState{
		active: true,
		ackCh:  make(chan int64, queueDepth),
		stopCh: make(chan struct{}),
		doneCh: make(chan struct{}),
	}
}

func (s *screencastAckState) Active() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active
}

func (s *screencastAckState) Ack(sessionID int64) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.active {
		return
	}
	select {
	case s.ackCh <- sessionID:
	default:
	}
}

func (s *screencastAckState) run(ctx context.Context, ack func(context.Context, int64)) {
	defer close(s.doneCh)
	if ack == nil {
		ack = func(context.Context, int64) {}
	}
	for {
		select {
		case <-s.stopCh:
			return
		default:
		}
		select {
		case <-s.stopCh:
			return
		case sessionID := <-s.ackCh:
			ack(ctx, sessionID)
		}
	}
}

func (s *screencastAckState) Stop(timeout time.Duration) bool {
	if s == nil {
		return true
	}
	s.stopOnce.Do(func() {
		s.mu.Lock()
		s.active = false
		close(s.stopCh)
		s.mu.Unlock()
	})
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-s.doneCh:
		return true
	case <-timer.C:
		return false
	}
}

// Chromedp capture backend.
type chromedpCaptureBackend struct {
	ctx context.Context

	mu      sync.Mutex
	runtime *screencastRuntime
	started bool
}

type screencastRuntime struct {
	state        *screencastAckState
	cancelListen context.CancelFunc
}

func newChromedpCaptureBackend(ctx context.Context) *chromedpCaptureBackend {
	return &chromedpCaptureBackend{ctx: ctx}
}

func (b *chromedpCaptureBackend) contextFor(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	base := b.ctx
	if base == nil {
		base = context.Background()
	}
	opCtx, cancel := context.WithTimeout(base, timeout)
	if ctx == nil {
		return opCtx, cancel
	}
	stop := context.AfterFunc(ctx, cancel)
	return opCtx, func() {
		stop()
		cancel()
	}
}

func (b *chromedpCaptureBackend) StartScreencast(ctx context.Context, limits CaptureLimits, onFrame func(captureFrame)) error {
	baseCtx := b.ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	listenCtx, cancelListen := context.WithCancel(baseCtx)
	state := newScreencastAckState(2048)

	b.mu.Lock()
	if b.started {
		b.mu.Unlock()
		cancelListen()
		return nil
	}
	b.runtime = &screencastRuntime{state: state, cancelListen: cancelListen}
	b.started = true
	b.mu.Unlock()

	go state.run(baseCtx, func(ackBase context.Context, sessionID int64) {
		ackCtx, cancel := context.WithTimeout(ackBase, 2*time.Second)
		defer cancel()
		_ = retryCapturePreempted(ackCtx, func(callCtx context.Context) error {
			_, err := captureBrowserCall(callCtx, page.ScreencastFrameAck, page.ScreencastFrameAckParams{SessionID: sessionID})
			return err
		})
	})
	listenErr := captureBrowserListen(listenCtx, listenCtx, func() error {
		return chromedp.Listen(listenCtx, func(event any) {
			if !state.Active() {
				return
			}
			frame, ok := event.(*page.EventScreencastFrame)
			if !ok {
				return
			}
			onFrame(captureFrame{
				Data: append([]byte(nil), frame.Data...),
				Ack: func() {
					state.Ack(frame.SessionID)
				},
			})
		})
	})
	if listenErr != nil {
		b.stopRuntime()
		return listenErr
	}
	opCtx, cancel := b.contextFor(ctx, 5*time.Second)
	defer cancel()
	quality := int64(75)
	if err := retryCapturePreempted(opCtx, func(callCtx context.Context) error {
		_, err := captureBrowserCall(callCtx, page.StartScreencast, page.StartScreencastParams{
			Format:        page.StartScreencastFormatJpeg,
			Quality:       &quality,
			MaxWidth:      int64(limits.MaxWidth),
			MaxHeight:     int64(limits.MaxHeight),
			EveryNthFrame: 1,
		})
		return err
	}); err != nil {
		b.stopRuntime()
		return err
	}
	return nil
}

func (b *chromedpCaptureBackend) stopRuntime() {
	b.mu.Lock()
	runtime := b.runtime
	b.runtime = nil
	b.started = false
	b.mu.Unlock()
	if runtime == nil {
		return
	}
	if runtime.cancelListen != nil {
		runtime.cancelListen()
	}
	if runtime.state != nil {
		runtime.state.Stop(3 * time.Second)
	}
}

func callChromedpBounded(ctx context.Context, timeout time.Duration, call func(context.Context) error) error {
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- call(callCtx)
	}()
	select {
	case err := <-done:
		return err
	case <-callCtx.Done():
		return callCtx.Err()
	}
}

func (b *chromedpCaptureBackend) StopScreencast(ctx context.Context) error {
	const timeout = 2 * time.Second
	opCtx, cancel := b.contextFor(ctx, timeout)
	err := callChromedpBounded(opCtx, timeout, func(callCtx context.Context) error {
		_, callErr := captureBrowserCall(callCtx, page.StopScreencast, cdp.Empty{})
		return callErr
	})
	cancel()
	b.stopRuntime()
	return err
}

func (b *chromedpCaptureBackend) CaptureScreenshot(ctx context.Context, selector string) ([]byte, string, error) {
	opCtx, cancel := b.contextFor(ctx, 10*time.Second)
	defer cancel()
	var data []byte
	err := retryCapturePreempted(opCtx, func(callCtx context.Context) error {
		var captureErr error
		if selector == "" {
			data, captureErr = captureBrowserRun(callCtx, chromedp.CaptureScreenshot())
		} else {
			data, captureErr = captureBrowserRun(callCtx, chromedp.Screenshot(chromedp.CSS(selector)))
		}
		return captureErr
	})
	return data, "image/png", err
}
