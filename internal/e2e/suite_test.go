package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PeterKopa/ck-train/internal/challenges"
	"github.com/PeterKopa/ck-train/internal/kube"
	"github.com/cucumber/godog"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

type memoryEnv struct {
	mu          sync.Mutex
	values      map[string]string
	failRestore bool
}

func newMemoryEnv(initial map[string]string) *memoryEnv {
	copied := make(map[string]string, len(initial))
	for key, value := range initial {
		copied[key] = value
	}
	return &memoryEnv{values: copied}
}

func (m *memoryEnv) FailRestore() {
	m.mu.Lock()
	m.failRestore = true
	m.mu.Unlock()
}

func (m *memoryEnv) ops() envOps {
	return envOps{
		Lookup: func(key string) (string, bool) {
			m.mu.Lock()
			defer m.mu.Unlock()
			value, ok := m.values[key]
			return value, ok
		},
		Set: func(key, value string) error {
			m.mu.Lock()
			defer m.mu.Unlock()
			if m.failRestore && key == "KUBECONFIG" && value == "/developer/config" {
				return errors.New("SENTINEL_ENV_RESTORE_FAILURE")
			}
			m.values[key] = value
			return nil
		},
		Unset: func(key string) error {
			m.mu.Lock()
			defer m.mu.Unlock()
			if m.failRestore {
				return errors.New("SENTINEL_ENV_UNSET_FAILURE")
			}
			delete(m.values, key)
			return nil
		},
	}
}

func (m *memoryEnv) Get(key string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	value, ok := m.values[key]
	return value, ok
}

func (m *memoryEnv) Snapshot() map[string]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	copied := make(map[string]string, len(m.values))
	for key, value := range m.values {
		copied[key] = value
	}
	return copied
}

type suiteEvent struct {
	Seq       int
	Kind      string
	Channel   string
	Namespace string
	Detail    string
}

type recorderCommand struct {
	Channel     string
	Namespace   string
	ChallengeID string
	Command     command
}

type suiteRecorder struct {
	mu                  sync.Mutex
	seq                 int
	events              []suiteEvent
	commands            []recorderCommand
	checksByChallenge   map[string][]challenges.Check
	baselineByChallenge map[string][]string
	sequences           map[string]func(call int, env channelEnv) (channelVerifyResponse, error)
	onStart             func(ctx context.Context, env channelEnv) error
	onExecute           func(ctx context.Context, env channelEnv, cmd command) error
	onClose             func(ctx context.Context, env channelEnv) error
	activeExamples      int
	maxActiveExamples   int
	activeByChannel     map[string]int
	maxActiveByChannel  map[string]int
	factoryCalls        map[string]int
	completed           []string
}

func newSuiteRecorder(checksByChallenge map[string][]challenges.Check, baselineByChallenge map[string][]string) *suiteRecorder {
	return &suiteRecorder{
		checksByChallenge:   checksByChallenge,
		baselineByChallenge: baselineByChallenge,
		sequences:           make(map[string]func(int, channelEnv) (channelVerifyResponse, error)),
		activeByChannel:     make(map[string]int),
		maxActiveByChannel:  make(map[string]int),
		factoryCalls:        make(map[string]int),
	}
}

func (r *suiteRecorder) record(kind, channel, namespace, detail string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	r.events = append(r.events, suiteEvent{Seq: r.seq, Kind: kind, Channel: channel, Namespace: namespace, Detail: detail})
}

func (r *suiteRecorder) Events() []suiteEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]suiteEvent(nil), r.events...)
}

func (r *suiteRecorder) Commands() []recorderCommand {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]recorderCommand(nil), r.commands...)
}

func (r *suiteRecorder) CommandsFor(channel string) []command {
	r.mu.Lock()
	defer r.mu.Unlock()
	result := make([]command, 0)
	for _, item := range r.commands {
		if item.Channel == channel {
			result = append(result, item.Command)
		}
	}
	return result
}

func (r *suiteRecorder) enter(channel string, env channelEnv) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.factoryCalls[channel]++
	r.activeExamples++
	if r.activeExamples > r.maxActiveExamples {
		r.maxActiveExamples = r.activeExamples
	}
	r.activeByChannel[channel]++
	if r.activeByChannel[channel] > r.maxActiveByChannel[channel] {
		r.maxActiveByChannel[channel] = r.activeByChannel[channel]
	}
	r.seq++
	r.events = append(r.events, suiteEvent{Seq: r.seq, Kind: "factory", Channel: channel, Namespace: env.Namespace})
}

func (r *suiteRecorder) leave(channel string, env channelEnv) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.activeExamples--
	r.activeByChannel[channel]--
	r.completed = append(r.completed, env.Namespace+"/"+channel)
}

func (r *suiteRecorder) Stats() (maxActive int, maxGUI int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.maxActiveExamples, r.maxActiveByChannel["GUI"]
}

func (r *suiteRecorder) SetSequence(channel, namespace string, sequence func(call int, env channelEnv) (channelVerifyResponse, error)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sequences[channel+"/"+namespace] = sequence
}

func (r *suiteRecorder) Factories() map[string]channelFactory {
	return map[string]channelFactory{
		"CLI": r.factory("CLI"),
		"GUI": r.factory("GUI"),
	}
}

func (r *suiteRecorder) factory(channelName string) channelFactory {
	return func(env channelEnv) (channel, error) {
		r.enter(channelName, env)
		return &recordingChannel{rec: r, name: channelName, createdEnv: env}, nil
	}
}

func (r *suiteRecorder) defaultVerify(channel string, env channelEnv, call int) (channelVerifyResponse, error) {
	r.mu.Lock()
	checks := r.checksByChallenge[env.ChallengeID]
	baseline, hasBaseline := r.baselineByChallenge[env.ChallengeID]
	r.mu.Unlock()
	if len(checks) == 0 {
		return channelVerifyResponse{}, errors.New("no checks configured for " + env.ChallengeID)
	}
	if hasBaseline && call == 1 {
		passed := make(map[string]bool, len(baseline))
		for _, id := range baseline {
			passed[id] = true
		}
		return responseFor(checks, false, passed, nil), nil
	}
	passed := make(map[string]bool, len(checks))
	for _, check := range checks {
		passed[check.ID] = true
	}
	return responseFor(checks, true, passed, nil), nil
}

type recordingChannel struct {
	rec         *suiteRecorder
	name        string
	createdEnv  channelEnv
	verifyCalls int
	closeOnce   sync.Once
}

func (c *recordingChannel) Start(ctx context.Context, env channelEnv) error {
	c.rec.record("start", c.name, env.Namespace, env.ChallengeID)
	if hook := c.rec.onStart; hook != nil {
		if err := hook(ctx, env); err != nil {
			return err
		}
	}
	return nil
}

func (c *recordingChannel) Execute(ctx context.Context, env channelEnv, cmd command) error {
	c.rec.mu.Lock()
	c.rec.commands = append(c.rec.commands, recorderCommand{Channel: c.name, Namespace: env.Namespace, ChallengeID: env.ChallengeID, Command: cmd})
	c.rec.mu.Unlock()
	c.rec.record("execute", c.name, env.Namespace, cmd.ExpandedText)
	if hook := c.rec.onExecute; hook != nil {
		if err := hook(ctx, env, cmd); err != nil {
			return err
		}
	}
	return nil
}

func (c *recordingChannel) Verify(ctx context.Context, env channelEnv) (channelVerifyResponse, error) {
	c.verifyCalls++
	call := c.verifyCalls
	c.rec.record("verify", c.name, env.Namespace, fmt.Sprintf("%d", call))
	c.rec.mu.Lock()
	sequence := c.rec.sequences[c.name+"/"+env.Namespace]
	c.rec.mu.Unlock()
	if sequence != nil {
		return sequence(call, env)
	}
	return c.rec.defaultVerify(c.name, env, call)
}

func (c *recordingChannel) Close(ctx context.Context) error {
	var err error
	c.closeOnce.Do(func() {
		c.rec.record("close", c.name, c.createdEnv.Namespace, "")
		if hook := c.rec.onClose; hook != nil {
			err = hook(ctx, c.createdEnv)
		}
		c.rec.leave(c.name, c.createdEnv)
	})
	return err
}

type scriptedNamespaceBackend struct {
	mu              sync.Mutex
	rec             *suiteRecorder
	namespaces      map[string]string
	nextUID         int
	failDelete      bool
	keepAfterDelete bool
}

func newScriptedNamespaceBackend(rec *suiteRecorder) *scriptedNamespaceBackend {
	return &scriptedNamespaceBackend{rec: rec, namespaces: make(map[string]string)}
}

func (b *scriptedNamespaceBackend) Create(ctx context.Context, object *unstructured.Unstructured, opts metav1.CreateOptions) (*unstructured.Unstructured, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	name := object.GetName()
	if _, exists := b.namespaces[name]; exists {
		return nil, apierrors.NewAlreadyExists(schema.GroupResource{Resource: "namespaces"}, name)
	}
	b.nextUID++
	uid := fmt.Sprintf("uid-%d", b.nextUID)
	b.namespaces[name] = uid
	if b.rec != nil {
		b.rec.record("ns-create", "", name, uid)
	}
	created := object.DeepCopy()
	created.SetUID(types.UID(uid))
	return created, nil
}

func (b *scriptedNamespaceBackend) Get(ctx context.Context, name string, opts metav1.GetOptions) (*unstructured.Unstructured, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	uid, exists := b.namespaces[name]
	if !exists {
		return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, name)
	}
	object := namespaceObjectWithUID(name, types.UID(uid))
	return object, nil
}

func (b *scriptedNamespaceBackend) Delete(ctx context.Context, name string, opts metav1.DeleteOptions) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	uid, exists := b.namespaces[name]
	if !exists {
		return apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, name)
	}
	if opts.Preconditions == nil || opts.Preconditions.UID == nil || string(*opts.Preconditions.UID) != uid {
		return apierrors.NewConflict(schema.GroupResource{Resource: "namespaces"}, name, errors.New("precondition"))
	}
	if b.failDelete {
		return apierrors.NewInternalError(errors.New("SENTINEL_NS_DELETE_FAILURE"))
	}
	if b.rec != nil {
		b.rec.record("ns-delete", "", name, uid)
	}
	if !b.keepAfterDelete {
		delete(b.namespaces, name)
	}
	return nil
}

func (b *scriptedNamespaceBackend) Exists(name string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, exists := b.namespaces[name]
	return exists
}

func (b *scriptedNamespaceBackend) UID(name string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.namespaces[name]
}

func loadChecksForSuiteTest(t *testing.T, challengesDir, challengeID string) []challenges.Check {
	t.Helper()
	plan, err := planFixture(fixtureOptions{
		ChallengesDir: challengesDir,
		ChallengeID:   challengeID,
		Namespace:     "ck-train-e2e-checks",
	})
	if err != nil {
		t.Fatalf("plan checks fixture: %v", err)
	}
	prepared, err := plan.materialize(filepath.Join(t.TempDir(), "challenges"))
	if err != nil {
		t.Fatalf("materialize checks fixture: %v", err)
	}
	return prepared.Challenge.Spec.Checks
}

