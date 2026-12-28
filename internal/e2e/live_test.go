package main

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PeterKopa/ck-train/internal/challenges"
	"github.com/chromedp/chromedp"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type livePlayabilitySetup struct {
	opts            Options
	browserManager  *browserManager
	preparedBrowser *preparedBrowserImage
	examBefore      string
}

func prepareLivePlayability(ctx context.Context, repo string, lookupEnv func(string) (string, bool), deps mainDeps, load liveBrowserLoader, open func(context.Context, targetOptions) (*suiteTarget, error)) (livePlayabilitySetup, error) {
	opts, manager, prepared, err := prepareLiveEnvironment(ctx, repo, lookupEnv, deps, load)
	if err != nil {
		return livePlayabilitySetup{}, fmt.Errorf("prepare live browser environment: %w", err)
	}
	if open == nil {
		open = openTarget
	}
	beforeTarget, err := open(ctx, targetOptions{RepoRoot: repo, ReuseOnly: opts.ReuseOnly})
	if err != nil {
		return livePlayabilitySetup{}, fmt.Errorf("open target before live run: %w", err)
	}
	examBefore, err := liveExamBasicState(ctx, beforeTarget)
	_ = beforeTarget.Close()
	if err != nil {
		return livePlayabilitySetup{}, fmt.Errorf("inspect exam-basic before: %w", err)
	}
	return livePlayabilitySetup{
		opts:            opts,
		browserManager:  manager,
		preparedBrowser: prepared,
		examBefore:      examBefore,
	}, nil
}

func liveSuiteDeps(manager *browserManager) suiteDeps {
	return suiteDeps{startBrowser: manager.Start}
}

func liveReadMaybe(path string) ([]byte, bool, error) {
	content, err := os.ReadFile(path) //nolint:gosec // path is a test-controlled progress/kubeconfig location.
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return content, true, nil
}

func liveCurrentContext() string {
	output, err := exec.Command("kubectl", "config", "current-context").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(output))
}

func liveExamBasicState(ctx context.Context, target *suiteTarget) (string, error) {
	if target == nil || target.Client == nil {
		return "", errors.New("target client unavailable")
	}
	object, err := target.Client.Resource(namespaceGVR).Get(ctx, "exam-basic", metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "absent", nil
	}
	if err != nil {
		return "", err
	}
	return "present:" + string(object.GetUID()), nil
}

func liveAssertArtifacts(t *testing.T, artifacts []string, artifactRoot string) {
	t.Helper()
	required := []string{
		"ready-terminal.png",
		"verified-terminal.png",
		"verified-status.png",
		"verified-results.png",
		"video-frames.zip",
		"verification.json",
		"transcript.txt",
	}
	optional := map[string]bool{
		"ready-status.png":   true,
		"ready-results.png":  true,
		"ready-viewport.png": true,
	}
	allowed := append(append([]string(nil), required...), "ready-status.png", "ready-results.png", "ready-viewport.png")
	found := make(map[string]bool, len(artifacts))
	for _, artifact := range artifacts {
		safe, ok := safePublishedArtifact(artifact, artifactRoot, allowed)
		if !ok {
			t.Fatalf("artifact outside generated allowlist: %q root=%q", artifact, artifactRoot)
		}
		info, err := os.Stat(safe)
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			t.Fatalf("artifact missing or empty: %q err=%v", safe, err)
		}
		content, err := os.ReadFile(safe) //nolint:gosec // path is validated under the test-controlled artifact root.
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(content), "SENTINEL") {
			t.Fatalf("artifact leaked sentinel content: %q", safe)
		}
		base := filepath.Base(safe)
		if !optional[base] && !containsString(required, base) {
			t.Fatalf("unexpected artifact %q in %v", base, artifacts)
		}
		found[base] = true
	}
	for _, name := range required {
		if !found[name] {
			t.Fatalf("required artifact %q missing from %v", name, artifacts)
		}
	}
}

