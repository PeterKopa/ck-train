package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PeterKopa/ck-train/internal/challenges"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func liveBrowserPath() string {
	return resolveBrowserPath(guiChannelOptions{}, channelEnv{})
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
	repo := repoRootForTest(t)
	shippedFeaturesDir := filepath.Join(repo, "internal", "e2e", "features")
	shippedPath := filepath.Join(shippedFeaturesDir, "playability", "basic-workload.feature")
	shipped, err := os.ReadFile(shippedPath) //nolint:gosec // repository fixture path in test.
	if err != nil {
		t.Fatal(err)
	}
	shippedCases, err := discoverFeatureCasesFromPaths(shippedFeaturesDir, []string{"."})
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

func TestLivePlayability(t *testing.T) {
	if os.Getenv("CKTRAIN_E2E_LIVE") != "1" {
		t.Skip("set CKTRAIN_E2E_LIVE=1 to run live cluster/browser playability evidence")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	repo := repoRootForTest(t)
	browserPath := liveBrowserPath()
	if browserPath == "" {
		t.Fatal("no browser executable found (set CKTRAIN_E2E_BROWSER, CHROME_PATH, or CHROME)")
	}
	reuseOnly := os.Getenv("CKTRAIN_E2E_REUSE_ONLY") == "1"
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
	featuresDir := filepath.Join(repo, "internal", "e2e", "features")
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

	beforeTarget, err := openTarget(ctx, targetOptions{RepoRoot: repo, ReuseOnly: reuseOnly})
	if err != nil {
		t.Fatalf("open target before live run: %v", err)
	}
	examBefore, err := liveExamBasicState(ctx, beforeTarget)
	_ = beforeTarget.Close()
	if err != nil {
		t.Fatalf("inspect exam-basic before: %v", err)
	}

	var reports [2]Report
	var durations [2]time.Duration
	for run := 1; run <= 2; run++ {
		screenshots := captureOff
		video := captureOff
		if run == 1 {
			screenshots = captureAlways
			video = captureAlways
		}
		opts := Options{
			RepoRoot:           repo,
			FeaturesDir:        featuresDir,
			ChallengesDir:      filepath.Join(repo, "challenges"),
			ArtifactDir:        filepath.Join(t.TempDir(), fmt.Sprintf("artifacts-%d", run)),
			BrowserPath:        browserPath,
			ReuseOnly:          reuseOnly,
			Concurrency:        1,
			BrowserConcurrency: 1,
			Screenshots:        screenshots,
			Video:              video,
		}
		runStart := time.Now()
		report, err := Run(ctx, opts)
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
			liveAssertArtifacts(t, guiExample.Artifacts, opts.ArtifactDir)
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
	liveNonZeroGUIFailureEvidence(t, ctx, repo, browserPath, reuseOnly)

	// Parallel browser/channel capture evidence stays in its own artifact tree.
	liveParallelCaptureEvidence(t, ctx, repo, featuresDir, browserPath, reuseOnly)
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

func liveNonZeroGUIFailureEvidence(t *testing.T, ctx context.Context, repo, browserPath string, reuseOnly bool) {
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
	prepared := fixture.Prepared
	env := channelEnv{
		Channel:          "GUI",
		BaseURL:          fixture.BaseURL,
		Origin:           fixture.Origin,
		ChallengeID:      "basic-workload",
		Namespace:        namespace,
		KubeconfigPath:   target.Snapshot.KubeconfigPath,
		BrowserPath:      browserPath,
		RuntimeDir:       fixture.RuntimeDir,
		ArtifactDir:      t.TempDir(),
		Screenshots:      captureOff,
		Video:            captureOff,
		ExpectedChecks:   prepared.Challenge.Spec.Checks,
		ChallengeTitle:   prepared.Challenge.Metadata.Title,
		ChallengeSummary: prepared.Challenge.Spec.Summary,
		Instructions:     prepared.Challenge.Spec.Instructions,
		HintTitles:       hintTitles(prepared.Challenge),
		CaptureLimits:    defaultCaptureLimits(),
		MediaBudget:      newSuiteMediaBudget(defaultCaptureLimits().SuiteMediaBudget),
	}
	adapter := newGUIChannel(guiChannelOptions{BrowserPath: browserPath})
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

	closed, err := evalGUIValue[bool](adapter.channelCtx, `(() => {
		if (typeof socket !== 'undefined' && socket) {
			socket.close();
			return true;
		}
		return false;
	})()`)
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

type liveOverlapChannel struct {
	*guiChannel
	barrier   *chan struct{}
	peerError <-chan error
	failed    chan<- error
	failOnce  *sync.Once
	started   *atomic.Int32
	active    *atomic.Int32
	max       *atomic.Int32
	closeOnce sync.Once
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
		return nil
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
}

func (c *liveOverlapChannel) Close(ctx context.Context) error {
	c.closeOnce.Do(func() {
		c.active.Add(-1)
	})
	return c.guiChannel.Close(ctx)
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

func liveParallelCaptureEvidence(t *testing.T, ctx context.Context, repo, shippedFeaturesDir, browserPath string, reuseOnly bool) {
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
	barrier := make(chan struct{})
	peerFailure := make(chan error, 2)
	var failOnce sync.Once
	var started, active, maxActive atomic.Int32
	deps := suiteDeps{
		channels: map[string]channelFactory{
			"GUI": func(env channelEnv) (channel, error) {
				return &liveOverlapChannel{
					guiChannel: newGUIChannel(guiChannelOptions{BrowserPath: browserPath}),
					barrier:    &barrier,
					peerError:  peerFailure,
					failed:     peerFailure,
					failOnce:   &failOnce,
					started:    &started,
					active:     &active,
					max:        &maxActive,
				}, nil
			},
		},
	}
	opts := Options{
		RepoRoot:           repo,
		FeaturesDir:        featuresDir,
		ChallengesDir:      filepath.Join(repo, "challenges"),
		ArtifactDir:        filepath.Join(t.TempDir(), "parallel-artifacts"),
		BrowserPath:        browserPath,
		ReuseOnly:          reuseOnly,
		ParallelChannels:   true,
		Concurrency:        2,
		BrowserConcurrency: 2,
		Screenshots:        captureAlways,
		Video:              captureAlways,
		CaptureLimits:      limits,
	}
	report, err := runSuite(ctx, opts, deps)
	liveCleanupRetainedNamespaces(t, repo, reuseOnly, report)
	if err != nil || !report.Passed || len(report.Examples) != 2 {
		t.Fatalf("live parallel browser capture run failed: err=%v report=%+v", err, report)
	}
	if maxActive.Load() < 2 {
		t.Fatalf("parallel GUI examples did not overlap: maxActive=%d", maxActive.Load())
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
				totalMediaBytes += info.Size()
			} else if strings.HasSuffix(strings.ToLower(artifact), ".png") || strings.HasSuffix(strings.ToLower(artifact), ".jpg") || strings.HasSuffix(strings.ToLower(artifact), ".jpeg") {
				totalMediaBytes += info.Size()
			}
		}
		if !foundVideo {
			t.Fatalf("parallel GUI example missing bounded video recording: %v", example.Artifacts)
		}
		logParts = append(logParts, fmt.Sprintf("namespace=%s artifacts=%v", example.Namespace, example.Artifacts))
	}
	if totalMediaBytes <= 0 || totalMediaBytes > limits.SuiteMediaBudget {
		t.Fatalf("parallel capture aggregate media bytes=%d limit=%d", totalMediaBytes, limits.SuiteMediaBudget)
	}
	t.Logf("live parallel browser capture evidence: maxActive=%d mediaBytes=%d limit=%d %s", maxActive.Load(), totalMediaBytes, limits.SuiteMediaBudget, strings.Join(logParts, "; "))
}