func suiteTestDeps(t *testing.T, rec *suiteRecorder, backend *scriptedNamespaceBackend, env *memoryEnv) suiteDeps {
	t.Helper()
	snapshotPath := filepath.Join(t.TempDir(), "snapshot-kubeconfig")
	if err := os.WriteFile(snapshotPath, []byte("apiVersion: v1\nkind: Config\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return suiteDeps{
		openTarget: func(context.Context, targetOptions) (*suiteTarget, error) {
			return &suiteTarget{
				Snapshot:         &kube.Target{KubeconfigPath: snapshotPath, KindClusterName: "ck-train-kind"},
				ClusterName:      "ck-train-kind",
				Ownership:        ownershipReused,
				Context:          "kind-ck-train-kind",
				ManualDeleteHint: "kind delete cluster --name ck-train-kind",
			}, nil
		},
		namespaceClientFactory: func(*suiteTarget) (namespaceClient, error) {
			backend.rec = rec
			return backend, nil
		},
		channels:                rec.Factories(),
		env:                     env.ops(),
		verificationClock:       realVerificationClock{},
		verificationInterval:    time.Millisecond,
		verificationTimeout:     100 * time.Millisecond,
		namespaceCleanup:        namespaceCleanupOptions{Timeout: 100 * time.Millisecond, PollInterval: time.Millisecond},
		namespaceCreateTimeout:  time.Second,
		namespaceConfirmTimeout: time.Second,
		httpDrain: httpDrainOptions{
			ShutdownTimeout:   100 * time.Millisecond,
			DrainTimeout:      100 * time.Millisecond,
			ForceCloseTimeout: 100 * time.Millisecond,
			PollInterval:      5 * time.Millisecond,
		},
		tempDirParent: t.TempDir(),
	}
}

func TestEveryChallengeHasPairedPlayability(t *testing.T) {
	root := repoRootForTest(t)
	opts := Options{RepoRoot: root, RunID: "coverage", ArtifactDir: t.TempDir()}
	opts, cases, _, err := prepareSuitePreflight(opts)
	if err != nil {
		t.Fatal(err)
	}
	registry, err := challenges.LoadDir(opts.ChallengesDir)
	if err != nil {
		t.Fatal(err)
	}
	covered := make(map[string]bool)
	for _, item := range cases {
		if !strings.HasPrefix(item.FeatureURI, "playability/") {
			continue
		}
		if !item.Paired || !item.HasBaseline || len(item.BaselineIDs) >= len(item.ExpectedChecks) || len(item.Commands) == 0 || !item.HasVerifyStep {
			t.Errorf("%s:%d requires @paired-playability, an unsolved baseline, commands and final verification", item.FeatureURI, item.OutlineKey.Line)
			continue
		}
		covered[item.ChallengeID] = true
	}
	for _, challenge := range registry.List() {
		if !covered[challenge.Metadata.ID] {
			t.Errorf("challenge %q needs a GoDog CLI/GUI scenario under internal/e2e/features/playability/", challenge.Metadata.ID)
		}
	}
}

func basicWorkloadFeatures(t *testing.T) string {
	t.Helper()
	const recipe = "playability/basic-workload.feature"
	content, err := os.ReadFile("features/" + recipe)
	if err != nil {
		t.Fatal(err)
	}
	return writeFeatureTree(t, map[string]string{recipe: string(content)})
}

func repoSuiteOptions(t *testing.T, runID string) Options {
	t.Helper()
	root := repoRootForTest(t)
	return Options{
		RepoRoot:           root,
		FeaturesDir:        basicWorkloadFeatures(t),
		ChallengesDir:      filepath.Join(root, "challenges"),
		ArtifactDir:        t.TempDir(),
		Concurrency:        1,
		BrowserConcurrency: 1,
		RunID:              runID,
	}
}

func writeFeatureTree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for rel, content := range files {
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func createSyntheticChallengeForSuite(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	challenge := `apiVersion: cktrain.dev/v1alpha1
kind: Challenge
metadata:
  id: second-recipe
  title: Synthetic second recipe
  difficulty: beginner
  tags:
    - synthetic
spec:
  cluster: kind
  summary: Arbeite im Namespace exam-basic.
  instructions:
    - Verwende den Namespace exam-basic.
  setup:
    apply:
      - setup/namespace.yaml
      - setup/deploy.yaml
  reset:
    delete:
      - solution/solution.yaml
      - setup/namespace.yaml
  solution:
    file: solution/solution.yaml
  checks:
    - id: ns-owned
      type: resource_exists
      message: Namespace exam-basic existiert.
      resource:
        apiVersion: v1
        kind: Namespace
        name: exam-basic
    - id: api-exists
      type: resource_exists
      message: Deployment api existiert in exam-basic.
      resource:
        apiVersion: apps/v1
        kind: Deployment
        namespace: exam-basic
        name: api
    - id: api-available
      type: deployment_available
      message: Deployment api ist verfuegbar.
      resource:
        apiVersion: apps/v1
        kind: Deployment
        namespace: exam-basic
        name: api
      minAvailable: 1
    - id: api-image
      type: container_image
      message: Container api nutzt busybox:1.36.
      resource:
        apiVersion: apps/v1
        kind: Deployment
        namespace: exam-basic
        name: api
      container: api
      value: busybox:1.36
    - id: api-service
      type: service_port
      message: Service api in exam-basic.
      resource:
        apiVersion: v1
        kind: Service
        namespace: exam-basic
        name: api
      port: 80
      targetPort: 8080
`
	writeFixtureChallenge(t, root, "second-recipe", map[string]string{
		"challenge.yaml":         challenge,
		"setup/namespace.yaml":   "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: exam-basic\n",
		"setup/deploy.yaml":      syntheticDeployment,
		"solution/solution.yaml": syntheticSolution,
		"hints/one.md":           "Namespace exam-basic verwenden.\n",
	})
	return root
}

const syntheticFeatureContent = `Feature: Synthetic playability

  @paired-playability
  Scenario Outline: Solve second recipe through <channel>
    Given I started challenge "second-recipe" through "<channel>"
    And only these checks pass after Start:
      | check ID |
      | ns-owned |
    When I run these kubectl commands:
      | command |
      | kubectl create deployment api --image=busybox:1.36 --replicas=2 --port=8080 -n {{namespace}} |
      | kubectl patch deployment api -n {{namespace}} --type=json -p='[{"op":"replace","path":"/spec/template/spec/containers/0/name","value":"api"}]' |
      | kubectl expose deployment api --name=api --port=8080 --target-port=8080 -n {{namespace}} |
    Then verification eventually passes all challenge checks

    Examples:
      | channel |
      | CLI     |
      | GUI     |
`

func TestSuiteShippedFeatureDefaultSequentialSameNameNewUID(t *testing.T) {
	repo := repoRootForTest(t)
	opts := repoSuiteOptions(t, "ship1")
	shippedCases, err := discoverFeatureCases(opts.FeaturesDir)
	if err != nil {
		t.Fatalf("discover shipped feature: %v", err)
	}
	var shippedCLISpec *caseSpec
	for _, item := range shippedCases {
		if item.Channel == "CLI" {
			shippedCLISpec = item
			break
		}
	}
	if shippedCLISpec == nil {
		t.Fatal("shipped feature has no CLI case")
	}
	checks := loadChecksForSuiteTest(t, filepath.Join(repo, "challenges"), "basic-workload")
	rec := newSuiteRecorder(map[string][]challenges.Check{"basic-workload": checks}, map[string][]string{"basic-workload": append([]string(nil), shippedCLISpec.BaselineIDs...)})
	env := newMemoryEnv(map[string]string{"KUBECONFIG": "/developer/config"})
	var seenPinnedEnv []string
	rec.onStart = func(ctx context.Context, channelEnv channelEnv) error {
		envMu := env.Snapshot()
		seenPinnedEnv = append(seenPinnedEnv, envMu["KUBECONFIG"]+"|"+envMu["CKTRAIN_KIND_CLUSTER"])
		return nil
	}
	backend := newScriptedNamespaceBackend(rec)
	report, err := runSuite(context.Background(), opts, suiteTestDeps(t, rec, backend, env))
	if err != nil {
		t.Fatalf("runSuite: %v", err)
	}
	if !report.Passed || len(report.Examples) != 2 {
		t.Fatalf("report=%+v", report)
	}
	cliExample := report.Examples[0]
	guiExample := report.Examples[1]
	if cliExample.Channel != "CLI" || guiExample.Channel != "GUI" {
		t.Fatalf("order=%s,%s", cliExample.Channel, guiExample.Channel)
	}
	if cliExample.Namespace != guiExample.Namespace {
		t.Fatalf("default channels should reuse namespace name: %q vs %q", cliExample.Namespace, guiExample.Namespace)
	}
	if !strings.HasPrefix(cliExample.Namespace, "ck-train-e2e-ship1-") || len(cliExample.Namespace) > 63 {
		t.Fatalf("namespace=%q", cliExample.Namespace)
	}
	if cliExample.NamespaceUID == guiExample.NamespaceUID || cliExample.NamespaceUID == "" || guiExample.NamespaceUID == "" {
		t.Fatalf("UIDs should differ: %q %q", cliExample.NamespaceUID, guiExample.NamespaceUID)
	}
	for _, example := range report.Examples {
		if example.DeletionState != namespaceDeletionConfirmed || !example.DeletionAccepted {
			t.Fatalf("example deletion=%+v", example)
		}
	}
	if report.Cluster.Ownership != ownershipReused || report.Cluster.Context != "kind-ck-train-kind" || !strings.Contains(report.Cluster.ManualDeleteHint, "kind delete cluster --name") {
		t.Fatalf("cluster report=%+v", report.Cluster)
	}
	if rec.maxActiveExamples != 1 {
		t.Fatalf("concurrency 1 overlapped: %d", rec.maxActiveExamples)
	}
	// CLI deletion must be confirmed before GUI recreates the same name.
	events := rec.Events()
	deleteSeq := 0
	guiCreateSeq := 0
	for _, event := range events {
		if event.Kind == "ns-delete" && event.Namespace == cliExample.Namespace && deleteSeq == 0 {
			deleteSeq = event.Seq
		}
		if event.Kind == "ns-create" && guiCreateSeq == 0 && deleteSeq > 0 && event.Namespace == cliExample.Namespace {
			guiCreateSeq = event.Seq
		}
	}
	if deleteSeq == 0 || guiCreateSeq == 0 || deleteSeq > guiCreateSeq {
		t.Fatalf("no confirmed deletion barrier before GUI recreate: events=%+v", events)
	}
	// Ordered command parity derived from Gherkin.
	cliCommands := rec.CommandsFor("CLI")
	guiCommands := rec.CommandsFor("GUI")
	if len(cliCommands) != 3 || len(guiCommands) != 3 {
		t.Fatalf("commands CLI=%d GUI=%d", len(cliCommands), len(guiCommands))
	}
	for index := range cliCommands {
		if cliCommands[index].ExpandedText != guiCommands[index].ExpandedText || !reflect.DeepEqual(cliCommands[index].Argv, guiCommands[index].Argv) {
			t.Fatalf("command %d parity mismatch: %+v vs %+v", index, cliCommands[index], guiCommands[index])
		}
	}
	expectedCommands, err := validateCommandTable(shippedCLISpec.CommandRows, cliExample.Namespace)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cliCommands, expectedCommands) {
		t.Fatalf("recorded commands=%+v want=%+v", cliCommands, expectedCommands)
	}
	if len(seenPinnedEnv) != 2 {
		t.Fatalf("pinned env samples=%v", seenPinnedEnv)
	}
	for _, value := range seenPinnedEnv {
		if !strings.HasSuffix(value, "|ck-train-kind") || strings.Contains(value, "/developer/config") {
			t.Fatalf("environment not pinned during workers: %q", value)
		}
	}
	if after := env.Snapshot(); after["KUBECONFIG"] != "/developer/config" {
		t.Fatalf("environment not restored: %v", after)
	}
	if _, exists := env.Snapshot()["CKTRAIN_KIND_CLUSTER"]; exists {
		t.Fatalf("CKTRAIN_KIND_CLUSTER not restored: %v", env.Snapshot())
	}
}

func TestSuiteBaselineOnlyFeature(t *testing.T) {
	repo := repoRootForTest(t)
	checks := loadChecksForSuiteTest(t, filepath.Join(repo, "challenges"), "basic-workload")
	rec := newSuiteRecorder(map[string][]challenges.Check{"basic-workload": checks}, map[string][]string{"basic-workload": {"namespace-exists"}})
	backend := newScriptedNamespaceBackend(rec)
	env := newMemoryEnv(nil)
	featuresDir := writeFeatureTree(t, map[string]string{
		"baseline/untouched.feature": `Feature: Verify before solving

  Scenario Outline: An untouched challenge is unsolved through <channel>
    Given I started challenge "basic-workload" through "<channel>"
    Then only these checks pass after Start:
      | check ID         |
      | namespace-exists |

    Examples:
      | channel |
      | GUI     |
`,
	})
	opts := repoSuiteOptions(t, "base1")
	opts.FeaturesDir = featuresDir
	report, err := runSuite(context.Background(), opts, suiteTestDeps(t, rec, backend, env))
	if err != nil {
		t.Fatalf("runSuite: %v", err)
	}
	if !report.Passed || len(report.Examples) != 1 || report.Examples[0].Channel != "GUI" {
		t.Fatalf("report=%+v", report)
	}
	if len(rec.Commands()) != 0 {
		t.Fatalf("baseline-only example executed commands: %+v", rec.Commands())
	}
	verifyCalls := 0
	for _, event := range rec.Events() {
		if event.Kind == "verify" {
			verifyCalls++
		}
	}
	if verifyCalls != 1 {
		t.Fatalf("baseline-only verify calls=%d want 1 fresh Verify", verifyCalls)
	}
}

func TestSuiteSyntheticSecondChallengeUsesSameSteps(t *testing.T) {
	challengesRoot := createSyntheticChallengeForSuite(t)
	checks := loadChecksForSuiteTest(t, challengesRoot, "second-recipe")
	rec := newSuiteRecorder(map[string][]challenges.Check{"second-recipe": checks}, map[string][]string{"second-recipe": {"ns-owned"}})
	backend := newScriptedNamespaceBackend(rec)
	env := newMemoryEnv(nil)
	featuresDir := writeFeatureTree(t, map[string]string{
		"second/recipe.feature": syntheticFeatureContent,
	})
	opts := Options{
		RepoRoot:           repoRootForTest(t),
		FeaturesDir:        featuresDir,
		ChallengesDir:      challengesRoot,
		ArtifactDir:        t.TempDir(),
		Concurrency:        1,
		BrowserConcurrency: 1,
		RunID:              "syn1",
	}
	report, err := runSuite(context.Background(), opts, suiteTestDeps(t, rec, backend, env))
	if err != nil {
		t.Fatalf("runSuite: %v", err)
	}
	if !report.Passed || len(report.Examples) != 2 {
		t.Fatalf("report=%+v", report)
	}
	for _, example := range report.Examples {
		if example.ChallengeID != "second-recipe" || !example.Passed {
			t.Fatalf("example=%+v", example)
		}
	}
	cliCommands := rec.CommandsFor("CLI")
	if len(cliCommands) != 3 || !strings.Contains(cliCommands[0].ExpandedText, "deployment api") || !strings.Contains(cliCommands[2].ExpandedText, "--target-port=8080") {
		t.Fatalf("synthetic commands=%+v", cliCommands)
	}
	ids := map[string]bool{}
	for _, check := range checks {
		ids[check.ID] = true
	}
	if !ids["ns-owned"] || !ids["api-service"] || ids["namespace-exists"] {
		t.Fatalf("synthetic checks not distinct: %v", ids)
	}
}

func TestBuildNamespaceSlugUsesCompleteURIAndRetainsHash(t *testing.T) {
	key := outlineKey{Line: 12, Column: 3}
	first, err := buildNamespaceSlug("run1", "a/recipe.feature", key, "")
	if err != nil {
		t.Fatal(err)
	}
	second, err := buildNamespaceSlug("run1", "b/recipe.feature", key, "")
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatalf("same basename in different directories collided: %q", first)
	}
	longFeature := "directory/" + strings.Repeat("very-long-feature-name-", 12) + "recipe.feature"
	longSlug, err := buildNamespaceSlug("run1", longFeature, key, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(longSlug) > 63 || !fixtureNamespaceExpr.MatchString(longSlug) {
		t.Fatalf("long slug invalid: %q len=%d", longSlug, len(longSlug))
	}
	hashExpr := regexp.MustCompile(`-[0-9a-f]{8}$`)
	if !hashExpr.MatchString(longSlug) || !hashExpr.MatchString(first) {
		t.Fatalf("fixed hash suffix missing: long=%q first=%q", longSlug, first)
	}
	longWithChannel, err := buildNamespaceSlug("run1", longFeature, key, "gui")
	if err != nil {
		t.Fatal(err)
	}
	if len(longWithChannel) > 63 || !strings.HasSuffix(longWithChannel, "-gui") {
		t.Fatalf("long channel slug invalid: %q", longWithChannel)
	}
	hashWithChannel := regexp.MustCompile(`-[0-9a-f]{8}-gui$`)
	if !hashWithChannel.MatchString(longWithChannel) {
		t.Fatalf("hash suffix not retained before channel suffix: %q", longWithChannel)
	}
	otherOutline, err := buildNamespaceSlug("run1", longFeature, outlineKey{Line: 25, Column: 3}, "")
	if err != nil {
		t.Fatal(err)
	}
	if otherOutline == longSlug {
		t.Fatalf("multiple outlines in one feature collided: %q", longSlug)
	}
	// Same identity always derives the same slug.
	again, err := buildNamespaceSlug("run1", longFeature, key, "")
	if err != nil {
		t.Fatal(err)
	}
	if again != longSlug {
		t.Fatalf("slug not deterministic: %q vs %q", again, longSlug)
	}
}

func TestSuiteMultiFeatureScheduling(t *testing.T) {
	combinedChallenges := copyShippedChallenge(t, "basic-workload")
	syntheticRoot := createSyntheticChallengeForSuite(t)
	if err := copyChallengeTree(filepath.Join(syntheticRoot, "second-recipe"), filepath.Join(combinedChallenges, "second-recipe")); err != nil {
		t.Fatal(err)
	}
	basicChecks := loadChecksForSuiteTest(t, combinedChallenges, "basic-workload")
	secondChecks := loadChecksForSuiteTest(t, combinedChallenges, "second-recipe")
	rec := newSuiteRecorder(
		map[string][]challenges.Check{"basic-workload": basicChecks, "second-recipe": secondChecks},
		map[string][]string{"basic-workload": {"namespace-exists"}, "second-recipe": {"ns-owned"}},
	)
	rec.onStart = func(ctx context.Context, env channelEnv) error {
		time.Sleep(10 * time.Millisecond)
		return nil
	}
	backend := newScriptedNamespaceBackend(rec)
	featuresDir := writeFeatureTree(t, map[string]string{
		"a/basic.feature": `Feature: Basic baseline

  @paired-playability
  Scenario Outline: Basic through <channel>
    Given I started challenge "basic-workload" through "<channel>"
    Then only these checks pass after Start:
      | check ID |
      | namespace-exists |
    Examples:
      | channel |
      | CLI |
      | GUI |
`,
		"b/second.feature": strings.Replace(syntheticFeatureContent, "Feature: Synthetic playability", "Feature: Second feature", 1),
	})
	opts := Options{
		RepoRoot:           repoRootForTest(t),
		FeaturesDir:        featuresDir,
		ChallengesDir:      combinedChallenges,
		ArtifactDir:        t.TempDir(),
		Concurrency:        2,
		BrowserConcurrency: 1,
		RunID:              "multi1",
	}
	report, err := runSuite(context.Background(), opts, suiteTestDeps(t, rec, backend, newMemoryEnv(nil)))
	if err != nil {
		t.Fatalf("runSuite: %v", err)
	}
	if !report.Passed || len(report.Examples) != 4 {
		t.Fatalf("report=%+v", report)
	}
	wantOrder := []struct {
		uri     string
		channel string
	}{
		{"a/basic.feature", "CLI"},
		{"a/basic.feature", "GUI"},
		{"b/second.feature", "CLI"},
		{"b/second.feature", "GUI"},
	}
	for index, want := range wantOrder {
		got := report.Examples[index]
		if got.FeatureURI != want.uri || got.Channel != want.channel {
			t.Fatalf("example %d=%s/%s want %s/%s", index, got.FeatureURI, got.Channel, want.uri, want.channel)
		}
	}
	if maxActive, _ := rec.Stats(); maxActive < 2 {
		t.Fatalf("multi-feature scheduling did not overlap: %d", maxActive)
	}
}

func TestSuiteRepeatedTitlesAndMultipleExamplesBlocks(t *testing.T) {
	repo := repoRootForTest(t)
	checks := loadChecksForSuiteTest(t, filepath.Join(repo, "challenges"), "basic-workload")
	rec := newSuiteRecorder(map[string][]challenges.Check{"basic-workload": checks}, map[string][]string{"basic-workload": {"namespace-exists"}})
	backend := newScriptedNamespaceBackend(rec)
	env := newMemoryEnv(nil)
	featuresDir := writeFeatureTree(t, map[string]string{
		"repeated/same-title.feature": `Feature: Repeated titles

  @paired-playability
  Scenario Outline: Same title
    Given I started challenge "basic-workload" through "<channel>"
    Then only these checks pass after Start:
      | check ID |
      | namespace-exists |
    Examples:
      | channel |
      | CLI |
    Examples:
      | channel |
      | GUI |

  @paired-playability
  Scenario Outline: Same title
    Given I started challenge "basic-workload" through "<channel>"
    Then only these checks pass after Start:
      | check ID |
      | namespace-exists |
    Examples:
      | channel |
      | CLI |
    Examples:
      | channel |
      | GUI |
`,
	})
	opts := repoSuiteOptions(t, "rep1")
	opts.FeaturesDir = featuresDir
	report, err := runSuite(context.Background(), opts, suiteTestDeps(t, rec, backend, env))
	if err != nil {
		t.Fatalf("runSuite: %v", err)
	}
	if !report.Passed || len(report.Examples) != 4 {
		t.Fatalf("report=%+v", report)
	}
	seen := map[string]bool{}
	channels := []string{}
	for _, example := range report.Examples {
		seen[example.Namespace] = true
		channels = append(channels, example.Channel)
	}
	if len(seen) != 2 {
		t.Fatalf("expected two unique outline namespaces, got %v", seen)
	}
	if !reflect.DeepEqual(channels, []string{"CLI", "GUI", "CLI", "GUI"}) {
		t.Fatalf("channel order=%v", channels)
	}
	lines := []int64{}
	for _, example := range report.Examples {
		lines = append(lines, example.OutlineLine)
	}
	if lines[0] != lines[1] || lines[2] != lines[3] || lines[0] == lines[2] {
		t.Fatalf("outline locations not distinct: %v", lines)
	}
	if rec.factoryCalls["CLI"] != 2 || rec.factoryCalls["GUI"] != 2 {
		t.Fatalf("each example should execute once: %v", rec.factoryCalls)
	}
}

func TestSuiteDiscoveryDeduplicatesPathsByURI(t *testing.T) {
	featuresDir := basicWorkloadFeatures(t)
	cases, err := discoverFeatureCasesFromPaths(featuresDir, []string{".", ".", "playability/basic-workload.feature"})
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if len(cases) != 2 {
		t.Fatalf("cases=%d want 2 (dedup by URI)", len(cases))
	}
	seen := map[string]bool{}
	for _, item := range cases {
		key := item.OutlineKey.URI + "|" + item.Channel + "|" + strconv.FormatInt(item.OutlineKey.Line, 10)
		if seen[key] {
			t.Fatalf("duplicate case: %s", key)
		}
		seen[key] = true
	}
}

func TestSuitePreflightFailuresPerformZeroMutations(t *testing.T) {
	type preflightCase struct {
		name         string
		featureFiles map[string]string
		challenges   func(t *testing.T) string
		wantErr      string
	}
	baseChallenge := func(t *testing.T) string {
		return filepath.Join(repoRootForTest(t), "challenges")
	}
	invalidFixture := func(t *testing.T) string {
		root := copyShippedChallenge(t, "basic-workload")
		path := filepath.Join(root, "basic-workload", "solution", "solution.yaml")
		overwriteFile(t, path, readFileString(t, path)+"\n---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: bad\n  namespace: exam-basic\n")
		return root
	}
	invalidHostNetworkFixture := func(t *testing.T) string {
		root := copyShippedChallenge(t, "basic-workload")
		path := filepath.Join(root, "basic-workload", "solution", "solution.yaml")
		overwriteFile(t, path, strings.Replace(readFileString(t, path), "    spec:\n      containers:", "    spec:\n      hostNetwork: true\n      containers:", 1))
		return root
	}
	invalidExternalServiceFixture := func(t *testing.T) string {
		root := copyShippedChallenge(t, "basic-workload")
		path := filepath.Join(root, "basic-workload", "solution", "solution.yaml")
		overwriteFile(t, path, strings.Replace(readFileString(t, path), "  type: ClusterIP", "  type: NodePort", 1))
		return root
	}
	invalidHintOverlapFixture := func(t *testing.T) string {
		root := t.TempDir()
		writeSelfContainedHintChallenge(t, root, "basic-workload",
			"    - title: Own hint\n      file: setup/namespace.yaml\n", nil)
		return root
	}
	validBaselineFeature := `Feature: Shipped

  @paired-playability
  Scenario Outline: Shipped
    Given I started challenge "basic-workload" through "<channel>"
    And only these checks pass after Start:
      | check ID |
      | namespace-exists |
    Then verification eventually passes all challenge checks
    Examples:
      | channel |
      | CLI |
      | GUI |
`
	cases := []preflightCase{
		{name: "empty features directory", featureFiles: map[string]string{}, challenges: baseChallenge, wantErr: "no feature files were discovered"},
		{name: "feature with zero cases", featureFiles: map[string]string{"empty.feature": "Feature: Nothing\n"}, challenges: baseChallenge, wantErr: `feature "empty.feature" has no executable examples`},
		{name: "empty outline examples", featureFiles: map[string]string{"empty-outline.feature": "Feature: Empty outline\n\n  Scenario Outline: Nothing\n    Given I started challenge \"basic-workload\" through \"<channel>\"\n\n    Examples:\n      | channel |\n"}, challenges: baseChallenge, wantErr: "has no executable Examples rows"},
		{name: "unknown channel", featureFiles: map[string]string{"unknown.feature": "Feature: Unknown\n\n  Scenario Outline: Unknown\n    Given I started challenge \"basic-workload\" through \"<channel>\"\n    Then only these checks pass after Start:\n      | check ID |\n      | namespace-exists |\n    Examples:\n      | channel |\n      | WEB |\n"}, challenges: baseChallenge, wantErr: `unknown channel "WEB"`},
		{name: "paired missing GUI", featureFiles: map[string]string{"paired.feature": "Feature: Pair\n\n  @paired-playability\n  Scenario Outline: Pair\n    Given I started challenge \"basic-workload\" through \"<channel>\"\n    Then only these checks pass after Start:\n      | check ID |\n      | namespace-exists |\n    Examples:\n      | channel |\n      | CLI |\n"}, challenges: baseChallenge, wantErr: "requires exactly one CLI row and one GUI row"},
		{name: "paired duplicate CLI", featureFiles: map[string]string{"paired.feature": "Feature: Pair\n\n  @paired-playability\n  Scenario Outline: Pair\n    Given I started challenge \"basic-workload\" through \"<channel>\"\n    Then only these checks pass after Start:\n      | check ID |\n      | namespace-exists |\n    Examples:\n      | channel |\n      | CLI |\n      | CLI |\n"}, challenges: baseChallenge, wantErr: "requires exactly one CLI row and one GUI row"},
		{name: "paired duplicate GUI", featureFiles: map[string]string{"paired.feature": "Feature: Pair\n\n  @paired-playability\n  Scenario Outline: Pair\n    Given I started challenge \"basic-workload\" through \"<channel>\"\n    Then only these checks pass after Start:\n      | check ID |\n      | namespace-exists |\n    Examples:\n      | channel |\n      | GUI |\n      | GUI |\n"}, challenges: baseChallenge, wantErr: "requires exactly one CLI row and one GUI row"},
		{name: "paired expansion differs beyond channel", featureFiles: map[string]string{"paired.feature": "Feature: Pair\n\n  @paired-playability\n  Scenario Outline: Pair\n    Given I started challenge \"basic-workload\" through \"<channel>\"\n    And only these checks pass after Start:\n      | check ID |\n      | namespace-exists |\n    When I run these kubectl commands:\n      | command |\n      | kubectl create deployment demo --image=busybox:1.36 --port=<port> -n {{namespace}} |\n    Then verification eventually passes all challenge checks\n    Examples:\n      | channel | port |\n      | CLI | 80 |\n      | GUI | 81 |\n"}, challenges: baseChallenge, wantErr: "varies recipe expansion beyond the channel"},
		{name: "missing channel column", featureFiles: map[string]string{"m.channel.feature": "Feature: Pair\n\n  Scenario Outline: Pair\n    Given I started challenge \"basic-workload\" through \"<channel>\"\n    Then only these checks pass after Start:\n      | check ID |\n      | namespace-exists |\n    Examples:\n      | mode |\n      | CLI |\n"}, challenges: baseChallenge, wantErr: "examples must contain a channel column"},
		{name: "duplicate channel column", featureFiles: map[string]string{"d.channel.feature": "Feature: Pair\n\n  Scenario Outline: Pair\n    Given I started challenge \"basic-workload\" through \"<channel>\"\n    Then only these checks pass after Start:\n      | check ID |\n      | namespace-exists |\n    Examples:\n      | channel | channel |\n      | CLI | CLI |\n"}, challenges: baseChallenge, wantErr: "examples has more than one channel column"},
		{name: "unsupported scope tag", featureFiles: map[string]string{"scope.feature": "Feature: Scope\n\n  @scope:cluster\n  Scenario Outline: Scope\n    Given I started challenge \"basic-workload\" through \"<channel>\"\n    Then only these checks pass after Start:\n      | check ID |\n      | namespace-exists |\n    Examples:\n      | channel |\n      | GUI |\n"}, challenges: baseChallenge, wantErr: `unsupported scope tag "@scope:cluster"`},
		{name: "unsupported step", featureFiles: map[string]string{"step.feature": "Feature: Step\n\n  Scenario Outline: Step\n    Given I started challenge \"basic-workload\" through \"<channel>\"\n    And something unsupported happens\n    Examples:\n      | channel |\n      | GUI |\n"}, challenges: baseChallenge, wantErr: `unsupported step "something unsupported happens"`},
		{name: "invalid command", featureFiles: map[string]string{"cmd.feature": "Feature: Command\n\n  Scenario Outline: Command\n    Given I started challenge \"basic-workload\" through \"<channel>\"\n    When I run these kubectl commands:\n      | command |\n      | kubectl delete deployment demo -n {{namespace}} |\n    Then verification eventually passes all challenge checks\n    Examples:\n      | channel |\n      | GUI |\n"}, challenges: baseChallenge, wantErr: `command row 2: unsupported kubectl command "delete" "deployment"`},
		{name: "invalid last command rejects whole table", featureFiles: map[string]string{"last.feature": "Feature: Last command\n\n  Scenario Outline: Last command\n    Given I started challenge \"basic-workload\" through \"<channel>\"\n    And only these checks pass after Start:\n      | check ID |\n      | namespace-exists |\n    When I run these kubectl commands:\n      | command |\n      | kubectl create deployment demo --image=busybox:1.36 -n {{namespace}} |\n      | kubectl delete deployment demo -n {{namespace}} |\n    Then verification eventually passes all challenge checks\n    Examples:\n      | channel |\n      | GUI |\n"}, challenges: baseChallenge, wantErr: `command row 3: unsupported kubectl command "delete" "deployment"`},
		{name: "invalid fixture second document", featureFiles: map[string]string{"shipped.feature": validBaselineFeature}, challenges: invalidFixture, wantErr: "unsupported manifest v1/ConfigMap"},
		{name: "invalid fixture host namespace", featureFiles: map[string]string{"shipped.feature": validBaselineFeature}, challenges: invalidHostNetworkFixture, wantErr: "Deployment.spec.template.spec.hostNetwork is unsupported"},
		{name: "invalid fixture external service", featureFiles: map[string]string{"shipped.feature": validBaselineFeature}, challenges: invalidExternalServiceFixture, wantErr: "Service.spec.type has an unsupported value"},
		{name: "invalid fixture hint overlap", featureFiles: map[string]string{"shipped.feature": validBaselineFeature}, challenges: invalidHintOverlapFixture, wantErr: "overlaps a manifest or challenge.yaml"},
		{name: "start channel mismatch", featureFiles: map[string]string{"mismatch.feature": "Feature: Mismatch\n\n  Scenario Outline: Mismatch\n    Given I started challenge \"basic-workload\" through \"CLI\"\n    Then only these checks pass after Start:\n      | check ID |\n      | namespace-exists |\n    Examples:\n      | channel |\n      | GUI |\n"}, challenges: baseChallenge, wantErr: `start step channel "CLI" does not match Examples channel "GUI"`},
		{name: "commands missing final verification", featureFiles: map[string]string{"missing-final.feature": "Feature: Missing final\n\n  Scenario Outline: Missing final\n    Given I started challenge \"basic-workload\" through \"<channel>\"\n    And only these checks pass after Start:\n      | check ID |\n      | namespace-exists |\n    When I run these kubectl commands:\n      | command |\n      | kubectl create deployment demo --image=busybox:1.36 -n {{namespace}} |\n    Examples:\n      | channel |\n      | GUI |\n"}, challenges: baseChallenge, wantErr: "commands require a final eventual verification step"},
		{name: "verify before commands", featureFiles: map[string]string{"reordered.feature": "Feature: Reordered\n\n  Scenario Outline: Reordered\n    Given I started challenge \"basic-workload\" through \"<channel>\"\n    Then verification eventually passes all challenge checks\n    When I run these kubectl commands:\n      | command |\n      | kubectl create deployment demo --image=busybox:1.36 -n {{namespace}} |\n    Examples:\n      | channel |\n      | GUI |\n"}, challenges: baseChallenge, wantErr: "commands step must appear before final verification"},
		{name: "baseline after commands", featureFiles: map[string]string{"reordered-baseline.feature": "Feature: Reordered baseline\n\n  Scenario Outline: Reordered baseline\n    Given I started challenge \"basic-workload\" through \"<channel>\"\n    When I run these kubectl commands:\n      | command |\n      | kubectl create deployment demo --image=busybox:1.36 -n {{namespace}} |\n    And only these checks pass after Start:\n      | check ID |\n      | namespace-exists |\n    Then verification eventually passes all challenge checks\n    Examples:\n      | channel |\n      | GUI |\n"}, challenges: baseChallenge, wantErr: "baseline step must appear before commands and final verification"},
		{name: "baseline after verification", featureFiles: map[string]string{"reordered-baseline2.feature": "Feature: Reordered baseline two\n\n  Scenario Outline: Reordered baseline two\n    Given I started challenge \"basic-workload\" through \"<channel>\"\n    Then verification eventually passes all challenge checks\n    And only these checks pass after Start:\n      | check ID |\n      | namespace-exists |\n    Examples:\n      | channel |\n      | GUI |\n"}, challenges: baseChallenge, wantErr: "baseline step must appear before commands and final verification"},
		{name: "mixed valid and empty outline", featureFiles: map[string]string{"mixed.feature": "Feature: Mixed outlines\n\n  Scenario Outline: Valid outline\n    Given I started challenge \"basic-workload\" through \"<channel>\"\n    Then only these checks pass after Start:\n      | check ID |\n      | namespace-exists |\n    Examples:\n      | channel |\n      | GUI |\n\n  Scenario Outline: Empty outline\n    Given I started challenge \"basic-workload\" through \"<channel>\"\n    Then only these checks pass after Start:\n      | check ID |\n      | namespace-exists |\n    Examples:\n      | channel |\n"}, challenges: baseChallenge, wantErr: "has no executable Examples rows"},
		{name: "empty outline inside rule", featureFiles: map[string]string{"rule.feature": "Feature: Rule outline\n\n  Rule: Grouped\n    Scenario Outline: Empty rule outline\n      Given I started challenge \"basic-workload\" through \"<channel>\"\n      Then only these checks pass after Start:\n        | check ID |\n        | namespace-exists |\n      Examples:\n        | channel |\n"}, challenges: baseChallenge, wantErr: "has no executable Examples rows"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			featuresDir := writeFeatureTree(t, tc.featureFiles)
			deps, counts := newPreflightFailingDeps()
			opts := Options{
				RepoRoot:           repoRootForTest(t),
				FeaturesDir:        featuresDir,
				ChallengesDir:      tc.challenges(t),
				ArtifactDir:        t.TempDir(),
				Concurrency:        1,
				BrowserConcurrency: 1,
				RunID:              "pre1",
			}
			report, err := runSuite(context.Background(), opts, deps)
			if err == nil {
				t.Fatalf("expected preflight failure, report=%+v", report)
			}
			if tc.wantErr == "" {
				t.Fatalf("preflight case %q must declare wantErr", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("preflight error = %v, want %q", err, tc.wantErr)
			}
			if len(report.Examples) != 0 || report.Passed {
				t.Fatalf("preflight failure returned examples: %+v", report)
			}
			if counts.target.Load() != 0 || counts.ns.Load() != 0 || counts.factory.Load() != 0 || counts.start.Load() != 0 {
				t.Fatalf("preflight failure performed mutations: target=%d ns=%d factory=%d start=%d",
					counts.target.Load(), counts.ns.Load(), counts.factory.Load(), counts.start.Load())
			}
		})
	}
}

type preflightCounters struct {
	target  atomic.Int64
	ns      atomic.Int64
	factory atomic.Int64
	start   atomic.Int64
}

type countingPreflightChannel struct {
	c *preflightCounters
}

func (c *countingPreflightChannel) Start(context.Context, channelEnv) error {
	c.c.start.Add(1)
	return errors.New("start must not run")
}
func (c *countingPreflightChannel) Execute(context.Context, channelEnv, command) error {
	c.c.start.Add(1)
	return errors.New("execute must not run")
}
func (c *countingPreflightChannel) Verify(context.Context, channelEnv) (channelVerifyResponse, error) {
	c.c.start.Add(1)
	return channelVerifyResponse{}, errors.New("verify must not run")
}
func (c *countingPreflightChannel) Close(context.Context) error { return nil }

func newPreflightFailingDeps() (suiteDeps, *preflightCounters) {
	c := &preflightCounters{}
	env := newMemoryEnv(nil)
	return suiteDeps{
		openTarget: func(context.Context, targetOptions) (*suiteTarget, error) {
			c.target.Add(1)
			return nil, errors.New("target must not open during preflight failure")
		},
		namespaceClientFactory: func(*suiteTarget) (namespaceClient, error) {
			c.ns.Add(1)
			return nil, errors.New("namespace client must not be created")
		},
		channels: map[string]channelFactory{
			"CLI": func(channelEnv) (channel, error) {
				c.factory.Add(1)
				return &countingPreflightChannel{c: c}, nil
			},
			"GUI": func(channelEnv) (channel, error) {
				c.factory.Add(1)
				return &countingPreflightChannel{c: c}, nil
			},
		},
		env: env.ops(),
	}, c
}

func TestSuiteCLIFailureBlocksGUIAndRetainsNamespace(t *testing.T) {
	repo := repoRootForTest(t)
	checks := loadChecksForSuiteTest(t, filepath.Join(repo, "challenges"), "basic-workload")
	rec := newSuiteRecorder(map[string][]challenges.Check{"basic-workload": checks}, map[string][]string{"basic-workload": {"namespace-exists"}})
	rec.onExecute = func(ctx context.Context, env channelEnv, cmd command) error {
		if env.Channel == "CLI" {
			return errors.New("command execution failed")
		}
		return nil
	}
	backend := newScriptedNamespaceBackend(rec)
	env := newMemoryEnv(nil)
	report, err := runSuite(context.Background(), repoSuiteOptions(t, "fail1"), suiteTestDeps(t, rec, backend, env))
	if err == nil {
		t.Fatal("expected run failure")
	}
	if len(report.Examples) != 2 {
		t.Fatalf("examples=%d", len(report.Examples))
	}
	cli := report.Examples[0]
	gui := report.Examples[1]
	if cli.Passed || cli.DeletionState != namespaceDeletionRetained {
		t.Fatalf("cli=%+v", cli)
	}
	if gui.Passed || !gui.Blocked || gui.DeletionState != namespaceDeletionNotAttempted {
		t.Fatalf("gui should be blocked without execution: %+v", gui)
	}
	if !backend.Exists(cli.Namespace) {
		t.Fatalf("failed example namespace was deleted")
	}
	if rec.factoryCalls["GUI"] != 0 || rec.factoryCalls["CLI"] != 1 {
		t.Fatalf("factory calls=%v", rec.factoryCalls)
	}
}

func TestSuiteCleanupFailureBlocksGUIAndReportsDeletion(t *testing.T) {
	repo := repoRootForTest(t)
	checks := loadChecksForSuiteTest(t, filepath.Join(repo, "challenges"), "basic-workload")
	for _, tc := range []struct {
		name         string
		keep         bool
		fail         bool
		wantState    string
		wantAccepted bool
	}{
		{name: "delete rejection", fail: true, wantState: namespaceDeletionRetained, wantAccepted: false},
		{name: "accepted timeout", keep: true, wantState: namespaceDeletionAcceptedTimeout, wantAccepted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := newSuiteRecorder(map[string][]challenges.Check{"basic-workload": checks}, map[string][]string{"basic-workload": {"namespace-exists"}})
			backend := newScriptedNamespaceBackend(rec)
			backend.keepAfterDelete = tc.keep
			backend.failDelete = tc.fail
			env := newMemoryEnv(nil)
			opts := repoSuiteOptions(t, "clean1")
			deps := suiteTestDeps(t, rec, backend, env)
			deps.namespaceCleanup = namespaceCleanupOptions{Timeout: 30 * time.Millisecond, PollInterval: 2 * time.Millisecond}
			report, err := runSuite(context.Background(), opts, deps)
			if err == nil {
				t.Fatal("expected run failure")
			}
			if len(report.Examples) != 2 {
				t.Fatalf("examples=%d", len(report.Examples))
			}
			cli := report.Examples[0]
			gui := report.Examples[1]
			if cli.Passed || cli.DeletionState != tc.wantState || cli.DeletionAccepted != tc.wantAccepted {
				t.Fatalf("cli=%+v", cli)
			}
			for _, message := range cli.Errors {
				if strings.Contains(message, "SENTINEL") {
					t.Fatalf("raw delete error leaked: %q", message)
				}
			}
			if !gui.Blocked || gui.Passed || rec.factoryCalls["GUI"] != 0 {
				t.Fatalf("GUI not blocked: %+v factoryCalls=%v", gui, rec.factoryCalls)
			}
			if !backend.Exists(cli.Namespace) {
				t.Fatal("cleanup failure should retain namespace")
			}
		})
	}
}