func liveCleanupRetainedNamespaces(t *testing.T, repo string, reuseOnly bool, report Report) {
	t.Helper()
	pending := make([]ExampleReport, 0)
	for _, example := range report.Examples {
		if example.Namespace == "" || example.NamespaceUID == "" {
			continue
		}
		if example.DeletionState == namespaceDeletionConfirmed || example.DeletionState == namespaceDeletionAlreadyAbsent {
			continue
		}
		pending = append(pending, example)
	}
	if len(pending) == 0 {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	target, err := openTarget(cleanupCtx, targetOptions{RepoRoot: repo, ReuseOnly: reuseOnly})
	if err != nil {
		t.Errorf("live cleanup open target: %v", err)
		return
	}
	defer func() {
		if closeErr := target.Close(); closeErr != nil {
			t.Errorf("live cleanup close target: %v", closeErr)
		}
	}()
	for _, example := range pending {
		result := CleanupRecoveryNamespace(cleanupCtx, target.Client, example.Namespace, example.NamespaceUID, 60*time.Second)
		if result.State != namespaceDeletionConfirmed && result.State != namespaceDeletionAlreadyAbsent {
			t.Errorf("live cleanup retained namespace=%s uid=%s state=%s err=%v", example.Namespace, example.NamespaceUID, result.State, result.Err)
			continue
		}
		t.Logf("live cleanup confirmed namespace=%s uid=%s state=%s", example.Namespace, example.NamespaceUID, result.State)
	}
}

func TestDeriveParallelGUIFeaturesFromShippedRecipe(t *testing.T) {
	shippedFeaturesDir := basicWorkloadFeatures(t)
	shippedPath := filepath.Join(shippedFeaturesDir, "playability", "basic-workload.feature")
	shipped, err := os.ReadFile(shippedPath) //nolint:gosec // repository fixture path in test.
	if err != nil {
		t.Fatal(err)
	}
	shippedCases, err := discoverFeatureCases(shippedFeaturesDir)
	if err != nil {
		t.Fatal(err)
	}
	var shippedCLI *caseSpec
	for _, item := range shippedCases {
		if item.Channel == "CLI" {
			shippedCLI = item
			break
		}
	}
	if shippedCLI == nil || len(shippedCLI.CommandRows) < 4 {
		t.Fatalf("shipped CLI recipe unavailable: %+v", shippedCLI)
	}
	temp := t.TempDir()
	for _, name := range []string{"alpha", "beta"} {
		derived, err := deriveLiveParallelGUIRecipe(string(shipped), name)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(derived, "@paired-playability") {
			t.Fatalf("derived feature retained paired tag:\n%s", derived)
		}
		if err := os.WriteFile(filepath.Join(temp, name+".feature"), []byte(derived), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	derivedCases, err := discoverFeatureCasesFromPaths(temp, []string{"."})
	if err != nil {
		t.Fatal(err)
	}
	if len(derivedCases) != 2 {
		t.Fatalf("derived cases=%d want 2", len(derivedCases))
	}
	for _, item := range derivedCases {
		if item.Channel != "GUI" {
			t.Fatalf("derived channel=%q want GUI", item.Channel)
		}
		if len(item.CommandRows) != len(shippedCLI.CommandRows) {
			t.Fatalf("derived commands=%v want derived from %v", item.CommandRows, shippedCLI.CommandRows)
		}
		for index := range item.CommandRows {
			if item.CommandRows[index] != shippedCLI.CommandRows[index] {
				t.Fatalf("derived command %d=%q want %q", index, item.CommandRows[index], shippedCLI.CommandRows[index])
			}
		}
		if len(item.BaselineIDs) != len(shippedCLI.BaselineIDs) || len(item.StepTexts) != len(shippedCLI.StepTexts) {
			t.Fatalf("derived recipe structure differs: %+v", item)
		}
	}
}

func TestLiveGUIEnvironmentUsesPinnedGermanLocale(t *testing.T) {
	const (
		id           = "basic-workload"
		newNamespace = "ck-train-e2e-live-locale"
		expectedURL  = "http://127.0.0.1:8080/challenges/" + id
	)
	if guiLocale != "de" {
		t.Fatalf("pinned GUI locale = %q, want de", guiLocale)
	}
	root := copyShippedChallenge(t, id)
	plan, err := planFixture(fixtureOptions{ChallengesDir: root, ChallengeID: id, Namespace: newNamespace})
	if err != nil {
		t.Fatalf("planFixture: %v", err)
	}
	prepared, err := plan.materialize(filepath.Join(t.TempDir(), "challenges"))
	if err != nil {
		t.Fatalf("materialize: %v", err)
	}
	canonicalChecks := append([]challenges.Check(nil), prepared.Challenge.Spec.Checks...)
	localized := localizedGUIChallenge(prepared.Challenge, guiLocale)
	if localized.Title != prepared.Challenge.Metadata.TitleI18n[guiLocale] {
		t.Fatalf("localized title = %q, want %q", localized.Title, prepared.Challenge.Metadata.TitleI18n[guiLocale])
	}
	if localized.Title == prepared.Challenge.Metadata.Title {
		t.Fatalf("localized title did not override English base %q", localized.Title)
	}
	if localized.Summary != prepared.Challenge.Spec.SummaryI18n[guiLocale] {
		t.Fatalf("localized summary = %q", localized.Summary)
	}
	if !reflect.DeepEqual(localized.Instructions, prepared.Challenge.Spec.InstructionsI18n[guiLocale]) {
		t.Fatalf("localized instructions = %#v", localized.Instructions)
	}
	if reflect.DeepEqual(localized.Instructions, prepared.Challenge.Spec.Instructions) {
		t.Fatalf("localized instructions did not override differing English-derived base %#v", prepared.Challenge.Spec.Instructions)
	}
	if localized.Summary == prepared.Challenge.Spec.SummaryI18n["en"] {
		t.Fatalf("localized summary did not override English entry %q", localized.Summary)
	}
	if len(localized.HintTitles) != len(prepared.Challenge.Spec.Hints) {
		t.Fatalf("localized hint count = %d, want %d", len(localized.HintTitles), len(prepared.Challenge.Spec.Hints))
	}
	for index, hint := range prepared.Challenge.Spec.Hints {
		if localized.HintTitles[index] != hint.TitleI18n[guiLocale] {
			t.Errorf("localized hint %d title = %q, want %q", index, localized.HintTitles[index], hint.TitleI18n[guiLocale])
		}
	}
	for index, check := range prepared.Challenge.Spec.Checks {
		if localized.Checks[index].Message != check.MessageI18n[guiLocale] {
			t.Errorf("localized check %d message = %q, want %q", index, localized.Checks[index].Message, check.MessageI18n[guiLocale])
		}
		if localized.Checks[index].Resource != check.Resource {
			t.Errorf("localized check %d resource = %+v, want %+v", index, localized.Checks[index].Resource, check.Resource)
		}
	}
	if !reflect.DeepEqual(prepared.Challenge.Spec.Checks, canonicalChecks) {
		t.Fatalf("canonical materialized checks were modified: %#v", prepared.Challenge.Spec.Checks)
	}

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
		localized.Title,
		localized.Summary,
		localized.Instructions[0],
		localized.HintTitles[0],
		localized.Checks[0].Message,
		"Namespace/" + newNamespace + " fehlt",
	} {
		guard.ObserveVisibleLine(line)
	}
	if !guard.Eligible() {
		t.Fatalf("expected shipped German fixture text eligible: %s", guard.Reason())
	}
	rejected := buildMediaGuard(expectedURL, env)
	rejected.ObserveNavigation(expectedURL, 200)
	rejected.ObserveVisibleLine(localized.Title)
	rejected.ObserveVisibleLine(prepared.Challenge.Metadata.Title)
	if rejected.Eligible() || rejected.Reason() != "unknown_visible_text" {
		t.Fatalf("English-only title not rejected: eligible=%v reason=%q", rejected.Eligible(), rejected.Reason())
	}
}

func TestDirectLiveGUIEnvironmentUsesGermanMapForBrokenDeployment(t *testing.T) {
	const (
		id           = "broken-deployment"
		newNamespace = "ck-train-e2e-live-broken-de"
		expectedURL  = "http://127.0.0.1:8080/challenges/" + id
	)
	root := t.TempDir()
	source := filepath.Join(repoRootForTest(t), "challenges", id)
	if err := copyChallengeTree(source, filepath.Join(root, id)); err != nil {
		t.Fatal(err)
	}
	plan, err := planFixture(fixtureOptions{ChallengesDir: root, ChallengeID: id, Namespace: newNamespace})
	if err != nil {
		t.Fatalf("planFixture: %v", err)
	}
	prepared, err := plan.materialize(filepath.Join(t.TempDir(), "challenges"))
	if err != nil {
		t.Fatalf("materialize: %v", err)
	}
	localized := localizedGUIChallenge(prepared.Challenge, guiLocale)
	if localized.Title != prepared.Challenge.Metadata.TitleI18n[guiLocale] || localized.Title == prepared.Challenge.Metadata.TitleI18n["en"] {
		t.Fatalf("localized title = %q, want German map", localized.Title)
	}
	if localized.Summary != prepared.Challenge.Spec.SummaryI18n[guiLocale] || localized.Summary == prepared.Challenge.Spec.SummaryI18n["en"] {
		t.Fatalf("localized summary = %q, want German map", localized.Summary)
	}
	if !reflect.DeepEqual(localized.Instructions, prepared.Challenge.Spec.InstructionsI18n[guiLocale]) ||
		reflect.DeepEqual(localized.Instructions, prepared.Challenge.Spec.InstructionsI18n["en"]) {
		t.Fatalf("localized instructions = %#v, want German map", localized.Instructions)
	}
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
		localized.Title,
		localized.Summary,
		localized.Instructions[0],
		localized.HintTitles[0],
		localized.Checks[0].Message,
		"Deployment/portal fehlt",
	} {
		guard.ObserveVisibleLine(line)
	}
	if !guard.Eligible() {
		t.Fatalf("expected broken-deployment German map text eligible: %s", guard.Reason())
	}
	rejected := buildMediaGuard(expectedURL, env)
	rejected.ObserveNavigation(expectedURL, 200)
	rejected.ObserveVisibleLine(localized.Title)
	rejected.ObserveVisibleLine(prepared.Challenge.Spec.SummaryI18n["en"])
	if rejected.Eligible() || rejected.Reason() != "unknown_visible_text" {
		t.Fatalf("English summary not rejected: eligible=%v reason=%q", rejected.Eligible(), rejected.Reason())
	}
}

type recordingTestChannel struct{}

func (recordingTestChannel) Start(context.Context, channelEnv) error { return nil }
func (recordingTestChannel) Execute(context.Context, channelEnv, command) error {
	return nil
}
func (recordingTestChannel) Verify(context.Context, channelEnv) (channelVerifyResponse, error) {
	return channelVerifyResponse{}, nil
}
func (recordingTestChannel) Close(context.Context) error { return nil }

func TestExecuteExamplePassesLocalizedTextOnlyToGUIChannel(t *testing.T) {
	const (
		id           = "inline-hints"
		newNamespace = "ck-train-e2e-suite-locale"
	)
	root := t.TempDir()
	writeFixtureChallenge(t, root, id, multilingualGUITestFiles(id)("exam-basic"))
	plan, err := planFixture(fixtureOptions{ChallengesDir: root, ChallengeID: id, Namespace: newNamespace})
	if err != nil {
		t.Fatalf("planFixture: %v", err)
	}
	prepared, err := plan.materialize(filepath.Join(t.TempDir(), "challenges"))
	if err != nil {
		t.Fatalf("materialize: %v", err)
	}
	canonical := prepared.Challenge
	localized := localizedGUIChallenge(canonical, guiLocale)
	opts := Options{Screenshots: captureOff, Video: captureOff}
	nsClient := &fakeNamespaceClient{
		create: func(context.Context, *unstructured.Unstructured, metav1.CreateOptions) (*unstructured.Unstructured, error) {
			return nil, errors.New("stop after channel setup")
		},
	}
	for _, tc := range []struct {
		channel   string
		wantTitle string
		wantText  func(channelEnv) bool
	}{
		{
			channel:   "CLI",
			wantTitle: canonical.Metadata.Title,
			wantText: func(env channelEnv) bool {
				return env.ChallengeSummary == canonical.Spec.Summary &&
					reflect.DeepEqual(env.Instructions, canonical.Spec.Instructions) &&
					reflect.DeepEqual(env.HintTitles, hintTitles(canonical)) &&
					reflect.DeepEqual(env.ExpectedChecks, canonical.Spec.Checks)
			},
		},
		{
			channel:   "GUI",
			wantTitle: localized.Title,
			wantText: func(env channelEnv) bool {
				return env.ChallengeSummary == localized.Summary &&
					reflect.DeepEqual(env.Instructions, localized.Instructions) &&
					reflect.DeepEqual(env.HintTitles, localized.HintTitles) &&
					reflect.DeepEqual(env.ExpectedChecks, localized.Checks)
			},
		},
	} {
		t.Run(tc.channel, func(t *testing.T) {
			var captured channelEnv
			deps := suiteDeps{
				channels: map[string]channelFactory{
					tc.channel: func(env channelEnv) (channel, error) {
						captured = env
						return recordingTestChannel{}, nil
					},
				},
			}
			_ = executeExample(t.Context(), opts, deps, nil, nsClient, nil, &caseSpec{
				Channel:        tc.channel,
				ChallengeID:    id,
				Namespace:      newNamespace,
				Plan:           plan,
				ExpectedChecks: append([]challenges.Check(nil), canonical.Spec.Checks...),
			})
			if captured.ChallengeTitle != tc.wantTitle {
				t.Fatalf("channel %s title = %q, want %q", tc.channel, captured.ChallengeTitle, tc.wantTitle)
			}
			if !tc.wantText(captured) {
				t.Fatalf("channel %s environment text does not match %s expectations: %+v", tc.channel, tc.channel, captured)
			}
		})
	}
}

func TestLivePlayability(t *testing.T) {
	if os.Getenv("CKTRAIN_E2E_LIVE") != "1" {
		t.Skip("set CKTRAIN_E2E_LIVE=1 to run live cluster/browser playability evidence")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	repo := repoRootForTest(t)
	progressPath := filepath.Join(repo, ".ck-train-progress.json")
	progressBefore, progressExisted, err := liveReadMaybe(progressPath)
	if err != nil {
		t.Fatal(err)
	}
	kubeconfigPath := os.Getenv("KUBECONFIG")
	if kubeconfigPath == "" {
		if home, err := os.UserHomeDir(); err == nil {
			kubeconfigPath = filepath.Join(home, ".kube", "config")
		}
	}
	kubeconfigBefore, kubeconfigExisted, err := liveReadMaybe(kubeconfigPath)
	if err != nil {
		t.Fatal(err)
	}
	contextBefore := liveCurrentContext()
	setup, err := prepareLivePlayability(ctx, repo, os.LookupEnv, mainDeps{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	opts, browserManager, preparedBrowser := setup.opts, setup.browserManager, setup.preparedBrowser
	reuseOnly := opts.ReuseOnly

	registry, err := challenges.LoadDir(filepath.Join(repo, "challenges"))
	if err != nil {
		t.Fatal(err)
	}
	challenge, ok := registry.Get("basic-workload")
	if !ok {
		t.Fatal("basic-workload challenge missing")
	}
	if len(challenge.Spec.Checks) != 9 {
		t.Fatalf("basic-workload checks=%d want 9", len(challenge.Spec.Checks))
	}
	// This evidence run checks the nine basic-workload checks and namespace reuse.
	// make test-e2e runs the entire catalogue.
	featuresDir := basicWorkloadFeatures(t)
	shippedCases, err := discoverFeatureCasesFromPaths(featuresDir, []string{"."})
	if err != nil {
		t.Fatal(err)
	}
	var cliCase *caseSpec
	for _, item := range shippedCases {
		if item.Channel == "CLI" {
			cliCase = item
			break
		}
	}
	if cliCase == nil || len(cliCase.BaselineIDs) != 1 {
		t.Fatalf("shipped feature baseline table not 1/9: %+v", cliCase)
	}
	baselineID := cliCase.BaselineIDs[0]
	baselineKnown := false
	for _, check := range challenge.Spec.Checks {
		if check.ID == baselineID {
			baselineKnown = true
			break
		}
	}
	if !baselineKnown {
		t.Fatalf("baseline check id %q not in challenge checks", baselineID)
	}

	examBefore := setup.examBefore

	// This evidence harness performs two complete suite invocations (capture on
	// then off) plus extra probes; it is distinct from one `make test-e2e` run.
	var reports [2]Report
	var durations [2]time.Duration
	for run := 1; run <= 2; run++ {
		screenshots := captureOff
		video := captureOff
		if run == 1 {
			screenshots = captureAlways
			video = captureAlways
		}
		runOpts := Options{
			RepoRoot:           repo,
			FeaturesDir:        featuresDir,
			ChallengesDir:      filepath.Join(repo, "challenges"),
			ArtifactDir:        filepath.Join(t.TempDir(), fmt.Sprintf("artifacts-%d", run)),
			BrowserImageTag:    browserManager.imageTag,
			ReuseOnly:          reuseOnly,
			Concurrency:        1,
			BrowserConcurrency: 1,
			Screenshots:        screenshots,
			Video:              video,
			preparedBrowser:    preparedBrowser,
		}
		runStart := time.Now()
		report, err := runSuite(ctx, runOpts, liveSuiteDeps(browserManager))
		durations[run-1] = time.Since(runStart)
		liveCleanupRetainedNamespaces(t, repo, reuseOnly, report)
		if err != nil {
			t.Fatalf("live run %d failed: %v report=%+v", run, err, report)
		}
		if !report.Passed || len(report.Examples) != 2 {
			t.Fatalf("live run %d report=%+v", run, report)
		}
		cliExample, guiExample := report.Examples[0], report.Examples[1]
		if cliExample.Channel != "CLI" || guiExample.Channel != "GUI" {
			t.Fatalf("live run %d channel order=%s,%s", run, cliExample.Channel, guiExample.Channel)
		}
		if !cliExample.Passed || !guiExample.Passed {
			t.Fatalf("live run %d examples failed: %+v", run, report.Examples)
		}
		if cliExample.Namespace != guiExample.Namespace {
			t.Fatalf("live run %d default channels used different namespaces: %q %q", run, cliExample.Namespace, guiExample.Namespace)
		}
		if cliExample.NamespaceUID == "" || guiExample.NamespaceUID == "" || cliExample.NamespaceUID == guiExample.NamespaceUID {
			t.Fatalf("live run %d namespace UID recreation missing: %q -> %q", run, cliExample.NamespaceUID, guiExample.NamespaceUID)
		}
		for _, example := range report.Examples {
			if example.DeletionState != namespaceDeletionConfirmed || !example.DeletionAccepted {
				t.Fatalf("live run %d deletion not confirmed: %+v", run, example)
			}
		}
		if reuseOnly {
			if report.Cluster.Ownership != ownershipReused {
				t.Fatalf("live reuse run %d did not reuse target: ownership=%q", run, report.Cluster.Ownership)
			}
		} else if report.Cluster.Ownership != ownershipReused && report.Cluster.Ownership != ownershipCreated {
			t.Fatalf("live run %d ownership=%q", run, report.Cluster.Ownership)
		}
		if !strings.Contains(report.Cluster.ManualDeleteHint, "kind delete cluster --name") {
			t.Fatalf("live run %d manual hint missing: %q", run, report.Cluster.ManualDeleteHint)
		}
		reports[run-1] = report
		t.Logf("live run %d ok: duration=%s cluster=%s context=%s ownership=%s namespace=%s UID=%s->%s baseline=1/9 final=9/9",
			run, durations[run-1], report.Cluster.Name, report.Cluster.Context, report.Cluster.Ownership, cliExample.Namespace, cliExample.NamespaceUID, guiExample.NamespaceUID)
		if run == 1 {
			t.Logf("live run 1 GUI artifacts=%v captureErrors=%v", guiExample.Artifacts, guiExample.CaptureErrors)
			if len(guiExample.CaptureErrors) != 0 {
				t.Fatalf("live run 1 capture errors: %v", guiExample.CaptureErrors)
			}
			liveAssertArtifacts(t, guiExample.Artifacts, runOpts.ArtifactDir)
		} else if len(guiExample.Artifacts) != 0 || len(guiExample.CaptureErrors) != 0 {
			t.Fatalf("live run 2 capture disabled but artifacts/errors present: artifacts=%v errors=%v", guiExample.Artifacts, guiExample.CaptureErrors)
		}
	}
	if reports[0].Cluster.Name != reports[1].Cluster.Name || reports[0].Cluster.Context != reports[1].Cluster.Context || reports[0].Cluster.Ownership != reports[1].Cluster.Ownership {
		t.Fatalf("live runs did not target the same cluster/context/ownership: run1=%+v run2=%+v", reports[0].Cluster, reports[1].Cluster)
	}
	if reports[0].Examples[0].Namespace == reports[1].Examples[0].Namespace {
		t.Fatalf("live runs reused the same namespace: %q", reports[0].Examples[0].Namespace)
	}
	t.Logf("live timing comparison: capture-enabled=%s capture-disabled=%s", durations[0], durations[1])

	// Developer kubeconfig/context and normal progress remain untouched.
	if kubeconfigExisted {
		after, existed, err := liveReadMaybe(kubeconfigPath)
		if err != nil {
			t.Fatal(err)
		}
		if !existed || string(after) != string(kubeconfigBefore) {
			t.Fatalf("developer kubeconfig changed during live runs")
		}
	}
	if contextBefore != "" {
		if after := liveCurrentContext(); after != contextBefore {
			t.Fatalf("developer context changed: %q -> %q", contextBefore, after)
		}
	}
	progressAfter, progressStillExists, err := liveReadMaybe(progressPath)
	if err != nil {
		t.Fatal(err)
	}
	if progressExisted != progressStillExists || (progressExisted && string(progressAfter) != string(progressBefore)) {
		t.Fatalf("normal progress file changed during live runs")
	}

	afterTarget, err := openTarget(ctx, targetOptions{RepoRoot: repo, ReuseOnly: reuseOnly})
	if err != nil {
		t.Fatalf("open target after live run: %v", err)
	}
	defer func() {
		closeErr := afterTarget.Close()
		if closeErr != nil {
			t.Errorf("close after target: %v", closeErr)
		}
	}()
	examAfter, err := liveExamBasicState(ctx, afterTarget)
	if err != nil {
		t.Fatalf("inspect exam-basic after: %v", err)
	}
	if examAfter != examBefore {
		t.Fatalf("exam-basic namespace changed: %q -> %q", examBefore, examAfter)
	}

	// Independently inspect the live workload shape produced by the learner recipe.
	liveInspectWorkload(t, ctx, repo, afterTarget, cliCase)

	// Real xterm non-zero failure and disconnect evidence.
	liveNonZeroGUIFailureEvidence(t, ctx, repo, browserManager, preparedBrowser, reuseOnly)

	// Parallel browser/channel capture evidence stays in its own artifact tree.
	liveParallelCaptureEvidence(t, ctx, repo, featuresDir, browserManager, preparedBrowser, reuseOnly)
}

func liveInspectWorkload(t *testing.T, ctx context.Context, repo string, target *suiteTarget, cliCase *caseSpec) {
	t.Helper()
	if cliCase == nil {
		t.Fatal("CLI feature case missing for learner recipe inspection")
	}
	namespace := fmt.Sprintf("ck-train-e2e-live-inspect-%d", time.Now().UnixNano()%1000000)
	plan, err := planFixture(fixtureOptions{
		ChallengesDir: filepath.Join(repo, "challenges"),
		ChallengeID:   "basic-workload",
		Namespace:     namespace,
	})
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := plan.materialize(filepath.Join(t.TempDir(), "challenges"))
	if err != nil {
		t.Fatal(err)
	}
	nsClient := newDynamicNamespaceClient(target.Client)
	owner, err := createOwnedNamespace(ctx, nsClient, prepared.NamespaceObject)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		result := deleteOwnedNamespace(nsClient, owner, namespaceCleanupOptions{Timeout: 90 * time.Second, PollInterval: 200 * time.Millisecond})
		if result.State != namespaceDeletionConfirmed && result.State != namespaceDeletionAlreadyAbsent {
			t.Errorf("live inspect namespace cleanup failed: %+v", result)
		}
	}()
	commands, err := validateCommandTable(cliCase.CommandRows, namespace)
	if err != nil {
		t.Fatal(err)
	}
	cliAdapter := newCLIChannel(cliChannelOptions{})
	cliEnv := channelEnv{
		Channel:        "CLI",
		Namespace:      namespace,
		KubeconfigPath: target.Snapshot.KubeconfigPath,
	}
	for _, command := range commands {
		if err := cliAdapter.Execute(ctx, cliEnv, command); err != nil {
			t.Fatalf("execute learner recipe command %q: %v", command.ExpandedText, err)
		}
	}
	deployment, err := target.Client.Resource(schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}).
		Namespace(namespace).Get(ctx, "web", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get live deployment: %v", err)
	}
	containers, ok, err := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "containers")
	if err != nil || !ok || len(containers) == 0 {
		t.Fatalf("live deployment containers missing: ok=%v err=%v", ok, err)
	}
	foundContainer := false
	for _, raw := range containers {
		container, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if container["name"] != "web" {
			continue
		}
		foundContainer = true
		ports, ok, err := unstructured.NestedSlice(container, "ports")
		if err != nil || !ok {
			t.Fatalf("live container ports missing: ok=%v err=%v", ok, err)
		}
		foundPort := false
		for _, rawPort := range ports {
			port, ok := rawPort.(map[string]any)
			if ok && port["containerPort"] == int64(80) {
				foundPort = true
			}
		}
		if !foundPort {
			t.Fatalf("live container web does not expose containerPort 80: %+v", ports)
		}
	}
	if !foundContainer {
		t.Fatalf("live deployment has no container named web: %+v", containers)
	}
	service, err := target.Client.Resource(schema.GroupVersionResource{Version: "v1", Resource: "services"}).
		Namespace(namespace).Get(ctx, "web", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get live service: %v", err)
	}
	serviceType, _, _ := unstructured.NestedString(service.Object, "spec", "type")
	if serviceType != "ClusterIP" {
		t.Fatalf("live service type=%q want ClusterIP", serviceType)
	}
	selector, ok, err := unstructured.NestedStringMap(service.Object, "spec", "selector")
	if err != nil || !ok || selector["app"] != "web" {
		t.Fatalf("live service selector=%v ok=%v err=%v", selector, ok, err)
	}
	t.Logf("live learner-recipe workload inspection ok: container web port 80, ClusterIP service selector app=web")
}

func liveNonZeroGUIFailureEvidence(t *testing.T, ctx context.Context, repo string, browserManager *browserManager, prepared *preparedBrowserImage, reuseOnly bool) {
	t.Helper()
	target, err := openTarget(ctx, targetOptions{RepoRoot: repo, ReuseOnly: reuseOnly})
	if err != nil {
		t.Fatalf("open target for nonzero probe: %v", err)
	}
	defer func() {
		if closeErr := target.Close(); closeErr != nil {
			t.Errorf("close nonzero probe target: %v", closeErr)
		}
	}()
	restore, err := pinSuiteEnvironment(defaultEnvOps(), target.Snapshot.KubeconfigPath, target.ClusterName)
	if err != nil {
		t.Fatalf("pin env for nonzero probe: %v", err)
	}
	defer func() {
		if restoreErr := restore.restore(); restoreErr != nil {
			t.Errorf("restore nonzero probe environment: %v", restoreErr)
		}
	}()
	namespace := fmt.Sprintf("ck-train-e2e-live-fail-%d", time.Now().UnixNano()%1000000)
	plan, err := planFixture(fixtureOptions{
		ChallengesDir: filepath.Join(repo, "challenges"),
		ChallengeID:   "basic-workload",
		Namespace:     namespace,
	})
	if err != nil {
		t.Fatal(err)
	}
	nsClient := newDynamicNamespaceClient(target.Client)
	fixture, err := newExampleFixture(exampleFixtureConfig{
		Plan:            plan,
		NamespaceClient: nsClient,
		RuntimeParent:   t.TempDir(),
		Cleanup:         namespaceCleanupOptions{Timeout: 90 * time.Second, PollInterval: 200 * time.Millisecond},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if closeErr := fixture.Close(); closeErr != nil {
			t.Errorf("close nonzero probe fixture: %v", closeErr)
		}
	}()
	if _, err := fixture.CreateNamespace(ctx); err != nil {
		t.Fatal(err)
	}
	cleanupNamespace := true
	defer func() {
		if cleanupNamespace {
			_ = fixture.DeleteNamespace()
		}
	}()
	shared, err := browserManager.Start(ctx, prepared)
	if err != nil {
		t.Fatalf("start shared browser for nonzero probe: %v", err)
	}
	defer func() {
		if closeErr := shared.Close(); closeErr != nil {
			t.Errorf("close shared browser for nonzero probe: %v", closeErr)
		}
	}()
	localized := localizedGUIChallenge(fixture.Prepared.Challenge, guiLocale)
	env := channelEnv{
		Channel:          "GUI",
		BaseURL:          fixture.BaseURL,
		Origin:           fixture.Origin,
		ChallengeID:      "basic-workload",
		Namespace:        namespace,
		KubeconfigPath:   target.Snapshot.KubeconfigPath,
		Browser:          shared,
		RuntimeDir:       fixture.RuntimeDir,
		ArtifactDir:      t.TempDir(),
		Screenshots:      captureOff,
		Video:            captureOff,
		ExpectedChecks:   localized.Checks,
		ChallengeTitle:   localized.Title,
		ChallengeSummary: localized.Summary,
		Instructions:     localized.Instructions,
		HintTitles:       localized.HintTitles,
		CaptureLimits:    defaultCaptureLimits(),
		MediaBudget:      newSuiteMediaBudget(defaultCaptureLimits().SuiteMediaBudget),
	}
	adapter := newGUIChannel(guiChannelOptions{})
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := adapter.Close(closeCtx); err != nil {
			t.Errorf("close nonzero GUI adapter: %v", err)
		}
	}()
	if err := adapter.Start(ctx, env); err != nil {
		t.Fatalf("start live GUI nonzero probe: %v", err)
	}
	rows := []string{
		"command",
		`kubectl patch deployment missing -n {{namespace}} --type=json -p='[{"op":"replace","path":"/spec/replicas","value":2}]'`,
	}
	commands, err := validateCommandTable(rows, namespace)
	if err != nil {
		t.Fatal(err)
	}
	execErr := adapter.Execute(ctx, env, commands[0])
	if execErr == nil || !strings.Contains(execErr.Error(), "gui_command_failed") {
		t.Fatalf("expected live xterm non-zero failure evidence, got %v", execErr)
	}
	t.Logf("live GUI non-zero evidence: %v", execErr)

	closeCtx, cancelClose := adapter.operationContext(ctx, guiVerifyTimeout)
	closed, err := evalGUIValue[bool](closeCtx, `(() => {
		if (typeof socket !== 'undefined' && socket) {
			socket.close();
			return true;
		}
		return false;
	})()`)
	cancelClose()
	if err != nil || !closed {
		t.Fatalf("close live GUI WebSocket: closed=%v err=%v", closed, err)
	}
	disconnectDeadline := time.Now().Add(5 * time.Second)
	for adapter.observer.TerminalIntegrityError() == nil && time.Now().Before(disconnectDeadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if adapter.observer.TerminalIntegrityError() == nil {
		t.Fatal("live GUI WebSocket disconnect was not observed")
	}
	disconnectCtx, cancelDisconnect := context.WithTimeout(ctx, 5*time.Second)
	_, disconnectErr := adapter.Verify(disconnectCtx, env)
	cancelDisconnect()
	if disconnectErr == nil || !strings.Contains(disconnectErr.Error(), "terminal_disconnected") {
		t.Fatalf("expected live GUI disconnect failure evidence, got %v", disconnectErr)
	}
	t.Logf("live GUI disconnect evidence: %v", disconnectErr)

	if err := adapter.StopCapture(ctx, captureOutcome{Passed: false}); err != nil {
		t.Logf("nonzero probe capture stop error: %v", err)
	}
	_ = adapter.PublishCapture(captureOutcome{Passed: false})
	deletion := fixture.DeleteNamespace()
	if deletion.State != namespaceDeletionConfirmed && deletion.State != namespaceDeletionAlreadyAbsent {
		t.Fatalf("nonzero probe namespace cleanup failed: %+v", deletion)
	}
	cleanupNamespace = false
}

type liveParallelIsolationState struct {
	mu              sync.Mutex
	ready           atomic.Int32
	markerReady     chan struct{}
	labels          map[string]string
	identities      map[string]string
	contextID       map[string]string
	targetID        map[string]string
	markers         map[string]string
	errors          []string
	markerBarrierOK bool
}

func newLiveParallelIsolationState() *liveParallelIsolationState {
	return &liveParallelIsolationState{
		markerReady: make(chan struct{}),
		labels:      make(map[string]string),
		identities:  make(map[string]string),
		contextID:   make(map[string]string),
		targetID:    make(map[string]string),
		markers:     make(map[string]string),
	}
}

func (s *liveParallelIsolationState) recordError(message string) {
	s.mu.Lock()
	s.errors = append(s.errors, message)
	s.mu.Unlock()
}

func (s *liveParallelIsolationState) recordIdentity(label, marker, contextID, targetID string) {
	s.mu.Lock()
	s.labels[label] = label
	s.markers[label] = marker
	s.contextID[label] = contextID
	s.targetID[label] = targetID
	s.identities[label] = contextID + "/" + targetID
	s.mu.Unlock()
}

func (s *liveParallelIsolationState) validate() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.errors) > 0 {
		return errors.New(strings.Join(s.errors, "; "))
	}
	if len(s.labels) != 2 || len(s.identities) != 2 || len(s.markers) != 2 {
		return errors.New("parallel browser isolation did not record both contexts")
	}
	seenContexts := map[string]bool{}
	seenTargets := map[string]bool{}
	seenMarkers := map[string]bool{}
	seenIdentities := map[string]bool{}
	for label := range s.labels {
		if s.contextID[label] == "" || s.targetID[label] == "" || s.markers[label] == "" {
			return fmt.Errorf("parallel browser context %s identity/marker incomplete", label)
		}
		if seenContexts[s.contextID[label]] || seenTargets[s.targetID[label]] || seenMarkers[s.markers[label]] || seenIdentities[s.identities[label]] {
			return fmt.Errorf("parallel browser contexts collided: identities=%v markers=%v", s.identities, s.markers)
		}
		seenContexts[s.contextID[label]] = true
		seenTargets[s.targetID[label]] = true
		seenMarkers[s.markers[label]] = true
		seenIdentities[s.identities[label]] = true
	}
	s.markerBarrierOK = true
	return nil
}

