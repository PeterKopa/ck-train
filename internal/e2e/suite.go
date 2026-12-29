package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/PeterKopa/ck-train/internal/challenges"
	gherkin "github.com/cucumber/gherkin/go/v42"
	"github.com/cucumber/godog"
	messages "github.com/cucumber/messages/go/v35"
)

type Options struct {
	RepoRoot           string
	FeaturesDir        string
	ChallengesDir      string
	ArtifactDir        string
	BrowserImageTag    string
	BrowserImageID     string
	KubectlPath        string
	KindPath           string
	ReuseOnly          bool
	ParallelChannels   bool
	Concurrency        int
	BrowserConcurrency int
	Screenshots        string
	Video              string
	RunID              string
	CaptureLimits      CaptureLimits

	preparedBrowser *preparedBrowserImage
	preflightCases  []*caseSpec
}

type ClusterReport struct {
	Name             string `json:"name"`
	Context          string `json:"context"`
	Ownership        string `json:"ownership"`
	ManualDeleteHint string `json:"manualDeleteHint"`
}

type ExampleReport struct {
	FeatureURI          string               `json:"featureUri"`
	FeatureName         string               `json:"featureName"`
	Outline             string               `json:"outline"`
	OutlineLine         int64                `json:"outlineLine"`
	OutlineColumn       int64                `json:"outlineColumn"`
	Channel             string               `json:"channel"`
	ChallengeID         string               `json:"challengeId"`
	Namespace           string               `json:"namespace"`
	NamespaceUID        string               `json:"namespaceUid,omitempty"`
	UID                 string               `json:"uid,omitempty"`
	Passed              bool                 `json:"passed"`
	Blocked             bool                 `json:"blocked,omitempty"`
	DeletionState       string               `json:"deletionState"`
	DeletionAccepted    bool                 `json:"deletionAccepted"`
	Errors              []string             `json:"errors,omitempty"`
	CaptureErrors       []string             `json:"captureErrors,omitempty"`
	Artifacts           []string             `json:"artifacts,omitempty"`
	WorkloadDiagnostics []workloadDiagnostic `json:"workloadDiagnostics,omitempty"`
}

type Report struct {
	Cluster          ClusterReport   `json:"cluster"`
	ClusterName      string          `json:"clusterName"`
	Context          string          `json:"context"`
	Ownership        string          `json:"ownership"`
	ManualDeleteHint string          `json:"manualDeleteHint"`
	Examples         []ExampleReport `json:"examples"`
	Errors           []string        `json:"errors,omitempty"`
	Passed           bool            `json:"passed"`
}

func OptionsFromEnv(repoRoot string, lookup ...func(string) (string, bool)) (Options, error) {
	envLookup := os.LookupEnv
	if len(lookup) > 0 && lookup[0] != nil {
		envLookup = lookup[0]
	}
	return optionsFromEnv(repoRoot, envLookup)
}

func optionsFromEnv(repoRoot string, envLookup func(string) (string, bool)) (Options, error) {
	if repoRoot == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return Options{}, errors.New("workspace root could not be resolved")
		}
		repoRoot = cwd
	}
	if envLookup == nil {
		envLookup = os.LookupEnv
	}
	opts := Options{
		RepoRoot:           repoRoot,
		FeaturesDir:        filepath.Join(repoRoot, "internal", "e2e", "features"),
		ChallengesDir:      filepath.Join(repoRoot, "challenges"),
		ArtifactDir:        filepath.Join(repoRoot, "artifacts", "e2e"),
		BrowserImageTag:    defaultBrowserImageTag,
		Concurrency:        1,
		BrowserConcurrency: 1,
		Screenshots:        "on-failure",
		Video:              "off",
	}
	if value, ok := envLookup("E2E_ARTIFACT_DIR"); ok && strings.TrimSpace(value) != "" {
		opts.ArtifactDir = strings.TrimSpace(value)
	}
	if value, ok := envLookup("CKTRAIN_E2E_REUSE_ONLY"); ok && strings.TrimSpace(value) != "" {
		switch strings.TrimSpace(value) {
		case "0":
			opts.ReuseOnly = false
		case "1":
			opts.ReuseOnly = true
		default:
			return Options{}, errors.New("CKTRAIN_E2E_REUSE_ONLY must be 0 or 1")
		}
	}
	browserImageTag, err := browserTagFromEnv(envLookup)
	if err != nil {
		return Options{}, err
	}
	opts.BrowserImageTag = browserImageTag
	browserImageID, err := expectedBrowserImageIDFromEnv(envLookup)
	if err != nil {
		return Options{}, err
	}
	opts.BrowserImageID = browserImageID
	if value, ok := envLookup("E2E_CONCURRENCY"); ok && strings.TrimSpace(value) != "" {
		parsed, err := parsePositiveEnvInt("E2E_CONCURRENCY", value)
		if err != nil {
			return Options{}, err
		}
		opts.Concurrency = parsed
	}
	if value, ok := envLookup("E2E_BROWSER_CONCURRENCY"); ok && strings.TrimSpace(value) != "" {
		parsed, err := parsePositiveEnvInt("E2E_BROWSER_CONCURRENCY", value)
		if err != nil {
			return Options{}, err
		}
		if parsed > opts.Concurrency {
			parsed = opts.Concurrency
		}
		opts.BrowserConcurrency = parsed
	} else {
		opts.BrowserConcurrency = opts.Concurrency
	}
	if value, ok := envLookup("E2E_PARALLEL_CHANNELS"); ok && strings.TrimSpace(value) != "" {
		switch strings.ToLower(strings.TrimSpace(value)) {
		case "true":
			opts.ParallelChannels = true
		case "false":
			opts.ParallelChannels = false
		default:
			return Options{}, errors.New("E2E_PARALLEL_CHANNELS must be true or false")
		}
	}
	if value, ok := envLookup("E2E_SCREENSHOTS"); ok && strings.TrimSpace(value) != "" {
		mode := strings.ToLower(strings.TrimSpace(value))
		if !validScreenshotMode(mode) {
			return Options{}, errors.New("E2E_SCREENSHOTS must be on-failure, always, or off")
		}
		opts.Screenshots = mode
	}
	if value, ok := envLookup("E2E_VIDEO"); ok && strings.TrimSpace(value) != "" {
		mode := strings.ToLower(strings.TrimSpace(value))
		if !validVideoMode(mode) {
			return Options{}, errors.New("E2E_VIDEO must be off, on-failure, or always")
		}
		opts.Video = mode
	}
	return opts, nil
}

func parsePositiveEnvInt(name, value string) (int, error) {
	trimmed := strings.TrimSpace(value)
	parsed := 0
	if trimmed == "" {
		return 0, fmt.Errorf("%s must be a positive integer", name)
	}
	for _, r := range trimmed {
		if r < '0' || r > '9' {
			return 0, fmt.Errorf("%s must be a positive integer", name)
		}
		parsed = parsed*10 + int(r-'0')
		if parsed > 1000 {
			return 0, fmt.Errorf("%s is too large", name)
		}
	}
	if parsed < 1 {
		return 0, fmt.Errorf("%s must be a positive integer", name)
	}
	return parsed, nil
}

func validScreenshotMode(mode string) bool {
	return mode == "on-failure" || mode == "always" || mode == "off"
}

func validVideoMode(mode string) bool {
	return mode == "off" || mode == "on-failure" || mode == "always"
}

func normalizeSuiteOptions(opts Options) (Options, error) {
	if opts.RepoRoot == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return Options{}, errors.New("workspace root could not be resolved")
		}
		opts.RepoRoot = cwd
	}
	if opts.FeaturesDir == "" {
		opts.FeaturesDir = filepath.Join(opts.RepoRoot, "internal", "e2e", "features")
	}
	if opts.ChallengesDir == "" {
		opts.ChallengesDir = filepath.Join(opts.RepoRoot, "challenges")
	}
	if opts.ArtifactDir == "" {
		opts.ArtifactDir = filepath.Join(opts.RepoRoot, "artifacts", "e2e")
	}
	if opts.BrowserImageTag == "" {
		opts.BrowserImageTag = defaultBrowserImageTag
	}
	if err := validateBrowserImageTag(opts.BrowserImageTag); err != nil {
		return Options{}, err
	}
	if opts.Concurrency == 0 {
		opts.Concurrency = 1
	}
	if opts.Concurrency < 1 {
		return Options{}, errors.New("concurrency must be at least 1")
	}
	if opts.BrowserConcurrency == 0 {
		opts.BrowserConcurrency = opts.Concurrency
	}
	if opts.BrowserConcurrency < 1 {
		return Options{}, errors.New("browser concurrency must be at least 1")
	}
	if opts.BrowserConcurrency > opts.Concurrency {
		opts.BrowserConcurrency = opts.Concurrency
	}
	if opts.Screenshots == "" {
		opts.Screenshots = "on-failure"
	}
	if !validScreenshotMode(opts.Screenshots) {
		return Options{}, errors.New("screenshots must be on-failure, always, or off")
	}
	if opts.Video == "" {
		opts.Video = "off"
	}
	if !validVideoMode(opts.Video) {
		return Options{}, errors.New("video must be off, on-failure, or always")
	}
	if opts.RunID != "" && !runIDPattern.MatchString(opts.RunID) {
		return Options{}, errors.New("run id must be DNS-safe lowercase letters, digits, and inner hyphens")
	}
	opts.CaptureLimits = normalizeCaptureLimits(opts.CaptureLimits)
	return opts, nil
}

var runIDPattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,22}[a-z0-9])?$`)

type suiteDeps struct {
	openTarget              func(context.Context, targetOptions) (*suiteTarget, error)
	closeTarget             func(*suiteTarget) error
	namespaceClientFactory  func(*suiteTarget) (namespaceClient, error)
	channels                map[string]channelFactory
	guiChannelFactory       channelFactory
	prepareBrowser          func(context.Context, Options) (*preparedBrowserImage, error)
	startBrowser            func(context.Context, *preparedBrowserImage) (sharedBrowser, error)
	env                     envOps
	verificationClock       verificationClock
	verificationInterval    time.Duration
	verificationTimeout     time.Duration
	namespaceCleanup        namespaceCleanupOptions
	namespaceCreateTimeout  time.Duration
	namespaceConfirmTimeout time.Duration
	httpDrain               httpDrainOptions
	tempDirParent           string
	mediaBudget             *suiteMediaBudget
	fixtureDrain            func(*exampleFixture) error
	fixtureRemoveRuntime    func(*exampleFixture) error
	captureStagingParent    func(string) (string, error)
}

func defaultSuiteDeps(opts Options) suiteDeps {
	return suiteDeps{
		openTarget: openTarget,
		closeTarget: func(target *suiteTarget) error {
			if target == nil {
				return nil
			}
			return target.Close()
		},
		namespaceClientFactory: func(target *suiteTarget) (namespaceClient, error) {
			if target == nil || target.Client == nil {
				return nil, errors.New("suite target client is unavailable")
			}
			return newDynamicNamespaceClient(target.Client), nil
		},
		channels: map[string]channelFactory{
			"CLI": func(channelEnv) (channel, error) {
				return newCLIChannel(cliChannelOptions{KubectlPath: opts.KubectlPath}), nil
			},
			"GUI": func(channelEnv) (channel, error) {
				return newGUIChannel(guiChannelOptions{}), nil
			},
		},
		prepareBrowser: func(ctx context.Context, options Options) (*preparedBrowserImage, error) {
			manager := newBrowserManager(options.RepoRoot, options.BrowserImageTag)
			return manager.PrepareWithExpected(ctx, options.BrowserImageID)
		},
		startBrowser: func(ctx context.Context, prepared *preparedBrowserImage) (sharedBrowser, error) {
			return newBrowserManager(opts.RepoRoot, opts.BrowserImageTag).Start(ctx, prepared)
		},
		env:                     defaultEnvOps(),
		verificationClock:       realVerificationClock{},
		verificationInterval:    2 * time.Second,
		verificationTimeout:     2 * time.Minute,
		namespaceCleanup:        namespaceCleanupOptions{Timeout: 90 * time.Second, PollInterval: 200 * time.Millisecond},
		namespaceCreateTimeout:  30 * time.Second,
		namespaceConfirmTimeout: 15 * time.Second,
		httpDrain:               defaultHTTPDrainOptions(),
	}
}

func (deps suiteDeps) withDefaults(opts Options) suiteDeps {
	defaults := defaultSuiteDeps(opts)
	if deps.openTarget == nil {
		deps.openTarget = defaults.openTarget
	}
	if deps.closeTarget == nil {
		deps.closeTarget = defaults.closeTarget
	}
	if deps.namespaceClientFactory == nil {
		deps.namespaceClientFactory = defaults.namespaceClientFactory
	}
	if deps.channels == nil {
		if deps.guiChannelFactory != nil {
			guiFactory := deps.guiChannelFactory
			deps.channels = map[string]channelFactory{
				"CLI": defaults.channels["CLI"],
				"GUI": guiFactory,
			}
		} else {
			deps.channels = defaults.channels
		}
	}
	if deps.prepareBrowser == nil {
		deps.prepareBrowser = defaults.prepareBrowser
	}
	if deps.startBrowser == nil {
		deps.startBrowser = defaults.startBrowser
	}
	if deps.env.Lookup == nil || deps.env.Set == nil || deps.env.Unset == nil {
		deps.env = defaults.env
	}
	if deps.verificationClock == nil {
		deps.verificationClock = defaults.verificationClock
	}
	if deps.verificationInterval <= 0 {
		deps.verificationInterval = defaults.verificationInterval
	}
	if deps.verificationTimeout <= 0 {
		deps.verificationTimeout = defaults.verificationTimeout
	}
	if deps.namespaceCleanup.Timeout <= 0 {
		deps.namespaceCleanup = defaults.namespaceCleanup
	}
	if deps.namespaceCreateTimeout <= 0 {
		deps.namespaceCreateTimeout = defaults.namespaceCreateTimeout
	}
	if deps.namespaceConfirmTimeout <= 0 {
		deps.namespaceConfirmTimeout = defaults.namespaceConfirmTimeout
	}
	if deps.httpDrain.ShutdownTimeout <= 0 && deps.httpDrain.DrainTimeout <= 0 && deps.httpDrain.ForceCloseTimeout <= 0 {
		deps.httpDrain = defaults.httpDrain
	} else {
		deps.httpDrain = normalizeHTTPDrainOptions(deps.httpDrain)
	}
	if deps.mediaBudget == nil {
		deps.mediaBudget = newSuiteMediaBudget(opts.CaptureLimits.SuiteMediaBudget)
	}
	return deps
}

func Run(ctx context.Context, opts Options) (Report, error) {
	return runSuite(ctx, opts, suiteDeps{})
}

func prepareSuitePreflight(opts Options) (Options, []*caseSpec, bool, error) {
	normalized, err := normalizeSuiteOptions(opts)
	if err != nil {
		return Options{}, nil, false, err
	}
	deps := defaultSuiteDeps(normalized)
	cases, err := preflightSuite(normalized, deps)
	if err != nil {
		return Options{}, nil, false, err
	}
	return normalized, cases, suiteHasGUICase(cases), nil
}

func runSuite(ctx context.Context, opts Options, deps suiteDeps) (Report, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	normalized, err := normalizeSuiteOptions(opts)
	if err != nil {
		return Report{}, err
	}
	opts = normalized
	usesDefaultChannels := deps.channels == nil
	deps = deps.withDefaults(opts)

	var cases []*caseSpec
	if usesDefaultChannels && opts.preflightCases != nil {
		cases = opts.preflightCases
	} else {
		cases, err = preflightSuite(opts, deps)
		if err != nil {
			return Report{}, err
		}
	}

	var shared sharedBrowser
	sharedClosed := false
	closeShared := func() error {
		if sharedClosed {
			return nil
		}
		sharedClosed = true
		if shared == nil {
			return nil
		}
		return shared.Close()
	}
	defer func() {
		if !sharedClosed {
			_ = closeShared()
		}
	}()

	if usesDefaultChannels && suiteHasGUICase(cases) {
		prepared := opts.preparedBrowser
		if prepared == nil {
			prepared, err = deps.prepareBrowser(ctx, opts)
			if err != nil {
				return Report{Errors: []string{"browser_setup_failed"}}, fmt.Errorf("browser setup failed: %w", err)
			}
		}
		if prepared == nil {
			return Report{Errors: []string{"browser_setup_failed"}}, errors.New("browser setup failed: browser image is not prepared")
		}
		shared, err = deps.startBrowser(ctx, prepared)
		if err != nil {
			return Report{Errors: []string{"browser_start_failed"}}, fmt.Errorf("browser start failed: %w", err)
		}
		if shared == nil {
			return Report{Errors: []string{"browser_start_failed"}}, errors.New("browser start failed: shared browser is not initialized")
		}
	}

	target, err := deps.openTarget(ctx, targetOptions{
		RepoRoot:  opts.RepoRoot,
		KindPath:  opts.KindPath,
		ReuseOnly: opts.ReuseOnly,
	})
	if err != nil {
		report := Report{}
		var targetErr *targetFailure
		if errors.As(err, &targetErr) {
			report.Cluster = ClusterReport{
				Name:             targetErr.ClusterName,
				Context:          targetErr.Context,
				Ownership:        targetErr.Ownership,
				ManualDeleteHint: targetErr.ManualDeleteHint,
			}
			report.ClusterName = targetErr.ClusterName
			report.Context = targetErr.Context
			report.Ownership = targetErr.Ownership
			report.ManualDeleteHint = targetErr.ManualDeleteHint
		}
		report.Errors = appendReportError(report.Errors, "target_acquisition_failed")
		cleanupErr := closeShared()
		if cleanupErr != nil {
			report.Errors = appendReportError(report.Errors, "browser_cleanup_failed")
		}
		return report, joinBrowserCleanup(errors.New("target acquisition failed"), cleanupErr)
	}
	if target == nil || target.Snapshot == nil {
		report := Report{Errors: []string{"target_not_initialized"}}
		cleanupErr := closeShared()
		if cleanupErr != nil {
			report.Errors = appendReportError(report.Errors, "browser_cleanup_failed")
		}
		return report, joinBrowserCleanup(errors.New("suite target was not initialized"), cleanupErr)
	}
	report := Report{
		Cluster: ClusterReport{
			Name:             target.ClusterName,
			Context:          target.Context,
			Ownership:        target.Ownership,
			ManualDeleteHint: target.ManualDeleteHint,
		},
		ClusterName:      target.ClusterName,
		Context:          target.Context,
		Ownership:        target.Ownership,
		ManualDeleteHint: target.ManualDeleteHint,
	}

	targetClosed := false
	closeTarget := func() error {
		if targetClosed {
			return nil
		}
		targetClosed = true
		if deps.closeTarget != nil {
			return deps.closeTarget(target)
		}
		return target.Close()
	}
	defer func() {
		if !targetClosed {
			_ = closeTarget()
		}
	}()

	restore, err := pinSuiteEnvironment(deps.env, target.Snapshot.KubeconfigPath, target.ClusterName)
	if err != nil {
		report.Errors = appendReportError(report.Errors, "suite_environment_pin_failed")
		closeErr := closeTarget()
		browserCloseErr := closeShared()
		var errs []error
		errs = append(errs, errors.New("suite environment pin failed"))
		if closeErr != nil {
			report.Errors = appendReportError(report.Errors, "suite_target_cleanup_failed")
			errs = append(errs, errors.New("suite_target_cleanup_failed"))
		}
		if browserCloseErr != nil {
			report.Errors = appendReportError(report.Errors, "browser_cleanup_failed")
			errs = append(errs, browserCloseErr)
		}
		return report, errors.Join(errs...)
	}
	restored := false
	defer func() {
		if !restored {
			_ = restore.restore()
		}
	}()

	nsClient, err := deps.namespaceClientFactory(target)
	if err != nil || nsClient == nil {
		restoreErr := restore.restore()
		restored = true
		closeErr := closeTarget()
		browserCloseErr := closeShared()
		report.Errors = appendReportError(report.Errors, "namespace_client_setup_failed")
		var errs []error
		errs = append(errs, errors.New("namespace client setup failed"))
		if restoreErr != nil {
			report.Errors = appendReportError(report.Errors, "suite_environment_restore_failed")
			errs = append(errs, errors.New("suite_environment_restore_failed"))
		}
		if closeErr != nil {
			report.Errors = appendReportError(report.Errors, "suite_target_cleanup_failed")
			errs = append(errs, errors.New("suite_target_cleanup_failed"))
		}
		if browserCloseErr != nil {
			report.Errors = appendReportError(report.Errors, "browser_cleanup_failed")
			errs = append(errs, browserCloseErr)
		}
		report.Passed = false
		return report, errors.Join(errs...)
	}

	examples, runErr := runScheduledCases(ctx, opts, deps, target, nsClient, shared, cases)
	restoreErr := restore.restore()
	restored = true
	browserCloseErr := closeShared()
	closeErr := closeTarget()
	report.Examples = examples
	failed := 0
	for _, example := range examples {
		if !example.Passed {
			failed++
		}
	}
	if runErr != nil {
		report.Errors = appendReportError(report.Errors, "suite_run_failed")
	}
	if restoreErr != nil {
		report.Errors = appendReportError(report.Errors, "suite_environment_restore_failed")
	}
	if browserCloseErr != nil {
		report.Errors = appendReportError(report.Errors, "browser_cleanup_failed")
	}
	if closeErr != nil {
		report.Errors = appendReportError(report.Errors, "suite_target_cleanup_failed")
	}
	report.Passed = len(examples) > 0 && failed == 0 && runErr == nil && restoreErr == nil && closeErr == nil && browserCloseErr == nil
	var runErrs []error
	if runErr != nil {
		runErrs = append(runErrs, errors.New("suite_run_failed"))
	}
	if failed > 0 {
		runErrs = append(runErrs, fmt.Errorf("%d of %d examples failed", failed, len(examples)))
	}
	if restoreErr != nil {
		runErrs = append(runErrs, errors.New("suite_environment_restore_failed"))
	}
	if browserCloseErr != nil {
		runErrs = append(runErrs, browserCloseErr)
	}
	if closeErr != nil {
		runErrs = append(runErrs, errors.New("suite_target_cleanup_failed"))
	}
	return report, errors.Join(runErrs...)
}

func suiteHasGUICase(cases []*caseSpec) bool {
	for _, item := range cases {
		if item != nil && item.Channel == "GUI" {
			return true
		}
	}
	return false
}

type outlineKey struct {
	URI    string
	Line   int64
	Column int64
}

type caseSpec struct {
	FeatureURI      string
	FeatureName     string
	OutlineKey      outlineKey
	OutlineName     string
	RowLine         int64
	Channel         string
	ChallengeID     string
	Tags            []string
	Content         []byte
	StepTexts       []string
	Signature       string
	CommandRows     []string
	HasCommandsStep bool
	BaselineIDs     []string
	HasBaseline     bool
	HasVerifyStep   bool
	Commands        []command
	Plan            *fixturePlan
	ExpectedChecks  []challenges.Check
	Namespace       string
	Paired          bool
}

var (
	startStepExpr    = regexp.MustCompile(`^I started challenge "([^"]+)" through "([^"]+)"$`)
	baselineStepExpr = regexp.MustCompile(`^only these checks pass after Start:$`)
	commandsStepExpr = regexp.MustCompile(`^I run these kubectl commands:$`)
	verifyStepExpr   = regexp.MustCompile(`^verification eventually passes all challenge checks$`)
)

func preflightSuite(opts Options, deps suiteDeps) ([]*caseSpec, error) {
	if len(deps.channels) == 0 {
		return nil, errors.New("no channel adapters are registered")
	}
	knownChannels := make([]string, 0, len(deps.channels))
	for name := range deps.channels {
		knownChannels = append(knownChannels, name)
	}
	sort.Strings(knownChannels)

	cases, err := discoverFeatureCases(opts.FeaturesDir)
	if err != nil {
		return nil, err
	}
	for _, item := range cases {
		if _, known := deps.channels[item.Channel]; !known {
			return nil, fmt.Errorf("unknown channel %q for feature %s", item.Channel, item.FeatureURI)
		}
		if err := validateScopeTags(item.Tags); err != nil {
			return nil, fmt.Errorf("feature %s: %w", item.FeatureURI, err)
		}
	}

	sort.SliceStable(cases, func(i, j int) bool {
		if cases[i].FeatureURI != cases[j].FeatureURI {
			return cases[i].FeatureURI < cases[j].FeatureURI
		}
		if cases[i].OutlineKey.Line != cases[j].OutlineKey.Line {
			return cases[i].OutlineKey.Line < cases[j].OutlineKey.Line
		}
		if cases[i].OutlineKey.Column != cases[j].OutlineKey.Column {
			return cases[i].OutlineKey.Column < cases[j].OutlineKey.Column
		}
		if channelOrder(cases[i].Channel) != channelOrder(cases[j].Channel) {
			return channelOrder(cases[i].Channel) < channelOrder(cases[j].Channel)
		}
		if cases[i].Channel != cases[j].Channel {
			return cases[i].Channel < cases[j].Channel
		}
		return cases[i].RowLine < cases[j].RowLine
	})

	groups := make(map[outlineKey][]*caseSpec)
	groupOrder := make([]outlineKey, 0)
	for _, item := range cases {
		if _, exists := groups[item.OutlineKey]; !exists {
			groupOrder = append(groupOrder, item.OutlineKey)
		}
		groups[item.OutlineKey] = append(groups[item.OutlineKey], item)
	}

	for _, key := range groupOrder {
		group := groups[key]
		paired := groupHasPairedTag(group)
		if paired {
			cliCount := 0
			guiCount := 0
			for _, item := range group {
				switch item.Channel {
				case "CLI":
					cliCount++
				case "GUI":
					guiCount++
				}
				item.Paired = true
			}
			if cliCount != 1 || guiCount != 1 || len(group) != 2 {
				return nil, fmt.Errorf("paired outline %s:%d requires exactly one CLI row and one GUI row", key.URI, key.Line)
			}
			signature := group[0].Signature
			for _, item := range group[1:] {
				if item.Signature != signature {
					return nil, fmt.Errorf("paired outline %s:%d varies recipe expansion beyond the channel", key.URI, key.Line)
				}
			}
		}
	}

	runID := opts.RunID
	if runID == "" {
		generated, err := generateRunID()
		if err != nil {
			return nil, err
		}
		runID = generated
	}
	namespaceClaims := make(map[string]*caseSpec)
	for _, key := range groupOrder {
		group := groups[key]
		paired := groupHasPairedTag(group)
		for _, item := range group {
			suffix := ""
			if paired {
				if opts.ParallelChannels {
					suffix = strings.ToLower(item.Channel)
				}
			} else if len(group) > 1 {
				suffix = strings.ToLower(item.Channel)
			}
			namespace, err := buildNamespaceSlug(runID, item.FeatureURI, item.OutlineKey, suffix)
			if err != nil {
				return nil, err
			}
			if existing, duplicate := namespaceClaims[namespace]; duplicate {
				allowedReuse := paired && !opts.ParallelChannels &&
					existing.OutlineKey == item.OutlineKey && existing.Channel != item.Channel
				if !allowedReuse {
					return nil, fmt.Errorf("namespace slug collision %q for %s:%d", namespace, item.FeatureURI, item.OutlineKey.Line)
				}
			} else {
				namespaceClaims[namespace] = item
			}
			item.Namespace = namespace
		}
	}

	for _, item := range cases {
		plan, err := planFixture(fixtureOptions{
			ChallengesDir: opts.ChallengesDir,
			ChallengeID:   item.ChallengeID,
			Namespace:     item.Namespace,
		})
		if err != nil {
			return nil, fmt.Errorf("fixture preflight for %s: %w", item.ChallengeID, err)
		}
		item.Plan = plan
		loaded, err := loadPreparedChallengeForPreflight(plan, deps.tempDirParent)
		if err != nil {
			return nil, fmt.Errorf("fixture preflight for %s: %w", item.ChallengeID, err)
		}
		item.ExpectedChecks = append([]challenges.Check(nil), loaded.Spec.Checks...)
		if len(item.ExpectedChecks) == 0 {
			return nil, fmt.Errorf("challenge %q has no checks", item.ChallengeID)
		}
		if item.HasBaseline {
			expectedIDs := make(map[string]struct{}, len(item.ExpectedChecks))
			for _, check := range item.ExpectedChecks {
				expectedIDs[check.ID] = struct{}{}
			}
			for _, id := range item.BaselineIDs {
				if _, known := expectedIDs[id]; !known {
					return nil, fmt.Errorf("baseline table references unknown check id %q", id)
				}
			}
		}
		if !item.HasBaseline && !item.HasVerifyStep {
			return nil, fmt.Errorf("feature %s outline %d has no verification step", item.FeatureURI, item.OutlineKey.Line)
		}
		if item.HasCommandsStep {
			commands, err := validateCommandTable(item.CommandRows, item.Namespace)
			if err != nil {
				return nil, fmt.Errorf("feature %s outline %d commands: %w", item.FeatureURI, item.OutlineKey.Line, err)
			}
			item.Commands = commands
		}
	}
	return cases, nil
}

func channelOrder(name string) int {
	switch name {
	case "CLI":
		return 0
	case "GUI":
		return 1
	default:
		return 2
	}
}

func groupHasPairedTag(group []*caseSpec) bool {
	for _, item := range group {
		for _, tag := range item.Tags {
			if tag == "@paired-playability" {
				return true
			}
		}
	}
	return false
}

func validateScopeTags(tags []string) error {
	for _, tag := range tags {
		lower := strings.ToLower(tag)
		switch {
		case lower == "@scope:namespaced" || lower == "@scope=namespaced":
			continue
		case strings.HasPrefix(lower, "@scope:") || strings.HasPrefix(lower, "@scope=") || strings.HasPrefix(lower, "@scope-") || lower == "@cluster-scoped":
			return fmt.Errorf("unsupported scope tag %q", tag)
		}
	}
	return nil
}

func discoverFeatureCases(featuresDir string) ([]*caseSpec, error) {
	return discoverFeatureCasesFromPaths(featuresDir, []string{"."})
}

func discoverFeatureCasesFromPaths(featuresDir string, paths []string) ([]*caseSpec, error) {
	if len(paths) == 0 {
		paths = []string{"."}
	}
	info, err := os.Stat(featuresDir)
	if err != nil || !info.IsDir() {
		return nil, errors.New("features directory is not available")
	}
	walked := make([]string, 0)
	walkedSet := make(map[string]struct{})
	if err := filepath.WalkDir(featuresDir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink is not allowed in feature tree: %s", path)
		}
		if entry.IsDir() {
			return nil
		}
		if !strings.HasSuffix(entry.Name(), ".feature") {
			return nil
		}
		rel, err := filepath.Rel(featuresDir, path)
		if err != nil {
			return err
		}
		uri := filepath.ToSlash(rel)
		if _, duplicate := walkedSet[uri]; duplicate {
			return nil
		}
		walkedSet[uri] = struct{}{}
		walked = append(walked, uri)
		return nil
	}); err != nil {
		return nil, fmt.Errorf("discover features: %w", err)
	}
	if len(walked) == 0 {
		return nil, errors.New("no feature files were discovered")
	}
	sort.Strings(walked)

	suite := godog.TestSuite{
		Options: &godog.Options{
			FS:      os.DirFS(featuresDir),
			Paths:   append([]string(nil), paths...),
			Dialect: "en",
		},
	}
	rawFeatures, err := suite.RetrieveFeatures()
	if err != nil {
		return nil, fmt.Errorf("retrieve features: %w", err)
	}

	seenURI := make(map[string]struct{})
	cases := make([]*caseSpec, 0)
	for _, feature := range rawFeatures {
		if feature == nil || feature.GherkinDocument == nil {
			return nil, errors.New("discovered feature has no Gherkin document")
		}
		uri := normalizeFeatureURI(feature.Uri)
		if _, duplicate := seenURI[uri]; duplicate {
			continue
		}
		seenURI[uri] = struct{}{}
		if _, exists := walkedSet[uri]; !exists {
			if _, err := os.Stat(filepath.Join(featuresDir, filepath.FromSlash(uri))); err != nil {
				return nil, fmt.Errorf("feature URI %q is outside the feature directory", uri)
			}
		}
		if err := validateDeclaredOutlines(uri, feature.GherkinDocument, feature.Pickles); err != nil {
			return nil, err
		}
		for _, pickle := range feature.Pickles {
			if pickle == nil {
				continue
			}
			item, err := parsePickleCase(feature.GherkinDocument, uri, pickle)
			if err != nil {
				return nil, fmt.Errorf("feature %s: %w", uri, err)
			}
			cases = append(cases, item)
		}
	}
	for _, uri := range walked {
		if _, ok := seenURI[uri]; ok {
			continue
		}
		if err := inspectNonExecutableFeature(featuresDir, uri); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("feature %q has no executable examples", uri)
	}
	if len(cases) == 0 {
		return nil, errors.New("no executable feature examples were discovered")
	}
	return cases, nil
}

func normalizeFeatureURI(uri string) string {
	clean := filepath.ToSlash(strings.TrimSpace(uri))
	clean = strings.TrimPrefix(clean, "./")
	return clean
}

func inspectNonExecutableFeature(featuresDir, uri string) error {
	content, err := os.ReadFile(filepath.Join(featuresDir, filepath.FromSlash(uri))) //nolint:gosec // feature path is validated under the selected features directory.
	if err != nil {
		return fmt.Errorf("feature %q could not be read", uri)
	}
	incrementing := &messages.Incrementing{}
	doc, err := gherkin.ParseGherkinDocumentForLanguage(bytes.NewReader(content), "en", incrementing.NewId)
	if err != nil {
		return fmt.Errorf("feature %q could not be parsed: %v", uri, err)
	}
	if doc == nil || doc.Feature == nil {
		return fmt.Errorf("feature %q has no Gherkin feature", uri)
	}
	if err := validateDeclaredOutlines(uri, doc, nil); err != nil {
		return err
	}
	return nil
}

func validateDeclaredOutlines(uri string, doc *messages.GherkinDocument, pickles []*messages.Pickle) error {
	if doc == nil || doc.Feature == nil {
		return fmt.Errorf("feature %q has no Gherkin feature", uri)
	}
	pickleRows := make(map[string]map[string]struct{})
	pickleCounts := make(map[string]int)
	for _, pickle := range pickles {
		if pickle == nil || len(pickle.AstNodeIds) == 0 {
			continue
		}
		scenarioID := pickle.AstNodeIds[0]
		pickleCounts[scenarioID]++
		if len(pickle.AstNodeIds) > 1 {
			if pickleRows[scenarioID] == nil {
				pickleRows[scenarioID] = make(map[string]struct{})
			}
			pickleRows[scenarioID][pickle.AstNodeIds[1]] = struct{}{}
		}
	}
	checkScenario := func(scenario *messages.Scenario) error {
		if scenario == nil {
			return nil
		}
		keyword := strings.ToLower(scenario.Keyword)
		isOutline := len(scenario.Examples) > 0 || strings.Contains(keyword, "outline") || strings.Contains(keyword, "template")
		if !isOutline {
			return nil
		}
		line := int64(0)
		if scenario.Location != nil {
			line = scenario.Location.Line
		}
		declaredRows := make(map[string]struct{})
		for _, examples := range scenario.Examples {
			if examples == nil {
				continue
			}
			for _, row := range examples.TableBody {
				if row != nil {
					declaredRows[row.Id] = struct{}{}
				}
			}
		}
		if len(declaredRows) == 0 {
			return fmt.Errorf("feature %s outline %q at line %d has no executable Examples rows", uri, scenario.Name, line)
		}
		actualRows := pickleRows[scenario.Id]
		if len(actualRows) != len(declaredRows) || pickleCounts[scenario.Id] != len(declaredRows) {
			return fmt.Errorf("feature %s outline %q at line %d does not reconcile with expanded Examples rows", uri, scenario.Name, line)
		}
		for rowID := range declaredRows {
			if _, ok := actualRows[rowID]; !ok {
				return fmt.Errorf("feature %s outline %q at line %d is missing an expanded Examples row", uri, scenario.Name, line)
			}
		}
		for rowID := range actualRows {
			if _, ok := declaredRows[rowID]; !ok {
				return fmt.Errorf("feature %s outline %q at line %d has an unexpected expanded Examples row", uri, scenario.Name, line)
			}
		}
		return nil
	}
	for _, child := range doc.Feature.Children {
		if child == nil {
			continue
		}
		if child.Scenario != nil {
			if err := checkScenario(child.Scenario); err != nil {
				return err
			}
		}
		if child.Rule != nil {
			for _, ruleChild := range child.Rule.Children {
				if ruleChild != nil && ruleChild.Scenario != nil {
					if err := checkScenario(ruleChild.Scenario); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

func parsePickleCase(doc *messages.GherkinDocument, uri string, pickle *messages.Pickle) (*caseSpec, error) {
	if doc == nil || doc.Feature == nil {
		return nil, errors.New("feature AST is missing")
	}
	if len(pickle.AstNodeIds) == 0 {
		return nil, errors.New("pickle has no AST node ids")
	}
	scenario := findScenarioAST(doc, pickle.AstNodeIds[0])
	if scenario == nil {
		return nil, errors.New("pickle outline could not be located in the AST")
	}
	if scenario.Location == nil {
		return nil, errors.New("pickle outline has no source location")
	}
	channel, err := extractChannelFromExamples(scenario, pickle)
	if err != nil {
		return nil, err
	}
	item := &caseSpec{
		FeatureURI:  uri,
		FeatureName: doc.Feature.Name,
		OutlineKey: outlineKey{
			URI:    uri,
			Line:   scenario.Location.Line,
			Column: scenario.Location.Column,
		},
		OutlineName: scenario.Name,
		Channel:     channel,
		Tags:        collectTags(doc, scenario, pickle),
	}
	if pickle.Location != nil {
		item.RowLine = pickle.Location.Line
	}

	startCount := 0
	baselineCount := 0
	commandsCount := 0
	verifyCount := 0
	for index, step := range pickle.Steps {
		text := step.Text
		item.StepTexts = append(item.StepTexts, text)
		switch {
		case startStepExpr.MatchString(text):
			startCount++
			if index != 0 {
				return nil, errors.New("the start step must be the first step")
			}
			if step.Argument != nil {
				return nil, errors.New("the start step must not have an attachment")
			}
			match := startStepExpr.FindStringSubmatch(text)
			item.ChallengeID = match[1]
			if match[2] != channel {
				return nil, fmt.Errorf("start step channel %q does not match Examples channel %q", match[2], channel)
			}
		case baselineStepExpr.MatchString(text):
			baselineCount++
			if baselineCount > 1 {
				return nil, errors.New("baseline step must appear at most once")
			}
			if commandsCount > 0 || verifyCount > 0 {
				return nil, errors.New("baseline step must appear before commands and final verification")
			}
			if step.Argument != nil && step.Argument.DocString != nil {
				return nil, errors.New("baseline step does not support doc strings")
			}
			if step.Argument != nil && step.Argument.DataTable != nil {
				ids, err := parseBaselineTable(step.Argument.DataTable)
				if err != nil {
					return nil, err
				}
				item.BaselineIDs = ids
				item.HasBaseline = true
			} else {
				item.HasBaseline = true
			}
		case commandsStepExpr.MatchString(text):
			commandsCount++
			if commandsCount > 1 {
				return nil, errors.New("commands step must appear at most once")
			}
			if verifyCount > 0 {
				return nil, errors.New("commands step must appear before final verification")
			}
			if step.Argument == nil || step.Argument.DataTable == nil || step.Argument.DocString != nil {
				return nil, errors.New("commands step requires a command table")
			}
			rows, err := pickleTableRows(step.Argument.DataTable)
			if err != nil {
				return nil, err
			}
			if len(rows) == 0 {
				return nil, errors.New("command table is empty")
			}
			commandRows := make([]string, len(rows))
			for rowIndex, row := range rows {
				if len(row) != 1 {
					return nil, errors.New("command table must have exactly one column")
				}
				commandRows[rowIndex] = row[0]
			}
			item.CommandRows = commandRows
			item.HasCommandsStep = true
		case verifyStepExpr.MatchString(text):
			verifyCount++
			if verifyCount > 1 {
				return nil, errors.New("verification step must appear at most once")
			}
			if step.Argument != nil {
				return nil, errors.New("verification step must not have an attachment")
			}
			item.HasVerifyStep = true
		default:
			return nil, fmt.Errorf("unsupported step %q", text)
		}
	}
	if startCount != 1 {
		return nil, errors.New("scenario must contain exactly one start step")
	}
	if commandsCount > 0 && verifyCount == 0 {
		return nil, errors.New("commands require a final eventual verification step")
	}
	if baselineCount == 0 && verifyCount == 0 {
		return nil, errors.New("scenario requires a baseline assertion or final verification step")
	}
	if item.ChallengeID == "" {
		return nil, errors.New("challenge id is missing")
	}
	item.Signature = computeCaseSignature(pickle, channel)

	content, err := renderCaseFeature(doc, pickle)
	if err != nil {
		return nil, err
	}
	item.Content = content
	return item, nil
}

func findScenarioAST(doc *messages.GherkinDocument, id string) *messages.Scenario {
	if doc == nil || doc.Feature == nil {
		return nil
	}
	for _, child := range doc.Feature.Children {
		if child.Scenario != nil && child.Scenario.Id == id {
			return child.Scenario
		}
		if child.Rule != nil {
			for _, ruleChild := range child.Rule.Children {
				if ruleChild.Scenario != nil && ruleChild.Scenario.Id == id {
					return ruleChild.Scenario
				}
			}
		}
	}
	return nil
}

func findStepASTKeyword(doc *messages.GherkinDocument, astNodeIDs []string) string {
	if doc == nil || doc.Feature == nil || len(astNodeIDs) == 0 {
		return ""
	}
	id := astNodeIDs[0]
	for _, child := range doc.Feature.Children {
		if keyword := findKeywordInFeatureChild(child, id); keyword != "" {
			return keyword
		}
	}
	return ""
}

func findKeywordInFeatureChild(child *messages.FeatureChild, id string) string {
	if child == nil {
		return ""
	}
	if child.Background != nil {
		for _, step := range child.Background.Steps {
			if step.Id == id {
				return step.Keyword
			}
		}
	}
	if child.Scenario != nil {
		for _, step := range child.Scenario.Steps {
			if step.Id == id {
				return step.Keyword
			}
		}
	}
	if child.Rule != nil {
		for _, ruleChild := range child.Rule.Children {
			if ruleChild.Background != nil {
				for _, step := range ruleChild.Background.Steps {
					if step.Id == id {
						return step.Keyword
					}
				}
			}
			if ruleChild.Scenario != nil {
				for _, step := range ruleChild.Scenario.Steps {
					if step.Id == id {
						return step.Keyword
					}
				}
			}
		}
	}
	return ""
}

func extractChannelFromExamples(scenario *messages.Scenario, pickle *messages.Pickle) (string, error) {
	if len(pickle.AstNodeIds) < 2 {
		return "", errors.New("outline must select channel through an Examples channel column")
	}
	rowID := pickle.AstNodeIds[1]
	var header *messages.TableRow
	var row *messages.TableRow
	for _, examples := range scenario.Examples {
		for _, candidate := range examples.TableBody {
			if candidate.Id == rowID {
				header = examples.TableHeader
				row = candidate
				break
			}
		}
		if row != nil {
			break
		}
	}
	if row == nil || header == nil {
		return "", errors.New("examples row for channel could not be located")
	}
	if len(header.Cells) != len(row.Cells) {
		return "", errors.New("examples row does not match its header")
	}
	channelIndex := -1
	for index, cell := range header.Cells {
		if strings.TrimSpace(cell.Value) == "channel" {
			if channelIndex >= 0 {
				return "", errors.New("examples has more than one channel column")
			}
			channelIndex = index
		}
	}
	if channelIndex < 0 {
		return "", errors.New("examples must contain a channel column")
	}
	channel := strings.TrimSpace(row.Cells[channelIndex].Value)
	if channel == "" {
		return "", errors.New("examples channel must not be empty")
	}
	return channel, nil
}

func collectTags(doc *messages.GherkinDocument, scenario *messages.Scenario, pickle *messages.Pickle) []string {
	seen := make(map[string]struct{})
	tags := make([]string, 0)
	add := func(tag string) {
		if tag == "" {
			return
		}
		if _, exists := seen[tag]; exists {
			return
		}
		seen[tag] = struct{}{}
		tags = append(tags, tag)
	}
	if doc != nil && doc.Feature != nil {
		for _, tag := range doc.Feature.Tags {
			add(tag.Name)
		}
	}
	if scenario != nil {
		for _, tag := range scenario.Tags {
			add(tag.Name)
		}
	}
	if pickle != nil {
		for _, tag := range pickle.Tags {
			add(tag.Name)
		}
	}
	return tags
}

func pickleTableRows(table *messages.PickleTable) ([][]string, error) {
	if table == nil {
		return nil, errors.New("table is missing")
	}
	rows := make([][]string, 0, len(table.Rows))
	width := -1
	for rowIndex, row := range table.Rows {
		if row == nil {
			return nil, errors.New("table row is missing")
		}
		cells := make([]string, len(row.Cells))
		for index, cell := range row.Cells {
			if cell == nil {
				return nil, errors.New("table cell is missing")
			}
			cells[index] = cell.Value
		}
		if width < 0 {
			width = len(cells)
		} else if len(cells) != width {
			return nil, fmt.Errorf("table row %d has %d columns, expected %d", rowIndex+1, len(cells), width)
		}
		rows = append(rows, cells)
	}
	if len(rows) == 0 {
		return nil, errors.New("table is empty")
	}
	return rows, nil
}

func parseBaselineTable(table *messages.PickleTable) ([]string, error) {
	rows, err := pickleTableRows(table)
	if err != nil {
		return nil, err
	}
	if len(rows[0]) != 1 {
		return nil, errors.New("baseline table must have exactly one column")
	}
	if strings.TrimSpace(rows[0][0]) != "check ID" {
		return nil, errors.New("baseline table header must be \"check ID\"")
	}
	ids := make([]string, 0, len(rows)-1)
	seen := make(map[string]struct{})
	for _, row := range rows[1:] {
		if len(row) != 1 {
			return nil, errors.New("baseline table must have exactly one column")
		}
		id := strings.TrimSpace(row[0])
		if id == "" {
			return nil, errors.New("baseline table contains an empty check id")
		}
		if _, duplicate := seen[id]; duplicate {
			return nil, fmt.Errorf("baseline table lists check id %q more than once", id)
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	return ids, nil
}

func computeCaseSignature(pickle *messages.Pickle, channel string) string {
	var builder strings.Builder
	for _, step := range pickle.Steps {
		text := step.Text
		if match := startStepExpr.FindStringSubmatch(text); match != nil {
			text = fmt.Sprintf(`I started challenge "%s" through "<channel>"`, match[1])
		}
		builder.WriteString(text)
		builder.WriteByte(0)
		if step.Argument != nil {
			if step.Argument.DataTable != nil {
				for _, row := range step.Argument.DataTable.Rows {
					for _, cell := range row.Cells {
						builder.WriteString(cell.Value)
						builder.WriteByte(0x1f)
					}
					builder.WriteByte(0x1e)
				}
			}
			if step.Argument.DocString != nil {
				builder.WriteString("doc:")
				builder.WriteString(step.Argument.DocString.MediaType)
				builder.WriteByte(0x1f)
				builder.WriteString(step.Argument.DocString.Content)
			}
		}
		builder.WriteByte('\n')
	}
	return builder.String()
}

func renderCaseFeature(doc *messages.GherkinDocument, pickle *messages.Pickle) ([]byte, error) {
	if doc == nil || doc.Feature == nil {
		return nil, errors.New("feature AST is missing")
	}
	featureName := sanitizeScenarioText(doc.Feature.Name)
	if featureName == "" {
		featureName = "Feature"
	}
	scenarioName := sanitizeScenarioText(pickle.Name)
	if scenarioName == "" {
		scenarioName = "Scenario"
	}
	var builder strings.Builder
	fmt.Fprintf(&builder, "Feature: %s\n\n", featureName)
	fmt.Fprintf(&builder, "  Scenario: %s\n", scenarioName)
	for _, step := range pickle.Steps {
		keyword := strings.TrimSpace(findStepASTKeyword(doc, step.AstNodeIds))
		if keyword == "" {
			switch step.Type {
			case messages.PickleStepType_CONTEXT:
				keyword = "Given"
			case messages.PickleStepType_ACTION:
				keyword = "When"
			case messages.PickleStepType_OUTCOME:
				keyword = "Then"
			default:
				keyword = "Given"
			}
		}
		stepText := strings.NewReplacer("\r", " ", "\n", " ").Replace(step.Text)
		fmt.Fprintf(&builder, "    %s %s\n", keyword, stepText)
		if step.Argument == nil {
			continue
		}
		if step.Argument.DataTable != nil {
			for _, row := range step.Argument.DataTable.Rows {
				builder.WriteString("      |")
				for _, cell := range row.Cells {
					builder.WriteByte(' ')
					builder.WriteString(escapeGherkinTableCell(cell.Value))
					builder.WriteString(" |")
				}
				builder.WriteByte('\n')
			}
		}
		if step.Argument.DocString != nil {
			mediaType := strings.TrimSpace(step.Argument.DocString.MediaType)
			fmt.Fprintf(&builder, "      \"\"\"%s\n", mediaType)
			content := strings.ReplaceAll(step.Argument.DocString.Content, "\r\n", "\n")
			for _, line := range strings.Split(content, "\n") {
				fmt.Fprintf(&builder, "      %s\n", line)
			}
			builder.WriteString("      \"\"\"\n")
		}
	}
	return []byte(builder.String()), nil
}

func sanitizeScenarioText(value string) string {
	replacer := strings.NewReplacer("\r", " ", "\n", " ")
	return strings.TrimSpace(replacer.Replace(value))
}

func escapeGherkinTableCell(value string) string {
	value = strings.ReplaceAll(value, `\`, `\\`)
	value = strings.ReplaceAll(value, "|", `\|`)
	value = strings.ReplaceAll(value, "\n", `\n`)
	value = strings.ReplaceAll(value, "\r", `\r`)
	return value
}

func generateRunID() (string, error) {
	bytes := make([]byte, 4)
	if _, err := rand.Read(bytes); err != nil {
		return "", errors.New("run id could not be generated")
	}
	return hex.EncodeToString(bytes), nil
}

func sanitizeSlugSegment(value string) string {
	var builder strings.Builder
	lastHyphen := false
	for _, r := range strings.ToLower(value) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			if r > unicode.MaxASCII {
				continue
			}
			builder.WriteRune(r)
			lastHyphen = false
			continue
		}
		if !lastHyphen && builder.Len() > 0 {
			builder.WriteByte('-')
			lastHyphen = true
		}
	}
	result := strings.Trim(builder.String(), "-")
	if result == "" {
		return "scenario"
	}
	return result
}

func buildNamespaceSlug(runID, featureURI string, key outlineKey, suffix string) (string, error) {
	if !runIDPattern.MatchString(runID) {
		return "", errors.New("run id must be DNS-safe lowercase letters, digits, and inner hyphens")
	}
	base := strings.TrimSuffix(filepath.Base(filepath.FromSlash(featureURI)), ".feature")
	segment := fmt.Sprintf("%s-l%d-c%d", base, key.Line, key.Column)
	scenarioPart := sanitizeSlugSegment(segment)
	identity := fmt.Sprintf("%s|%d|%d", featureURI, key.Line, key.Column)
	digest := sha256.Sum256([]byte(identity))
	hashPart := "-" + hex.EncodeToString(digest[:4])
	suffixPart := ""
	if suffix != "" {
		suffixPart = "-" + sanitizeSlugSegment(suffix)
	}
	prefix := "ck-train-e2e-" + runID + "-"
	budget := 63 - len(prefix) - len(hashPart) - len(suffixPart)
	if budget < 1 {
		return "", errors.New("namespace slug could not fit within 63 characters")
	}
	if len(scenarioPart) > budget {
		scenarioPart = strings.TrimRight(scenarioPart[:budget], "-")
		if scenarioPart == "" {
			scenarioPart = "outline"
		}
		if len(scenarioPart) > budget {
			scenarioPart = scenarioPart[:budget]
		}
	}
	slug := prefix + scenarioPart + hashPart + suffixPart
	if len(slug) > 63 || !fixtureNamespaceExpr.MatchString(slug) {
		return "", fmt.Errorf("namespace slug %q is not DNS-safe", slug)
	}
	return slug, nil
}

func loadPreparedChallengeForPreflight(plan *fixturePlan, tempParent string) (challenges.Challenge, error) {
	dir, err := os.MkdirTemp(tempParent, "ck-train-e2e-preflight-*")
	if err != nil {
		return challenges.Challenge{}, errors.New("preflight directory could not be created")
	}
	defer func() { _ = os.RemoveAll(dir) }()
	prepared, err := plan.materialize(filepath.Join(dir, "challenges"))
	if err != nil {
		return challenges.Challenge{}, err
	}
	return prepared.Challenge, nil
}

type caseExecState struct {
	spec   *caseSpec
	index  int
	state  string
	prereq *caseExecState
	report ExampleReport
}

type caseDone struct {
	state  *caseExecState
	report ExampleReport
}

func baseExampleReport(spec *caseSpec) ExampleReport {
	return ExampleReport{
		FeatureURI:    spec.FeatureURI,
		FeatureName:   spec.FeatureName,
		Outline:       spec.OutlineName,
		OutlineLine:   spec.OutlineKey.Line,
		OutlineColumn: spec.OutlineKey.Column,
		Channel:       spec.Channel,
		ChallengeID:   spec.ChallengeID,
		Namespace:     spec.Namespace,
		DeletionState: namespaceDeletionNotAttempted,
	}
}

func isBrowserCase(spec *caseSpec) bool {
	return spec != nil && spec.Channel == "GUI"
}

func runScheduledCases(ctx context.Context, opts Options, deps suiteDeps, target *suiteTarget, nsClient namespaceClient, shared sharedBrowser, cases []*caseSpec) ([]ExampleReport, error) {
	states := make([]*caseExecState, len(cases))
	results := make([]ExampleReport, len(cases))
	byOutline := make(map[outlineKey][]*caseExecState)
	for index, spec := range cases {
		state := &caseExecState{
			spec:   spec,
			index:  index,
			state:  "pending",
			report: baseExampleReport(spec),
		}
		states[index] = state
		byOutline[spec.OutlineKey] = append(byOutline[spec.OutlineKey], state)
	}
	if !opts.ParallelChannels {
		for _, group := range byOutline {
			var cli *caseExecState
			for _, state := range group {
				if state.spec.Paired && state.spec.Channel == "CLI" {
					cli = state
					break
				}
			}
			if cli == nil {
				continue
			}
			for _, state := range group {
				if state.spec.Paired && state.spec.Channel == "GUI" {
					state.prereq = cli
				}
			}
		}
	}

	unfinished := len(states)
	active := 0
	activeBrowser := 0
	canceled := false
	doneCh := make(chan *caseDone, len(states))

	markBlocked := func(state *caseExecState, message string) {
		state.state = "blocked"
		state.report = baseExampleReport(state.spec)
		state.report.Blocked = true
		state.report.Errors = appendReportError(state.report.Errors, message)
		results[state.index] = state.report
		unfinished--
	}

	for unfinished > 0 {
		if canceled || ctx.Err() != nil {
			canceled = true
			if active == 0 {
				for _, state := range states {
					if state.state == "pending" {
						markBlocked(state, "run canceled before example execution")
					}
				}
				break
			}
			done := <-doneCh
			active--
			if isBrowserCase(done.state.spec) {
				activeBrowser--
			}
			done.state.state = "done"
			done.state.report = done.report
			results[done.state.index] = done.report
			unfinished--
			continue
		}

		dispatchedAny := false
		for _, state := range states {
			if active >= opts.Concurrency {
				break
			}
			if state.state != "pending" {
				continue
			}
			if state.prereq != nil {
				if state.prereq.state == "blocked" || (state.prereq.state == "done" && !state.prereq.report.Passed) {
					markBlocked(state, "blocked: CLI channel failed or cleanup was not confirmed")
					dispatchedAny = true
					continue
				}
				if state.prereq.state != "done" || !state.prereq.report.Passed {
					continue
				}
			}
			if isBrowserCase(state.spec) && activeBrowser >= opts.BrowserConcurrency {
				continue
			}
			state.state = "running"
			active++
			if isBrowserCase(state.spec) {
				activeBrowser++
			}
			dispatchedAny = true
			go func(scheduled *caseExecState) {
				report := executeExample(ctx, opts, deps, target, nsClient, shared, scheduled.spec)
				doneCh <- &caseDone{state: scheduled, report: report}
			}(state)
		}

		if active == 0 {
			if unfinished == 0 {
				break
			}
			if dispatchedAny {
				continue
			}
			for _, state := range states {
				if state.state == "pending" {
					markBlocked(state, "example could not be scheduled")
				}
			}
			break
		}

		done := <-doneCh
		active--
		if isBrowserCase(done.state.spec) {
			activeBrowser--
		}
		done.state.state = "done"
		done.state.report = done.report
		results[done.state.index] = done.report
		unfinished--
	}
	return results, ctx.Err()
}

func createCaptureStagingParent(parent string) (string, error) {
	if strings.TrimSpace(parent) == "" {
		parent = os.TempDir()
	}
	dir, err := os.MkdirTemp(parent, "ck-train-capture-parent-*")
	if err != nil {
		return "", err
	}
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // owner-only directory permission; execute bit is required for traversal.
		_ = os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

func appendReportError(existing []string, message string) []string {
	if len(existing) >= 8 {
		return existing
	}
	sanitized := sanitizeText(message, 512)
	if sanitized == "" {
		return existing
	}
	return append(existing, sanitized)
}

func sanitizeError(err error) string {
	if err == nil {
		return ""
	}
	return sanitizeText(err.Error(), 512)
}

func executeExample(ctx context.Context, opts Options, deps suiteDeps, target *suiteTarget, nsClient namespaceClient, shared sharedBrowser, spec *caseSpec) ExampleReport {
	report := baseExampleReport(spec)
	if spec == nil || spec.Plan == nil {
		report.Errors = appendReportError(report.Errors, "fixture_plan_missing")
		return report
	}
	fixture, err := newExampleFixture(exampleFixtureConfig{
		Plan:            spec.Plan,
		NamespaceClient: nsClient,
		RuntimeParent:   deps.tempDirParent,
		Drain:           deps.httpDrain,
		Cleanup:         deps.namespaceCleanup,
	})
	if err != nil {
		report.Errors = appendReportError(report.Errors, "fixture_setup_failed")
		return report
	}

	channelFactory, ok := deps.channels[spec.Channel]
	if !ok {
		report.Errors = appendReportError(report.Errors, "channel_not_registered")
		if err := fixture.Close(); err != nil {
			report.Errors = appendReportError(report.Errors, "fixture_cleanup_failed")
		}
		return report
	}
	kubeconfigPath := ""
	if target != nil && target.Snapshot != nil {
		kubeconfigPath = target.Snapshot.KubeconfigPath
	}
	captureStagingParent := ""
	if spec.Channel == "GUI" && (opts.Screenshots != captureOff || opts.Video != captureOff) {
		createParent := deps.captureStagingParent
		if createParent == nil {
			createParent = createCaptureStagingParent
		}
		dir, err := createParent(deps.tempDirParent)
		if err != nil {
			report.CaptureErrors = appendSafeList(report.CaptureErrors, "capture_staging_failed")
		} else if dir != "" {
			captureStagingParent = dir
			defer func() {
				_ = os.RemoveAll(captureStagingParent)
			}()
		}
	}
	env := channelEnv{
		Channel:              spec.Channel,
		BaseURL:              fixture.BaseURL,
		Origin:               fixture.Origin,
		ChallengeID:          spec.ChallengeID,
		Namespace:            spec.Namespace,
		KubeconfigPath:       kubeconfigPath,
		KubectlPath:          opts.KubectlPath,
		Browser:              shared,
		RuntimeDir:           fixture.RuntimeDir,
		CaptureStagingParent: captureStagingParent,
		ArtifactDir:          opts.ArtifactDir,
		Screenshots:          opts.Screenshots,
		Video:                opts.Video,
		ExpectedChecks:       append([]challenges.Check(nil), spec.ExpectedChecks...),
		Commands:             append([]command(nil), spec.Commands...),
		ChallengeTitle:       fixture.Prepared.Challenge.Metadata.Title,
		ChallengeSummary:     fixture.Prepared.Challenge.Spec.Summary,
		Instructions:         append([]string(nil), fixture.Prepared.Challenge.Spec.Instructions...),
		HintTitles:           hintTitles(fixture.Prepared.Challenge),
		CaptureLimits:        opts.CaptureLimits,
		MediaBudget:          deps.mediaBudget,
	}
	if spec.Channel == "GUI" {
		localized := localizedGUIChallenge(fixture.Prepared.Challenge, guiLocale)
		env.ExpectedChecks = localized.Checks
		env.ChallengeTitle = localized.Title
		env.ChallengeSummary = localized.Summary
		env.Instructions = localized.Instructions
		env.HintTitles = localized.HintTitles
		firstHint, required, hintErr := firstHintExpectationForCase(spec.ChallengeID, spec.Channel, fixture.Prepared.Challenge)
		if hintErr != nil {
			report.Errors = appendReportError(report.Errors, "gui_hint_expectation_missing")
			if err := fixture.Close(); err != nil {
				report.Errors = appendReportError(report.Errors, "fixture_cleanup_failed")
			}
			return report
		}
		if required {
			env.FirstHint = firstHint
		}
	}
	adapter, err := channelFactory(env)
	if err != nil || adapter == nil {
		report.Errors = appendReportError(report.Errors, "channel_setup_failed")
		if err := fixture.Close(); err != nil {
			report.Errors = appendReportError(report.Errors, "fixture_cleanup_failed")
		}
		return report
	}

	createCtx, cancelCreate := context.WithTimeout(ctx, deps.namespaceCreateTimeout)
	owner, createErr := fixture.CreateNamespace(createCtx)
	cancelCreate()
	if createErr != nil {
		report.Errors = appendReportError(report.Errors, "namespace_create_failed reason="+namespaceLifecycleCategory(createErr))
		report.DeletionState = namespaceDeletionNotAttempted
		closeAdapterAndFixture(adapter, fixture, &report)
		return report
	}
	report.NamespaceUID = string(owner.UID)
	report.UID = string(owner.UID)

	runtime := &caseRuntime{
		spec:     spec,
		fixture:  fixture,
		adapter:  adapter,
		env:      env,
		target:   target,
		deps:     deps,
		expected: spec.ExpectedChecks,
	}
	_, runErr := runCaseWithGodog(ctx, caseRunConfig{
		URI:           spec.FeatureURI,
		Content:       spec.Content,
		ExpectedSteps: spec.StepTexts,
		Init:          runtime.register,
		Verified:      runtime.verificationComplete,
	})
	if runErr != nil {
		issue := runtime.failureIssue
		if issue == "" {
			issue = "example_step_failed"
		}
		report.Errors = appendReportError(report.Errors, issue)
	}
	if !runtime.verificationComplete() && runErr == nil {
		report.Errors = appendReportError(report.Errors, "verification_incomplete")
	}
	provisionalPassed := runErr == nil && runtime.verificationComplete()
	finalPassed := provisionalPassed

	controller, hasCapture := adapter.(captureController)
	if hasCapture {
		if err := controller.StopCapture(ctx, captureOutcome{Passed: provisionalPassed}); err != nil {
			report.CaptureErrors = appendSafeList(report.CaptureErrors, captureErrorIssue(err))
		}
	}
	closeCtx, cancelClose := context.WithTimeout(context.Background(), 5*time.Second)
	closeErr := adapter.Close(closeCtx)
	cancelClose()
	if closeErr != nil {
		finalPassed = false
		report.Errors = appendReportError(report.Errors, "channel_close_failed")
	}
	drainFixture := deps.fixtureDrain
	if drainFixture == nil {
		drainFixture = func(f *exampleFixture) error { return f.DrainHTTP() }
	}
	if err := drainFixture(fixture); err != nil {
		finalPassed = false
		report.Errors = appendReportError(report.Errors, "fixture_http_drain_failed")
	}
	removeRuntime := deps.fixtureRemoveRuntime
	if removeRuntime == nil {
		removeRuntime = func(f *exampleFixture) error { return f.RemoveRuntime() }
	}
	if err := removeRuntime(fixture); err != nil {
		finalPassed = false
		report.Errors = appendReportError(report.Errors, "fixture_runtime_cleanup_failed")
	}
	if finalPassed {
		deletion := fixture.DeleteNamespace()
		report.DeletionState = deletion.State
		report.DeletionAccepted = deletion.Accepted
		if deletion.Err != nil {
			report.Errors = appendReportError(report.Errors, "namespace_cleanup_failed state="+deletion.State)
		}
		if !deletion.Confirmed || deletion.Err != nil {
			finalPassed = false
		}
	} else {
		retained := fixture.RetainNamespace()
		report.DeletionState = retained.State
		report.DeletionAccepted = retained.Accepted
	}
	if hasCapture {
		published := controller.PublishCapture(captureOutcome{Passed: finalPassed})
		for _, artifact := range published.Artifacts {
			if safe, ok := safePublishedArtifact(artifact, opts.ArtifactDir, published.AllowedNames); ok {
				report.Artifacts = append(report.Artifacts, safe)
			} else {
				report.CaptureErrors = appendSafeList(report.CaptureErrors, "capture_publish_failed")
			}
		}
		for _, issue := range published.Errors {
			report.CaptureErrors = appendSafeList(report.CaptureErrors, sanitizeCaptureIssue(issue))
		}
	}
	report.WorkloadDiagnostics = append([]workloadDiagnostic(nil), runtime.workloadDiagnostics...)
	report.Passed = finalPassed
	return report
}

func sanitizeCaptureIssue(issue string) string {
	if strings.HasPrefix(issue, "capture_") && len(issue) <= 80 {
		for _, r := range issue {
			if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' {
				continue
			}
			return "capture_error"
		}
		return issue
	}
	return "capture_error"
}

func isGeneratedArtifactName(name string) bool {
	for _, pattern := range generatedArtifactNamePatterns {
		if pattern.MatchString(name) {
			return true
		}
	}
	return false
}

func safePublishedArtifact(path, root string, allowedNames []string) (string, bool) {
	if path == "" || root == "" || strings.ContainsAny(path, "\r\n\x00") {
		return "", false
	}
	cleaned := filepath.Clean(path)
	absoluteRoot, err := filepath.Abs(root)
	if err != nil {
		return "", false
	}
	if !filepath.IsAbs(cleaned) {
		cleaned = filepath.Join(absoluteRoot, cleaned)
	}
	rel, err := filepath.Rel(absoluteRoot, cleaned)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	resolvedRoot, err := filepath.EvalSymlinks(absoluteRoot)
	if err != nil {
		return "", false
	}
	resolvedFile, err := filepath.EvalSymlinks(cleaned)
	if err != nil {
		return "", false
	}
	resolvedRel, err := filepath.Rel(resolvedRoot, resolvedFile)
	if err != nil || resolvedRel == ".." || strings.HasPrefix(resolvedRel, ".."+string(filepath.Separator)) {
		return "", false
	}
	info, err := os.Lstat(cleaned)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return "", false
	}
	base := filepath.Base(cleaned)
	if !isGeneratedArtifactName(base) {
		return "", false
	}
	for _, allowed := range allowedNames {
		if base == allowed {
			return resolvedFile, true
		}
	}
	return "", false
}

func hintTitles(challenge challenges.Challenge) []string {
	titles := make([]string, 0, len(challenge.Spec.Hints))
	for _, hint := range challenge.Spec.Hints {
		titles = append(titles, hint.Title)
	}
	return titles
}

const guiFirstHintChallengeID = "broken-image"

var approvedGUIHintStartIssues = map[string]struct{}{
	"gui_hint_state_unavailable":   {},
	"gui_hint_click_failed":        {},
	"gui_hint_response_invalid":    {},
	"gui_hint_request_timeout":     {},
	"gui_hint_render_incomplete":   {},
	"gui_hint_render_mismatch":     {},
	"gui_hint_render_timeout":      {},
	"gui_hint_content_missing":     {},
	"gui_hint_content_stale":       {},
	"gui_hint_content_unexpected":  {},
	"gui_hint_placeholder_missing": {},
	"gui_hint_content_extra":       {},
	"gui_hint_heading_missing":     {},
	"gui_hint_heading_mismatch":    {},
	"gui_hint_body_missing":        {},
	"gui_hint_body_mismatch":       {},
}

func channelStartFailureIssue(err error) string {
	if err != nil {
		if _, approved := approvedGUIHintStartIssues[err.Error()]; approved {
			return err.Error()
		}
	}
	return "channel_start_failed"
}

func firstHintExpectationForCase(challengeID, channelName string, challenge challenges.Challenge) (firstHintExpectation, bool, error) {
	if channelName != "GUI" || challengeID != guiFirstHintChallengeID {
		return firstHintExpectation{}, false, nil
	}
	if len(challenge.Spec.Hints) == 0 {
		return firstHintExpectation{}, true, errors.New("broken-image challenge fixture has no first hint")
	}
	first := challenge.Spec.Hints[0]
	title := guiLocalizedText(guiLocale, first.TitleI18n)
	body := guiLocalizedText(guiLocale, first.TextI18n)
	if strings.TrimSpace(title) == "" || strings.TrimSpace(body) == "" {
		return firstHintExpectation{}, true, errors.New("broken-image challenge first hint has a blank localized title or body")
	}
	return firstHintExpectation{Title: title, Body: body}, true, nil
}

func appendSafeList(existing []string, issue string) []string {
	if len(existing) >= 8 || issue == "" {
		return existing
	}
	return append(existing, sanitizeText(issue, 512))
}

func closeAdapterAndFixture(adapter channel, fixture *exampleFixture, report *ExampleReport) bool {
	failed := false
	if adapter != nil {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := adapter.Close(closeCtx)
		cancel()
		if err != nil {
			report.Errors = appendReportError(report.Errors, "channel_close_failed")
			failed = true
		}
	}
	if fixture != nil {
		if err := fixture.Close(); err != nil {
			report.Errors = appendReportError(report.Errors, "fixture_cleanup_failed")
			failed = true
		}
	}
	return failed
}

type caseRuntime struct {
	spec                *caseSpec
	fixture             *exampleFixture
	adapter             channel
	env                 channelEnv
	target              *suiteTarget
	deps                suiteDeps
	expected            []challenges.Check
	baselineVerified    bool
	solutionVerified    bool
	started             bool
	failureIssue        string
	workloadDiagnostics []workloadDiagnostic
}

func (r *caseRuntime) recordFailure(issue string) {
	if r.failureIssue == "" {
		r.failureIssue = sanitizeText(issue, 512)
	}
}

func (r *caseRuntime) verificationComplete() bool {
	if r == nil {
		return false
	}
	if r.spec != nil && r.spec.HasBaseline && r.spec.HasVerifyStep {
		return r.baselineVerified && r.solutionVerified
	}
	if r.spec != nil && r.spec.HasVerifyStep {
		return r.solutionVerified
	}
	return r.baselineVerified
}

func (r *caseRuntime) register(sc *godog.ScenarioContext) {
	sc.Step(`^I started challenge "([^"]+)" through "([^"]+)"$`, func(ctx context.Context, challengeID, channelName string) error {
		if challengeID != r.spec.ChallengeID || channelName != r.spec.Channel {
			r.recordFailure("start_step_mismatch")
			return errors.New("start step does not match the dispatched example")
		}
		if err := r.adapter.Start(ctx, r.env); err != nil {
			issue := channelStartFailureIssue(err)
			r.recordFailure(issue)
			return errors.New(issue)
		}
		confirmCtx, cancel := context.WithTimeout(ctx, r.deps.namespaceConfirmTimeout)
		defer cancel()
		if err := r.fixture.ConfirmNamespace(confirmCtx); err != nil {
			r.recordFailure("namespace_ownership_failed reason=" + namespaceLifecycleCategory(err))
			return errors.New("namespace_ownership_failed")
		}
		r.started = true
		return nil
	})
	sc.Step(`^only these checks pass after Start:$`, func(ctx context.Context) error {
		if !r.started {
			r.recordFailure("baseline_before_start")
			return errors.New("baseline assertion requires a completed Start")
		}
		raw, err := r.adapter.Verify(ctx, r.env)
		if err != nil {
			r.recordFailure("channel_verify_failed")
			return errors.New("channel_verify_failed")
		}
		decoded, err := decodeChannelVerifyResponse(raw, r.expected)
		if err != nil {
			r.recordFailure("verify_response_invalid")
			return errors.New("verify_response_invalid")
		}
		table := tableFromStepContext(ctx)
		var ids []string
		hasTable := table != nil
		if hasTable {
			ids, err = parseBaselineTable(table)
			if err != nil {
				r.recordFailure("baseline_table_invalid")
				return errors.New("baseline_table_invalid")
			}
		}
		if err := validateBaseline(decoded, ids, hasTable); err != nil {
			r.recordFailure("baseline_verification_failed")
			return errors.New("baseline_verification_failed")
		}
		r.baselineVerified = true
		return nil
	})
	sc.Step(`^I run these kubectl commands:$`, func(ctx context.Context) error {
		if !r.started {
			r.recordFailure("commands_before_start")
			return errors.New("commands require a completed Start")
		}
		table := tableFromStepContext(ctx)
		if table == nil {
			r.recordFailure("command_table_missing")
			return errors.New("command table is required")
		}
		rows, err := pickleTableRows(table)
		if err != nil {
			r.recordFailure("command_table_invalid")
			return errors.New("command_table_invalid")
		}
		if len(rows) == 0 {
			r.recordFailure("command_table_invalid")
			return errors.New("command table is empty")
		}
		commandRows := make([]string, len(rows))
		for index, row := range rows {
			if len(row) != 1 {
				r.recordFailure("command_table_invalid")
				return errors.New("command table must have exactly one column")
			}
			commandRows[index] = row[0]
		}
		commands, err := validateCommandTable(commandRows, r.spec.Namespace)
		if err != nil {
			r.recordFailure("command_validation_failed")
			return errors.New("command_validation_failed")
		}
		if len(commands) != len(r.spec.Commands) {
			r.recordFailure("command_table_changed")
			return errors.New("command table changed since preflight")
		}
		for index := range commands {
			if commands[index].ExpandedText != r.spec.Commands[index].ExpandedText || !equalStringSlices(commands[index].Argv, r.spec.Commands[index].Argv) {
				r.recordFailure("command_table_changed")
				return errors.New("command table changed since preflight")
			}
		}
		for _, cmd := range commands {
			if err := r.adapter.Execute(ctx, r.env, cmd); err != nil {
				r.recordFailure("channel_command_failed")
				return errors.New("channel_command_failed")
			}
		}
		return nil
	})
	sc.Step(`^verification eventually passes all challenge checks$`, func(ctx context.Context) error {
		if !r.started {
			r.recordFailure("verification_before_start")
			return errors.New("verification requires a completed Start")
		}
		policy := verificationPolicy{
			Expected:   r.expected,
			Predicates: productionPendingPredicates(),
			Interval:   r.deps.verificationInterval,
			Timeout:    r.deps.verificationTimeout,
			Clock:      r.deps.verificationClock,
			Verify: func(verifyCtx context.Context) (channelVerifyResponse, error) {
				return r.adapter.Verify(verifyCtx, r.env)
			},
			Diagnostics: func(diagnosticsCtx context.Context) []workloadDiagnostic {
				if r.target == nil {
					return nil
				}
				boundedCtx, cancel := context.WithTimeout(diagnosticsCtx, 5*time.Second)
				defer cancel()
				return collectWorkloadDiagnostics(boundedCtx, r.target.Client, r.spec.Namespace, r.expected)
			},
		}
		if _, err := verifyEventually(ctx, policy); err != nil {
			var timeout *verificationTimeoutError
			var failure *verificationFailureError
			switch {
			case errors.As(err, &timeout):
				r.workloadDiagnostics = sanitizeWorkloadDiagnostics(timeout.Diagnostics)
				r.recordFailure(safeVerificationTimeoutIssue(timeout))
			case errors.As(err, &failure):
				r.recordFailure(safeVerificationFailureIssue(err))
			case strings.Contains(err.Error(), "invalid verification response"):
				r.recordFailure("verify_response_invalid")
			case strings.Contains(err.Error(), "verification request failed"):
				r.recordFailure("channel_verify_failed")
			case strings.Contains(err.Error(), "canceled"):
				r.recordFailure("verification_canceled")
			default:
				r.recordFailure("verification_failed")
			}
			return errors.New("verification_failed")
		}
		r.solutionVerified = true
		return nil
	})
}

func equalStringSlices(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

type caseRunConfig struct {
	URI           string
	Content       []byte
	ExpectedSteps []string
	Init          func(*godog.ScenarioContext)
	Verified      func() bool
}

type stepObservation struct {
	Text   string
	Status godog.StepResultStatus
	Err    error
}

type caseEvidence struct {
	ScenarioStarts int
	Steps          []stepObservation
}

type stepTableKey struct{}

type stepTableValue struct {
	table *godog.Table
}

func tableFromStepContext(ctx context.Context) *godog.Table {
	if ctx == nil {
		return nil
	}
	value, _ := ctx.Value(stepTableKey{}).(stepTableValue)
	return value.table
}

var godogEnvGuard struct {
	mu     sync.Mutex
	active int
	seed   string
	seedOK bool
	pkg    string
	pkgOK  bool
}

func withPreservedGodogEnv(run func()) {
	godogEnvGuard.mu.Lock()
	if godogEnvGuard.active == 0 {
		godogEnvGuard.seed, godogEnvGuard.seedOK = os.LookupEnv("GODOG_SEED")
		godogEnvGuard.pkg, godogEnvGuard.pkgOK = os.LookupEnv("GODOG_TESTED_PACKAGE")
	}
	godogEnvGuard.active++
	godogEnvGuard.mu.Unlock()
	defer func() {
		godogEnvGuard.mu.Lock()
		godogEnvGuard.active--
		if godogEnvGuard.active == 0 {
			if godogEnvGuard.seedOK {
				_ = os.Setenv("GODOG_SEED", godogEnvGuard.seed)
			} else {
				_ = os.Unsetenv("GODOG_SEED")
			}
			if godogEnvGuard.pkgOK {
				_ = os.Setenv("GODOG_TESTED_PACKAGE", godogEnvGuard.pkg)
			} else {
				_ = os.Unsetenv("GODOG_TESTED_PACKAGE")
			}
		}
		godogEnvGuard.mu.Unlock()
	}()
	run()
}

func runCaseWithGodog(ctx context.Context, cfg caseRunConfig) (caseEvidence, error) {
	if strings.TrimSpace(cfg.URI) == "" {
		return caseEvidence{}, errors.New("feature URI is required")
	}
	if len(cfg.Content) == 0 {
		return caseEvidence{}, errors.New("feature content is empty")
	}
	if len(cfg.ExpectedSteps) == 0 {
		return caseEvidence{}, errors.New("expected steps are empty")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var evidence caseEvidence
	var output bytes.Buffer
	suite := godog.TestSuite{
		ScenarioInitializer: func(sc *godog.ScenarioContext) {
			if cfg.Init != nil {
				cfg.Init(sc)
			}
			sc.Before(func(ctx context.Context, _ *godog.Scenario) (context.Context, error) {
				evidence.ScenarioStarts++
				return ctx, nil
			})
			sc.StepContext().Before(func(ctx context.Context, step *godog.Step) (context.Context, error) {
				var table *godog.Table
				if step != nil && step.Argument != nil && step.Argument.DataTable != nil {
					table = step.Argument.DataTable
				}
				return context.WithValue(ctx, stepTableKey{}, stepTableValue{table: table}), nil
			})
			sc.StepContext().After(func(ctx context.Context, step *godog.Step, status godog.StepResultStatus, err error) (context.Context, error) {
				text := ""
				if step != nil {
					text = step.Text
				}
				evidence.Steps = append(evidence.Steps, stepObservation{Text: text, Status: status, Err: err})
				return ctx, nil
			})
		},
		Options: &godog.Options{
			FeatureContents: []godog.Feature{{Name: cfg.URI, Contents: cfg.Content}},
			Format:          "progress",
			Concurrency:     1,
			Strict:          true,
			NoColors:        true,
			Output:          &output,
			DefaultContext:  ctx,
		},
	}
	status := 0
	withPreservedGodogEnv(func() {
		status = suite.Run()
	})
	if err := evaluateCaseEvidence(cfg, evidence, status); err != nil {
		return evidence, err
	}
	return evidence, nil
}

func evaluateCaseEvidence(cfg caseRunConfig, evidence caseEvidence, exitStatus int) error {
	if len(cfg.ExpectedSteps) == 0 {
		return errors.New("no expected steps were discovered")
	}
	if evidence.ScenarioStarts == 0 {
		return errors.New("no scenario was executed")
	}
	if evidence.ScenarioStarts != 1 {
		return fmt.Errorf("expected exactly one scenario run, got %d", evidence.ScenarioStarts)
	}
	if len(evidence.Steps) != len(cfg.ExpectedSteps) {
		return fmt.Errorf("expected %d executed steps, got %d", len(cfg.ExpectedSteps), len(evidence.Steps))
	}
	for index, expected := range cfg.ExpectedSteps {
		observed := evidence.Steps[index]
		if observed.Text != expected {
			return fmt.Errorf("step %d executed as %q instead of %q", index+1, observed.Text, expected)
		}
		if observed.Status != godog.StepPassed || observed.Err != nil {
			message := fmt.Sprintf("step %d (%s) ended with status %s", index+1, expected, stepStatusLabel(observed.Status))
			if observed.Err != nil {
				message += ": " + sanitizeError(observed.Err)
			}
			return errors.New(message)
		}
	}
	if exitStatus != 0 {
		return fmt.Errorf("GoDog run failed with status %d", exitStatus)
	}
	if cfg.Verified != nil && !cfg.Verified() {
		return errors.New("verification step did not confirm success")
	}
	return nil
}

func stepStatusLabel(status godog.StepResultStatus) string {
	switch status {
	case godog.StepPassed:
		return "passed"
	case godog.StepFailed:
		return "failed"
	case godog.StepSkipped:
		return "skipped"
	case godog.StepUndefined:
		return "undefined"
	case godog.StepPending:
		return "pending"
	case godog.StepAmbiguous:
		return "ambiguous"
	default:
		return "unknown"
	}
}