func TestSuiteParallelChannelsUseDistinctNamespacesAndCanOverlap(t *testing.T) {
	repo := repoRootForTest(t)
	checks := loadChecksForSuiteTest(t, filepath.Join(repo, "challenges"), "basic-workload")
	t.Run("overlap with capacity", func(t *testing.T) {
		rec := newSuiteRecorder(map[string][]challenges.Check{"basic-workload": checks}, map[string][]string{"basic-workload": {"namespace-exists"}})
		barrier := make(chan struct{})
		var once sync.Once
		var startedMu sync.Mutex
		started := 0
		rec.onStart = func(ctx context.Context, env channelEnv) error {
			startedMu.Lock()
			started++
			if started == 2 {
				once.Do(func() { close(barrier) })
			}
			startedMu.Unlock()
			select {
			case <-barrier:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(2 * time.Second):
				return errors.New("parallel channels did not overlap")
			}
		}
		backend := newScriptedNamespaceBackend(rec)
		opts := repoSuiteOptions(t, "par1")
		opts.ParallelChannels = true
		opts.Concurrency = 2
		opts.BrowserConcurrency = 1
		report, err := runSuite(context.Background(), opts, suiteTestDeps(t, rec, backend, newMemoryEnv(nil)))
		if err != nil {
			t.Fatalf("runSuite: %v", err)
		}
		if !report.Passed || len(report.Examples) != 2 {
			t.Fatalf("report=%+v", report)
		}
		cli, gui := report.Examples[0], report.Examples[1]
		if cli.Namespace == gui.Namespace {
			t.Fatalf("parallel modes must use distinct namespaces: %q", cli.Namespace)
		}
		if !strings.HasSuffix(cli.Namespace, "-cli") || !strings.HasSuffix(gui.Namespace, "-gui") {
			t.Fatalf("channel suffixes missing: %q %q", cli.Namespace, gui.Namespace)
		}
		maxActive, _ := rec.Stats()
		if maxActive < 2 {
			t.Fatalf("parallel channels did not overlap: maxActive=%d", maxActive)
		}
	})
	t.Run("concurrency one sequential without overlap", func(t *testing.T) {
		rec := newSuiteRecorder(map[string][]challenges.Check{"basic-workload": checks}, map[string][]string{"basic-workload": {"namespace-exists"}})
		rec.onStart = func(ctx context.Context, env channelEnv) error {
			time.Sleep(10 * time.Millisecond)
			return nil
		}
		backend := newScriptedNamespaceBackend(rec)
		opts := repoSuiteOptions(t, "par2")
		opts.ParallelChannels = true
		opts.Concurrency = 1
		opts.BrowserConcurrency = 1
		report, err := runSuite(context.Background(), opts, suiteTestDeps(t, rec, backend, newMemoryEnv(nil)))
		if err != nil {
			t.Fatalf("runSuite: %v", err)
		}
		if !report.Passed || len(report.Examples) != 2 {
			t.Fatalf("report=%+v", report)
		}
		if maxActive, _ := rec.Stats(); maxActive != 1 {
			t.Fatalf("concurrency 1 overlapped: %d", maxActive)
		}
		if report.Examples[0].Namespace == report.Examples[1].Namespace {
			t.Fatal("parallel modes should still use distinct namespaces")
		}
	})
}