func (s *liveParallelIsolationState) summary() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	parts := make([]string, 0, len(s.labels))
	for _, label := range []string{"1", "2"} {
		if _, ok := s.labels[label]; !ok {
			continue
		}
		parts = append(parts, fmt.Sprintf("ctx%s=%s marker=%s", label, s.identities[label], s.markers[label]))
	}
	return strings.Join(parts, " ")
}

func (s *liveParallelIsolationState) validateMarkersInSnapshots(channel *liveOverlapChannel, snapshot terminalSnapshot) error {
	if err := s.validate(); err != nil {
		return err
	}
	if !snapshot.HasExactMarker(channel.marker) {
		return fmt.Errorf("own terminal marker %q missing from context %s", channel.marker, channel.label)
	}
	if snapshot.HasExactMarker(channel.peerMarker) {
		return fmt.Errorf("peer terminal marker %q leaked into context %s", channel.peerMarker, channel.label)
	}
	return nil
}

type liveOverlapChannel struct {
	*guiChannel
	barrier         *chan struct{}
	peerError       <-chan error
	failed          chan<- error
	failOnce        *sync.Once
	started         *atomic.Int32
	active          *atomic.Int32
	max             *atomic.Int32
	waitPeerClosed  <-chan struct{}
	signalPeerClose func()
	peerSurvived    *atomic.Bool
	closeOnce       sync.Once
	label           string
	marker          string
	peerMarker      string
	isolation       *liveParallelIsolationState
}