func TestSuiteWorkerAndBrowserCeilings(t *testing.T) {
	repo := repoRootForTest(t)
	checks := loadChecksForSuiteTest(t, filepath.Join(repo, "challenges"), "basic-workload")
	rec := newSuiteRecorder(map[string][]challenges.Check{"basic-workload": checks}, map[string][]string{"basic-workload": {"namespace-exists"}})
	rec.onStart = func(ctx context.Context, env channelEnv) error {
		time.Sleep(15 * time.Millisecond)
		return nil
	}
	backend := newScriptedNamespaceBackend(rec)
	featuresDir := writeFeatureTree(t, map[string]string{
		"ceilings/two.feature": `Feature: Two paired outlines

  @paired-playability
  Scenario Outline: First outline through <channel>
    Given I started challenge "basic-workload" through "<channel>"
    Then only these checks pass after Start:
      | check ID |
      | namespace-exists |
    Examples:
      | channel |
      | CLI |
      | GUI |

  @paired-playability
  Scenario Outline: Second outline through <channel>
    Given I started challenge "basic-workload" through "<channel>"
    Then only these checks pass after Start:
      | check ID |
      | namespace-exists |
    Examples:
      | channel |
      | CLI |
      | GUI |
`,
	})
	opts := repoSuiteOptions(t, "ceil1")
	opts.FeaturesDir = featuresDir
	opts.Concurrency = 2
	opts.BrowserConcurrency = 1
	report, err := runSuite(context.Background(), opts, suiteTestDeps(t, rec, backend, newMemoryEnv(nil)))
	if err != nil {
		t.Fatalf("runSuite: %v", err)
	}
	if !report.Passed || len(report.Examples) != 4 {
		t.Fatalf("report=%+v", report)
	}
	maxActive, maxGUI := rec.Stats()
	if maxActive > 2 || maxGUI > 1 {
		t.Fatalf("ceilings exceeded: maxActive=%d maxGUI=%d", maxActive, maxGUI)
	}
	if maxActive < 2 {
		t.Fatalf("expected two workers to be used, maxActive=%d", maxActive)
	}
	if maxGUI < 1 {
		t.Fatalf("expected GUI to run, maxGUI=%d", maxGUI)
	}
}

func TestSuiteDeterministicReportingOutOfOrderCompletion(t *testing.T) {
	repo := repoRootForTest(t)
	checks := loadChecksForSuiteTest(t, filepath.Join(repo, "challenges"), "basic-workload")
	rec := newSuiteRecorder(map[string][]challenges.Check{"basic-workload": checks}, map[string][]string{"basic-workload": {"namespace-exists"}})
	lineExpr := regexp.MustCompile(`-l([0-9]+)-`)
	rec.onStart = func(ctx context.Context, env channelEnv) error {
		match := lineExpr.FindStringSubmatch(env.Namespace)
		if len(match) == 2 {
			line, _ := strconv.Atoi(match[1])
			if line >= 10 {
				time.Sleep(2 * time.Millisecond)
			} else {
				time.Sleep(40 * time.Millisecond)
			}
		}
		return nil
	}
	backend := newScriptedNamespaceBackend(rec)
	featuresDir := writeFeatureTree(t, map[string]string{
		"order/out-of-order.feature": `Feature: Ordering

  @paired-playability
  Scenario Outline: First outline through <channel>
    Given I started challenge "basic-workload" through "<channel>"
    Then only these checks pass after Start:
      | check ID |
      | namespace-exists |
    Examples:
      | channel |
      | CLI |
      | GUI |

  @paired-playability
  Scenario Outline: Second outline through <channel>
    Given I started challenge "basic-workload" through "<channel>"
    Then only these checks pass after Start:
      | check ID |
      | namespace-exists |
    Examples:
      | channel |
      | CLI |
      | GUI |
`,
	})
	opts := repoSuiteOptions(t, "ord1")
	opts.FeaturesDir = featuresDir
	opts.Concurrency = 2
	opts.BrowserConcurrency = 1
	report, err := runSuite(context.Background(), opts, suiteTestDeps(t, rec, backend, newMemoryEnv(nil)))
	if err != nil {
		t.Fatalf("runSuite: %v", err)
	}
	if !report.Passed || len(report.Examples) != 4 {
		t.Fatalf("report=%+v", report)
	}
	ordered := append([]ExampleReport(nil), report.Examples...)
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].FeatureURI != ordered[j].FeatureURI {
			return ordered[i].FeatureURI < ordered[j].FeatureURI
		}
		if ordered[i].OutlineLine != ordered[j].OutlineLine {
			return ordered[i].OutlineLine < ordered[j].OutlineLine
		}
		if ordered[i].OutlineColumn != ordered[j].OutlineColumn {
			return ordered[i].OutlineColumn < ordered[j].OutlineColumn
		}
		return channelOrder(ordered[i].Channel) < channelOrder(ordered[j].Channel)
	})
	if !reflect.DeepEqual(report.Examples, ordered) {
		t.Fatalf("report order is not deterministic: %+v vs %+v", report.Examples, ordered)
	}
	for index := range report.Examples {
		if index == 0 {
			continue
		}
		prev := report.Examples[index-1]
		current := report.Examples[index]
		if prev.OutlineLine > current.OutlineLine {
			t.Fatalf("outline order wrong: %d > %d", prev.OutlineLine, current.OutlineLine)
		}
		if prev.OutlineLine == current.OutlineLine && channelOrder(prev.Channel) > channelOrder(current.Channel) {
			t.Fatalf("channel order wrong: %v", report.Examples)
		}
	}
	rec.mu.Lock()
	completed := append([]string(nil), rec.completed...)
	rec.mu.Unlock()
	if len(completed) != 4 {
		t.Fatalf("completed=%v", completed)
	}
	namespaceToLine := make(map[string]int64)
	for _, example := range report.Examples {
		namespaceToLine[example.Namespace] = example.OutlineLine
	}
	firstOutlineLine := report.Examples[0].OutlineLine
	secondOutlineLine := report.Examples[2].OutlineLine
	firstCompletionIndex := -1
	secondCompletionIndex := -1
	for index, entry := range completed {
		namespace := strings.Split(entry, "/")[0]
		line := namespaceToLine[namespace]
		if line == firstOutlineLine && firstCompletionIndex < 0 {
			firstCompletionIndex = index
		}
		if line == secondOutlineLine && secondCompletionIndex < 0 {
			secondCompletionIndex = index
		}
	}
	if firstCompletionIndex < 0 || secondCompletionIndex < 0 || secondCompletionIndex > firstCompletionIndex {
		t.Fatalf("expected out-of-order completion, completed=%v first=%d second=%d", completed, firstCompletionIndex, secondCompletionIndex)
	}
}

func TestGoDogFalseSuccessGuards(t *testing.T) {
	guardContent := []byte("Feature: Guard\n\n  Scenario: Guard case\n    Given a guard step\n")
	successInit := func(sc *godog.ScenarioContext) {
		sc.Step(`^a guard step$`, func() error { return nil })
	}
	baseCfg := caseRunConfig{
		URI:           "guard.feature",
		Content:       guardContent,
		ExpectedSteps: []string{"a guard step"},
		Init:          successInit,
		Verified:      func() bool { return true },
	}
	if _, err := runCaseWithGodog(context.Background(), baseCfg); err != nil {
		t.Fatalf("positive guard case failed: %v", err)
	}
	cases := []struct {
		name string
		cfg  caseRunConfig
	}{
		{
			name: "empty content",
			cfg: func() caseRunConfig {
				cfg := baseCfg
				cfg.Content = nil
				return cfg
			}(),
		},
		{
			name: "empty expected steps",
			cfg: func() caseRunConfig {
				cfg := baseCfg
				cfg.ExpectedSteps = nil
				return cfg
			}(),
		},
		{
			name: "no scenario executed",
			cfg: func() caseRunConfig {
				cfg := baseCfg
				cfg.Content = []byte("Feature: Empty\n")
				return cfg
			}(),
		},
		{
			name: "undefined step",
			cfg: func() caseRunConfig {
				cfg := baseCfg
				cfg.Init = nil
				return cfg
			}(),
		},
		{
			name: "skipped step",
			cfg: func() caseRunConfig {
				cfg := baseCfg
				cfg.Init = func(sc *godog.ScenarioContext) {
					sc.Step(`^a guard step$`, func() error { return godog.ErrSkip })
				}
				return cfg
			}(),
		},
		{
			name: "pending step",
			cfg: func() caseRunConfig {
				cfg := baseCfg
				cfg.Init = func(sc *godog.ScenarioContext) {
					sc.Step(`^a guard step$`, func() error { return godog.ErrPending })
				}
				return cfg
			}(),
		},
		{
			name: "ambiguous step",
			cfg: func() caseRunConfig {
				cfg := baseCfg
				cfg.Init = func(sc *godog.ScenarioContext) {
					sc.Step(`^a guard step$`, func() error { return nil })
					sc.Step(`^a guard step$`, func() error { return nil })
				}
				return cfg
			}(),
		},
		{
			name: "step error",
			cfg: func() caseRunConfig {
				cfg := baseCfg
				cfg.Init = func(sc *godog.ScenarioContext) {
					sc.Step(`^a guard step$`, func() error { return errors.New("step failed hard") })
				}
				return cfg
			}(),
		},
		{
			name: "verification missing",
			cfg: func() caseRunConfig {
				cfg := baseCfg
				cfg.Verified = func() bool { return false }
				return cfg
			}(),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := runCaseWithGodog(context.Background(), tc.cfg); err == nil {
				t.Fatalf("expected guard failure for %s", tc.name)
			}
		})
	}
}

func TestGoDogEnvPreservationAndConcurrentRuns(t *testing.T) {
	t.Setenv("GODOG_SEED", "original-seed")
	t.Setenv("GODOG_TESTED_PACKAGE", "original-package")
	content := []byte("Feature: Env\n\n  Scenario: Env\n    Given an env step\n")
	cfg := caseRunConfig{
		URI:           "env.feature",
		Content:       content,
		ExpectedSteps: []string{"an env step"},
		Init: func(sc *godog.ScenarioContext) {
			sc.Step(`^an env step$`, func() error { return nil })
		},
		Verified: func() bool { return true },
	}
	const workers = 6
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for index := 0; index < workers; index++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := runCaseWithGodog(context.Background(), cfg); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent run failed: %v", err)
	}
	if value := os.Getenv("GODOG_SEED"); value != "original-seed" {
		t.Fatalf("GODOG_SEED=%q", value)
	}
	if value := os.Getenv("GODOG_TESTED_PACKAGE"); value != "original-package" {
		t.Fatalf("GODOG_TESTED_PACKAGE=%q", value)
	}

	// Restore absent values as unset too.
	oldSeed, hadSeed := os.LookupEnv("GODOG_SEED")
	oldPackage, hadPackage := os.LookupEnv("GODOG_TESTED_PACKAGE")
	defer func() {
		if hadSeed {
			_ = os.Setenv("GODOG_SEED", oldSeed)
		} else {
			_ = os.Unsetenv("GODOG_SEED")
		}
		if hadPackage {
			_ = os.Setenv("GODOG_TESTED_PACKAGE", oldPackage)
		} else {
			_ = os.Unsetenv("GODOG_TESTED_PACKAGE")
		}
	}()
	_ = os.Unsetenv("GODOG_SEED")
	_ = os.Unsetenv("GODOG_TESTED_PACKAGE")
	if _, err := runCaseWithGodog(context.Background(), cfg); err != nil {
		t.Fatalf("unset env run: %v", err)
	}
	if _, ok := os.LookupEnv("GODOG_SEED"); ok {
		t.Fatal("GODOG_SEED should remain unset")
	}
	if _, ok := os.LookupEnv("GODOG_TESTED_PACKAGE"); ok {
		t.Fatal("GODOG_TESTED_PACKAGE should remain unset")
	}
}