func (c *liveOverlapChannel) waitForPeerClose(ctx context.Context) error {
	if c.waitPeerClosed == nil {
		return nil
	}
	timer := time.NewTimer(90 * time.Second)
	defer timer.Stop()
	select {
	case <-c.waitPeerClosed:
		if c.peerSurvived != nil {
			c.peerSurvived.Store(true)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return errors.New("parallel peer context did not close in time")
	}
}

func (c *liveOverlapChannel) Execute(ctx context.Context, env channelEnv, cmd command) error {
	if err := c.waitForPeerClose(ctx); err != nil {
		return err
	}
	return c.guiChannel.Execute(ctx, env, cmd)
}

func (c *liveOverlapChannel) Verify(ctx context.Context, env channelEnv) (channelVerifyResponse, error) {
	if err := c.waitForPeerClose(ctx); err != nil {
		return channelVerifyResponse{}, err
	}
	return c.guiChannel.Verify(ctx, env)
}

func (c *liveOverlapChannel) Start(ctx context.Context, env channelEnv) error {
	if err := c.guiChannel.Start(ctx, env); err != nil {
		c.failOnce.Do(func() { c.failed <- err })
		_ = c.guiChannel.Close(context.Background())
		return err
	}
	current := c.active.Add(1)
	for {
		previous := c.max.Load()
		if current <= previous || c.max.CompareAndSwap(previous, current) {
			break
		}
	}
	if c.started.Add(1) == 2 {
		close(*c.barrier)
	}
	timer := time.NewTimer(90 * time.Second)
	defer timer.Stop()
	select {
	case <-*c.barrier:
	case err := <-c.peerError:
		_ = c.Close(context.Background())
		if err == nil {
			err = errors.New("parallel peer start failed")
		}
		return err
	case <-timer.C:
		_ = c.Close(context.Background())
		return errors.New("parallel start barrier timeout")
	case <-ctx.Done():
		_ = c.Close(context.Background())
		return ctx.Err()
	}
	if err := c.verifyIsolation(ctx, env); err != nil {
		c.failOnce.Do(func() { c.failed <- err })
		_ = c.Close(context.Background())
		return err
	}
	return nil
}

func (c *liveOverlapChannel) verifyIsolation(ctx context.Context, env channelEnv) (err error) {
	if c.isolation == nil || c.marker == "" || c.peerMarker == "" || c.label == "" {
		return nil
	}
	signaled := false
	signalReady := func() {
		if signaled {
			return
		}
		signaled = true
		if c.isolation.ready.Add(1) == 2 {
			close(c.isolation.markerReady)
		}
	}
	defer func() {
		if err != nil {
			c.isolation.recordError(err.Error())
		}
		signalReady()
	}()
	chromeCtx := chromedp.FromContext(c.channelCtx)
	if chromeCtx == nil || chromeCtx.Target == nil || chromeCtx.BrowserContextID == "" || chromeCtx.Target.TargetID == "" {
		return fmt.Errorf("context %s browser identity unavailable", c.label)
	}
	c.isolation.recordIdentity(c.label, c.marker, string(chromeCtx.BrowserContextID), string(chromeCtx.Target.TargetID))
	if c.guard != nil {
		c.guard.AllowLine(c.marker)
	}
	if err := c.guiChannel.Execute(ctx, env, command{ExpandedText: "echo " + c.marker}); err != nil {
		return fmt.Errorf("context %s marker write failed: %w", c.label, err)
	}
	expression := fmt.Sprintf(`(() => { localStorage.setItem('ck-train-parallel-probe', %q); return localStorage.getItem('ck-train-parallel-probe'); })()`, c.marker)
	evalCtx, cancelEval := c.probeContext(ctx)
	stored, err := evalGUIValue[string](evalCtx, expression)
	cancelEval()
	if err != nil || stored != c.marker {
		return fmt.Errorf("context %s storage marker write failed: stored=%q err=%v", c.label, stored, err)
	}
	signalReady()
	markerTimer := time.NewTimer(90 * time.Second)
	defer markerTimer.Stop()
	select {
	case <-c.isolation.markerReady:
	case <-ctx.Done():
		return ctx.Err()
	case <-markerTimer.C:
		return errors.New("parallel marker barrier timeout")
	}
	if err := c.isolation.validate(); err != nil {
		return err
	}
	snapshotCtx, cancelSnapshot := c.probeContext(ctx)
	snapshot, err := readTerminalSnapshot(snapshotCtx)
	cancelSnapshot()
	if err != nil {
		return fmt.Errorf("context %s terminal snapshot failed: %w", c.label, err)
	}
	if err := c.isolation.validateMarkersInSnapshots(c, snapshot); err != nil {
		return err
	}
	finalCtx, cancelFinal := c.probeContext(ctx)
	stored, err = evalGUIValue[string](finalCtx, `localStorage.getItem('ck-train-parallel-probe')`)
	cancelFinal()
	if err != nil || stored != c.marker {
		return fmt.Errorf("context %s storage marker crossed or changed: stored=%q err=%v", c.label, stored, err)
	}
	return nil
}

func (c *liveOverlapChannel) probeContext(parent context.Context) (context.Context, context.CancelFunc) {
	if c.guiChannel != nil {
		return c.operationContext(parent, guiVerifyTimeout)
	}
	return context.WithTimeout(parent, guiVerifyTimeout)
}

func (c *liveOverlapChannel) Close(ctx context.Context) error {
	var err error
	c.closeOnce.Do(func() {
		c.active.Add(-1)
		err = c.guiChannel.Close(ctx)
		if c.signalPeerClose != nil {
			c.signalPeerClose()
		}
	})
	return err
}

func parseGherkinRow(row string) []string {
	trimmed := strings.TrimSpace(row)
	trimmed = strings.TrimPrefix(trimmed, "|")
	trimmed = strings.TrimSuffix(trimmed, "|")
	parts := strings.Split(trimmed, "|")
	cells := make([]string, len(parts))
	for index, part := range parts {
		cells[index] = strings.TrimSpace(part)
	}
	return cells
}

func deriveLiveParallelGUIRecipe(shipped, name string) (string, error) {
	normalized := strings.ReplaceAll(shipped, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	out := make([]string, 0, len(lines))
	featureRenamed := false
	examplesIndex := -1
	headerWritten := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "@paired-playability") {
			continue
		}
		if examplesIndex < 0 && strings.HasPrefix(trimmed, "Examples:") {
			examplesIndex = len(out)
			out = append(out, line)
			continue
		}
		if examplesIndex >= 0 {
			if strings.HasPrefix(trimmed, "|") {
				if headerWritten {
					continue
				}
				cells := parseGherkinRow(trimmed)
				channelIndex := -1
				for index, cell := range cells {
					if cell == "channel" {
						channelIndex = index
						break
					}
				}
				if channelIndex < 0 {
					return "", errors.New("shipped recipe Examples table has no channel column")
				}
				out = append(out, line)
				row := make([]string, len(cells))
				row[channelIndex] = "GUI"
				indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
				out = append(out, indent+"| "+strings.Join(row, " | ")+" |")
				headerWritten = true
			}
			continue
		}
		if !featureRenamed && strings.HasPrefix(trimmed, "Feature:") {
			indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
			featureName := strings.TrimSpace(strings.TrimPrefix(trimmed, "Feature:"))
			out = append(out, indent+"Feature: "+featureName+" ("+name+")")
			featureRenamed = true
			continue
		}
		out = append(out, line)
	}
	if !featureRenamed || !headerWritten {
		return "", errors.New("shipped recipe could not be derived into a GUI feature")
	}
	return strings.TrimRight(strings.Join(out, "\n"), "\n") + "\n", nil
}