func TestOptionsFromEnv(t *testing.T) {
	repo := t.TempDir()
	lookup := func(values map[string]string) func(string) (string, bool) {
		return func(key string) (string, bool) {
			value, ok := values[key]
			return value, ok
		}
	}
	opts, err := OptionsFromEnv(repo, lookup(nil))
	if err != nil {
		t.Fatal(err)
	}
	if opts.Concurrency != 1 || opts.BrowserConcurrency != 1 || opts.ParallelChannels || opts.Screenshots != "on-failure" || opts.Video != "off" {
		t.Fatalf("defaults=%+v", opts)
	}
	if opts.FeaturesDir != filepath.Join(repo, "internal", "e2e", "features") || opts.ChallengesDir != filepath.Join(repo, "challenges") {
		t.Fatalf("derived paths=%+v", opts)
	}
	opts, err = OptionsFromEnv(repo, lookup(map[string]string{
		"E2E_CONCURRENCY":         "3",
		"E2E_BROWSER_CONCURRENCY": "2",
		"E2E_PARALLEL_CHANNELS":   "true",
		"E2E_SCREENSHOTS":         "always",
		"E2E_VIDEO":               "on-failure",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if opts.Concurrency != 3 || opts.BrowserConcurrency != 2 || !opts.ParallelChannels || opts.Screenshots != "always" || opts.Video != "on-failure" {
		t.Fatalf("parsed=%+v", opts)
	}
	opts, err = OptionsFromEnv(repo, lookup(map[string]string{"E2E_CONCURRENCY": "2", "E2E_BROWSER_CONCURRENCY": "9"}))
	if err != nil {
		t.Fatal(err)
	}
	if opts.BrowserConcurrency != 2 {
		t.Fatalf("browser concurrency should be capped: %+v", opts)
	}
	opts, err = OptionsFromEnv(repo, lookup(map[string]string{"E2E_CONCURRENCY": "3"}))
	if err != nil {
		t.Fatal(err)
	}
	if opts.BrowserConcurrency != 3 {
		t.Fatalf("browser concurrency default should follow concurrency: %+v", opts)
	}
	opts, err = OptionsFromEnv(repo, lookup(map[string]string{"E2E_SCREENSHOTS": "off", "E2E_VIDEO": "always"}))
	if err != nil {
		t.Fatal(err)
	}
	if opts.Screenshots != "off" || opts.Video != "always" {
		t.Fatalf("capture modes parsed=%+v", opts)
	}
	invalid := []map[string]string{
		{"E2E_CONCURRENCY": "0"},
		{"E2E_CONCURRENCY": "abc"},
		{"E2E_CONCURRENCY": "-1"},
		{"E2E_BROWSER_CONCURRENCY": "0"},
		{"E2E_BROWSER_CONCURRENCY": "x"},
		{"E2E_PARALLEL_CHANNELS": "yes"},
		{"E2E_PARALLEL_CHANNELS": "1"},
		{"E2E_SCREENSHOTS": "sometimes"},
		{"E2E_VIDEO": "sometimes"},
	}
	for _, values := range invalid {
		if _, err := OptionsFromEnv(repo, lookup(values)); err == nil {
			t.Fatalf("expected invalid env failure: %v", values)
		}
	}
}

func TestOptionsFromEnvReuseArtifactAndBrowserImageTag(t *testing.T) {
	repo := t.TempDir()
	lookup := func(values map[string]string) func(string) (string, bool) {
		return func(key string) (string, bool) {
			value, ok := values[key]
			return value, ok
		}
	}
	opts, err := OptionsFromEnv(repo, lookup(map[string]string{}))
	if err != nil {
		t.Fatal(err)
	}
	if opts.ReuseOnly || opts.ArtifactDir != filepath.Join(repo, "artifacts", "e2e") {
		t.Fatalf("defaults reuse=%t artifactDir=%q", opts.ReuseOnly, opts.ArtifactDir)
	}
	if opts.BrowserImageTag != defaultBrowserImageTag {
		t.Fatalf("default browser image tag=%q want %q", opts.BrowserImageTag, defaultBrowserImageTag)
	}
	if opts.BrowserImageID != "" {
		t.Fatalf("default browser image ID=%q want empty", opts.BrowserImageID)
	}
	artifactDir := filepath.Join(t.TempDir(), "custom-artifacts")
	expectedImageID := "sha256:" + strings.Repeat("a", 64)
	opts, err = OptionsFromEnv(repo, lookup(map[string]string{
		"CKTRAIN_E2E_REUSE_ONLY":       "1",
		"E2E_ARTIFACT_DIR":             artifactDir,
		"CKTRAIN_E2E_BROWSER_IMAGE":    "ck-train-e2e-browser:custom",
		"CKTRAIN_E2E_BROWSER_IMAGE_ID": expectedImageID,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !opts.ReuseOnly || opts.ArtifactDir != artifactDir || opts.BrowserImageTag != "ck-train-e2e-browser:custom" ||
		opts.BrowserImageID != expectedImageID {
		t.Fatalf("reuse/artifact/tag/image ID parsed=%+v", opts)
	}
	for _, invalidID := range []string{
		"not-an-image-id",
		"ck-train-e2e-browser:custom",
		"sha256:short",
		"sha512:" + strings.Repeat("a", 64),
	} {
		if _, err := OptionsFromEnv(repo, lookup(map[string]string{"CKTRAIN_E2E_BROWSER_IMAGE_ID": invalidID})); err == nil {
			t.Fatalf("expected invalid CKTRAIN_E2E_BROWSER_IMAGE_ID failure for %q", invalidID)
		}
	}
	opts, err = OptionsFromEnv(repo, lookup(map[string]string{"CKTRAIN_E2E_REUSE_ONLY": "0"}))
	if err != nil {
		t.Fatal(err)
	}
	if opts.ReuseOnly {
		t.Fatalf("reuse-only 0 parsed true: %+v", opts)
	}
	for _, invalid := range []string{"true", "yes", "2", "-1"} {
		if _, err := OptionsFromEnv(repo, lookup(map[string]string{"CKTRAIN_E2E_REUSE_ONLY": invalid})); err == nil {
			t.Fatalf("expected invalid CKTRAIN_E2E_REUSE_ONLY failure for %q", invalid)
		}
	}
	for _, invalidTag := range []string{
		"sha256:" + strings.Repeat("c", 64),
		"chromedp/headless-shell:" + testSyntheticBrowserVer + "@" + testSyntheticBrowserDigest,
		"registry.example/ck-train-e2e-browser:local",
		"ck-train-e2e-browser",
		"--help",
		"ck-train-e2e-browser:bad tag",
	} {
		if _, err := OptionsFromEnv(repo, lookup(map[string]string{"CKTRAIN_E2E_BROWSER_IMAGE": invalidTag})); err == nil {
			t.Fatalf("expected invalid CKTRAIN_E2E_BROWSER_IMAGE failure for %q", invalidTag)
		}
	}
}

func TestSuiteReportSanitizesSensitiveRuntimeContent(t *testing.T) {
	repo := repoRootForTest(t)
	checks := loadChecksForSuiteTest(t, filepath.Join(repo, "challenges"), "basic-workload")
	baselineMap := map[string][]string{"basic-workload": {"namespace-exists"}}
	opts := repoSuiteOptions(t, "san1")
	t.Run("verifier detail sentinel", func(t *testing.T) {
		rec := newSuiteRecorder(map[string][]challenges.Check{"basic-workload": checks}, baselineMap)
		rec.onStart = func(_ context.Context, env channelEnv) error {
			if env.Channel == "CLI" {
				rec.SetSequence("CLI", env.Namespace, func(call int, _ channelEnv) (channelVerifyResponse, error) {
					return responseFor(checks, false, map[string]bool{"namespace-exists": true}, map[string]string{
						"deployment-available": "SENTINEL_VERIFIER_DETAIL_LEAK",
					}), nil
				})
			}
			return nil
		}
		backend := newScriptedNamespaceBackend(rec)
		report, err := runSuite(context.Background(), opts, suiteTestDeps(t, rec, backend, newMemoryEnv(nil)))
		if err == nil {
			t.Fatal("expected failure")
		}
		assertReportHasNoSentinel(t, report, "SENTINEL")
		if report.Passed {
			t.Fatal("report unexpectedly passed")
		}
		if len(report.Examples) < 1 || !containsSubstring(report.Examples[0].Errors, "verification_failed") {
			t.Fatalf("safe verification category missing: %+v", report.Examples)
		}
	})
	t.Run("adapter error sentinel", func(t *testing.T) {
		rec := newSuiteRecorder(map[string][]challenges.Check{"basic-workload": checks}, baselineMap)
		rec.onExecute = func(_ context.Context, env channelEnv, _ command) error {
			if env.Channel == "CLI" {
				return errors.New("SENTINEL_ADAPTER_TRANSPORT_ERROR")
			}
			return nil
		}
		backend := newScriptedNamespaceBackend(rec)
		report, err := runSuite(context.Background(), opts, suiteTestDeps(t, rec, backend, newMemoryEnv(nil)))
		if err == nil {
			t.Fatal("expected failure")
		}
		assertReportHasNoSentinel(t, report, "SENTINEL")
		if !containsSubstring(report.Examples[0].Errors, "channel_command_failed") {
			t.Fatalf("safe adapter category missing: %+v", report.Examples[0].Errors)
		}
	})
	t.Run("verify transport sentinel", func(t *testing.T) {
		rec := newSuiteRecorder(map[string][]challenges.Check{"basic-workload": checks}, baselineMap)
		rec.onStart = func(_ context.Context, env channelEnv) error {
			if env.Channel == "CLI" {
				rec.SetSequence("CLI", env.Namespace, func(int, channelEnv) (channelVerifyResponse, error) {
					return channelVerifyResponse{}, errors.New("SENTINEL_VERIFY_TRANSPORT")
				})
			}
			return nil
		}
		backend := newScriptedNamespaceBackend(rec)
		report, err := runSuite(context.Background(), opts, suiteTestDeps(t, rec, backend, newMemoryEnv(nil)))
		if err == nil {
			t.Fatal("expected failure")
		}
		assertReportHasNoSentinel(t, report, "SENTINEL")
	})
	t.Run("cleanup sentinel", func(t *testing.T) {
		rec := newSuiteRecorder(map[string][]challenges.Check{"basic-workload": checks}, baselineMap)
		backend := newScriptedNamespaceBackend(rec)
		backend.failDelete = true
		report, err := runSuite(context.Background(), opts, suiteTestDeps(t, rec, backend, newMemoryEnv(nil)))
		if err == nil {
			t.Fatal("expected failure")
		}
		assertReportHasNoSentinel(t, report, "SENTINEL")
		if !containsSubstring(report.Examples[0].Errors, "namespace_cleanup_failed") {
			t.Fatalf("safe cleanup category missing: %+v", report.Examples[0].Errors)
		}
	})
}

func assertReportHasNoSentinel(t *testing.T, report Report, sentinel string) {
	t.Helper()
	encoded, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), sentinel) {
		t.Fatalf("report leaked sentinel %q: %s", sentinel, encoded)
	}
}

func containsSubstring(values []string, substr string) bool {
	for _, value := range values {
		if strings.Contains(value, substr) {
			return true
		}
	}
	return false
}

func TestSuiteCleanupFailuresPropagateAndFailReport(t *testing.T) {
	repo := repoRootForTest(t)
	checks := loadChecksForSuiteTest(t, filepath.Join(repo, "challenges"), "basic-workload")
	baselineMap := map[string][]string{"basic-workload": {"namespace-exists"}}
	t.Run("environment restore failure", func(t *testing.T) {
		rec := newSuiteRecorder(map[string][]challenges.Check{"basic-workload": checks}, baselineMap)
		backend := newScriptedNamespaceBackend(rec)
		env := newMemoryEnv(map[string]string{"KUBECONFIG": "/developer/config"})
		env.FailRestore()
		report, err := runSuite(context.Background(), repoSuiteOptions(t, "cleanup1"), suiteTestDeps(t, rec, backend, env))
		if err == nil {
			t.Fatal("expected cleanup failure error")
		}
		if report.Passed {
			t.Fatalf("report passed despite env restore failure: %+v", report)
		}
		if !containsSubstring(report.Errors, "suite_environment_restore_failed") {
			t.Fatalf("safe env restore issue missing: %+v", report.Errors)
		}
		assertReportHasNoSentinel(t, report, "SENTINEL")
	})
	t.Run("target cleanup failure", func(t *testing.T) {
		rec := newSuiteRecorder(map[string][]challenges.Check{"basic-workload": checks}, baselineMap)
		backend := newScriptedNamespaceBackend(rec)
		deps := suiteTestDeps(t, rec, backend, newMemoryEnv(nil))
		deps.closeTarget = func(*suiteTarget) error {
			return errors.New("SENTINEL_CREDENTIAL_CLEANUP_FAILURE")
		}
		report, err := runSuite(context.Background(), repoSuiteOptions(t, "cleanup2"), deps)
		if err == nil {
			t.Fatal("expected target cleanup failure error")
		}
		if report.Passed {
			t.Fatalf("report passed despite target cleanup failure: %+v", report)
		}
		if !containsSubstring(report.Errors, "suite_target_cleanup_failed") {
			t.Fatalf("safe target cleanup issue missing: %+v", report.Errors)
		}
		assertReportHasNoSentinel(t, report, "SENTINEL")
	})
	t.Run("namespace client setup path cleanup failures", func(t *testing.T) {
		rec := newSuiteRecorder(map[string][]challenges.Check{"basic-workload": checks}, baselineMap)
		backend := newScriptedNamespaceBackend(rec)
		env := newMemoryEnv(map[string]string{"KUBECONFIG": "/developer/config"})
		env.FailRestore()
		deps := suiteTestDeps(t, rec, backend, env)
		deps.namespaceClientFactory = func(*suiteTarget) (namespaceClient, error) {
			return nil, errors.New("SENTINEL_NS_CLIENT")
		}
		deps.closeTarget = func(*suiteTarget) error {
			return errors.New("SENTINEL_TARGET_CLOSE")
		}
		report, err := runSuite(context.Background(), repoSuiteOptions(t, "cleanup3"), deps)
		if err == nil {
			t.Fatal("expected setup cleanup failure error")
		}
		if report.Passed {
			t.Fatal("report passed on namespace client setup failure")
		}
		for _, issue := range []string{"namespace_client_setup_failed", "suite_environment_restore_failed", "suite_target_cleanup_failed"} {
			if !containsSubstring(report.Errors, issue) {
				t.Fatalf("missing %s in report errors: %+v", issue, report.Errors)
			}
		}
		assertReportHasNoSentinel(t, report, "SENTINEL")
	})
}

type captureAwareTestChannel struct {
	*recordingChannel
	rec            *suiteRecorder
	closeErr       error
	publishErrors  []string
	artifactPath   string
	stopOutcome    captureOutcome
	publishOutcome captureOutcome
	stopCalls      int
	publishCalls   int
}

func (c *captureAwareTestChannel) StopCapture(_ context.Context, outcome captureOutcome) error {
	c.stopCalls++
	c.stopOutcome = outcome
	c.rec.record("capture-stop", c.name, c.createdEnv.Namespace, fmt.Sprintf("passed=%t", outcome.Passed))
	return nil
}

func (c *captureAwareTestChannel) PublishCapture(outcome captureOutcome) capturePublishResult {
	c.publishCalls++
	c.publishOutcome = outcome
	c.rec.record("capture-publish", c.name, c.createdEnv.Namespace, fmt.Sprintf("passed=%t", outcome.Passed))
	_ = os.MkdirAll(filepath.Dir(c.artifactPath), 0o750)
	_ = os.WriteFile(c.artifactPath, []byte("artifact"), 0o600)
	return capturePublishResult{
		Artifacts:    []string{c.artifactPath},
		Errors:       append([]string(nil), c.publishErrors...),
		AllowedNames: []string{filepath.Base(c.artifactPath)},
	}
}

func (c *captureAwareTestChannel) Close(ctx context.Context) error {
	c.rec.record("channel-close", c.name, c.createdEnv.Namespace, "")
	err := c.recordingChannel.Close(ctx)
	if c.closeErr != nil {
		return c.closeErr
	}
	return err
}

func captureAwareFactories(rec *suiteRecorder, artifactRoot string, channels map[string]*captureAwareTestChannel) map[string]channelFactory {
	factories := make(map[string]channelFactory, 2)
	for _, name := range []string{"CLI", "GUI"} {
		channelName := name
		factories[name] = func(env channelEnv) (channel, error) {
			rec.enter(channelName, env)
			channel := &captureAwareTestChannel{
				recordingChannel: &recordingChannel{rec: rec, name: channelName, createdEnv: env},
				rec:              rec,
				artifactPath:     filepath.Join(artifactRoot, strings.ToLower(channelName), "transcript.txt"),
			}
			channels[channelName] = channel
			return channel, nil
		}
	}
	return factories
}

func TestCaseRuntimeSeparatesBaselineAndSolutionVerification(t *testing.T) {
	both := &caseRuntime{spec: &caseSpec{HasBaseline: true, HasVerifyStep: true}}
	if both.verificationComplete() {
		t.Fatal("fresh runtime reported verification complete")
	}
	both.baselineVerified = true
	if both.verificationComplete() {
		t.Fatal("baseline alone completed a feature that requires final verification")
	}
	both.solutionVerified = true
	if !both.verificationComplete() {
		t.Fatal("baseline plus solution verification not complete")
	}
	baselineOnly := &caseRuntime{spec: &caseSpec{HasBaseline: true}}
	if baselineOnly.verificationComplete() {
		t.Fatal("fresh baseline-only runtime complete")
	}
	baselineOnly.baselineVerified = true
	if !baselineOnly.verificationComplete() {
		t.Fatal("baseline-only runtime not complete after baseline assertion")
	}
	verifyOnly := &caseRuntime{spec: &caseSpec{HasVerifyStep: true}}
	verifyOnly.solutionVerified = true
	if !verifyOnly.verificationComplete() {
		t.Fatal("verify-only runtime not complete after final verification")
	}
}

func TestSuiteRemovesRuntimeDirsOnSuccessAndFailure(t *testing.T) {
	repo := repoRootForTest(t)
	checks := loadChecksForSuiteTest(t, filepath.Join(repo, "challenges"), "basic-workload")
	baselineMap := map[string][]string{"basic-workload": {"namespace-exists"}}
	t.Run("success", func(t *testing.T) {
		rec := newSuiteRecorder(map[string][]challenges.Check{"basic-workload": checks}, baselineMap)
		backend := newScriptedNamespaceBackend(rec)
		runtimeParent := t.TempDir()
		deps := suiteTestDeps(t, rec, backend, newMemoryEnv(nil))
		deps.tempDirParent = runtimeParent
		report, err := runSuite(context.Background(), repoSuiteOptions(t, "runrm1"), deps)
		if err != nil || !report.Passed {
			t.Fatalf("runSuite report=%+v err=%v", report, err)
		}
		entries, err := os.ReadDir(runtimeParent)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("runtime directories retained after success: %v", entries)
		}
	})
	t.Run("failure", func(t *testing.T) {
		rec := newSuiteRecorder(map[string][]challenges.Check{"basic-workload": checks}, baselineMap)
		rec.onExecute = func(_ context.Context, env channelEnv, _ command) error {
			if env.Channel == "CLI" {
				return errors.New("failed command")
			}
			return nil
		}
		backend := newScriptedNamespaceBackend(rec)
		runtimeParent := t.TempDir()
		deps := suiteTestDeps(t, rec, backend, newMemoryEnv(nil))
		deps.tempDirParent = runtimeParent
		_, err := runSuite(context.Background(), repoSuiteOptions(t, "runrm2"), deps)
		if err == nil {
			t.Fatal("expected run failure")
		}
		entries, err := os.ReadDir(runtimeParent)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("runtime directories retained after failure: %v", entries)
		}
	})
}

func TestSuiteSameBasenameDifferentDirectoriesDistinctNamespaces(t *testing.T) {
	repo := repoRootForTest(t)
	checks := loadChecksForSuiteTest(t, filepath.Join(repo, "challenges"), "basic-workload")
	rec := newSuiteRecorder(map[string][]challenges.Check{"basic-workload": checks}, map[string][]string{"basic-workload": {"namespace-exists"}})
	backend := newScriptedNamespaceBackend(rec)
	featureTemplate := `Feature: Recipe in %s

  @paired-playability
  Scenario Outline: Baseline through <channel>
    Given I started challenge "basic-workload" through "<channel>"
    Then only these checks pass after Start:
      | check ID |
      | namespace-exists |
    Examples:
      | channel |
      | CLI |
      | GUI |
`
	featuresDir := writeFeatureTree(t, map[string]string{
		"a/recipe.feature": fmt.Sprintf(featureTemplate, "a"),
		"b/recipe.feature": fmt.Sprintf(featureTemplate, "b"),
	})
	opts := repoSuiteOptions(t, "slug1")
	opts.FeaturesDir = featuresDir
	report, err := runSuite(context.Background(), opts, suiteTestDeps(t, rec, backend, newMemoryEnv(nil)))
	if err != nil || !report.Passed || len(report.Examples) != 4 {
		t.Fatalf("report=%+v err=%v", report, err)
	}
	namespaces := map[string]bool{}
	for _, example := range report.Examples {
		namespaces[example.Namespace] = true
	}
	if len(namespaces) != 2 {
		t.Fatalf("expected two distinct namespaces for same-basename features, got %v", namespaces)
	}
	if report.Examples[0].FeatureURI != "a/recipe.feature" || report.Examples[2].FeatureURI != "b/recipe.feature" {
		t.Fatalf("feature order=%s,%s", report.Examples[0].FeatureURI, report.Examples[2].FeatureURI)
	}
}

func TestSuiteCaptureIntegrationOutcomeAndErrors(t *testing.T) {
	repo := repoRootForTest(t)
	checks := loadChecksForSuiteTest(t, filepath.Join(repo, "challenges"), "basic-workload")
	baselineMap := map[string][]string{"basic-workload": {"namespace-exists"}}
	t.Run("capture errors are separate and publication sees final outcome", func(t *testing.T) {
		rec := newSuiteRecorder(map[string][]challenges.Check{"basic-workload": checks}, baselineMap)
		backend := newScriptedNamespaceBackend(rec)
		channels := map[string]*captureAwareTestChannel{}
		deps := suiteTestDeps(t, rec, backend, newMemoryEnv(nil))
		artifactRoot := filepath.Join(t.TempDir(), "capture-artifacts")
		deps.channels = captureAwareFactories(rec, artifactRoot, channels)
		opts := repoSuiteOptions(t, "cap1")
		opts.ArtifactDir = artifactRoot
		report, err := runSuite(context.Background(), opts, deps)
		if err != nil {
			t.Fatalf("runSuite: %v", err)
		}
		if !report.Passed || len(report.Examples) != 2 {
			t.Fatalf("report=%+v", report)
		}
		for _, example := range report.Examples {
			if len(example.Artifacts) != 1 || example.Artifacts[0] == "" {
				t.Fatalf("artifacts missing: %+v", example)
			}
			if !example.Passed {
				t.Fatalf("capture errors changed playability outcome: %+v", example)
			}
		}
		cli := channels["CLI"]
		if cli.stopCalls != 1 || cli.publishCalls != 1 || !cli.stopOutcome.Passed || !cli.publishOutcome.Passed {
			t.Fatalf("CLI capture lifecycle=%+v", cli)
		}
		// Stop capture precedes page/channel close, and publish happens after close.
		events := rec.Events()
		stopSeq, closeSeq, publishSeq := 0, 0, 0
		for _, event := range events {
			if event.Channel != "CLI" {
				continue
			}
			switch event.Kind {
			case "capture-stop":
				if stopSeq == 0 {
					stopSeq = event.Seq
				}
			case "channel-close":
				if closeSeq == 0 {
					closeSeq = event.Seq
				}
			case "capture-publish":
				if publishSeq == 0 {
					publishSeq = event.Seq
				}
			}
		}
		if stopSeq == 0 || closeSeq == 0 || publishSeq == 0 || stopSeq >= closeSeq || closeSeq >= publishSeq {
			t.Fatalf("capture lifecycle order wrong: stop=%d close=%d publish=%d events=%+v", stopSeq, closeSeq, publishSeq, events)
		}
	})
	t.Run("cleanup failure publishes failure outcome", func(t *testing.T) {
		rec := newSuiteRecorder(map[string][]challenges.Check{"basic-workload": checks}, baselineMap)
		backend := newScriptedNamespaceBackend(rec)
		backend.failDelete = true
		channels := map[string]*captureAwareTestChannel{}
		deps := suiteTestDeps(t, rec, backend, newMemoryEnv(nil))
		artifactRoot := filepath.Join(t.TempDir(), "capture-artifacts")
		deps.channels = captureAwareFactories(rec, artifactRoot, channels)
		opts := repoSuiteOptions(t, "cap2")
		opts.ArtifactDir = artifactRoot
		report, err := runSuite(context.Background(), opts, deps)
		if err == nil {
			t.Fatal("expected cleanup failure")
		}
		cli := channels["CLI"]
		if cli == nil || cli.stopCalls != 1 || cli.publishCalls != 1 {
			t.Fatalf("CLI capture calls=%+v", cli)
		}
		if !cli.stopOutcome.Passed || cli.publishOutcome.Passed {
			t.Fatalf("cleanup failure not reflected in capture outcome: stop=%+v publish=%+v", cli.stopOutcome, cli.publishOutcome)
		}
		if report.Passed {
			t.Fatal("report passed after cleanup failure")
		}
	})
	t.Run("capture publish errors do not fail playability", func(t *testing.T) {
		rec := newSuiteRecorder(map[string][]challenges.Check{"basic-workload": checks}, baselineMap)
		backend := newScriptedNamespaceBackend(rec)
		channels := map[string]*captureAwareTestChannel{}
		deps := suiteTestDeps(t, rec, backend, newMemoryEnv(nil))
		artifactRoot := filepath.Join(t.TempDir(), "capture-artifacts")
		deps.channels = captureAwareFactories(rec, artifactRoot, channels)
		// Wrap factory to inject publish errors for both channels.
		original := deps.channels
		deps.channels = map[string]channelFactory{
			"CLI": func(env channelEnv) (channel, error) {
				adapter, err := original["CLI"](env)
				if err == nil {
					channels["CLI"].publishErrors = []string{"capture_publish_failed"}
				}
				return adapter, err
			},
			"GUI": func(env channelEnv) (channel, error) {
				adapter, err := original["GUI"](env)
				if err == nil {
					channels["GUI"].publishErrors = []string{"capture_media_ineligible"}
				}
				return adapter, err
			},
		}
		opts := repoSuiteOptions(t, "cap3")
		opts.ArtifactDir = artifactRoot
		report, err := runSuite(context.Background(), opts, deps)
		if err != nil {
			t.Fatalf("capture errors changed suite outcome: %v", err)
		}
		if !report.Passed {
			t.Fatalf("capture errors failed playability: %+v", report)
		}
		for _, example := range report.Examples {
			if !example.Passed || len(example.CaptureErrors) != 1 {
				t.Fatalf("capture errors not separated: %+v", example)
			}
		}
	})
}

type pendingVerifyChannel struct {
	channel
	calls int
}

func (c *pendingVerifyChannel) Verify(ctx context.Context, env channelEnv) (channelVerifyResponse, error) {
	c.calls++
	if c.calls == 1 {
		return c.channel.Verify(ctx, env)
	}
	passed := make(map[string]bool, len(env.ExpectedChecks))
	for _, check := range env.ExpectedChecks {
		if check.ID != "deployment-available" {
			passed[check.ID] = true
		}
	}
	return responseFor(env.ExpectedChecks, false, passed, map[string]string{
		"deployment-available": "verfuegbare Replikate: 1, erwartet mindestens 3",
	}), nil
}

func TestSuiteTeardownFailuresRetainNamespaceAndUseFinalCaptureOutcome(t *testing.T) {
	repo := repoRootForTest(t)
	checks := loadChecksForSuiteTest(t, filepath.Join(repo, "challenges"), "basic-workload")
	baselineMap := map[string][]string{"basic-workload": {"namespace-exists"}}
	cases := []struct {
		name      string
		wantError string
		setup     func(deps *suiteDeps, rec *suiteRecorder, backend *scriptedNamespaceBackend)
	}{
		{
			name:      "channel close failure",
			wantError: "channel_close_failed",
			setup: func(_ *suiteDeps, rec *suiteRecorder, _ *scriptedNamespaceBackend) {
				rec.onClose = func(_ context.Context, env channelEnv) error {
					if env.Channel == "CLI" {
						return errors.New("SENTINEL_CHANNEL_CLOSE")
					}
					return nil
				}
			},
		},
		{
			name:      "handler drain failure",
			wantError: "fixture_http_drain_failed",
			setup: func(deps *suiteDeps, _ *suiteRecorder, _ *scriptedNamespaceBackend) {
				deps.fixtureDrain = func(*exampleFixture) error {
					return errors.New("SENTINEL_DRAIN")
				}
			},
		},
		{
			name:      "runtime cleanup failure",
			wantError: "fixture_runtime_cleanup_failed",
			setup: func(deps *suiteDeps, _ *suiteRecorder, _ *scriptedNamespaceBackend) {
				deps.fixtureRemoveRuntime = func(*exampleFixture) error {
					return errors.New("SENTINEL_RUNTIME_REMOVE")
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := newSuiteRecorder(map[string][]challenges.Check{"basic-workload": checks}, baselineMap)
			backend := newScriptedNamespaceBackend(rec)
			channels := map[string]*captureAwareTestChannel{}
			deps := suiteTestDeps(t, rec, backend, newMemoryEnv(nil))
			artifactRoot := filepath.Join(t.TempDir(), "capture-artifacts")
			deps.channels = captureAwareFactories(rec, artifactRoot, channels)
			tc.setup(&deps, rec, backend)
			opts := repoSuiteOptions(t, "teardown1")
			opts.ArtifactDir = artifactRoot
			report, err := runSuite(context.Background(), opts, deps)
			if err == nil || report.Passed {
				t.Fatalf("teardown failure not reported: err=%v report=%+v", err, report)
			}
			cli := report.Examples[0]
			if cli.Passed || cli.DeletionState != namespaceDeletionRetained || cli.DeletionAccepted {
				t.Fatalf("CLI example did not retain namespace: %+v", cli)
			}
			if !containsString(cli.Errors, tc.wantError) {
				t.Fatalf("expected %q in errors=%v", tc.wantError, cli.Errors)
			}
			if !backend.Exists(cli.Namespace) {
				t.Fatal("namespace deleted despite teardown failure")
			}
			channel := channels["CLI"]
			if channel == nil || !channel.stopOutcome.Passed || channel.publishOutcome.Passed {
				t.Fatalf("capture outcome not final: channel=%+v", channel)
			}
			assertReportHasNoSentinel(t, report, "SENTINEL")
		})
	}
}

func TestSuiteReportIncludesSanitizedWorkloadDiagnostics(t *testing.T) {
	repo := repoRootForTest(t)
	checks := loadChecksForSuiteTest(t, filepath.Join(repo, "challenges"), "basic-workload")
	baselineMap := map[string][]string{"basic-workload": {"namespace-exists"}}
	rec := newSuiteRecorder(map[string][]challenges.Check{"basic-workload": checks}, baselineMap)
	backend := newScriptedNamespaceBackend(rec)
	deps := suiteTestDeps(t, rec, backend, newMemoryEnv(nil))
	deps.verificationTimeout = 30 * time.Millisecond
	deps.verificationInterval = 5 * time.Millisecond
	deps.namespaceCleanup = namespaceCleanupOptions{Timeout: 100 * time.Millisecond, PollInterval: time.Millisecond}
	originalOpen := deps.openTarget
	deps.openTarget = func(ctx context.Context, opts targetOptions) (*suiteTarget, error) {
		target, err := originalOpen(ctx, opts)
		if err != nil {
			return nil, err
		}
		scheme := runtime.NewScheme()
		deploymentGVR := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
		client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{
			deploymentGVR: "DeploymentList",
		})
		client.PrependReactor("get", "deployments", func(action k8stesting.Action) (bool, runtime.Object, error) {
			getAction, ok := action.(k8stesting.GetAction)
			if !ok {
				return false, nil, nil
			}
			object := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "apps/v1",
				"kind":       "Deployment",
				"metadata": map[string]any{
					"name":      getAction.GetName(),
					"namespace": getAction.GetNamespace(),
					"labels":    map[string]any{"secret": "SENTINEL_DIAGNOSTIC_LABEL"},
				},
				"spec": map[string]any{"replicas": int64(3)},
				"status": map[string]any{
					"availableReplicas": int64(1),
					"readyReplicas":     int64(1),
				},
			}}
			return true, object, nil
		})
		target.Client = client
		return target, nil
	}
	originalCLI := deps.channels["CLI"]
	deps.channels = map[string]channelFactory{
		"CLI": func(env channelEnv) (channel, error) {
			adapter, err := originalCLI(env)
			if err != nil {
				return nil, err
			}
			return &pendingVerifyChannel{channel: adapter}, nil
		},
		"GUI": deps.channels["GUI"],
	}
	opts := repoSuiteOptions(t, "diag1")
	report, err := runSuite(context.Background(), opts, deps)
	if err == nil || report.Passed {
		t.Fatalf("verification timeout not reported: err=%v report=%+v", err, report)
	}
	cli := report.Examples[0]
	if cli.Passed || cli.DeletionState != namespaceDeletionRetained {
		t.Fatalf("CLI example unexpectedly passed/cleaned: %+v", cli)
	}
	foundDeployment := false
	for _, diagnostic := range cli.WorkloadDiagnostics {
		if diagnostic.Kind == "Deployment" && diagnostic.Name == "web" && diagnostic.Exists && diagnostic.AvailableReplicas != nil && *diagnostic.AvailableReplicas == 1 {
			foundDeployment = true
		}
	}
	if !foundDeployment {
		t.Fatalf("workload diagnostics missing from report: %+v", cli.WorkloadDiagnostics)
	}
	encoded, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "SENTINEL") {
		t.Fatalf("report leaked raw diagnostic content: %s", encoded)
	}
	if err := json.Unmarshal(encoded, &Report{}); err != nil {
		t.Fatalf("report JSON malformed: %v", err)
	}
}

func TestSuiteCaptureSetupFailureIsBestEffortAndGUIOnly(t *testing.T) {
	repo := repoRootForTest(t)
	checks := loadChecksForSuiteTest(t, filepath.Join(repo, "challenges"), "basic-workload")
	baselineMap := map[string][]string{"basic-workload": {"namespace-exists"}}
	rec := newSuiteRecorder(map[string][]challenges.Check{"basic-workload": checks}, baselineMap)
	backend := newScriptedNamespaceBackend(rec)
	deps := suiteTestDeps(t, rec, backend, newMemoryEnv(nil))
	calls := 0
	deps.captureStagingParent = func(string) (string, error) {
		calls++
		return "", errors.New("SENTINEL_CAPTURE_STAGING_FAILURE")
	}
	opts := repoSuiteOptions(t, "capture-setup1")
	opts.Screenshots = captureAlways
	opts.ArtifactDir = filepath.Join(t.TempDir(), "artifacts")
	report, err := runSuite(context.Background(), opts, deps)
	if err != nil || !report.Passed || len(report.Examples) != 2 {
		t.Fatalf("capture setup failure altered playability: err=%v report=%+v", err, report)
	}
	if calls != 1 {
		t.Fatalf("capture staging parent requested %d times, want GUI only", calls)
	}
	cli, gui := report.Examples[0], report.Examples[1]
	if !cli.Passed || !gui.Passed {
		t.Fatalf("examples failed after capture setup error: cli=%+v gui=%+v", cli, gui)
	}
	if len(cli.CaptureErrors) != 0 {
		t.Fatalf("CLI received capture setup error: %v", cli.CaptureErrors)
	}
	if !containsString(gui.CaptureErrors, "capture_staging_failed") {
		t.Fatalf("GUI capture setup failure not reported: %+v", gui)
	}
	assertReportHasNoSentinel(t, report, "SENTINEL")
}