type liveSharedBrowserObserver struct {
	inner   sharedBrowser
	mu      sync.Mutex
	created int
	closed  int
}

func (o *liveSharedBrowserObserver) NewExampleContext(parent context.Context) (context.Context, context.CancelFunc, error) {
	exampleCtx, cancel, err := o.NewExampleContextWithDisposal(parent)
	if err != nil {
		return nil, nil, err
	}
	return exampleCtx, func() {
		_ = cancel()
	}, nil
}

func (o *liveSharedBrowserObserver) NewExampleContextWithDisposal(parent context.Context) (context.Context, func() error, error) {
	var cancel func() error
	var exampleCtx context.Context
	var err error
	if disposal, ok := o.inner.(sharedBrowserWithDisposal); ok {
		exampleCtx, cancel, err = disposal.NewExampleContextWithDisposal(parent)
	} else {
		var legacyCancel context.CancelFunc
		exampleCtx, legacyCancel, err = o.inner.NewExampleContext(parent)
		cancel = func() error {
			legacyCancel()
			return nil
		}
	}
	if err != nil {
		return nil, nil, err
	}
	o.mu.Lock()
	o.created++
	o.mu.Unlock()
	var once sync.Once
	var disposeErr error
	wrapped := func() error {
		once.Do(func() {
			disposeErr = cancel()
			o.mu.Lock()
			o.closed++
			o.mu.Unlock()
		})
		return disposeErr
	}
	return exampleCtx, wrapped, nil
}

func (o *liveSharedBrowserObserver) Close() error {
	return o.inner.Close()
}

func (o *liveSharedBrowserObserver) Counts() (int, int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.created, o.closed
}

type videoArchiveManifest struct {
	Frames    int `json:"frames"`
	MaxWidth  int `json:"maxWidth"`
	MaxHeight int `json:"maxHeight"`
	MaxFPS    int `json:"maxFPS"`
}

func readVideoArchiveManifest(path string) (videoArchiveManifest, error) {
	reader, err := zip.OpenReader(path)
	if err != nil {
		return videoArchiveManifest{}, fmt.Errorf("open video archive: %w", err)
	}
	defer func() { _ = reader.Close() }()
	for _, entry := range reader.File {
		if entry.Name != "manifest.json" {
			continue
		}
		file, err := entry.Open()
		if err != nil {
			return videoArchiveManifest{}, fmt.Errorf("open video manifest: %w", err)
		}
		var manifest videoArchiveManifest
		decodeErr := json.NewDecoder(file).Decode(&manifest)
		_ = file.Close()
		if decodeErr != nil {
			return videoArchiveManifest{}, fmt.Errorf("decode video manifest: %w", decodeErr)
		}
		return manifest, nil
	}
	return videoArchiveManifest{}, errors.New("video archive manifest missing")
}