func TestSuiteDepsHonorsConfiguredSuiteMediaBudget(t *testing.T) {
	opts := repoSuiteOptions(t, "budget1")
	opts.CaptureLimits = CaptureLimits{SuiteMediaBudget: 12345}
	normalized, err := normalizeSuiteOptions(opts)
	if err != nil {
		t.Fatal(err)
	}
	deps := suiteDeps{}.withDefaults(normalized)
	if deps.mediaBudget == nil || deps.mediaBudget.limit != 12345 {
		t.Fatalf("suite media budget limit not honored: %+v", deps.mediaBudget)
	}
}

func TestNormalizeSuiteOptionsValidation(t *testing.T) {
	opts, err := normalizeSuiteOptions(Options{RepoRoot: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if opts.Concurrency != 1 || opts.BrowserConcurrency != 1 || opts.Screenshots != "on-failure" || opts.Video != "off" {
		t.Fatalf("normalized=%+v", opts)
	}
	bad := []Options{
		{RepoRoot: t.TempDir(), Concurrency: -1},
		{RepoRoot: t.TempDir(), BrowserConcurrency: -1},
		{RepoRoot: t.TempDir(), Screenshots: "bad"},
		{RepoRoot: t.TempDir(), Video: "bad"},
		{RepoRoot: t.TempDir(), RunID: "BAD"},
	}
	for _, option := range bad {
		if _, err := normalizeSuiteOptions(option); err == nil {
			t.Fatalf("expected option validation failure: %+v", option)
		}
	}
}

type cancelOnDeleteNamespaceClient struct {
	namespaceClient
	cancel  context.CancelFunc
	deletes int
}

func (c *cancelOnDeleteNamespaceClient) Delete(ctx context.Context, name string, opts metav1.DeleteOptions) error {
	c.deletes++
	c.cancel()
	return c.namespaceClient.Delete(ctx, name, opts)
}

func suiteCancelDuringCleanupFixture(t *testing.T) (context.Context, Options, suiteDeps, *scriptedNamespaceBackend, *cancelOnDeleteNamespaceClient) {
	t.Helper()
	repo := repoRootForTest(t)
	checks := loadChecksForSuiteTest(t, filepath.Join(repo, "challenges"), "basic-workload")
	rec := newSuiteRecorder(map[string][]challenges.Check{"basic-workload": checks}, map[string][]string{"basic-workload": {"namespace-exists"}})
	backend := newScriptedNamespaceBackend(rec)
	featuresDir := writeFeatureTree(t, map[string]string{
		"cancel/cleanup.feature": `Feature: Parent cancellation during final cleanup

  Scenario Outline: Cleanup completes independently of the parent context through <channel>
    Given I started challenge "basic-workload" through "<channel>"
    Then only these checks pass after Start:
      | check ID         |
      | namespace-exists |

    Examples:
      | channel |
      | CLI     |
`,
	})
	opts := repoSuiteOptions(t, "cancel1")
	opts.FeaturesDir = featuresDir
	deps := suiteTestDeps(t, rec, backend, newMemoryEnv(nil))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	wrapper := &cancelOnDeleteNamespaceClient{namespaceClient: backend, cancel: cancel}
	deps.namespaceClientFactory = func(*suiteTarget) (namespaceClient, error) {
		backend.rec = rec
		return wrapper, nil
	}
	return ctx, opts, deps, backend, wrapper
}

func TestSuiteParentCancelDuringFinalCleanupPropagatesError(t *testing.T) {
	ctx, opts, deps, backend, wrapper := suiteCancelDuringCleanupFixture(t)
	report, err := runSuite(ctx, opts, deps)
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatalf("parent context was not canceled during cleanup: %v", ctx.Err())
	}
	if wrapper.deletes != 1 {
		t.Fatalf("namespace cleanup calls=%d want 1", wrapper.deletes)
	}
	if err == nil {
		t.Fatal("runSuite swallowed parent cancellation during final example cleanup")
	}
	if report.Passed {
		t.Fatal("canceled suite must not be reported as passed")
	}
	if len(report.Examples) != 1 || !report.Examples[0].Passed {
		t.Fatalf("final example should pass independently of parent cancellation: %+v", report.Examples)
	}
	example := report.Examples[0]
	if example.DeletionState != namespaceDeletionConfirmed || !example.DeletionAccepted {
		t.Fatalf("independent namespace cleanup did not confirm absence: %+v", example)
	}
	if backend.Exists(example.Namespace) {
		t.Fatalf("namespace %q still exists after independent cleanup", example.Namespace)
	}
	hasRunFailure := false
	for _, message := range report.Errors {
		if message == "suite_run_failed" {
			hasRunFailure = true
		}
	}
	if !hasRunFailure {
		t.Fatalf("report missing suite_run_failed error: %v", report.Errors)
	}
}

func TestRunScheduledCasesParentCancelDuringFinalCleanupReturnsCanceled(t *testing.T) {
	ctx, opts, deps, backend, wrapper := suiteCancelDuringCleanupFixture(t)
	normalized, err := normalizeSuiteOptions(opts)
	if err != nil {
		t.Fatal(err)
	}
	deps = deps.withDefaults(normalized)
	cases, err := preflightSuite(normalized, deps)
	if err != nil {
		t.Fatal(err)
	}
	target, err := deps.openTarget(ctx, targetOptions{RepoRoot: normalized.RepoRoot})
	if err != nil {
		t.Fatal(err)
	}
	nsClient, err := deps.namespaceClientFactory(target)
	if err != nil {
		t.Fatal(err)
	}
	results, err := runScheduledCases(ctx, normalized, deps, target, nsClient, nil, cases)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("runScheduledCases error=%v want context.Canceled", err)
	}
	if wrapper.deletes != 1 {
		t.Fatalf("namespace cleanup calls=%d want 1", wrapper.deletes)
	}
	if len(results) != 1 || !results[0].Passed || results[0].DeletionState != namespaceDeletionConfirmed {
		t.Fatalf("final example cleanup did not complete independently: %+v", results)
	}
	if backend.Exists(results[0].Namespace) {
		t.Fatalf("namespace %q still exists after independent cleanup", results[0].Namespace)
	}
}