func liveParallelCaptureEvidence(t *testing.T, ctx context.Context, repo, shippedFeaturesDir string, browserManager *browserManager, preparedBrowser *preparedBrowserImage, reuseOnly bool) {
	t.Helper()
	shippedPath := filepath.Join(shippedFeaturesDir, "playability", "basic-workload.feature")
	shipped, err := os.ReadFile(shippedPath) //nolint:gosec // path is under the repository's shipped features directory.
	if err != nil {
		t.Fatalf("read shipped parallel recipe: %v", err)
	}
	featuresDir := t.TempDir()
	for _, name := range []string{"alpha", "beta"} {
		derived, err := deriveLiveParallelGUIRecipe(string(shipped), name)
		if err != nil {
			t.Fatalf("derive parallel GUI feature %s: %v", name, err)
		}
		path := filepath.Join(featuresDir, name+".feature")
		if err := os.WriteFile(path, []byte(derived), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	limits := CaptureLimits{
		MaxWidth:         480,
		MaxHeight:        360,
		MaxFPS:           5,
		MaxDuration:      20 * time.Second,
		MaxFrames:        80,
		MaxBytes:         4 << 20,
		QueueDepth:       32,
		SuiteMediaBudget: 8 << 20,
	}
	markerToken, err := randomHexToken(6)
	if err != nil {
		t.Fatalf("generate parallel marker token: %v", err)
	}
	markers := map[string]string{
		"1": "CKTRAIN_PARALLEL_" + markerToken + "_1=alive",
		"2": "CKTRAIN_PARALLEL_" + markerToken + "_2=alive",
	}
	isolation := newLiveParallelIsolationState()
	barrier := make(chan struct{})
	peerClosed := make(chan struct{})
	peerFailure := make(chan error, 2)
	var failOnce sync.Once
	var peerCloseOnce sync.Once
	var started, active, maxActive, factorySeq atomic.Int32
	var peerSurvived atomic.Bool
	var sharedStartCalls atomic.Int32
	var sharedMu sync.Mutex
	var sharedObserver *liveSharedBrowserObserver
	signalPeerClose := func() {
		peerCloseOnce.Do(func() { close(peerClosed) })
	}
	deps := suiteDeps{
		guiChannelFactory: func(env channelEnv) (channel, error) {
			index := factorySeq.Add(1)
			label := "1"
			peerLabel := "2"
			if index%2 == 0 {
				label = "2"
				peerLabel = "1"
			}
			channel := &liveOverlapChannel{
				guiChannel:   newGUIChannel(guiChannelOptions{}),
				barrier:      &barrier,
				peerError:    peerFailure,
				failed:       peerFailure,
				failOnce:     &failOnce,
				started:      &started,
				active:       &active,
				max:          &maxActive,
				peerSurvived: &peerSurvived,
				label:        label,
				marker:       markers[label],
				peerMarker:   markers[peerLabel],
				isolation:    isolation,
			}
			if index == 1 {
				channel.signalPeerClose = signalPeerClose
			} else {
				channel.waitPeerClosed = peerClosed
			}
			return channel, nil
		},
		startBrowser: func(startCtx context.Context, image *preparedBrowserImage) (sharedBrowser, error) {
			sharedStartCalls.Add(1)
			if image == nil || image.ID != preparedBrowser.ID {
				return nil, errors.New("parallel probe received a different browser image identity")
			}
			shared, err := browserManager.Start(startCtx, image)
			if err != nil {
				return nil, err
			}
			observer := &liveSharedBrowserObserver{inner: shared}
			sharedMu.Lock()
			sharedObserver = observer
			sharedMu.Unlock()
			return observer, nil
		},
	}
	opts := Options{
		RepoRoot:           repo,
		FeaturesDir:        featuresDir,
		ChallengesDir:      filepath.Join(repo, "challenges"),
		ArtifactDir:        filepath.Join(t.TempDir(), "parallel-artifacts"),
		BrowserImageTag:    browserManager.imageTag,
		ReuseOnly:          reuseOnly,
		ParallelChannels:   true,
		Concurrency:        2,
		BrowserConcurrency: 2,
		Screenshots:        captureAlways,
		Video:              captureAlways,
		CaptureLimits:      limits,
		preparedBrowser:    preparedBrowser,
	}
	report, err := runSuite(ctx, opts, deps)
	liveCleanupRetainedNamespaces(t, repo, reuseOnly, report)
	if err != nil || !report.Passed || len(report.Examples) != 2 {
		t.Fatalf("live parallel browser capture run failed: err=%v report=%+v", err, report)
	}
	if maxActive.Load() != 2 {
		t.Fatalf("parallel GUI examples overlap maxActive=%d want 2", maxActive.Load())
	}
	if err := isolation.validate(); err != nil {
		t.Fatalf("parallel GUI marker/storage/identity isolation failed: %v", err)
	}
	if sharedStartCalls.Load() != 1 {
		t.Fatalf("parallel GUI examples started shared browser %d times, want 1", sharedStartCalls.Load())
	}
	sharedMu.Lock()
	observer := sharedObserver
	sharedMu.Unlock()
	if observer == nil {
		t.Fatal("parallel probe shared browser observer missing")
	}
	createdContexts, closedContexts := observer.Counts()
	if createdContexts != 2 || closedContexts != 2 {
		t.Fatalf("parallel browser contexts created=%d closed=%d, want 2/2 in one container", createdContexts, closedContexts)
	}
	if !peerSurvived.Load() {
		t.Fatal("parallel probe did not observe peer context survival after first context close")
	}
	namespaces := map[string]bool{}
	var totalMediaBytes int64
	logParts := make([]string, 0, 2)
	for _, example := range report.Examples {
		if example.Channel != "GUI" || !example.Passed || example.DeletionState != namespaceDeletionConfirmed || !example.DeletionAccepted {
			t.Fatalf("parallel GUI example failed: %+v", example)
		}
		if namespaces[example.Namespace] {
			t.Fatalf("parallel GUI examples shared namespace: %q", example.Namespace)
		}
		namespaces[example.Namespace] = true
		if len(example.CaptureErrors) != 0 {
			t.Fatalf("parallel GUI capture errors: %+v", example.CaptureErrors)
		}
		foundVideo := false
		archiveSummary := "frames=0"
		for _, artifact := range example.Artifacts {
			if !strings.Contains(artifact, example.Namespace+"-gui") {
				t.Fatalf("parallel GUI artifact not isolated to namespace %q: %q", example.Namespace, artifact)
			}
			info, err := os.Stat(artifact)
			if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
				t.Fatalf("parallel artifact missing/empty: %q err=%v", artifact, err)
			}
			if filepath.Base(artifact) == "video-frames.zip" {
				foundVideo = true
				manifest, err := readVideoArchiveManifest(artifact)
				if err != nil {
					t.Fatalf("parallel video archive manifest: %v", err)
				}
				if manifest.Frames <= 0 || manifest.Frames > limits.MaxFrames {
					t.Fatalf("parallel video frames=%d maxFrames=%d", manifest.Frames, limits.MaxFrames)
				}
				if info.Size() > limits.MaxBytes {
					t.Fatalf("parallel video archive bytes=%d maxBytes=%d", info.Size(), limits.MaxBytes)
				}
				if manifest.MaxWidth != limits.MaxWidth || manifest.MaxHeight != limits.MaxHeight || manifest.MaxFPS != limits.MaxFPS {
					t.Fatalf("parallel video archive manifest limits=%+v want width=%d height=%d fps=%d", manifest, limits.MaxWidth, limits.MaxHeight, limits.MaxFPS)
				}
				archiveSummary = fmt.Sprintf("frames=%d archiveBytes=%d maxFrames=%d maxBytes=%d maxFPS=%d", manifest.Frames, info.Size(), limits.MaxFrames, limits.MaxBytes, limits.MaxFPS)
				totalMediaBytes += info.Size()
			} else if strings.HasSuffix(strings.ToLower(artifact), ".png") || strings.HasSuffix(strings.ToLower(artifact), ".jpg") || strings.HasSuffix(strings.ToLower(artifact), ".jpeg") {
				totalMediaBytes += info.Size()
			}
		}
		if !foundVideo {
			t.Fatalf("parallel GUI example missing bounded video recording: %v", example.Artifacts)
		}
		logParts = append(logParts, fmt.Sprintf("namespace=%s %s artifacts=%v", example.Namespace, archiveSummary, example.Artifacts))
	}
	if totalMediaBytes <= 0 || totalMediaBytes > limits.SuiteMediaBudget {
		t.Fatalf("parallel capture aggregate media bytes=%d limit=%d", totalMediaBytes, limits.SuiteMediaBudget)
	}
	t.Logf("live parallel browser capture evidence: image=%s oneContainer=true contexts=%d/%d peerSurvivedAfterClose=true maxActive=%d mediaBytes=%d limit=%d maxFrames=%d maxBytes=%d isolation=[%s] %s",
		preparedBrowser.ID, createdContexts, closedContexts, maxActive.Load(), totalMediaBytes, limits.SuiteMediaBudget, limits.MaxFrames, limits.MaxBytes, isolation.summary(), strings.Join(logParts, "; "))
}
