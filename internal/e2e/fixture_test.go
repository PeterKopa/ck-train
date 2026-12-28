package main

import (
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/PeterKopa/ck-train/internal/app"
	"github.com/PeterKopa/ck-train/internal/challenges"
	"github.com/PeterKopa/ck-train/internal/progress"
	"go.yaml.in/yaml/v4"
)

func repoRootForTest(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func copyShippedChallenge(t *testing.T, id string) string {
	t.Helper()
	challengesRoot := t.TempDir()
	source := filepath.Join(repoRootForTest(t), "challenges", id)
	destination := filepath.Join(challengesRoot, id)
	if err := copyChallengeTree(source, destination); err != nil {
		t.Fatal(err)
	}
	return challengesRoot
}

func snapshotTree(t *testing.T, root string) map[string][]byte {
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
		content, err := os.ReadFile(path) //nolint:gosec // path is a test-controlled temporary fixture file. //nolint:gosec // test walks a controlled temporary fixture tree.
		if err != nil {
			return err
		}
		files[filepath.ToSlash(rel)] = content
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func readFileString(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile(path) //nolint:gosec // path is a test-controlled temporary fixture file.
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

func overwriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPlanFixtureRemapsShippedBasicWorkload(t *testing.T) {
	challengesRoot := copyShippedChallenge(t, "basic-workload")
	sourceDir := filepath.Join(challengesRoot, "basic-workload")
	before := snapshotTree(t, sourceDir)
	newNamespace := "ck-train-e2e-abc-basic-workload"

	plan, err := planFixture(fixtureOptions{
		ChallengesDir: challengesRoot,
		ChallengeID:   "basic-workload",
		Namespace:     newNamespace,
	})
	if err != nil {
		t.Fatalf("planFixture: %v", err)
	}
	wantRewrites := []string{"challenge.yaml", "setup/namespace.yaml", "solution/solution.yaml"}
	if len(plan.rewrites) != len(wantRewrites) {
		t.Fatalf("rewrites=%v want %v", mapKeys(plan.rewrites), wantRewrites)
	}
	for _, rel := range wantRewrites {
		if _, ok := plan.rewrites[rel]; !ok {
			t.Fatalf("missing rewrite %q in %v", rel, mapKeys(plan.rewrites))
		}
	}

	root := filepath.Join(t.TempDir(), "challenges")
	prepared, err := plan.materialize(root)
	if err != nil {
		t.Fatalf("materialize: %v", err)
	}
	if prepared.Namespace != newNamespace {
		t.Fatalf("namespace=%q", prepared.Namespace)
	}
	if prepared.Challenge.Metadata.ID != "basic-workload" {
		t.Fatalf("id=%q", prepared.Challenge.Metadata.ID)
	}
	if len(prepared.Challenge.Spec.Checks) != 9 {
		t.Fatalf("checks=%d", len(prepared.Challenge.Spec.Checks))
	}
	if prepared.NamespaceObject.GetName() != newNamespace || prepared.NamespaceObject.GetKind() != "Namespace" {
		t.Fatalf("namespace object=%+v", prepared.NamespaceObject.Object)
	}
	checkByID := map[string]challenges.Check{}
	for _, check := range prepared.Challenge.Spec.Checks {
		checkByID[check.ID] = check
	}
	if got := checkByID["namespace-exists"]; got.Resource.Name != newNamespace {
		t.Fatalf("namespace check name=%q", got.Resource.Name)
	}
	if got := checkByID["deployment-exists"]; got.Resource.Namespace != newNamespace {
		t.Fatalf("deployment check namespace=%q", got.Resource.Namespace)
	}
	if got := checkByID["service-port"]; got.Resource.Namespace != newNamespace {
		t.Fatalf("service check namespace=%q", got.Resource.Namespace)
	}
	if got := checkByID["service-selector"]; got.Type != "service_selector_matches" {
		t.Fatalf("service selector check type=%q", got.Type)
	}
	if got := checkByID["service-selector"]; got.Resource.Namespace != newNamespace {
		t.Fatalf("service selector check namespace=%q", got.Resource.Namespace)
	}
	if got := checkByID["service-selector"]; !reflect.DeepEqual(got.Labels, map[string]string{"app": "web"}) {
		t.Fatalf("service selector check labels=%v", got.Labels)
	}
	if strings.Contains(prepared.Challenge.Spec.Summary, "exam-basic") {
		t.Fatalf("summary retained old namespace: %q", prepared.Challenge.Spec.Summary)
	}
	foundInstructionNamespace := false
	for _, instruction := range prepared.Challenge.Spec.Instructions {
		if strings.Contains(instruction, "exam-basic") {
			t.Fatalf("instruction retained old namespace: %q", instruction)
		}
		if strings.Contains(instruction, newNamespace) {
			foundInstructionNamespace = true
		}
	}
	if !foundInstructionNamespace {
		t.Fatalf("instructions were not remapped: %#v", prepared.Challenge.Spec.Instructions)
	}
	for _, check := range prepared.Challenge.Spec.Checks {
		if strings.Contains(check.Message, "exam-basic") {
			t.Fatalf("check message retained old namespace: %q", check.Message)
		}
	}
	_, hintContent, err := prepared.Challenge.HintContent(1)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(hintContent, "exam-basic") || !strings.Contains(hintContent, newNamespace) {
		t.Fatalf("hint content=%q", hintContent)
	}

	manifestFiles := []string{
		"setup/namespace.yaml",
		"solution/solution.yaml",
	}
	for _, rel := range manifestFiles {
		content := readFileString(t, filepath.Join(prepared.Root, "basic-workload", filepath.FromSlash(rel)))
		if strings.Contains(content, "exam-basic") {
			t.Fatalf("%s retained old namespace:\n%s", rel, content)
		}
		if !strings.Contains(content, newNamespace) {
			t.Fatalf("%s does not contain new namespace:\n%s", rel, content)
		}
	}
	solutionBytes := []byte(readFileString(t, filepath.Join(prepared.Root, "basic-workload", "solution", "solution.yaml")))
	docs := decodeYAMLDocumentsForTest(t, solutionBytes)
	if len(docs) != 2 {
		t.Fatalf("solution documents=%d want 2", len(docs))
	}

	after := snapshotTree(t, sourceDir)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("source challenge tree was modified")
	}
}

func TestPlanFixtureRemapsShippedBrokenDeployment(t *testing.T) {
	challengesRoot := copyShippedChallenge(t, "broken-deployment")
	sourceDir := filepath.Join(challengesRoot, "broken-deployment")
	before := snapshotTree(t, sourceDir)
	newNamespace := "ck-train-e2e-abc-broken-deployment"

	plan, err := planFixture(fixtureOptions{
		ChallengesDir: challengesRoot,
		ChallengeID:   "broken-deployment",
		Namespace:     newNamespace,
	})
	if err != nil {
		t.Fatalf("planFixture: %v", err)
	}
	wantRewrites := []string{"challenge.yaml", "setup/namespace.yaml", "setup/deployment.yaml", "solution/solution.yaml"}
	if len(plan.rewrites) != len(wantRewrites) {
		t.Fatalf("rewrites=%v want %v", mapKeys(plan.rewrites), wantRewrites)
	}
	for _, rel := range wantRewrites {
		if _, ok := plan.rewrites[rel]; !ok {
			t.Fatalf("missing rewrite %q in %v", rel, mapKeys(plan.rewrites))
		}
	}

	root := filepath.Join(t.TempDir(), "challenges")
	prepared, err := plan.materialize(root)
	if err != nil {
		t.Fatalf("materialize: %v", err)
	}
	if prepared.Namespace != newNamespace {
		t.Fatalf("namespace=%q", prepared.Namespace)
	}
	if prepared.Challenge.Metadata.ID != "broken-deployment" {
		t.Fatalf("id=%q", prepared.Challenge.Metadata.ID)
	}
	if len(prepared.Challenge.Spec.Checks) != 4 {
		t.Fatalf("checks=%d", len(prepared.Challenge.Spec.Checks))
	}
	if prepared.NamespaceObject.GetName() != newNamespace || prepared.NamespaceObject.GetKind() != "Namespace" {
		t.Fatalf("namespace object=%+v", prepared.NamespaceObject.Object)
	}
	checkByID := map[string]challenges.Check{}
	for _, check := range prepared.Challenge.Spec.Checks {
		checkByID[check.ID] = check
	}
	if got := checkByID["deployment-exists"]; got.Resource.Namespace != newNamespace {
		t.Fatalf("deployment check namespace=%q", got.Resource.Namespace)
	}
	if got := checkByID["deployment-replicas"]; got.Resource.Namespace != newNamespace {
		t.Fatalf("replicas check namespace=%q", got.Resource.Namespace)
	}
	if strings.Contains(prepared.Challenge.Spec.Summary, "exam-repair") {
		t.Fatalf("summary retained old namespace: %q", prepared.Challenge.Spec.Summary)
	}
	foundInstructionNamespace := false
	for _, instruction := range prepared.Challenge.Spec.Instructions {
		if strings.Contains(instruction, "exam-repair") {
			t.Fatalf("instruction retained old namespace: %q", instruction)
		}
		if strings.Contains(instruction, newNamespace) {
			foundInstructionNamespace = true
		}
	}
	if !foundInstructionNamespace {
		t.Fatalf("instructions were not remapped: %#v", prepared.Challenge.Spec.Instructions)
	}
	for _, check := range prepared.Challenge.Spec.Checks {
		if strings.Contains(check.Message, "exam-repair") {
			t.Fatalf("check message retained old namespace: %q", check.Message)
		}
	}
	for index := range prepared.Challenge.Spec.Hints {
		_, hintContent, err := prepared.Challenge.HintContent(index)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(hintContent, "exam-repair") || !strings.Contains(hintContent, newNamespace) {
			t.Fatalf("hints[%d] content=%q", index, hintContent)
		}
	}

	manifestFiles := []string{
		"setup/namespace.yaml",
		"setup/deployment.yaml",
		"solution/solution.yaml",
	}
	for _, rel := range manifestFiles {
		content := readFileString(t, filepath.Join(prepared.Root, "broken-deployment", filepath.FromSlash(rel)))
		if strings.Contains(content, "exam-repair") {
			t.Fatalf("%s retained old namespace:\n%s", rel, content)
		}
		if !strings.Contains(content, newNamespace) {
			t.Fatalf("%s does not contain new namespace:\n%s", rel, content)
		}
	}
	solutionBytes := []byte(readFileString(t, filepath.Join(prepared.Root, "broken-deployment", "solution", "solution.yaml")))
	docs := decodeYAMLDocumentsForTest(t, solutionBytes)
	if len(docs) != 1 {
		t.Fatalf("solution documents=%d want 1", len(docs))
	}

	after := snapshotTree(t, sourceDir)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("source challenge tree was modified")
	}
}

func TestPlanFixtureRemapsShippedBrokenServiceSelector(t *testing.T) {
	const (
		id           = "broken-service-selector"
		oldNamespace = "exam-selector"
		newNamespace = "ck-train-e2e-abc-broken-service-selector"
	)
	challengesRoot := copyShippedChallenge(t, id)
	sourceDir := filepath.Join(challengesRoot, id)
	before := snapshotTree(t, sourceDir)

	plan, err := planFixture(fixtureOptions{
		ChallengesDir: challengesRoot,
		ChallengeID:   id,
		Namespace:     newNamespace,
	})
	if err != nil {
		t.Fatalf("planFixture: %v", err)
	}
	wantRewrites := []string{
		"challenge.yaml",
		"setup/namespace.yaml",
		"setup/deployment.yaml",
		"setup/service.yaml",
		"solution/solution.yaml",
	}
	if len(plan.rewrites) != len(wantRewrites) {
		t.Fatalf("rewrites=%v want %v", mapKeys(plan.rewrites), wantRewrites)
	}
	for _, rel := range wantRewrites {
		if _, ok := plan.rewrites[rel]; !ok {
			t.Fatalf("missing rewrite %q in %v", rel, mapKeys(plan.rewrites))
		}
	}

	prepared, err := plan.materialize(filepath.Join(t.TempDir(), "challenges"))
	if err != nil {
		t.Fatalf("materialize: %v", err)
	}
	if prepared.Namespace != newNamespace {
		t.Fatalf("namespace=%q", prepared.Namespace)
	}
	if prepared.Challenge.Metadata.ID != id {
		t.Fatalf("id=%q", prepared.Challenge.Metadata.ID)
	}
	if prepared.NamespaceObject.GetName() != newNamespace || prepared.NamespaceObject.GetKind() != "Namespace" {
		t.Fatalf("namespace object=%+v", prepared.NamespaceObject.Object)
	}
	wantChecks := []struct {
		id, typ, apiVersion, kind, name, field, value string
		labels                                        map[string]string
		port, targetPort                              int32
		valueMap                                      map[string]any
	}{
		{id: "deployment-exists", typ: "resource_exists", apiVersion: "apps/v1", kind: "Deployment", name: "web"},
		{id: "service-exists", typ: "resource_exists", apiVersion: "v1", kind: "Service", name: "web"},
		{id: "deployment-label", typ: "field_equals", apiVersion: "apps/v1", kind: "Deployment", name: "web", field: "spec.template.metadata.labels.app", value: "web"},
		{id: "service-port", typ: "service_port", apiVersion: "v1", kind: "Service", name: "web", port: 80, targetPort: 80},
		{id: "service-selector", typ: "service_selector_matches", apiVersion: "v1", kind: "Service", name: "web", labels: map[string]string{"app": "web"}},
		{id: "service-selector-exact", typ: "field_equals", apiVersion: "v1", kind: "Service", name: "web", field: "spec.selector", valueMap: map[string]any{"app": "web"}},
	}
	if len(prepared.Challenge.Spec.Checks) != len(wantChecks) {
		t.Fatalf("checks=%d want %d", len(prepared.Challenge.Spec.Checks), len(wantChecks))
	}
	for i, want := range wantChecks {
		got := prepared.Challenge.Spec.Checks[i]
		if got.ID != want.id || got.Type != want.typ ||
			got.Resource.APIVersion != want.apiVersion || got.Resource.Kind != want.kind ||
			got.Resource.Namespace != newNamespace || got.Resource.Name != want.name ||
			got.Field != want.field || got.Port != want.port || got.TargetPort != want.targetPort ||
			!reflect.DeepEqual(got.Labels, want.labels) {
			t.Errorf("spec.checks[%d] = %+v, want %+v", i, got, want)
		}
		if want.value != "" && fmt.Sprint(got.Value) != want.value {
			t.Errorf("spec.checks[%d].value = %v, want %q", i, got.Value, want.value)
		}
		if want.valueMap != nil && !reflect.DeepEqual(got.Value, want.valueMap) {
			t.Errorf("spec.checks[%d].value = %#v, want %#v", i, got.Value, want.valueMap)
		}
	}

	registry, err := challenges.LoadDir(challengesRoot)
	if err != nil {
		t.Fatal(err)
	}
	source, ok := registry.Get(id)
	if !ok {
		t.Fatal("missing shipped challenge")
	}
	c := prepared.Challenge
	remap := func(field, before, after string) bool {
		t.Helper()
		want := strings.ReplaceAll(before, oldNamespace, newNamespace)
		if after != want || strings.Contains(after, oldNamespace) {
			t.Errorf("%s = %q, want %q", field, after, want)
		}
		return strings.Contains(before, oldNamespace) && strings.Contains(after, newNamespace)
	}
	summaryRemapped, instructionsRemapped := false, false
	hintsRemapped, checksRemapped := false, false
	for _, locale := range []string{"de", "en"} {
		remap("metadata.titleI18n."+locale, source.Metadata.TitleI18n[locale], c.Metadata.TitleI18n[locale])
		summaryRemapped = remap("spec.summaryI18n."+locale, source.Spec.SummaryI18n[locale], c.Spec.SummaryI18n[locale]) || summaryRemapped
		remap("spec.solution.explanationI18n."+locale, source.Spec.Solution.ExplanationI18n[locale], c.Spec.Solution.ExplanationI18n[locale])
		steps := strings.Join(source.Spec.InstructionsI18n[locale], "\n")
		instructionsRemapped = remap("spec.instructionsI18n."+locale, steps, strings.Join(c.Spec.InstructionsI18n[locale], "\n")) || instructionsRemapped
	}
	for i, hint := range source.Spec.Hints {
		for _, locale := range []string{"de", "en"} {
			remap(fmt.Sprintf("spec.hints[%d].titleI18n.%s", i, locale), hint.TitleI18n[locale], c.Spec.Hints[i].TitleI18n[locale])
			hintsRemapped = remap(fmt.Sprintf("spec.hints[%d].textI18n.%s", i, locale), hint.TextI18n[locale], c.Spec.Hints[i].TextI18n[locale]) || hintsRemapped
		}
	}
	for i, check := range source.Spec.Checks {
		for _, locale := range []string{"de", "en"} {
			checksRemapped = remap(fmt.Sprintf("spec.checks[%d].messageI18n.%s", i, locale), check.MessageI18n[locale], c.Spec.Checks[i].MessageI18n[locale]) || checksRemapped
		}
	}
	for field, remapped := range map[string]bool{
		"summary": summaryRemapped, "instructions": instructionsRemapped,
		"hints": hintsRemapped, "checks": checksRemapped,
	} {
		if !remapped {
			t.Errorf("%s text was not remapped from %q to %q", field, oldNamespace, newNamespace)
		}
	}

	materializedDir := filepath.Join(prepared.Root, id)
	for _, rel := range wantRewrites[1:] {
		content := readFileString(t, filepath.Join(materializedDir, filepath.FromSlash(rel)))
		if strings.Contains(content, oldNamespace) || !strings.Contains(content, newNamespace) {
			t.Errorf("materialized %s namespace remapping incomplete:\n%s", rel, content)
		}
	}
	manifestOf := func(rel string) *yaml.Node {
		t.Helper()
		docs := decodeYAMLDocumentsForTest(t, []byte(readFileString(t, filepath.Join(materializedDir, filepath.FromSlash(rel)))))
		if len(docs) != 1 {
			t.Fatalf("%s documents=%d want 1", rel, len(docs))
		}
		return docs[0].Content[0]
	}
	assertIdentity := func(rel, apiVersion, kind, name string, withNamespace bool) *yaml.Node {
		t.Helper()
		root := manifestOf(rel)
		if got, err := scalarStringField(root, "apiVersion"); err != nil || got != apiVersion {
			t.Errorf("%s apiVersion = %q (err=%v), want %q", rel, got, err, apiVersion)
		}
		if got, err := scalarStringField(root, "kind"); err != nil || got != kind {
			t.Errorf("%s kind = %q (err=%v), want %q", rel, got, err, kind)
		}
		if got, err := scalarStringField(root, "metadata", "name"); err != nil || got != name {
			t.Errorf("%s metadata.name = %q (err=%v), want %q", rel, got, err, name)
		}
		if withNamespace {
			if got, err := scalarStringField(root, "metadata", "namespace"); err != nil || got != newNamespace {
				t.Errorf("%s metadata.namespace = %q (err=%v), want %q", rel, got, err, newNamespace)
			}
		}
		return root
	}
	assertIdentity("setup/namespace.yaml", "v1", "Namespace", newNamespace, false)
	deploymentRoot := assertIdentity("setup/deployment.yaml", "apps/v1", "Deployment", "web", true)
	for _, path := range [][]string{
		{"spec", "selector", "matchLabels", "app"},
		{"spec", "template", "metadata", "labels", "app"},
	} {
		if got, err := scalarStringField(deploymentRoot, path...); err != nil || got != "web" {
			t.Errorf("setup/deployment.yaml %v = %q (err=%v), want web", path, got, err)
		}
	}
	rawScalarField := func(node *yaml.Node, path ...string) (string, error) {
		t.Helper()
		current := node
		label := "root"
		for _, key := range path {
			entries, err := mappingEntries(current, label)
			if err != nil {
				return "", err
			}
			next, ok := entries[key]
			if !ok {
				return "", fmt.Errorf("%s.%s is required", label, key)
			}
			current = next
			label = label + "." + key
		}
		if current == nil || current.Kind != yaml.ScalarNode {
			return "", fmt.Errorf("%s must be a scalar", label)
		}
		return current.Value, nil
	}
	if got, err := rawScalarField(deploymentRoot, "spec", "replicas"); err != nil || got != "1" {
		t.Errorf("setup/deployment.yaml spec.replicas = %q (err=%v), want 1", got, err)
	}
	spec, err := mappingField(deploymentRoot, "setup/deployment.yaml", "spec")
	if err != nil {
		t.Fatal(err)
	}
	template, err := mappingField(spec, "setup/deployment.yaml.spec", "template")
	if err != nil {
		t.Fatal(err)
	}
	templateSpec, err := mappingField(template, "setup/deployment.yaml.spec.template", "spec")
	if err != nil {
		t.Fatal(err)
	}
	containers, err := mappingField(templateSpec, "setup/deployment.yaml.spec.template.spec", "containers")
	if err != nil {
		t.Fatal(err)
	}
	if len(containers.Content) != 1 {
		t.Fatalf("containers=%d want 1", len(containers.Content))
	}
	if got, err := scalarStringField(containers.Content[0], "name"); err != nil || got != "web" {
		t.Errorf("container name = %q (err=%v), want web", got, err)
	}
	if got, err := scalarStringField(containers.Content[0], "image"); err != nil || got != "nginx:1.27" {
		t.Errorf("container image = %q (err=%v), want nginx:1.27", got, err)
	}
	containerPorts, err := mappingField(containers.Content[0], "containers[0]", "ports")
	if err != nil {
		t.Fatal(err)
	}
	if len(containerPorts.Content) != 1 {
		t.Fatalf("container ports=%d want 1", len(containerPorts.Content))
	}
	if got, err := rawScalarField(containerPorts.Content[0], "containerPort"); err != nil || got != "80" {
		t.Errorf("container ports[0].containerPort = %q (err=%v), want 80", got, err)
	}
	assertExactSelector := func(rel string, root *yaml.Node, want map[string]string) {
		t.Helper()
		specNode, err := mappingField(root, rel, "spec")
		if err != nil {
			t.Fatal(err)
		}
		selector, err := mappingField(specNode, rel+".spec", "selector")
		if err != nil {
			t.Fatal(err)
		}
		entries, err := mappingEntries(selector, rel+".spec.selector")
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != len(want) {
			t.Fatalf("%s spec.selector = %d keys, want %v", rel, len(entries), want)
		}
		for key, expected := range want {
			node, ok := entries[key]
			if !ok {
				t.Errorf("%s spec.selector missing %q, want %q", rel, key, expected)
				continue
			}
			if got, err := scalarString(node, rel+".spec.selector."+key); err != nil || got != expected {
				t.Errorf("%s spec.selector.%s = %q (err=%v), want %q", rel, key, got, err, expected)
			}
		}
	}
	setupServiceRoot := assertIdentity("setup/service.yaml", "v1", "Service", "web", true)
	assertExactSelector("setup/service.yaml", setupServiceRoot, map[string]string{"app": "web-typo"})
	solutionServiceRoot := assertIdentity("solution/solution.yaml", "v1", "Service", "web", true)
	assertExactSelector("solution/solution.yaml", solutionServiceRoot, map[string]string{"app": "web"})
	for _, svc := range []struct {
		rel  string
		root *yaml.Node
	}{
		{"setup/service.yaml", setupServiceRoot},
		{"solution/solution.yaml", solutionServiceRoot},
	} {
		if got, err := scalarStringField(svc.root, "spec", "type"); err != nil || got != "ClusterIP" {
			t.Errorf("%s spec.type = %q (err=%v), want ClusterIP", svc.rel, got, err)
		}
		spec, err := mappingField(svc.root, svc.rel, "spec")
		if err != nil {
			t.Fatal(err)
		}
		ports, err := mappingField(spec, svc.rel+".spec", "ports")
		if err != nil {
			t.Fatal(err)
		}
		if len(ports.Content) != 1 {
			t.Fatalf("%s ports=%d want 1", svc.rel, len(ports.Content))
		}
		for key, want := range map[string]string{"port": "80", "targetPort": "80", "protocol": "TCP"} {
			if got, err := rawScalarField(ports.Content[0], key); err != nil || got != want {
				t.Errorf("%s ports[0].%s = %q (err=%v), want %q", svc.rel, key, got, err, want)
			}
		}
	}

	if after := snapshotTree(t, sourceDir); !reflect.DeepEqual(before, after) {
		t.Fatalf("source challenge tree was modified")
	}
}

func decodeYAMLDocumentsForTest(t *testing.T, content []byte) []*yaml.Node {
	t.Helper()
	docs, err := decodeYAMLDocuments(content)
	if err != nil {
		t.Fatalf("decode YAML: %v", err)
	}
	return docs
}

func mapKeys[V any](input map[string]V) []string {
	keys := make([]string, 0, len(input))
	for key := range input {
		keys = append(keys, key)
	}
	return keys
}

func writeFixtureChallenge(t *testing.T, root, id string, files map[string]string) {
	t.Helper()
	dir := filepath.Join(root, id)
	for rel, content := range files {
		path := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func syntheticChallengeYAML(id, namespace, checkYAML string) string {
	return `apiVersion: cktrain.dev/v1alpha1
kind: Challenge
metadata:
  id: ` + id + `
  title: Synthetic
  difficulty: beginner
  tags:
    - synthetic
spec:
  cluster: kind
  summary: Work in the ` + namespace + ` namespace.
  instructions:
    - Use namespace ` + namespace + `.
  setup:
    apply:
      - setup/deploy.yaml
  reset:
    delete:
      - solution/solution.yaml
  solution:
    file: solution/solution.yaml
  checks:
` + checkYAML
}

func syntheticHintChallengeYAML(id, namespace, hintsYAML string) string {
	return `apiVersion: cktrain.dev/v1alpha1
kind: Challenge
metadata:
  id: ` + id + `
  title: Synthetic
  difficulty: beginner
  tags:
    - synthetic
spec:
  cluster: kind
  summary: Work in the ` + namespace + ` namespace.
  instructions:
    - Use namespace ` + namespace + `.
  setup:
    apply:
      - setup/namespace.yaml
  reset:
    delete:
      - solution/solution.yaml
      - setup/namespace.yaml
  hints:
` + hintsYAML + `  solution:
    file: solution/solution.yaml
  checks:
    - id: namespace-exists
      type: resource_exists
      message: Namespace ` + namespace + ` existiert.
      resource:
        apiVersion: v1
        kind: Namespace
        name: ` + namespace + `
`
}

func writeSelfContainedHintChallenge(t *testing.T, root, id, hintsYAML string, extraFiles map[string]string) {
	t.Helper()
	if err := os.RemoveAll(filepath.Join(root, id)); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"challenge.yaml":         syntheticHintChallengeYAML(id, "exam-basic", hintsYAML),
		"setup/namespace.yaml":   "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: exam-basic\n",
		"solution/solution.yaml": syntheticSolution,
	}
	for rel, content := range extraFiles {
		files[rel] = content
	}
	writeFixtureChallenge(t, root, id, files)
}

func syntheticMultilingualHintChallengeYAML(id, namespace, hintsYAML, extraChecksYAML string) string {
	return `apiVersion: cktrain.dev/v1alpha1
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
  hints:
` + hintsYAML + `  solution:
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
` + extraChecksYAML
}

func syntheticInlineMultilingualChallengeYAML(id, namespace string) string {
	return syntheticMultilingualHintChallengeYAML(id, namespace, `    - titleI18n:
        de: Tipp eins `+namespace+`
        en: Hint one `+namespace+`
      textI18n:
        de: Hinweis eins im Namespace `+namespace+`.
        en: Hint one in the `+namespace+` namespace.
    - titleI18n:
        de: Tipp zwei `+namespace+`
        en: Hint two `+namespace+`
      textI18n:
        de: Hinweis zwei im Namespace `+namespace+`.
        en: Hint two in the `+namespace+` namespace.
`, `    - id: deployment-exists
      type: resource_exists
      messageI18n:
        de: Deployment api existiert in `+namespace+`.
        en: Deployment api exists in `+namespace+`.
      resource:
        apiVersion: apps/v1
        kind: Deployment
        namespace: `+namespace+`
        name: api
`)
}

const syntheticDeployment = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
  namespace: exam-basic
spec:
  replicas: 1
  selector:
    matchLabels:
      app: api
  template:
    metadata:
      labels:
        app: api
    spec:
      containers:
        - name: api
          image: busybox:1.36
          ports:
            - containerPort: 8080
`

const syntheticSolution = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
  namespace: exam-basic
spec:
  replicas: 1
  selector:
    matchLabels:
      app: api
  template:
    metadata:
      labels:
        app: api
    spec:
      containers:
        - name: api
          image: busybox:1.36
---
apiVersion: v1
kind: Service
metadata:
  name: api
  namespace: exam-basic
spec:
  type: ClusterIP
  selector:
    app: api
  ports:
    - port: 80
      targetPort: 8080
`

const syntheticRBACServiceAccount = `apiVersion: v1
kind: ServiceAccount
metadata:
  name: ci-runner
  namespace: exam-rbac
`

const syntheticRBACSolution = `apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: deployment-reader
  namespace: exam-rbac
rules:
  - apiGroups:
      - apps
    resources:
      - deployments
    verbs:
      - get
      - list
      - watch
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: deployment-reader-binding
  namespace: exam-rbac
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: deployment-reader
subjects:
  - kind: ServiceAccount
    name: ci-runner
    namespace: exam-rbac
`

func syntheticRBACChallengeYAML(id, namespace string) string {
	return `apiVersion: cktrain.dev/v1alpha1
kind: Challenge
metadata:
  id: ` + id + `
  title: RBAC fixture probe
  difficulty: beginner
  tags:
    - rbac
spec:
  cluster: kind
  summary: Work in the ` + namespace + ` namespace.
  instructions:
    - Use the ` + namespace + ` namespace.
  setup:
    apply:
      - setup/namespace.yaml
      - setup/serviceaccount.yaml
  reset:
    delete:
      - solution/solution.yaml
      - setup/serviceaccount.yaml
      - setup/namespace.yaml
  solution:
    file: solution/solution.yaml
  checks:
    - id: serviceaccount-exists
      type: resource_exists
      message: ServiceAccount ci-runner exists in ` + namespace + `.
      resource:
        apiVersion: v1
        kind: ServiceAccount
        namespace: ` + namespace + `
        name: ci-runner
    - id: role-exists
      type: resource_exists
      message: Role deployment-reader exists in ` + namespace + `.
      resource:
        apiVersion: rbac.authorization.k8s.io/v1
        kind: Role
        namespace: ` + namespace + `
        name: deployment-reader
    - id: rolebinding-exists
      type: resource_exists
      message: RoleBinding deployment-reader-binding exists in ` + namespace + `.
      resource:
        apiVersion: rbac.authorization.k8s.io/v1
        kind: RoleBinding
        namespace: ` + namespace + `
        name: deployment-reader-binding
    - id: deployment-get
      type: rbac_can_i
      message: The ci-runner ServiceAccount can get Deployments in ` + namespace + `.
      verb: get
      resource:
        apiVersion: apps/v1
        kind: Deployment
        namespace: ` + namespace + `
      subject:
        kind: ServiceAccount
        name: ci-runner
        namespace: ` + namespace + `
    - id: deployment-list
      type: rbac_can_i
      message: The ci-runner ServiceAccount can list Deployments in ` + namespace + `.
      verb: list
      resource:
        apiVersion: apps/v1
        kind: Deployment
        namespace: ` + namespace + `
      subject:
        kind: ServiceAccount
        name: ci-runner
        namespace: ` + namespace + `
    - id: deployment-watch
      type: rbac_can_i
      message: The ci-runner ServiceAccount can watch Deployments in ` + namespace + `.
      verb: watch
      resource:
        apiVersion: apps/v1
        kind: Deployment
        namespace: ` + namespace + `
      subject:
        kind: ServiceAccount
        name: ci-runner
        namespace: ` + namespace + `
`
}

func writeSyntheticRBACFixture(t *testing.T, root, id string) {
	t.Helper()
	writeFixtureChallenge(t, root, id, map[string]string{
		"challenge.yaml":            syntheticRBACChallengeYAML(id, "exam-rbac"),
		"setup/namespace.yaml":      "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: exam-rbac\n",
		"setup/serviceaccount.yaml": syntheticRBACServiceAccount,
		"solution/solution.yaml":    syntheticRBACSolution,
	})
}

func TestPlanFixtureSyntheticSecondChallenge(t *testing.T) {
	root := t.TempDir()
	checkYAML := `    - id: ns-owned
      type: resource_exists
      message: Namespace exam-basic vorhanden.
      resource:
        apiVersion: v1
        kind: Namespace
        name: exam-basic
    - id: api-exists
      type: resource_exists
      message: Deployment api fehlt in exam-basic.
      resource:
        apiVersion: apps/v1
        kind: Deployment
        namespace: exam-basic
        name: api
    - id: api-image
      type: container_image
      message: Image passt.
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
		"challenge.yaml":         syntheticChallengeYAML("second-recipe", "exam-basic", checkYAML),
		"setup/namespace.yaml":   "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: exam-basic\n",
		"setup/deploy.yaml":      syntheticDeployment,
		"solution/solution.yaml": syntheticSolution,
		"hints/one.md":           "Use namespace exam-basic.\n",
	})
	// Point setup.apply at a shared setup namespace file alongside the deployment.
	challengePath := filepath.Join(root, "second-recipe", "challenge.yaml")
	content := readFileString(t, challengePath)
	content = strings.Replace(content, "    apply:\n      - setup/deploy.yaml", "    apply:\n      - setup/namespace.yaml\n      - setup/deploy.yaml", 1)
	content = strings.Replace(content, "  solution:\n    file: solution/solution.yaml", "  hints:\n    - title: Namespace exam-basic\n      file: hints/one.md\n  solution:\n    file: solution/solution.yaml", 1)
	overwriteFile(t, challengePath, content)
	// The reset delete path shares setup/namespace.yaml to exercise dedup.
	content = strings.Replace(content, "      - solution/solution.yaml\n  hints:", "      - solution/solution.yaml\n      - setup/namespace.yaml\n  hints:", 1)
	overwriteFile(t, challengePath, content)

	before := snapshotTree(t, filepath.Join(root, "second-recipe"))
	newNamespace := "ck-train-e2e-xyz-second"
	plan, err := planFixture(fixtureOptions{ChallengesDir: root, ChallengeID: "second-recipe", Namespace: newNamespace})
	if err != nil {
		t.Fatalf("planFixture: %v", err)
	}
	if len(plan.rewrites) != 5 {
		t.Fatalf("rewrites=%v", mapKeys(plan.rewrites))
	}
	prepared, err := plan.materialize(filepath.Join(t.TempDir(), "challenges"))
	if err != nil {
		t.Fatalf("materialize: %v", err)
	}
	if prepared.Challenge.Metadata.ID != "second-recipe" {
		t.Fatalf("id=%q", prepared.Challenge.Metadata.ID)
	}
	ids := []string{}
	for _, check := range prepared.Challenge.Spec.Checks {
		ids = append(ids, check.ID)
	}
	if !reflect.DeepEqual(ids, []string{"ns-owned", "api-exists", "api-image", "api-service"}) {
		t.Fatalf("check ids=%v", ids)
	}
	hintContent := readFileString(t, filepath.Join(prepared.Root, "second-recipe", "hints", "one.md"))
	if !strings.Contains(hintContent, newNamespace) || strings.Contains(hintContent, "exam-basic") {
		t.Fatalf("hint=%q", hintContent)
	}
	solutionBytes := []byte(readFileString(t, filepath.Join(prepared.Root, "second-recipe", "solution", "solution.yaml")))
	if docs := decodeYAMLDocumentsForTest(t, solutionBytes); len(docs) != 2 {
		t.Fatalf("solution docs=%d", len(docs))
	}
	if after := snapshotTree(t, filepath.Join(root, "second-recipe")); !reflect.DeepEqual(before, after) {
		t.Fatalf("source synthetic tree changed")
	}
}

func TestPlanFixtureRemapsSyntheticRBACChallenge(t *testing.T) {
	const (
		id           = "rbac-fixture-probe"
		oldNamespace = "exam-rbac"
		newNamespace = "ck-train-e2e-rbac-probe"
	)
	root := t.TempDir()
	writeSyntheticRBACFixture(t, root, id)
	sourceDir := filepath.Join(root, id)
	before := snapshotTree(t, sourceDir)

	plan, err := planFixture(fixtureOptions{
		ChallengesDir: root,
		ChallengeID:   id,
		Namespace:     newNamespace,
	})
	if err != nil {
		t.Fatalf("planFixture: %v", err)
	}
	wantRewrites := []string{"challenge.yaml", "setup/namespace.yaml", "setup/serviceaccount.yaml", "solution/solution.yaml"}
	if len(plan.rewrites) != len(wantRewrites) {
		t.Fatalf("rewrites=%v want %v", mapKeys(plan.rewrites), wantRewrites)
	}
	for _, rel := range wantRewrites {
		if _, ok := plan.rewrites[rel]; !ok {
			t.Fatalf("missing rewrite %q in %v", rel, mapKeys(plan.rewrites))
		}
	}

	prepared, err := plan.materialize(filepath.Join(t.TempDir(), "challenges"))
	if err != nil {
		t.Fatalf("materialize: %v", err)
	}
	if prepared.Namespace != newNamespace {
		t.Fatalf("namespace=%q", prepared.Namespace)
	}
	if prepared.Challenge.Metadata.ID != id {
		t.Fatalf("id=%q", prepared.Challenge.Metadata.ID)
	}
	if prepared.NamespaceObject.GetName() != newNamespace || prepared.NamespaceObject.GetKind() != "Namespace" {
		t.Fatalf("namespace object=%+v", prepared.NamespaceObject.Object)
	}
	if strings.Contains(prepared.Challenge.Spec.Summary, oldNamespace) || !strings.Contains(prepared.Challenge.Spec.Summary, newNamespace) {
		t.Errorf("summary = %q, want namespace %q only", prepared.Challenge.Spec.Summary, newNamespace)
	}

	wantChecks := []struct {
		id, typ, apiVersion, kind, namespace, name, verb string
	}{
		{id: "serviceaccount-exists", typ: "resource_exists", apiVersion: "v1", kind: "ServiceAccount", namespace: newNamespace, name: "ci-runner"},
		{id: "role-exists", typ: "resource_exists", apiVersion: "rbac.authorization.k8s.io/v1", kind: "Role", namespace: newNamespace, name: "deployment-reader"},
		{id: "rolebinding-exists", typ: "resource_exists", apiVersion: "rbac.authorization.k8s.io/v1", kind: "RoleBinding", namespace: newNamespace, name: "deployment-reader-binding"},
		{id: "deployment-get", typ: "rbac_can_i", apiVersion: "apps/v1", kind: "Deployment", namespace: newNamespace, verb: "get"},
		{id: "deployment-list", typ: "rbac_can_i", apiVersion: "apps/v1", kind: "Deployment", namespace: newNamespace, verb: "list"},
		{id: "deployment-watch", typ: "rbac_can_i", apiVersion: "apps/v1", kind: "Deployment", namespace: newNamespace, verb: "watch"},
	}
	if len(prepared.Challenge.Spec.Checks) != len(wantChecks) {
		t.Fatalf("checks=%d want %d", len(prepared.Challenge.Spec.Checks), len(wantChecks))
	}
	for i, want := range wantChecks {
		got := prepared.Challenge.Spec.Checks[i]
		if got.ID != want.id || got.Type != want.typ ||
			got.Resource.APIVersion != want.apiVersion || got.Resource.Kind != want.kind ||
			got.Resource.Namespace != want.namespace || got.Resource.Name != want.name ||
			got.Verb != want.verb {
			t.Errorf("spec.checks[%d] = %+v, want %+v", i, got, want)
		}
		if strings.Contains(got.Message, oldNamespace) || !strings.Contains(got.Message, newNamespace) {
			t.Errorf("spec.checks[%d].message = %q, want namespace %q only", i, got.Message, newNamespace)
		}
		if want.typ == "rbac_can_i" {
			if got.Subject == nil {
				t.Errorf("spec.checks[%d].subject is missing", i)
				continue
			}
			if got.Subject.Kind != "ServiceAccount" || got.Subject.Name != "ci-runner" || got.Subject.Namespace != newNamespace {
				t.Errorf("spec.checks[%d].subject = %+v, want ServiceAccount ci-runner in %q", i, got.Subject, newNamespace)
			}
		}
	}

	challengeYAML := readFileString(t, filepath.Join(prepared.Root, id, "challenge.yaml"))
	if strings.Contains(challengeYAML, oldNamespace) || !strings.Contains(challengeYAML, newNamespace) {
		t.Errorf("materialized challenge.yaml namespace remapping incomplete:\n%s", challengeYAML)
	}

	serviceAccountYAML := readFileString(t, filepath.Join(prepared.Root, id, "setup", "serviceaccount.yaml"))
	if strings.Contains(serviceAccountYAML, oldNamespace) || !strings.Contains(serviceAccountYAML, newNamespace) {
		t.Errorf("materialized ServiceAccount namespace remapping incomplete:\n%s", serviceAccountYAML)
	}
	serviceAccountDocs := decodeYAMLDocumentsForTest(t, []byte(serviceAccountYAML))
	if len(serviceAccountDocs) != 1 {
		t.Fatalf("ServiceAccount documents=%d want 1", len(serviceAccountDocs))
	}
	serviceAccountRoot := serviceAccountDocs[0].Content[0]
	if name, err := scalarStringField(serviceAccountRoot, "metadata", "name"); err != nil || name != "ci-runner" {
		t.Errorf("ServiceAccount metadata.name = %q (err=%v), want ci-runner", name, err)
	}
	if namespace, err := scalarStringField(serviceAccountRoot, "metadata", "namespace"); err != nil || namespace != newNamespace {
		t.Errorf("ServiceAccount metadata.namespace = %q (err=%v), want %q", namespace, err, newNamespace)
	}

	solutionYAML := readFileString(t, filepath.Join(prepared.Root, id, "solution", "solution.yaml"))
	if strings.Contains(solutionYAML, oldNamespace) || !strings.Contains(solutionYAML, newNamespace) {
		t.Errorf("materialized solution namespace remapping incomplete:\n%s", solutionYAML)
	}
	solutionDocs := decodeYAMLDocumentsForTest(t, []byte(solutionYAML))
	if len(solutionDocs) != 2 {
		t.Fatalf("solution documents=%d want 2", len(solutionDocs))
	}
	roleRoot := solutionDocs[0].Content[0]
	if name, err := scalarStringField(roleRoot, "metadata", "name"); err != nil || name != "deployment-reader" {
		t.Errorf("Role metadata.name = %q (err=%v), want deployment-reader", name, err)
	}
	if namespace, err := scalarStringField(roleRoot, "metadata", "namespace"); err != nil || namespace != newNamespace {
		t.Errorf("Role metadata.namespace = %q (err=%v), want %q", namespace, err, newNamespace)
	}
	rules, err := mappingField(roleRoot, "Role", "rules")
	if err != nil {
		t.Fatal(err)
	}
	if len(rules.Content) != 1 {
		t.Fatalf("Role rules=%d want 1", len(rules.Content))
	}
	wantRuleFields := []struct {
		field  string
		values []string
	}{
		{field: "apiGroups", values: []string{"apps"}},
		{field: "resources", values: []string{"deployments"}},
		{field: "verbs", values: []string{"get", "list", "watch"}},
	}
	for _, want := range wantRuleFields {
		list, err := mappingField(rules.Content[0], "Role.rules[0]", want.field)
		if err != nil {
			t.Fatal(err)
		}
		got := make([]string, 0, len(list.Content))
		for _, item := range list.Content {
			value, err := scalarString(item, "Role.rules[0]."+want.field)
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, value)
		}
		if !reflect.DeepEqual(got, want.values) {
			t.Errorf("Role.rules[0].%s = %v, want %v", want.field, got, want.values)
		}
	}
	roleBindingRoot := solutionDocs[1].Content[0]
	if name, err := scalarStringField(roleBindingRoot, "metadata", "name"); err != nil || name != "deployment-reader-binding" {
		t.Errorf("RoleBinding metadata.name = %q (err=%v), want deployment-reader-binding", name, err)
	}
	if namespace, err := scalarStringField(roleBindingRoot, "metadata", "namespace"); err != nil || namespace != newNamespace {
		t.Errorf("RoleBinding metadata.namespace = %q (err=%v), want %q", namespace, err, newNamespace)
	}
	wantRoleRef := map[string]string{"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": "deployment-reader"}
	for key, want := range wantRoleRef {
		if got, err := scalarStringField(roleBindingRoot, "roleRef", key); err != nil || got != want {
			t.Errorf("RoleBinding roleRef.%s = %q (err=%v), want %q", key, got, err, want)
		}
	}
	subjects, err := mappingField(roleBindingRoot, "RoleBinding", "subjects")
	if err != nil {
		t.Fatal(err)
	}
	if len(subjects.Content) != 1 {
		t.Fatalf("RoleBinding subjects=%d want 1", len(subjects.Content))
	}
	subject := subjects.Content[0]
	if kind, err := scalarStringField(subject, "kind"); err != nil || kind != "ServiceAccount" {
		t.Errorf("RoleBinding subjects[0].kind = %q (err=%v), want ServiceAccount", kind, err)
	}
	if name, err := scalarStringField(subject, "name"); err != nil || name != "ci-runner" {
		t.Errorf("RoleBinding subjects[0].name = %q (err=%v), want ci-runner", name, err)
	}
	if namespace, err := scalarStringField(subject, "namespace"); err != nil || namespace != newNamespace {
		t.Errorf("RoleBinding subjects[0].namespace = %q (err=%v), want %q", namespace, err, newNamespace)
	}

	if after := snapshotTree(t, sourceDir); !reflect.DeepEqual(before, after) {
		t.Fatalf("source synthetic RBAC tree changed")
	}
}

func TestPlanFixtureAcceptsEmptyServiceAccountSubjectAPIGroup(t *testing.T) {
	const (
		id           = "rbac-fixture-probe"
		newNamespace = "ck-train-e2e-rbac-apigroup"
	)
	root := t.TempDir()
	writeSyntheticRBACFixture(t, root, id)
	path := filepath.Join(root, id, "solution", "solution.yaml")
	overwriteFile(t, path, strings.Replace(readFileString(t, path),
		"  - kind: ServiceAccount\n    name: ci-runner\n    namespace: exam-rbac\n",
		"  - kind: ServiceAccount\n    name: ci-runner\n    namespace: exam-rbac\n    apiGroup: \"\"\n", 1))
	plan, err := planFixture(fixtureOptions{ChallengesDir: root, ChallengeID: id, Namespace: newNamespace})
	if err != nil {
		t.Fatalf("planFixture: %v", err)
	}
	prepared, err := plan.materialize(filepath.Join(t.TempDir(), "challenges"))
	if err != nil {
		t.Fatalf("materialize: %v", err)
	}
	solutionDocs := decodeYAMLDocumentsForTest(t, []byte(readFileString(t, filepath.Join(prepared.Root, id, "solution", "solution.yaml"))))
	if len(solutionDocs) != 2 {
		t.Fatalf("solution documents=%d want 2", len(solutionDocs))
	}
	subjects, err := mappingField(solutionDocs[1].Content[0], "RoleBinding", "subjects")
	if err != nil {
		t.Fatal(err)
	}
	if len(subjects.Content) != 1 {
		t.Fatalf("RoleBinding subjects=%d want 1", len(subjects.Content))
	}
	if apiGroup, err := scalarStringField(subjects.Content[0], "apiGroup"); err != nil || apiGroup != "" {
		t.Errorf("RoleBinding subjects[0].apiGroup = %q (err=%v), want empty", apiGroup, err)
	}
	if namespace, err := scalarStringField(subjects.Content[0], "namespace"); err != nil || namespace != newNamespace {
		t.Errorf("RoleBinding subjects[0].namespace = %q (err=%v), want %q", namespace, err, newNamespace)
	}
}

func TestPlanFixtureAcceptsNamedRBACCanIResource(t *testing.T) {
	const (
		id           = "rbac-fixture-probe"
		newNamespace = "ck-train-e2e-rbac-named"
	)
	root := t.TempDir()
	writeSyntheticRBACFixture(t, root, id)
	path := filepath.Join(root, id, "challenge.yaml")
	overwriteFile(t, path, strings.Replace(readFileString(t, path),
		"      resource:\n        apiVersion: apps/v1\n        kind: Deployment\n        namespace: exam-rbac\n      subject:",
		"      resource:\n        apiVersion: apps/v1\n        kind: Deployment\n        namespace: exam-rbac\n        name: learner-deployment\n      subject:", 1))
	plan, err := planFixture(fixtureOptions{ChallengesDir: root, ChallengeID: id, Namespace: newNamespace})
	if err != nil {
		t.Fatalf("planFixture: %v", err)
	}
	prepared, err := plan.materialize(filepath.Join(t.TempDir(), "challenges"))
	if err != nil {
		t.Fatalf("materialize: %v", err)
	}
	if len(prepared.Challenge.Spec.Checks) != 6 {
		t.Fatalf("checks=%d want 6", len(prepared.Challenge.Spec.Checks))
	}
	check := prepared.Challenge.Spec.Checks[3]
	if check.ID != "deployment-get" || check.Resource.Name != "learner-deployment" || check.Resource.Namespace != newNamespace {
		t.Errorf("spec.checks[3] = %+v, want deployment-get with named resource in %q", check, newNamespace)
	}
}

func TestPlanFixtureRejectsInvalidRBACFixtures(t *testing.T) {
	const (
		id           = "rbac-fixture-probe"
		newNamespace = "ck-train-e2e-rbac-reject"
	)
	type testCase struct {
		name    string
		mutate  func(t *testing.T, root string)
		wantErr string
	}
	cases := []testCase{
		{
			name: "missing manifest namespace",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, id, "setup", "serviceaccount.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path), "  namespace: exam-rbac\n", "", 1))
			},
			wantErr: "ServiceAccount.metadata.namespace is required",
		},
		{
			name: "mismatched manifest namespace",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, id, "solution", "solution.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path),
					"metadata:\n  name: deployment-reader\n  namespace: exam-rbac",
					"metadata:\n  name: deployment-reader\n  namespace: other", 1))
			},
			wantErr: `Role references namespace "other" instead of the suite-owned "exam-rbac"`,
		},
		{
			name: "service account subject in foreign namespace",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, id, "solution", "solution.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path),
					"  - kind: ServiceAccount\n    name: ci-runner\n    namespace: exam-rbac\n",
					"  - kind: ServiceAccount\n    name: ci-runner\n    namespace: other\n", 1))
			},
			wantErr: `subjects[0] references namespace "other" instead of the suite-owned "exam-rbac"`,
		},
		{
			name: "empty subjects",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, id, "solution", "solution.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path),
					"subjects:\n  - kind: ServiceAccount\n    name: ci-runner\n    namespace: exam-rbac\n",
					"subjects: []\n", 1))
			},
			wantErr: "RoleBinding.subjects must not be empty",
		},
		{
			name: "user subject mixed into subjects",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, id, "solution", "solution.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path),
					"  - kind: ServiceAccount\n    name: ci-runner\n    namespace: exam-rbac\n",
					"  - kind: ServiceAccount\n    name: ci-runner\n    namespace: exam-rbac\n  - kind: User\n    name: alice\n", 1))
			},
			wantErr: "RoleBinding.subjects[1].kind has an unsupported value",
		},
		{
			name: "non-empty subject apiGroup",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, id, "solution", "solution.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path),
					"  - kind: ServiceAccount\n    name: ci-runner\n    namespace: exam-rbac\n",
					"  - kind: ServiceAccount\n    name: ci-runner\n    namespace: exam-rbac\n    apiGroup: rbac.authorization.k8s.io\n", 1))
			},
			wantErr: "RoleBinding.subjects[0].apiGroup has an unsupported value",
		},
		{
			name: "roleRef kind ClusterRole",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, id, "solution", "solution.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path),
					"roleRef:\n  apiGroup: rbac.authorization.k8s.io\n  kind: Role",
					"roleRef:\n  apiGroup: rbac.authorization.k8s.io\n  kind: ClusterRole", 1))
			},
			wantErr: "RoleBinding.roleRef.kind has an unsupported value",
		},
		{
			name: "ClusterRole manifest",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, id, "solution", "solution.yaml")
				overwriteFile(t, path, readFileString(t, path)+"\n---\napiVersion: rbac.authorization.k8s.io/v1\nkind: ClusterRole\nmetadata:\n  name: cluster-reader\n")
			},
			wantErr: "unsupported manifest rbac.authorization.k8s.io/v1/ClusterRole",
		},
		{
			name: "ClusterRoleBinding manifest",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, id, "solution", "solution.yaml")
				overwriteFile(t, path, readFileString(t, path)+"\n---\napiVersion: rbac.authorization.k8s.io/v1\nkind: ClusterRoleBinding\nmetadata:\n  name: cluster-reader\n")
			},
			wantErr: "unsupported manifest rbac.authorization.k8s.io/v1/ClusterRoleBinding",
		},
		{
			name: "role rule with unsupported key",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, id, "solution", "solution.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path),
					"    resources:\n      - deployments\n",
					"    resources:\n      - deployments\n    scope: namespaced\n", 1))
			},
			wantErr: "Role.rules[0].scope is unsupported",
		},
		{
			name: "role rule with empty verbs",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, id, "solution", "solution.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path),
					"    verbs:\n      - get\n      - list\n      - watch\n",
					"    verbs: []\n", 1))
			},
			wantErr: "Role.rules[0].verbs must not be empty",
		},
		{
			name: "resource_exists without name",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, id, "challenge.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path),
					"        kind: ServiceAccount\n        namespace: exam-rbac\n        name: ci-runner\n",
					"        kind: ServiceAccount\n        namespace: exam-rbac\n", 1))
			},
			wantErr: "resource kind and name are required",
		},
		{
			name: "rbac_can_i with user subject",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, id, "challenge.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path),
					"      subject:\n        kind: ServiceAccount\n        name: ci-runner\n        namespace: exam-rbac\n    - id: deployment-list",
					"      subject:\n        kind: User\n        name: alice\n    - id: deployment-list", 1))
			},
			wantErr: `spec.checks[3] rbac_can_i requires a ServiceAccount subject, got kind "User"`,
		},
		{
			name: "rbac_can_i without subject namespace",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, id, "challenge.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path),
					"      subject:\n        kind: ServiceAccount\n        name: ci-runner\n        namespace: exam-rbac\n    - id: deployment-list",
					"      subject:\n        kind: ServiceAccount\n        name: ci-runner\n    - id: deployment-list", 1))
			},
			wantErr: "subject.namespace is required for rbac_can_i ServiceAccount",
		},
		{
			name: "rbac_can_i with foreign subject namespace",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, id, "challenge.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path),
					"      subject:\n        kind: ServiceAccount\n        name: ci-runner\n        namespace: exam-rbac\n    - id: deployment-list",
					"      subject:\n        kind: ServiceAccount\n        name: ci-runner\n        namespace: other\n    - id: deployment-list", 1))
			},
			wantErr: `spec.checks[3] check references namespace "other" instead of "exam-rbac"`,
		},
		{
			name: "rbac_can_i without resource namespace",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, id, "challenge.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path),
					"      resource:\n        apiVersion: apps/v1\n        kind: Deployment\n        namespace: exam-rbac\n      subject:\n        kind: ServiceAccount\n        name: ci-runner\n        namespace: exam-rbac\n    - id: deployment-list",
					"      resource:\n        apiVersion: apps/v1\n        kind: Deployment\n      subject:\n        kind: ServiceAccount\n        name: ci-runner\n        namespace: exam-rbac\n    - id: deployment-list", 1))
			},
			wantErr: "spec.checks[3] check must bind to the suite-owned namespace",
		},
		{
			name: "rbac_can_i with unsupported target kind",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, id, "challenge.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path),
					"        apiVersion: apps/v1\n        kind: Deployment\n        namespace: exam-rbac\n",
					"        apiVersion: v1\n        kind: Pod\n        namespace: exam-rbac\n", 1))
			},
			wantErr: "spec.checks[3] rbac_can_i uses unsupported check resource v1/Pod",
		},
		{
			name: "ambiguous rbac_can_i resource name",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, id, "challenge.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path),
					"      resource:\n        apiVersion: apps/v1\n        kind: Deployment\n        namespace: exam-rbac\n      subject:",
					"      resource:\n        apiVersion: apps/v1\n        kind: Deployment\n        namespace: exam-rbac\n        name: exam-rbac-deployment\n      subject:", 1))
			},
			wantErr: "spec.checks[3] contains an ambiguous namespace reference",
		},
		{
			name: "ambiguous roleRef name",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, id, "solution", "solution.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path),
					"  name: deployment-reader\nsubjects:",
					"  name: exam-rbac-reader\nsubjects:", 1))
			},
			wantErr: "contains an unsupported namespace reference",
		},
		{
			name: "ambiguous annotation",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, id, "setup", "serviceaccount.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path),
					"  name: ci-runner\n  namespace: exam-rbac\n",
					"  name: ci-runner\n  namespace: exam-rbac\n  annotations:\n    note: exam-rbac-extra\n", 1))
			},
			wantErr: "contains an unsupported namespace reference",
		},
		{
			name: "ambiguous verb",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, id, "challenge.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path), "      verb: get\n", "      verb: exam-rbac\n", 1))
			},
			wantErr: "spec.checks[3] contains an ambiguous namespace reference",
		},
		{
			name: "pod_ready on Role",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, id, "challenge.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path),
					"    - id: role-exists\n      type: resource_exists\n      message:",
					"    - id: role-exists\n      type: pod_ready\n      message:", 1))
			},
			wantErr: `spec.checks[1] check type "pod_ready" must be resource_exists for resource rbac.authorization.k8s.io/v1/Role`,
		},
		{
			name: "field_equals on ServiceAccount",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, id, "challenge.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path),
					"    - id: serviceaccount-exists\n      type: resource_exists\n      message: ServiceAccount ci-runner exists in exam-rbac.\n      resource:\n        apiVersion: v1\n        kind: ServiceAccount\n        namespace: exam-rbac\n        name: ci-runner\n",
					"    - id: serviceaccount-exists\n      type: field_equals\n      message: ServiceAccount ci-runner exists in exam-rbac.\n      resource:\n        apiVersion: v1\n        kind: ServiceAccount\n        namespace: exam-rbac\n        name: ci-runner\n      field: metadata.name\n      value: ci-runner\n", 1))
			},
			wantErr: `spec.checks[0] check type "field_equals" must be resource_exists for resource v1/ServiceAccount`,
		},
		{
			name: "deployment_available on RoleBinding",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, id, "challenge.yaml")
				content := readFileString(t, path)
				content = strings.Replace(content,
					"    - id: rolebinding-exists\n      type: resource_exists\n      message:",
					"    - id: rolebinding-exists\n      type: deployment_available\n      message:", 1)
				content = strings.Replace(content,
					"        name: deployment-reader-binding\n    - id: deployment-get",
					"        name: deployment-reader-binding\n      minAvailable: 1\n    - id: deployment-get", 1)
				overwriteFile(t, path, content)
			},
			wantErr: `spec.checks[2] check type "deployment_available" must be resource_exists for resource rbac.authorization.k8s.io/v1/RoleBinding`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeSyntheticRBACFixture(t, root, id)
			tc.mutate(t, root)
			before := snapshotTree(t, filepath.Join(root, id))
			_, err := planFixture(fixtureOptions{
				ChallengesDir: root,
				ChallengeID:   id,
				Namespace:     newNamespace,
			})
			if err == nil {
				t.Fatal("expected preflight rejection")
			}
			if tc.wantErr != "" && !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("rejection error = %v, want %q", err, tc.wantErr)
			}
			after := snapshotTree(t, filepath.Join(root, id))
			if !reflect.DeepEqual(before, after) {
				t.Fatalf("rejection modified source tree")
			}
		})
	}
}

func TestPlanFixtureRBACRoleResourceNames(t *testing.T) {
	const (
		id           = "rbac-fixture-probe"
		oldNamespace = "exam-rbac"
		newNamespace = "ck-train-e2e-rbac-resource-names"
	)
	root := t.TempDir()
	writeSyntheticRBACFixture(t, root, id)
	solution := filepath.Join(root, id, "solution", "solution.yaml")
	overwriteFile(t, solution, strings.Replace(readFileString(t, solution),
		"    verbs:\n      - get\n      - list\n      - watch\n",
		"    verbs:\n      - get\n      - list\n      - watch\n    resourceNames:\n      - ci-runner\n", 1))
	plan, err := planFixture(fixtureOptions{ChallengesDir: root, ChallengeID: id, Namespace: newNamespace})
	if err != nil {
		t.Fatalf("planFixture: %v", err)
	}
	prepared, err := plan.materialize(filepath.Join(t.TempDir(), "challenges"))
	if err != nil {
		t.Fatalf("materialize: %v", err)
	}
	content := readFileString(t, filepath.Join(prepared.Root, id, "solution", "solution.yaml"))
	if strings.Contains(content, oldNamespace) {
		t.Fatalf("materialized solution still contains %q:\n%s", oldNamespace, content)
	}
	docs := decodeYAMLDocumentsForTest(t, []byte(content))
	if len(docs) != 2 {
		t.Fatalf("solution documents=%d want 2", len(docs))
	}
	rules, err := mappingField(docs[0].Content[0], "Role", "rules")
	if err != nil {
		t.Fatal(err)
	}
	names, err := mappingField(rules.Content[0], "Role.rules[0]", "resourceNames")
	if err != nil {
		t.Fatalf("Role.rules[0].resourceNames: %v", err)
	}
	if len(names.Content) != 1 {
		t.Fatalf("Role.rules[0].resourceNames=%d want 1", len(names.Content))
	}
	got, err := scalarString(names.Content[0], "Role.rules[0].resourceNames[0]")
	if err != nil || got != "ci-runner" {
		t.Errorf("Role.rules[0].resourceNames[0] = %q (err=%v), want ci-runner", got, err)
	}
}

func TestPlanFixtureRBACIndependentCheckNamespaces(t *testing.T) {
	const (
		id           = "rbac-fixture-probe"
		oldNamespace = "exam-rbac"
		newNamespace = "ck-train-e2e-rbac-namespaces"
	)
	root := t.TempDir()
	writeSyntheticRBACFixture(t, root, id)
	path := filepath.Join(root, id, "challenge.yaml")
	overwriteFile(t, path, strings.Replace(readFileString(t, path),
		"      subject:\n        kind: ServiceAccount\n        name: ci-runner\n        namespace: exam-rbac\n    - id: deployment-list",
		"      subject:\n        kind: ServiceAccount\n        name: ci-runner\n        namespace: \"exam-rbac\"\n    - id: deployment-list", 1))
	plan, err := planFixture(fixtureOptions{ChallengesDir: root, ChallengeID: id, Namespace: newNamespace})
	if err != nil {
		t.Fatalf("planFixture: %v", err)
	}
	prepared, err := plan.materialize(filepath.Join(t.TempDir(), "challenges"))
	if err != nil {
		t.Fatalf("materialize: %v", err)
	}
	canICount := 0
	for i, check := range prepared.Challenge.Spec.Checks {
		if check.Type != "rbac_can_i" {
			continue
		}
		canICount++
		if check.Resource.Namespace != newNamespace {
			t.Errorf("spec.checks[%d].resource.namespace = %q, want %q", i, check.Resource.Namespace, newNamespace)
		}
		if check.Subject == nil || check.Subject.Namespace != newNamespace {
			t.Errorf("spec.checks[%d].subject = %+v, want namespace %q", i, check.Subject, newNamespace)
		}
	}
	if canICount != 3 {
		t.Fatalf("rbac_can_i checks=%d want 3", canICount)
	}
	content := readFileString(t, filepath.Join(prepared.Root, id, "challenge.yaml"))
	if strings.Contains(content, oldNamespace) {
		t.Fatalf("materialized challenge.yaml still contains %q:\n%s", oldNamespace, content)
	}
}

func TestPlanFixtureRBACPathOrderIndependence(t *testing.T) {
	const (
		id           = "rbac-fixture-probe"
		oldNamespace = "exam-rbac"
		newNamespace = "ck-train-e2e-rbac-order"
	)
	root := t.TempDir()
	writeSyntheticRBACFixture(t, root, id)
	path := filepath.Join(root, id, "challenge.yaml")
	overwriteFile(t, path, strings.Replace(readFileString(t, path),
		"    apply:\n      - setup/namespace.yaml\n      - setup/serviceaccount.yaml\n",
		"    apply:\n      - setup/serviceaccount.yaml\n      - setup/namespace.yaml\n", 1))
	plan, err := planFixture(fixtureOptions{ChallengesDir: root, ChallengeID: id, Namespace: newNamespace})
	if err != nil {
		t.Fatalf("planFixture: %v", err)
	}
	prepared, err := plan.materialize(filepath.Join(t.TempDir(), "challenges"))
	if err != nil {
		t.Fatalf("materialize: %v", err)
	}
	for _, rel := range []string{"challenge.yaml", "setup/namespace.yaml", "setup/serviceaccount.yaml", "solution/solution.yaml"} {
		content := readFileString(t, filepath.Join(prepared.Root, id, filepath.FromSlash(rel)))
		if strings.Contains(content, oldNamespace) || !strings.Contains(content, newNamespace) {
			t.Errorf("materialized %s namespace remapping incomplete:\n%s", rel, content)
		}
	}
	solutionDocs := decodeYAMLDocumentsForTest(t, []byte(readFileString(t, filepath.Join(prepared.Root, id, "solution", "solution.yaml"))))
	if len(solutionDocs) != 2 {
		t.Fatalf("solution documents=%d want 2", len(solutionDocs))
	}
	subjects, err := mappingField(solutionDocs[1].Content[0], "RoleBinding", "subjects")
	if err != nil {
		t.Fatal(err)
	}
	if namespace, err := scalarStringField(subjects.Content[0], "namespace"); err != nil || namespace != newNamespace {
		t.Errorf("RoleBinding subjects[0].namespace = %q (err=%v), want %q", namespace, err, newNamespace)
	}
}

func TestPlanFixtureRejectsAdditionalRBACNamespaceReferences(t *testing.T) {
	const (
		id           = "rbac-fixture-probe"
		newNamespace = "ck-train-e2e-rbac-more-reject"
	)
	type testCase struct {
		name    string
		mutate  func(t *testing.T, root string)
		wantErr string
	}
	cases := []testCase{
		{
			name: "resource_exists ServiceAccount with foreign namespace",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, id, "challenge.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path),
					"        kind: ServiceAccount\n        namespace: exam-rbac\n",
					"        kind: ServiceAccount\n        namespace: other\n", 1))
			},
			wantErr: `spec.checks[0] check references namespace "other" instead of "exam-rbac"`,
		},
		{
			name: "resource_exists Role with foreign namespace",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, id, "challenge.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path),
					"        kind: Role\n        namespace: exam-rbac\n",
					"        kind: Role\n        namespace: other\n", 1))
			},
			wantErr: `spec.checks[1] check references namespace "other" instead of "exam-rbac"`,
		},
		{
			name: "resource_exists RoleBinding with foreign namespace",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, id, "challenge.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path),
					"        kind: RoleBinding\n        namespace: exam-rbac\n",
					"        kind: RoleBinding\n        namespace: other\n", 1))
			},
			wantErr: `spec.checks[2] check references namespace "other" instead of "exam-rbac"`,
		},
		{
			name: "Role annotation with source namespace",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, id, "solution", "solution.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path),
					"  name: deployment-reader\n  namespace: exam-rbac\n",
					"  name: deployment-reader\n  namespace: exam-rbac\n  annotations:\n    owner: exam-rbac-team\n", 1))
			},
			wantErr: "contains an unsupported namespace reference",
		},
		{
			name: "Role rule resources entry with source namespace",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, id, "solution", "solution.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path),
					"    resources:\n      - deployments\n",
					"    resources:\n      - exam-rbac-deployments\n", 1))
			},
			wantErr: "contains an unsupported namespace reference",
		},
		{
			name: "Role rule resourceNames entry with source namespace",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, id, "solution", "solution.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path),
					"    verbs:\n      - get\n      - list\n      - watch\n",
					"    verbs:\n      - get\n      - list\n      - watch\n    resourceNames:\n      - exam-rbac-runner\n", 1))
			},
			wantErr: "contains an unsupported namespace reference",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeSyntheticRBACFixture(t, root, id)
			tc.mutate(t, root)
			_, err := planFixture(fixtureOptions{
				ChallengesDir: root,
				ChallengeID:   id,
				Namespace:     newNamespace,
			})
			if err == nil {
				t.Fatal("expected preflight rejection")
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("rejection error = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestPlanFixtureAcceptsEmptyExistingSchemaLists(t *testing.T) {
	root := copyShippedChallenge(t, "basic-workload")
	path := filepath.Join(root, "basic-workload", "solution", "solution.yaml")
	content := readFileString(t, path)
	containersBefore := content
	content = strings.Replace(content, "      containers:\n        - name: web\n          image: nginx:1.27\n          ports:\n            - containerPort: 80\n", "      containers: []\n", 1)
	if content == containersBefore {
		t.Fatal("containers replacement did not match the shipped basic-workload solution")
	}
	portsBefore := content
	content = strings.Replace(content, "  ports:\n    - port: 80\n      targetPort: 80\n      protocol: TCP", "  ports: []", 1)
	if content == portsBefore {
		t.Fatal("ports replacement did not match the shipped basic-workload solution")
	}
	overwriteFile(t, path, content)
	_, err := planFixture(fixtureOptions{
		ChallengesDir: root,
		ChallengeID:   "basic-workload",
		Namespace:     "ck-train-e2e-empty-lists",
	})
	if err != nil {
		t.Fatalf("planFixture with empty existing schema lists: %v", err)
	}
}

func TestPlanFixtureInlineHintFixture(t *testing.T) {
	const (
		id           = "inline-hints"
		oldNamespace = "exam-basic"
		newNamespace = "ck-train-e2e-inline"
	)
	root := t.TempDir()
	writeFixtureChallenge(t, root, id, map[string]string{
		"challenge.yaml":         syntheticInlineMultilingualChallengeYAML(id, oldNamespace),
		"setup/namespace.yaml":   "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: " + oldNamespace + "\n",
		"solution/solution.yaml": syntheticSolution,
	})
	sourceDir := filepath.Join(root, id)
	before := snapshotTree(t, sourceDir)
	for rel := range before {
		if strings.HasSuffix(rel, ".md") {
			t.Fatalf("inline fixture unexpectedly contains Markdown file %q", rel)
		}
	}

	plan, err := planFixture(fixtureOptions{
		ChallengesDir: root,
		ChallengeID:   id,
		Namespace:     newNamespace,
	})
	if err != nil {
		t.Fatalf("planFixture: %v", err)
	}
	wantRewrites := []string{"challenge.yaml", "setup/namespace.yaml", "solution/solution.yaml"}
	if len(plan.rewrites) != len(wantRewrites) {
		t.Fatalf("rewrites=%v want %v", mapKeys(plan.rewrites), wantRewrites)
	}
	for _, rel := range wantRewrites {
		if _, ok := plan.rewrites[rel]; !ok {
			t.Fatalf("missing rewrite %q in %v", rel, mapKeys(plan.rewrites))
		}
	}

	prepared, err := plan.materialize(filepath.Join(t.TempDir(), "challenges"))
	if err != nil {
		t.Fatalf("materialize: %v", err)
	}
	c := prepared.Challenge
	if len(c.Spec.Hints) != 2 {
		t.Fatalf("hints=%d want 2", len(c.Spec.Hints))
	}
	if len(c.Spec.Checks) != 2 {
		t.Fatalf("checks=%d want 2", len(c.Spec.Checks))
	}
	requireRemapped := func(field, value string) {
		t.Helper()
		if !strings.Contains(value, newNamespace) || strings.Contains(value, oldNamespace) {
			t.Errorf("%s = %q, want namespace %q only", field, value, newNamespace)
		}
	}
	for _, locale := range []string{"de", "en"} {
		requireRemapped("metadata.titleI18n."+locale, c.Metadata.TitleI18n[locale])
		requireRemapped("spec.summaryI18n."+locale, c.Spec.SummaryI18n[locale])
		requireRemapped("spec.instructionsI18n."+locale, strings.Join(c.Spec.InstructionsI18n[locale], "\n"))
	}
	for i, hint := range c.Spec.Hints {
		for _, locale := range []string{"de", "en"} {
			requireRemapped(fmt.Sprintf("spec.hints[%d].titleI18n.%s", i, locale), hint.TitleI18n[locale])
			requireRemapped(fmt.Sprintf("spec.hints[%d].textI18n.%s", i, locale), hint.TextI18n[locale])
		}
		if hint.File != "" {
			t.Errorf("spec.hints[%d].file = %q, want empty", i, hint.File)
		}
	}
	for i, check := range c.Spec.Checks {
		for _, locale := range []string{"de", "en"} {
			requireRemapped(fmt.Sprintf("spec.checks[%d].messageI18n.%s", i, locale), check.MessageI18n[locale])
		}
	}

	if c.Metadata.Title != c.Metadata.TitleI18n["en"] {
		t.Errorf("derived title = %q, want %q", c.Metadata.Title, c.Metadata.TitleI18n["en"])
	}
	requireRemapped("metadata.title", c.Metadata.Title)
	if c.Spec.Summary != c.Spec.SummaryI18n["en"] {
		t.Errorf("derived summary = %q, want %q", c.Spec.Summary, c.Spec.SummaryI18n["en"])
	}
	requireRemapped("spec.summary", c.Spec.Summary)
	if !reflect.DeepEqual(c.Spec.Instructions, c.Spec.InstructionsI18n["en"]) {
		t.Errorf("derived instructions = %v, want %v", c.Spec.Instructions, c.Spec.InstructionsI18n["en"])
	}
	for i, hint := range c.Spec.Hints {
		if hint.Title != hint.TitleI18n["en"] {
			t.Errorf("spec.hints[%d].title = %q, want %q", i, hint.Title, hint.TitleI18n["en"])
		}
		requireRemapped(fmt.Sprintf("spec.hints[%d].title", i), hint.Title)
		_, body, err := c.HintContent(i)
		if err != nil {
			t.Fatalf("HintContent(%d): %v", i, err)
		}
		if body != hint.TextI18n["en"] {
			t.Errorf("spec.hints[%d] derived body = %q, want %q", i, body, hint.TextI18n["en"])
		}
		requireRemapped(fmt.Sprintf("spec.hints[%d] body", i), body)
	}
	for i, check := range c.Spec.Checks {
		if check.Message != check.MessageI18n["en"] {
			t.Errorf("spec.checks[%d].message = %q, want %q", i, check.Message, check.MessageI18n["en"])
		}
		requireRemapped(fmt.Sprintf("spec.checks[%d].message", i), check.Message)
	}

	if after := snapshotTree(t, sourceDir); !reflect.DeepEqual(before, after) {
		t.Fatalf("source inline fixture tree was modified")
	}
}

func requireRemappedNamespace(t *testing.T, field, value, oldNamespace, newNamespace string) {
	t.Helper()
	if !strings.Contains(value, newNamespace) || strings.Contains(value, oldNamespace) {
		t.Errorf("%s = %q, want namespace %q only", field, value, newNamespace)
	}
}

func TestPlanFixtureMixedInlineAndFileHints(t *testing.T) {
	const (
		id           = "mixed-hints"
		oldNamespace = "exam-basic"
		newNamespace = "ck-train-e2e-mixed"
	)
	root := t.TempDir()
	hintsYAML := `    - titleI18n:
        de: Inline-Tipp ` + oldNamespace + `
        en: Inline hint ` + oldNamespace + `
      textI18n:
        de: Inline-Hinweis in ` + oldNamespace + `.
        en: Inline hint in the ` + oldNamespace + ` namespace.
    - titleI18n:
        de: Datei-Tipp ` + oldNamespace + `
        en: File hint ` + oldNamespace + `
      textI18n:
        de: Datei-Hinweis in ` + oldNamespace + `.
        en: File hint in the ` + oldNamespace + ` namespace.
      file: hints/file-backed.md
`
	writeFixtureChallenge(t, root, id, map[string]string{
		"challenge.yaml":         syntheticMultilingualHintChallengeYAML(id, oldNamespace, hintsYAML, ""),
		"setup/namespace.yaml":   "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: " + oldNamespace + "\n",
		"solution/solution.yaml": syntheticSolution,
		"hints/file-backed.md":   "Use the " + oldNamespace + " namespace.\n",
	})
	sourceDir := filepath.Join(root, id)
	before := snapshotTree(t, sourceDir)

	plan, err := planFixture(fixtureOptions{ChallengesDir: root, ChallengeID: id, Namespace: newNamespace})
	if err != nil {
		t.Fatalf("planFixture: %v", err)
	}
	wantRewrites := []string{"challenge.yaml", "setup/namespace.yaml", "solution/solution.yaml", "hints/file-backed.md"}
	if len(plan.rewrites) != len(wantRewrites) {
		t.Fatalf("rewrites=%v want %v", mapKeys(plan.rewrites), wantRewrites)
	}
	for _, rel := range wantRewrites {
		if _, ok := plan.rewrites[rel]; !ok {
			t.Fatalf("missing rewrite %q in %v", rel, mapKeys(plan.rewrites))
		}
	}
	wantFileHint := "Use the " + newNamespace + " namespace.\n"
	if got := string(plan.rewrites["hints/file-backed.md"]); got != wantFileHint {
		t.Fatalf("file hint rewrite = %q, want %q", got, wantFileHint)
	}

	prepared, err := plan.materialize(filepath.Join(t.TempDir(), "challenges"))
	if err != nil {
		t.Fatalf("materialize: %v", err)
	}
	c := prepared.Challenge
	if len(c.Spec.Hints) != 2 {
		t.Fatalf("hints=%d want 2", len(c.Spec.Hints))
	}
	inline := c.Spec.Hints[0]
	if inline.File != "" {
		t.Errorf("inline hint file = %q, want empty", inline.File)
	}
	for _, locale := range []string{"de", "en"} {
		requireRemappedNamespace(t, "spec.hints[0].titleI18n."+locale, inline.TitleI18n[locale], oldNamespace, newNamespace)
		requireRemappedNamespace(t, "spec.hints[0].textI18n."+locale, inline.TextI18n[locale], oldNamespace, newNamespace)
	}
	if inline.Title != inline.TitleI18n["en"] {
		t.Errorf("derived inline hint title = %q, want %q", inline.Title, inline.TitleI18n["en"])
	}
	_, inlineBody, err := c.HintContent(0)
	if err != nil {
		t.Fatalf("HintContent(0): %v", err)
	}
	if inlineBody != inline.TextI18n["en"] {
		t.Errorf("derived inline hint body = %q, want %q", inlineBody, inline.TextI18n["en"])
	}
	requireRemappedNamespace(t, "spec.hints[0] body", inlineBody, oldNamespace, newNamespace)

	fileHint := c.Spec.Hints[1]
	if fileHint.File != "hints/file-backed.md" {
		t.Errorf("file hint file = %q, want hints/file-backed.md", fileHint.File)
	}
	for _, locale := range []string{"de", "en"} {
		requireRemappedNamespace(t, "spec.hints[1].titleI18n."+locale, fileHint.TitleI18n[locale], oldNamespace, newNamespace)
		requireRemappedNamespace(t, "spec.hints[1].textI18n."+locale, fileHint.TextI18n[locale], oldNamespace, newNamespace)
	}
	_, fileBody, err := c.HintContent(1)
	if err != nil {
		t.Fatalf("HintContent(1): %v", err)
	}
	if fileBody != fileHint.TextI18n["en"] {
		t.Errorf("derived file hint body = %q, want %q", fileBody, fileHint.TextI18n["en"])
	}
	materializedHint := readFileString(t, filepath.Join(prepared.Root, id, "hints", "file-backed.md"))
	if materializedHint != wantFileHint {
		t.Errorf("materialized file hint = %q, want %q", materializedHint, wantFileHint)
	}
	if after := snapshotTree(t, sourceDir); !reflect.DeepEqual(before, after) {
		t.Fatalf("source mixed fixture tree was modified")
	}
}

func TestPlanFixtureInlineGermanOnlyNamespaceToken(t *testing.T) {
	const (
		id           = "inline-de-token"
		oldNamespace = "exam-basic"
		newNamespace = "ck-train-e2e-de-only"
	)
	root := t.TempDir()
	hintsYAML := `    - titleI18n:
        de: Tipp ohne Namespace
        en: Hint without namespace
      textI18n:
        de: Prüfe den Namespace ` + oldNamespace + ` mit kubectl.
        en: Inspect the assigned namespace with kubectl.
`
	writeFixtureChallenge(t, root, id, map[string]string{
		"challenge.yaml":         syntheticMultilingualHintChallengeYAML(id, oldNamespace, hintsYAML, ""),
		"setup/namespace.yaml":   "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: " + oldNamespace + "\n",
		"solution/solution.yaml": syntheticSolution,
	})
	sourceDir := filepath.Join(root, id)
	before := snapshotTree(t, sourceDir)

	plan, err := planFixture(fixtureOptions{ChallengesDir: root, ChallengeID: id, Namespace: newNamespace})
	if err != nil {
		t.Fatalf("planFixture: %v", err)
	}
	wantRewrites := []string{"challenge.yaml", "setup/namespace.yaml", "solution/solution.yaml"}
	if len(plan.rewrites) != len(wantRewrites) {
		t.Fatalf("rewrites=%v want %v", mapKeys(plan.rewrites), wantRewrites)
	}

	prepared, err := plan.materialize(filepath.Join(t.TempDir(), "challenges"))
	if err != nil {
		t.Fatalf("materialize: %v", err)
	}
	c := prepared.Challenge
	if len(c.Spec.Hints) != 1 {
		t.Fatalf("hints=%d want 1", len(c.Spec.Hints))
	}
	hint := c.Spec.Hints[0]
	if hint.File != "" {
		t.Errorf("inline hint file = %q, want empty", hint.File)
	}
	if want := "Prüfe den Namespace " + newNamespace + " mit kubectl."; hint.TextI18n["de"] != want {
		t.Errorf("spec.hints[0].textI18n.de = %q, want %q", hint.TextI18n["de"], want)
	}
	if want := "Inspect the assigned namespace with kubectl."; hint.TextI18n["en"] != want {
		t.Errorf("spec.hints[0].textI18n.en = %q, want %q", hint.TextI18n["en"], want)
	}
	_, body, err := c.HintContent(0)
	if err != nil {
		t.Fatalf("HintContent(0): %v", err)
	}
	if body != hint.TextI18n["en"] {
		t.Errorf("derived inline hint body = %q, want %q", body, hint.TextI18n["en"])
	}
	materializedYAML := readFileString(t, filepath.Join(prepared.Root, id, "challenge.yaml"))
	if !strings.Contains(materializedYAML, newNamespace) || strings.Contains(materializedYAML, oldNamespace) {
		t.Errorf("materialized challenge.yaml namespace remapping incomplete")
	}
	if after := snapshotTree(t, sourceDir); !reflect.DeepEqual(before, after) {
		t.Fatalf("source German-only inline fixture tree was modified")
	}
}

func TestReplaceNamespaceTokensBoundary(t *testing.T) {
	replaced, err := replaceNamespaceTokens("Use exam-basic. Also exam-basic/foo and (exam-basic).", "exam-basic", "new-ns")
	if err != nil {
		t.Fatal(err)
	}
	if replaced != "Use new-ns. Also new-ns/foo and (new-ns)." {
		t.Fatalf("replaced=%q", replaced)
	}
	if _, err := replaceNamespaceTokens("Value exam-basic-extra is ambiguous", "exam-basic", "new-ns"); err == nil {
		t.Fatal("expected ambiguous namespace reference error")
	}
	if _, err := replaceNamespaceTokens("Value exam-basicx", "exam-basic", "new-ns"); err == nil {
		t.Fatal("expected embedded namespace error")
	}
}

func TestPlanFixtureRejections(t *testing.T) {
	newNamespace := "ck-train-e2e-reject"
	type testCase struct {
		name    string
		mutate  func(t *testing.T, root string)
		wantErr string
	}
	cases := []testCase{
		{
			name: "wrong apiVersion",
			mutate: func(t *testing.T, root string) {
				overwriteFile(t, filepath.Join(root, "basic-workload", "solution", "solution.yaml"),
					"apiVersion: apps/v1beta1\nkind: Deployment\nmetadata:\n  name: web\n  namespace: exam-basic\nspec:\n  selector: {}\n  template:\n    spec:\n      containers:\n        - name: web\n          image: busybox:1.36\n")
			},
			wantErr: "unsupported manifest apps/v1beta1/Deployment",
		},
		{
			name: "unsupported second document",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, "basic-workload", "solution", "solution.yaml")
				overwriteFile(t, path, readFileString(t, path)+"\n---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: extra\n  namespace: exam-basic\n")
			},
			wantErr: "unsupported manifest v1/ConfigMap",
		},
		{
			name: "top level List",
			mutate: func(t *testing.T, root string) {
				overwriteFile(t, filepath.Join(root, "basic-workload", "solution", "solution.yaml"),
					"apiVersion: v1\nkind: List\nitems: []\n")
			},
			wantErr: "unsupported manifest v1/List",
		},
		{
			name: "top level sequence",
			mutate: func(t *testing.T, root string) {
				overwriteFile(t, filepath.Join(root, "basic-workload", "solution", "solution.yaml"), "- a\n- b\n")
			},
			wantErr: "manifest document must be a mapping",
		},
		{
			name: "extra namespace",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, "basic-workload", "solution", "solution.yaml")
				overwriteFile(t, path, readFileString(t, path)+"\n---\napiVersion: v1\nkind: Namespace\nmetadata:\n  name: other\n")
			},
			wantErr: "manifests define more than one Namespace",
		},
		{
			name: "conflicting namespace",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, "basic-workload", "solution", "solution.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path), "namespace: exam-basic", "namespace: other", 1))
			},
			wantErr: `references namespace "other" instead of the suite-owned "exam-basic"`,
		},
		{
			name: "namespace scalar elsewhere",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, "basic-workload", "solution", "solution.yaml")
				old := "metadata:\n  name: web\n  namespace: exam-basic"
				replacement := "metadata:\n  name: web\n  namespace: exam-basic\n  annotations:\n    note: exam-basic-extra"
				overwriteFile(t, path, strings.Replace(readFileString(t, path), old, replacement, 1))
			},
			wantErr: "contains an unsupported namespace reference",
		},
		{
			name: "unsupported field",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, "basic-workload", "solution", "solution.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path), "spec:\n  replicas: 3", "spec:\n  bogus: true\n  replicas: 3", 1))
			},
			wantErr: "Deployment.spec.bogus is unsupported",
		},
		{
			name: "field_equals value encodes namespace",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, "basic-workload", "challenge.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path), "      value: 3", "      value: exam-basic", 1))
			},
			wantErr: "field_equals value references namespace without an explicit rule",
		},
		{
			name: "ambiguous namespace in challenge text",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, "basic-workload", "challenge.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path), "de: Namespace exam-basic existiert.", "de: Namespace exam-basic-extra existiert.", 1))
			},
			wantErr: "ambiguous namespace reference in text",
		},
		{
			name: "host namespace in pod spec",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, "basic-workload", "solution", "solution.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path), "    spec:\n      containers:", "    spec:\n      hostNetwork: true\n      containers:", 1))
			},
			wantErr: "Deployment.spec.template.spec.hostNetwork is unsupported",
		},
		{
			name: "unsupported nested container field",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, "basic-workload", "solution", "solution.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path), "          ports:\n            - containerPort: 80", "          resources:\n            limits:\n              cpu: 100m\n          ports:\n            - containerPort: 80", 1))
			},
			wantErr: "Deployment.spec.template.spec.containers[0].resources is unsupported",
		},
		{
			name: "external NodePort service",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, "basic-workload", "solution", "solution.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path), "  type: ClusterIP", "  type: NodePort", 1))
			},
			wantErr: "Service.spec.type has an unsupported value",
		},
		{
			name: "externalName service",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, "basic-workload", "solution", "solution.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path), "  type: ClusterIP", "  type: ClusterIP\n  externalName: example.com", 1))
			},
			wantErr: "Service.spec.externalName is unsupported",
		},
		{
			name: "nested namespace in pod template",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, "basic-workload", "solution", "solution.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path), "    metadata:\n      labels:\n        app: web", "    metadata:\n      namespace: other\n      labels:\n        app: web", 1))
			},
			wantErr: "Deployment.spec.template.metadata.namespace is unsupported",
		},
		{
			name: "env valueFrom unsupported",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, "basic-workload", "solution", "solution.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path), "          ports:", "          env:\n            - name: REF\n              valueFrom:\n                fieldRef:\n                  fieldPath: metadata.namespace\n          ports:", 1))
			},
			wantErr: "Deployment.spec.template.spec.containers[0].env[0].valueFrom is unsupported",
		},
		{
			name: "hint overlaps manifest path",
			mutate: func(t *testing.T, root string) {
				writeSelfContainedHintChallenge(t, root, "basic-workload",
					"    - title: Own hint\n      file: setup/namespace.yaml\n", nil)
			},
			wantErr: "overlaps a manifest or challenge.yaml",
		},
		{
			name: "hint overlaps solution path",
			mutate: func(t *testing.T, root string) {
				writeSelfContainedHintChallenge(t, root, "basic-workload",
					"    - title: Own hint\n      file: solution/solution.yaml\n", nil)
			},
			wantErr: "overlaps a manifest or challenge.yaml",
		},
		{
			name: "ambiguous namespace in hint",
			mutate: func(t *testing.T, root string) {
				writeSelfContainedHintChallenge(t, root, "basic-workload",
					"    - title: Own hint\n      file: hints/own.md\n",
					map[string]string{"hints/own.md": "Use exam-basic-other.\n"})
			},
			wantErr: "ambiguous namespace reference in text",
		},
		{
			name: "escaping path",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, "basic-workload", "challenge.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path), "- setup/namespace.yaml", "- ../outside.yaml", 1))
			},
			wantErr: `spec.setup.apply[0]: resolve path "../outside.yaml"`,
		},
		{
			name: "absolute path",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, "basic-workload", "challenge.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path), "- setup/namespace.yaml", "- /etc/passwd", 1))
			},
			wantErr: `spec.setup.apply[0]: path "/etc/passwd" must be relative`,
		},
		{
			name: "symlink in source tree",
			mutate: func(t *testing.T, root string) {
				writeSelfContainedHintChallenge(t, root, "basic-workload",
					"    - title: Own hint\n      file: hints/own.md\n",
					map[string]string{"hints/own.md": "Use exam-basic.\n"})
				target := filepath.Join(root, "outside.md")
				if err := os.WriteFile(target, []byte("outside\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				link := filepath.Join(root, "basic-workload", "hints", "own.md")
				if err := os.Remove(link); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, link); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: "symlink is not allowed",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := copyShippedChallenge(t, "basic-workload")
			tc.mutate(t, root)
			before := snapshotTree(t, filepath.Join(root, "basic-workload"))
			_, err := planFixture(fixtureOptions{
				ChallengesDir: root,
				ChallengeID:   "basic-workload",
				Namespace:     newNamespace,
			})
			if err == nil {
				t.Fatal("expected preflight rejection")
			}
			if tc.wantErr != "" && !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("rejection error = %v, want %q", err, tc.wantErr)
			}
			after := snapshotTree(t, filepath.Join(root, "basic-workload"))
			if !reflect.DeepEqual(before, after) {
				t.Fatalf("rejection modified source tree")
			}
		})
	}
}

func TestPlanFixtureAllowsDuplicateHintReferences(t *testing.T) {
	const id = "duplicate-hints"
	root := t.TempDir()
	writeSelfContainedHintChallenge(t, root, id,
		"    - title: Shared hint\n      file: hints/shared.md\n    - title: Shared hint again\n      file: hints/shared.md\n",
		map[string]string{"hints/shared.md": "Use exam-basic.\n"})
	plan, err := planFixture(fixtureOptions{ChallengesDir: root, ChallengeID: id, Namespace: "ck-train-e2e-reject"})
	if err != nil {
		t.Fatalf("duplicate hint reference should be supported: %v", err)
	}
	if len(plan.rewrites) != 4 {
		t.Fatalf("rewrites=%v want 4 deduplicated files", mapKeys(plan.rewrites))
	}
	rewritten, ok := plan.rewrites["hints/shared.md"]
	if !ok {
		t.Fatalf("shared hint missing from rewrites: %v", mapKeys(plan.rewrites))
	}
	if string(rewritten) != "Use ck-train-e2e-reject.\n" {
		t.Fatalf("shared hint rewrite=%q", rewritten)
	}
}

func TestPlanFixtureRejectsNamespaceOutsideSetup(t *testing.T) {
	root := t.TempDir()
	checkYAML := `    - id: api-exists
      type: resource_exists
      message: Deployment api existiert.
      resource:
        apiVersion: apps/v1
        kind: Deployment
        namespace: exam-basic
        name: api
`
	writeFixtureChallenge(t, root, "second-recipe", map[string]string{
		"challenge.yaml":         syntheticChallengeYAML("second-recipe", "exam-basic", checkYAML),
		"setup/deploy.yaml":      syntheticDeployment,
		"solution/solution.yaml": "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: exam-basic\n",
	})
	_, err := planFixture(fixtureOptions{ChallengesDir: root, ChallengeID: "second-recipe", Namespace: "ck-train-e2e-reject"})
	if err == nil || !strings.Contains(err.Error(), "setup.apply") {
		t.Fatalf("expected setup.apply namespace error, got %v", err)
	}
}

func TestPlanFixtureRejectsUnsafeIDsAndMissingPaths(t *testing.T) {
	root := copyShippedChallenge(t, "basic-workload")
	for _, id := range []string{"../basic-workload", "Bad_ID", "basic workload", ""} {
		_, err := planFixture(fixtureOptions{ChallengesDir: root, ChallengeID: id, Namespace: "ck-train-e2e-reject"})
		if err == nil {
			t.Fatalf("expected unsafe id %q to fail", id)
		}
	}
	// Missing challenge directory.
	_, err := planFixture(fixtureOptions{ChallengesDir: root, ChallengeID: "missing", Namespace: "ck-train-e2e-reject"})
	if err == nil {
		t.Fatal("expected missing challenge error")
	}
	// Invalid namespace.
	_, err = planFixture(fixtureOptions{ChallengesDir: root, ChallengeID: "basic-workload", Namespace: "Bad_Namespace"})
	if err == nil {
		t.Fatal("expected invalid namespace error")
	}
}

func TestMaterializeRejectsUnsafeDestination(t *testing.T) {
	root := copyShippedChallenge(t, "basic-workload")
	plan, err := planFixture(fixtureOptions{ChallengesDir: root, ChallengeID: "basic-workload", Namespace: "ck-train-e2e-reject"})
	if err != nil {
		t.Fatal(err)
	}
	plan.rewrites["../escape"] = []byte("no")
	_, err = plan.materialize(filepath.Join(t.TempDir(), "challenges"))
	if err == nil {
		t.Fatal("expected unsafe destination rejection")
	}
}

func requireNoMarkdownFiles(t *testing.T, root string) {
	t.Helper()
	for rel := range snapshotTree(t, root) {
		if strings.HasSuffix(strings.ToLower(rel), ".md") {
			t.Errorf("unexpected Markdown file %q under %s", rel, root)
		}
	}
}

func requireNoLegacyTextKeys(t *testing.T, challengeYAMLPath string) {
	t.Helper()
	content, err := os.ReadFile(challengeYAMLPath) //nolint:gosec // path is a test-controlled shipped or materialized challenge fixture.
	if err != nil {
		t.Fatal(err)
	}
	doc, err := decodeSingleYAMLDocument(content)
	if err != nil {
		t.Fatalf("parse %s: %v", challengeYAMLPath, err)
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 {
		t.Fatalf("%s: unexpected document shape", challengeYAMLPath)
	}
	root := doc.Content[0]
	assertAbsent := func(path string, node *yaml.Node, keys ...string) {
		t.Helper()
		entries, err := mappingEntries(node, path)
		if err != nil {
			t.Fatal(err)
		}
		for _, key := range keys {
			if _, ok := entries[key]; ok {
				t.Errorf("%s.%s is present, want legacy key omitted", path, key)
			}
		}
	}
	metadata, err := mappingField(root, "challenge", "metadata")
	if err != nil {
		t.Fatal(err)
	}
	assertAbsent("metadata", metadata, "title")
	spec, err := mappingField(root, "challenge", "spec")
	if err != nil {
		t.Fatal(err)
	}
	assertAbsent("spec", spec, "summary", "instructions")
	hints, err := mappingField(spec, "spec", "hints")
	if err != nil {
		t.Fatal(err)
	}
	if hints.Kind != yaml.SequenceNode {
		t.Fatalf("spec.hints must be a list")
	}
	for i, hint := range hints.Content {
		assertAbsent(fmt.Sprintf("spec.hints[%d]", i), hint, "title", "file")
	}
	checks, err := mappingField(spec, "spec", "checks")
	if err != nil {
		t.Fatal(err)
	}
	if checks.Kind != yaml.SequenceNode {
		t.Fatalf("spec.checks must be a list")
	}
	for i, check := range checks.Content {
		assertAbsent(fmt.Sprintf("spec.checks[%d]", i), check, "message")
	}
}

func TestPlanFixtureLocalizedText(t *testing.T) {
	root := filepath.Join(repoRootForTest(t), "challenges")
	registry, err := challenges.LoadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for id, original := range map[string]string{
		"basic-workload":          "exam-basic",
		"broken-deployment":       "exam-repair",
		"broken-service-selector": "exam-selector",
		"rbac-service-account":    "exam-rbac",
	} {
		t.Run(id, func(t *testing.T) {
			source, ok := registry.Get(id)
			if !ok {
				t.Fatalf("missing shipped challenge %q", id)
			}
			sourceDir := filepath.Join(root, id)
			requireNoMarkdownFiles(t, sourceDir)
			requireNoLegacyTextKeys(t, filepath.Join(sourceDir, "challenge.yaml"))
			const ns = "ck-train-e2e-localized"
			plan, err := planFixture(fixtureOptions{ChallengesDir: root, ChallengeID: id, Namespace: ns})
			if err != nil {
				t.Fatal(err)
			}
			prepared, err := plan.materialize(filepath.Join(t.TempDir(), "challenges"))
			if err != nil {
				t.Fatal(err)
			}
			materializedDir := filepath.Join(prepared.Root, id)
			requireNoMarkdownFiles(t, materializedDir)
			requireNoLegacyTextKeys(t, filepath.Join(materializedDir, "challenge.yaml"))
			c := prepared.Challenge
			checkText := func(field string, before, after challenges.LocalizedText) {
				t.Helper()
				for _, locale := range []string{"de", "en"} {
					want := strings.ReplaceAll(before[locale], original, ns)
					if want == "" || after[locale] != want {
						t.Errorf("%s.%s = %q, want %q", field, locale, after[locale], want)
					}
				}
			}
			checkDerivedText := func(field, before, after string) {
				t.Helper()
				want := strings.ReplaceAll(before, original, ns)
				if want == "" || after != want {
					t.Errorf("%s = %q, want %q", field, after, want)
				}
			}
			checkText("title", source.Metadata.TitleI18n, c.Metadata.TitleI18n)
			if c.Metadata.Title != c.Metadata.TitleI18n["en"] {
				t.Errorf("metadata.title = %q, want %q", c.Metadata.Title, c.Metadata.TitleI18n["en"])
			}
			checkDerivedText("metadata.title", source.Metadata.Title, c.Metadata.Title)
			checkText("summary", source.Spec.SummaryI18n, c.Spec.SummaryI18n)
			if c.Spec.Summary != c.Spec.SummaryI18n["en"] {
				t.Errorf("spec.summary = %q, want %q", c.Spec.Summary, c.Spec.SummaryI18n["en"])
			}
			checkDerivedText("spec.summary", source.Spec.Summary, c.Spec.Summary)
			checkText("explanation", source.Spec.Solution.ExplanationI18n, c.Spec.Solution.ExplanationI18n)
			for _, locale := range []string{"de", "en"} {
				steps := strings.Join(source.Spec.InstructionsI18n[locale], "\n")
				want := strings.ReplaceAll(steps, original, ns)
				if got := strings.Join(c.Spec.InstructionsI18n[locale], "\n"); got != want || !strings.Contains(got, ns) {
					t.Errorf("instructions.%s = %q, want %q", locale, got, want)
				}
			}
			if !reflect.DeepEqual(c.Spec.Instructions, c.Spec.InstructionsI18n["en"]) {
				t.Errorf("spec.instructions = %v, want %v", c.Spec.Instructions, c.Spec.InstructionsI18n["en"])
			}
			checkDerivedText("spec.instructions", strings.Join(source.Spec.Instructions, "\n"), strings.Join(c.Spec.Instructions, "\n"))
			for i, hint := range source.Spec.Hints {
				if hint.File != "" {
					t.Errorf("source spec.hints[%d].file = %q, want empty", i, hint.File)
				}
				checkText(fmt.Sprintf("spec.hints[%d].titleI18n", i), hint.TitleI18n, c.Spec.Hints[i].TitleI18n)
				checkText(fmt.Sprintf("spec.hints[%d].textI18n", i), hint.TextI18n, c.Spec.Hints[i].TextI18n)
				if c.Spec.Hints[i].File != "" {
					t.Errorf("spec.hints[%d].file = %q, want empty", i, c.Spec.Hints[i].File)
				}
				if c.Spec.Hints[i].Title != c.Spec.Hints[i].TitleI18n["en"] {
					t.Errorf("spec.hints[%d].title = %q, want %q", i, c.Spec.Hints[i].Title, c.Spec.Hints[i].TitleI18n["en"])
				}
				checkDerivedText(fmt.Sprintf("spec.hints[%d].title", i), hint.Title, c.Spec.Hints[i].Title)
				_, sourceBody, err := source.HintContent(i)
				if err != nil {
					t.Fatal(err)
				}
				_, body, err := c.HintContent(i)
				if err != nil {
					t.Fatal(err)
				}
				checkDerivedText(fmt.Sprintf("spec.hints[%d] body", i), sourceBody, body)
				if body != c.Spec.Hints[i].TextI18n["en"] {
					t.Errorf("spec.hints[%d] derived body = %q, want %q", i, body, c.Spec.Hints[i].TextI18n["en"])
				}
			}
			for i, check := range source.Spec.Checks {
				checkText(check.ID, check.MessageI18n, c.Spec.Checks[i].MessageI18n)
				if c.Spec.Checks[i].Message != c.Spec.Checks[i].MessageI18n["en"] {
					t.Errorf("spec.checks[%d].message = %q, want %q", i, c.Spec.Checks[i].Message, c.Spec.Checks[i].MessageI18n["en"])
				}
				checkDerivedText(check.ID+" message", check.Message, c.Spec.Checks[i].Message)
			}
			if c.Spec.Solution.File != source.Spec.Solution.File {
				t.Errorf("solution file changed: %q", c.Spec.Solution.File)
			}
		})
	}
}

func requireSingleTextPerLanguage(t *testing.T, path string, values challenges.LocalizedText) {
	t.Helper()
	if len(values) != 2 {
		t.Fatalf("%s locales=%v, want en and de only", path, mapKeys(map[string]string(values)))
	}
	for _, locale := range []string{"en", "de"} {
		if strings.TrimSpace(values[locale]) == "" {
			t.Errorf("%s.%s is empty", path, locale)
		}
	}
}

func TestShippedChallengesHaveSingleTextPerLanguage(t *testing.T) {
	root := filepath.Join(repoRootForTest(t), "challenges")
	registry, err := challenges.LoadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"basic-workload", "broken-deployment", "broken-service-selector", "rbac-service-account"} {
		t.Run(id, func(t *testing.T) {
			var raw challenges.Challenge
			content, err := os.ReadFile(filepath.Join(root, id, "challenge.yaml")) //nolint:gosec // path is a shipped challenge fixture in the repository.
			if err != nil {
				t.Fatal(err)
			}
			if err := yaml.Load(content, &raw); err != nil {
				t.Fatalf("parse raw challenge: %v", err)
			}
			source, ok := registry.Get(id)
			if !ok {
				t.Fatalf("missing shipped challenge %q", id)
			}
			requireSingleTextPerLanguage(t, "metadata.titleI18n", raw.Metadata.TitleI18n)
			requireSingleTextPerLanguage(t, "spec.summaryI18n", raw.Spec.SummaryI18n)
			requireSingleTextPerLanguage(t, "spec.solution.explanationI18n", raw.Spec.Solution.ExplanationI18n)
			if source.Metadata.Title != raw.Metadata.TitleI18n["en"] {
				t.Errorf("derived title = %q, want en map %q", source.Metadata.Title, raw.Metadata.TitleI18n["en"])
			}
			if source.Spec.Summary != raw.Spec.SummaryI18n["en"] {
				t.Errorf("derived summary = %q, want en map %q", source.Spec.Summary, raw.Spec.SummaryI18n["en"])
			}
			if len(raw.Spec.InstructionsI18n) != 2 {
				t.Fatalf("instructionsI18n locales=%v, want en and de only", mapKeys(raw.Spec.InstructionsI18n))
			}
			for _, locale := range []string{"en", "de"} {
				steps := raw.Spec.InstructionsI18n[locale]
				if len(steps) == 0 {
					t.Errorf("instructionsI18n.%s is empty", locale)
				}
				for i, step := range steps {
					if strings.TrimSpace(step) == "" {
						t.Errorf("instructionsI18n.%s[%d] is empty", locale, i)
					}
				}
				if !reflect.DeepEqual(steps, source.Spec.InstructionsI18n[locale]) {
					t.Errorf("instructionsI18n.%s = %v, want %v", locale, source.Spec.InstructionsI18n[locale], steps)
				}
			}
			if !reflect.DeepEqual(source.Spec.Instructions, raw.Spec.InstructionsI18n["en"]) {
				t.Errorf("derived instructions = %v, want en map %v", source.Spec.Instructions, raw.Spec.InstructionsI18n["en"])
			}
			if len(raw.Spec.Hints) != len(source.Spec.Hints) {
				t.Fatalf("hints=%d, want %d", len(source.Spec.Hints), len(raw.Spec.Hints))
			}
			for i, hint := range raw.Spec.Hints {
				path := fmt.Sprintf("spec.hints[%d]", i)
				requireSingleTextPerLanguage(t, path+".titleI18n", hint.TitleI18n)
				requireSingleTextPerLanguage(t, path+".textI18n", hint.TextI18n)
				if source.Spec.Hints[i].Title != hint.TitleI18n["en"] {
					t.Errorf("%s derived title = %q, want en map %q", path, source.Spec.Hints[i].Title, hint.TitleI18n["en"])
				}
				_, body, err := source.HintContent(i)
				if err != nil {
					t.Fatal(err)
				}
				if body != hint.TextI18n["en"] {
					t.Errorf("%s derived body = %q, want en map %q", path, body, hint.TextI18n["en"])
				}
			}
			if len(raw.Spec.Checks) != len(source.Spec.Checks) {
				t.Fatalf("checks=%d, want %d", len(source.Spec.Checks), len(raw.Spec.Checks))
			}
			for i, check := range raw.Spec.Checks {
				path := fmt.Sprintf("spec.checks[%d].messageI18n", i)
				requireSingleTextPerLanguage(t, path, check.MessageI18n)
				if source.Spec.Checks[i].Message != check.MessageI18n["en"] {
					t.Errorf("spec.checks[%d] derived message = %q, want en map %q", i, source.Spec.Checks[i].Message, check.MessageI18n["en"])
				}
			}
		})
	}
}

func TestShippedChallengesPreserveStructure(t *testing.T) {
	type wantCheck struct {
		id, typ, apiVersion, kind, namespace, name, field, value, container string
		verb, subjectKind, subjectName, subjectNamespace                    string
		port, targetPort, minAvailable                                      int32
		labels                                                              map[string]string
		valueMap                                                            map[string]any
	}
	want := map[string]struct {
		id, difficulty, cluster, solutionFile string
		tags, setupApply, resetDelete         []string
		checks                                []wantCheck
	}{
		"basic-workload": {
			id: "basic-workload", difficulty: "beginner", cluster: "kind",
			tags:         []string{"ckad", "cka", "deployment", "service"},
			setupApply:   []string{"setup/namespace.yaml"},
			resetDelete:  []string{"solution/solution.yaml", "setup/namespace.yaml"},
			solutionFile: "solution/solution.yaml",
			checks: []wantCheck{
				{id: "namespace-exists", typ: "resource_exists", apiVersion: "v1", kind: "Namespace", name: "exam-basic"},
				{id: "deployment-exists", typ: "resource_exists", apiVersion: "apps/v1", kind: "Deployment", namespace: "exam-basic", name: "web"},
				{id: "deployment-replicas", typ: "field_equals", apiVersion: "apps/v1", kind: "Deployment", namespace: "exam-basic", name: "web", field: "spec.replicas", value: "3"},
				{id: "deployment-label", typ: "field_equals", apiVersion: "apps/v1", kind: "Deployment", namespace: "exam-basic", name: "web", field: "spec.template.metadata.labels.app", value: "web"},
				{id: "container-image", typ: "container_image", apiVersion: "apps/v1", kind: "Deployment", namespace: "exam-basic", name: "web", container: "web", value: "nginx:1.27"},
				{id: "deployment-available", typ: "deployment_available", apiVersion: "apps/v1", kind: "Deployment", namespace: "exam-basic", name: "web", minAvailable: 3},
				{id: "service-exists", typ: "resource_exists", apiVersion: "v1", kind: "Service", namespace: "exam-basic", name: "web"},
				{id: "service-selector", typ: "service_selector_matches", apiVersion: "v1", kind: "Service", namespace: "exam-basic", name: "web", labels: map[string]string{"app": "web"}},
				{id: "service-port", typ: "service_port", apiVersion: "v1", kind: "Service", namespace: "exam-basic", name: "web", port: 80, targetPort: 80},
			},
		},
		"broken-deployment": {
			id: "broken-deployment", difficulty: "beginner", cluster: "kind",
			tags:         []string{"cka", "ckad", "deployment", "troubleshooting"},
			setupApply:   []string{"setup/namespace.yaml", "setup/deployment.yaml"},
			resetDelete:  []string{"setup/deployment.yaml", "setup/namespace.yaml"},
			solutionFile: "solution/solution.yaml",
			checks: []wantCheck{
				{id: "deployment-exists", typ: "resource_exists", apiVersion: "apps/v1", kind: "Deployment", namespace: "exam-repair", name: "portal"},
				{id: "container-image", typ: "container_image", apiVersion: "apps/v1", kind: "Deployment", namespace: "exam-repair", name: "portal", container: "portal", value: "nginx:1.27"},
				{id: "deployment-replicas", typ: "field_equals", apiVersion: "apps/v1", kind: "Deployment", namespace: "exam-repair", name: "portal", field: "spec.replicas", value: "2"},
				{id: "deployment-available", typ: "deployment_available", apiVersion: "apps/v1", kind: "Deployment", namespace: "exam-repair", name: "portal", minAvailable: 2},
			},
		},
		"broken-service-selector": {
			id: "broken-service-selector", difficulty: "beginner", cluster: "kind",
			tags:         []string{"cka", "ckad", "service", "troubleshooting"},
			setupApply:   []string{"setup/namespace.yaml", "setup/deployment.yaml", "setup/service.yaml"},
			resetDelete:  []string{"solution/solution.yaml", "setup/service.yaml", "setup/deployment.yaml", "setup/namespace.yaml"},
			solutionFile: "solution/solution.yaml",
			checks: []wantCheck{
				{id: "deployment-exists", typ: "resource_exists", apiVersion: "apps/v1", kind: "Deployment", namespace: "exam-selector", name: "web"},
				{id: "service-exists", typ: "resource_exists", apiVersion: "v1", kind: "Service", namespace: "exam-selector", name: "web"},
				{id: "deployment-label", typ: "field_equals", apiVersion: "apps/v1", kind: "Deployment", namespace: "exam-selector", name: "web", field: "spec.template.metadata.labels.app", value: "web"},
				{id: "service-port", typ: "service_port", apiVersion: "v1", kind: "Service", namespace: "exam-selector", name: "web", port: 80, targetPort: 80},
				{id: "service-selector", typ: "service_selector_matches", apiVersion: "v1", kind: "Service", namespace: "exam-selector", name: "web", labels: map[string]string{"app": "web"}},
				{id: "service-selector-exact", typ: "field_equals", apiVersion: "v1", kind: "Service", namespace: "exam-selector", name: "web", field: "spec.selector", value: "map[app:web]", valueMap: map[string]any{"app": "web"}},
			},
		},
		"rbac-service-account": {
			id: "rbac-service-account", difficulty: "intermediate", cluster: "kind",
			tags:         []string{"cka", "ckad", "rbac", "serviceaccount"},
			setupApply:   []string{"setup/namespace.yaml", "setup/serviceaccount.yaml"},
			resetDelete:  []string{"solution/solution.yaml", "setup/serviceaccount.yaml", "setup/namespace.yaml"},
			solutionFile: "solution/solution.yaml",
			checks: []wantCheck{
				{id: "serviceaccount-exists", typ: "resource_exists", apiVersion: "v1", kind: "ServiceAccount", namespace: "exam-rbac", name: "ci-runner"},
				{id: "role-exists", typ: "resource_exists", apiVersion: "rbac.authorization.k8s.io/v1", kind: "Role", namespace: "exam-rbac", name: "deployment-reader"},
				{id: "rolebinding-exists", typ: "resource_exists", apiVersion: "rbac.authorization.k8s.io/v1", kind: "RoleBinding", namespace: "exam-rbac", name: "deployment-reader-binding"},
				{id: "deployment-get", typ: "rbac_can_i", apiVersion: "apps/v1", kind: "Deployment", namespace: "exam-rbac", verb: "get", subjectKind: "ServiceAccount", subjectName: "ci-runner", subjectNamespace: "exam-rbac"},
				{id: "deployment-list", typ: "rbac_can_i", apiVersion: "apps/v1", kind: "Deployment", namespace: "exam-rbac", verb: "list", subjectKind: "ServiceAccount", subjectName: "ci-runner", subjectNamespace: "exam-rbac"},
				{id: "deployment-watch", typ: "rbac_can_i", apiVersion: "apps/v1", kind: "Deployment", namespace: "exam-rbac", verb: "watch", subjectKind: "ServiceAccount", subjectName: "ci-runner", subjectNamespace: "exam-rbac"},
			},
		},
	}
	registry, err := challenges.LoadDir(filepath.Join(repoRootForTest(t), "challenges"))
	if err != nil {
		t.Fatal(err)
	}
	for id, expected := range want {
		t.Run(id, func(t *testing.T) {
			c, ok := registry.Get(id)
			if !ok {
				t.Fatalf("missing shipped challenge %q", id)
			}
			if c.Metadata.ID != expected.id || c.Metadata.Difficulty != expected.difficulty || c.Spec.Cluster != expected.cluster {
				t.Errorf("identity = %q/%q/%q, want %q/%q/%q", c.Metadata.ID, c.Metadata.Difficulty, c.Spec.Cluster, expected.id, expected.difficulty, expected.cluster)
			}
			if !reflect.DeepEqual(c.Metadata.Tags, expected.tags) {
				t.Errorf("tags = %v, want %v", c.Metadata.Tags, expected.tags)
			}
			if !reflect.DeepEqual(c.Spec.Setup.Apply, expected.setupApply) {
				t.Errorf("setup.apply = %v, want %v", c.Spec.Setup.Apply, expected.setupApply)
			}
			if !reflect.DeepEqual(c.Spec.Reset.Delete, expected.resetDelete) {
				t.Errorf("reset.delete = %v, want %v", c.Spec.Reset.Delete, expected.resetDelete)
			}
			if c.Spec.Solution.File != expected.solutionFile {
				t.Errorf("solution.file = %q, want %q", c.Spec.Solution.File, expected.solutionFile)
			}
			if len(c.Spec.Hints) != 2 {
				t.Errorf("hints = %d, want 2", len(c.Spec.Hints))
			}
			if len(c.Spec.Checks) != len(expected.checks) {
				t.Fatalf("checks = %d, want %d", len(c.Spec.Checks), len(expected.checks))
			}
			for i, check := range c.Spec.Checks {
				w := expected.checks[i]
				gotValue := ""
				if check.Value != nil {
					gotValue = fmt.Sprint(check.Value)
				}
				var gotSubject challenges.SubjectRef
				if check.Subject != nil {
					gotSubject = *check.Subject
				}
				if check.ID != w.id || check.Type != w.typ ||
					check.Resource.APIVersion != w.apiVersion || check.Resource.Kind != w.kind ||
					check.Resource.Namespace != w.namespace || check.Resource.Name != w.name ||
					check.Field != w.field || gotValue != w.value || check.Container != w.container ||
					check.Port != w.port || check.TargetPort != w.targetPort || check.MinAvailable != w.minAvailable ||
					check.Verb != w.verb || gotSubject.Kind != w.subjectKind ||
					gotSubject.Name != w.subjectName || gotSubject.Namespace != w.subjectNamespace ||
					!reflect.DeepEqual(check.Labels, w.labels) {
					t.Errorf("spec.checks[%d] = %+v, want %+v", i, check, w)
				}
				if w.valueMap != nil && !reflect.DeepEqual(check.Value, w.valueMap) {
					t.Errorf("spec.checks[%d].value = %#v, want %#v", i, check.Value, w.valueMap)
				}
			}
		})
	}
}

func requestLocalizedShippedRoute(t *testing.T, handler http.Handler, method, path, locale string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, "http://127.0.0.1:8080"+path, nil)
	r.Header.Set("Cookie", "cktrain_lang="+locale)
	r.Header.Set("Origin", "http://127.0.0.1:8080")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("%s %s (%s): status %d: %s", method, path, locale, w.Code, w.Body.String())
	}
	if got := w.Header().Get("Content-Language"); got != locale {
		t.Fatalf("%s %s: Content-Language=%q, want %q", method, path, got, locale)
	}
	return w
}

func TestShippedChallengesRenderLocaleMapsAndPreserveEnglishProgress(t *testing.T) {
	shippedRoot := filepath.Join(repoRootForTest(t), "challenges")
	registry, err := challenges.LoadDir(shippedRoot)
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{"basic-workload", "broken-deployment", "broken-service-selector", "rbac-service-account"}
	progressPath := filepath.Join(t.TempDir(), "progress.json")
	store, err := progress.NewStore(progressPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		c, ok := registry.Get(id)
		if !ok {
			t.Fatalf("missing shipped challenge %q", id)
		}
		results := make([]progress.CheckResult, 0, len(c.Spec.Checks))
		for _, check := range c.Spec.Checks {
			results = append(results, progress.CheckResult{ID: check.ID, Message: check.MessageI18n["en"], Passed: true})
		}
		if err := store.RecordVerification(id, results, true); err != nil {
			t.Fatal(err)
		}
	}
	server, err := app.NewServer(app.Config{ChallengesDir: shippedRoot, ProgressFile: progressPath})
	if err != nil {
		t.Fatal(err)
	}
	handler := server.Routes()

	for _, locale := range []string{"en", "de"} {
		catalogue := requestLocalizedShippedRoute(t, handler, "GET", "/challenges", locale).Body.String()
		for _, id := range ids {
			c, ok := registry.Get(id)
			if !ok {
				t.Fatalf("missing shipped challenge %q", id)
			}
			for _, field := range []string{c.Metadata.TitleI18n[locale], c.Spec.SummaryI18n[locale]} {
				if !strings.Contains(catalogue, html.EscapeString(field)) {
					t.Errorf("%s catalogue missing %q", locale, field)
				}
			}
			detail := requestLocalizedShippedRoute(t, handler, "GET", "/challenges/"+id, locale).Body.String()
			requireRendered := func(field, text string) {
				t.Helper()
				if !strings.Contains(detail, html.EscapeString(text)) {
					t.Errorf("%s %s detail missing %q", locale, id, field)
				}
			}
			requireRendered("title", c.Metadata.TitleI18n[locale])
			requireRendered("summary", c.Spec.SummaryI18n[locale])
			for i, step := range c.Spec.InstructionsI18n[locale] {
				requireRendered(fmt.Sprintf("instructions[%d]", i), step)
			}
			for i, hint := range c.Spec.Hints {
				requireRendered(fmt.Sprintf("hints[%d].title", i), hint.TitleI18n[locale])
				hintRoute := requestLocalizedShippedRoute(t, handler, "GET", fmt.Sprintf("/api/challenges/%s/hints/%d", id, i+1), locale)
				var payload struct{ Title, Content string }
				if err := json.Unmarshal(hintRoute.Body.Bytes(), &payload); err != nil {
					t.Fatalf("%s %s hints/%d: %v", locale, id, i+1, err)
				}
				if payload.Title != hint.TitleI18n[locale] || payload.Content != hint.TextI18n[locale] {
					t.Errorf("%s %s hints/%d = %q/%q, want %q/%q", locale, id, i+1, payload.Title, payload.Content, hint.TitleI18n[locale], hint.TextI18n[locale])
				}
			}
			for _, check := range c.Spec.Checks {
				requireRendered("check "+check.ID, check.MessageI18n[locale])
			}
			solutionRoute := requestLocalizedShippedRoute(t, handler, "GET", "/api/challenges/"+id+"/solution", locale)
			var solution struct{ Explanation string }
			if err := json.Unmarshal(solutionRoute.Body.Bytes(), &solution); err != nil {
				t.Fatalf("%s %s solution: %v", locale, id, err)
			}
			if solution.Explanation != c.Spec.Solution.ExplanationI18n[locale] {
				t.Errorf("%s %s explanation = %q, want %q", locale, id, solution.Explanation, c.Spec.Solution.ExplanationI18n[locale])
			}
		}
	}

	saved, err := os.ReadFile(progressPath) //nolint:gosec // path is a test-controlled temporary progress file.
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		c, ok := registry.Get(id)
		if !ok {
			t.Fatalf("missing shipped challenge %q", id)
		}
		for _, check := range c.Spec.Checks {
			if !strings.Contains(string(saved), check.MessageI18n["en"]) {
				t.Errorf("progress file missing English message %q", check.MessageI18n["en"])
			}
			if german := check.MessageI18n["de"]; german != check.MessageI18n["en"] && strings.Contains(string(saved), german) {
				t.Errorf("progress file stored German message %q", german)
			}
		}
	}
}

func TestShippedRBACServiceAccountFixtureRemapping(t *testing.T) {
	const (
		id           = "rbac-service-account"
		oldNamespace = "exam-rbac"
		newNamespace = "ck-train-e2e-rbac-shipped"
	)
	root := filepath.Join(repoRootForTest(t), "challenges")
	sourceDir := filepath.Join(root, id)
	before := snapshotTree(t, sourceDir)

	plan, err := planFixture(fixtureOptions{ChallengesDir: root, ChallengeID: id, Namespace: newNamespace})
	if err != nil {
		t.Fatalf("planFixture: %v", err)
	}
	wantRewrites := []string{"challenge.yaml", "setup/namespace.yaml", "setup/serviceaccount.yaml", "solution/solution.yaml"}
	if len(plan.rewrites) != len(wantRewrites) {
		t.Fatalf("rewrites=%v want %v", mapKeys(plan.rewrites), wantRewrites)
	}
	for _, rel := range wantRewrites {
		if _, ok := plan.rewrites[rel]; !ok {
			t.Fatalf("missing rewrite %q in %v", rel, mapKeys(plan.rewrites))
		}
	}

	prepared, err := plan.materialize(filepath.Join(t.TempDir(), "challenges"))
	if err != nil {
		t.Fatalf("materialize: %v", err)
	}
	materializedDir := filepath.Join(prepared.Root, id)
	for rel := range snapshotTree(t, materializedDir) {
		content := readFileString(t, filepath.Join(materializedDir, filepath.FromSlash(rel)))
		if strings.Contains(content, oldNamespace) {
			t.Errorf("materialized %s retained %q:\n%s", rel, oldNamespace, content)
		}
	}
	c := prepared.Challenge
	if !reflect.DeepEqual(c.Spec.Setup.Apply, []string{"setup/namespace.yaml", "setup/serviceaccount.yaml"}) {
		t.Errorf("setup.apply = %v", c.Spec.Setup.Apply)
	}
	if !reflect.DeepEqual(c.Spec.Reset.Delete, []string{"solution/solution.yaml", "setup/serviceaccount.yaml", "setup/namespace.yaml"}) {
		t.Errorf("reset.delete = %v", c.Spec.Reset.Delete)
	}
	wantHintShapes := []string{
		"kubectl create role <name> --verb=<verbs> --resource=<resource>.<group> -n <namespace>",
		"kubectl create rolebinding <name> --role=<role> --serviceaccount=<namespace>:<name> -n <namespace>",
	}
	for _, locale := range []string{"de", "en"} {
		steps := c.Spec.InstructionsI18n[locale]
		requireRemappedNamespace(t, "instructions."+locale, strings.Join(steps, "\n"), oldNamespace, newNamespace)
		for i, step := range steps {
			standalone := false
			for _, word := range strings.Fields(step) {
				if strings.Trim(word, ".,;:!?()[]`\"'") == newNamespace {
					standalone = true
					break
				}
			}
			if !standalone {
				t.Errorf("instructions.%s[%d] = %q, want standalone namespace %q", locale, i, step, newNamespace)
			}
		}
		for i, hint := range c.Spec.Hints {
			if strings.Contains(hint.TitleI18n[locale], oldNamespace) {
				t.Errorf("hints[%d].titleI18n.%s retained %q: %q", i, locale, oldNamespace, hint.TitleI18n[locale])
			}
			text := hint.TextI18n[locale]
			if strings.Contains(text, oldNamespace) {
				t.Errorf("hints[%d].textI18n.%s retained %q: %q", i, locale, oldNamespace, text)
			}
		}
		for _, shape := range wantHintShapes {
			found := false
			for _, hint := range c.Spec.Hints {
				if strings.Contains(hint.TextI18n[locale], shape) {
					found = true
				}
			}
			if !found {
				t.Errorf("hints.%s missing command shape %q", locale, shape)
			}
		}
	}

	solutionYAML := readFileString(t, filepath.Join(materializedDir, "solution", "solution.yaml"))
	solutionDocs := decodeYAMLDocumentsForTest(t, []byte(solutionYAML))
	if len(solutionDocs) != 2 {
		t.Fatalf("solution documents=%d want 2", len(solutionDocs))
	}
	roleRoot := solutionDocs[0].Content[0]
	rules, err := mappingField(roleRoot, "Role", "rules")
	if err != nil {
		t.Fatal(err)
	}
	if len(rules.Content) != 1 {
		t.Fatalf("Role rules=%d want 1", len(rules.Content))
	}
	for _, want := range []struct {
		field  string
		values []string
	}{
		{field: "apiGroups", values: []string{"apps"}},
		{field: "resources", values: []string{"deployments"}},
		{field: "verbs", values: []string{"get", "list", "watch"}},
	} {
		list, err := mappingField(rules.Content[0], "Role.rules[0]", want.field)
		if err != nil {
			t.Fatal(err)
		}
		got := make([]string, 0, len(list.Content))
		for _, item := range list.Content {
			value, err := scalarString(item, "Role.rules[0]."+want.field)
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, value)
		}
		if !reflect.DeepEqual(got, want.values) {
			t.Errorf("Role.rules[0].%s = %v, want %v", want.field, got, want.values)
		}
	}
	roleBindingRoot := solutionDocs[1].Content[0]
	for key, want := range map[string]string{"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": "deployment-reader"} {
		if got, err := scalarStringField(roleBindingRoot, "roleRef", key); err != nil || got != want {
			t.Errorf("RoleBinding roleRef.%s = %q (err=%v), want %q", key, got, err, want)
		}
	}
	subjects, err := mappingField(roleBindingRoot, "RoleBinding", "subjects")
	if err != nil {
		t.Fatal(err)
	}
	if len(subjects.Content) != 1 {
		t.Fatalf("RoleBinding subjects=%d want 1", len(subjects.Content))
	}
	subject := subjects.Content[0]
	if kind, err := scalarStringField(subject, "kind"); err != nil || kind != "ServiceAccount" {
		t.Errorf("RoleBinding subjects[0].kind = %q (err=%v), want ServiceAccount", kind, err)
	}
	if name, err := scalarStringField(subject, "name"); err != nil || name != "ci-runner" {
		t.Errorf("RoleBinding subjects[0].name = %q (err=%v), want ci-runner", name, err)
	}
	if subjectNamespace, err := scalarStringField(subject, "namespace"); err != nil || subjectNamespace != newNamespace {
		t.Errorf("RoleBinding subjects[0].namespace = %q (err=%v), want %q", subjectNamespace, err, newNamespace)
	}
	wantCheckIDs := []string{"serviceaccount-exists", "role-exists", "rolebinding-exists", "deployment-get", "deployment-list", "deployment-watch"}
	if len(c.Spec.Checks) != len(wantCheckIDs) {
		t.Fatalf("checks=%d want %d", len(c.Spec.Checks), len(wantCheckIDs))
	}
	wantVerbs := map[string]string{"deployment-get": "get", "deployment-list": "list", "deployment-watch": "watch"}
	for i, check := range c.Spec.Checks {
		if check.ID != wantCheckIDs[i] {
			t.Errorf("checks[%d].id = %q, want %q", i, check.ID, wantCheckIDs[i])
		}
		if check.Resource.Namespace != newNamespace {
			t.Errorf("checks[%d].resource.namespace = %q, want %q", i, check.Resource.Namespace, newNamespace)
		}
		for _, locale := range []string{"de", "en"} {
			requireRemappedNamespace(t, fmt.Sprintf("checks[%d].messageI18n.%s", i, locale), check.MessageI18n[locale], oldNamespace, newNamespace)
		}
		if verb, ok := wantVerbs[check.ID]; ok {
			if check.Type != "rbac_can_i" || check.Verb != verb {
				t.Errorf("checks[%d] = %+v, want rbac_can_i with verb %q", i, check, verb)
			}
			if check.Resource.Name != "" {
				t.Errorf("checks[%d].resource.name = %q, want empty", i, check.Resource.Name)
			}
			if check.Subject == nil || check.Subject.Kind != "ServiceAccount" || check.Subject.Name != "ci-runner" || check.Subject.Namespace != newNamespace {
				t.Errorf("checks[%d].subject = %+v, want ServiceAccount ci-runner in %q", i, check.Subject, newNamespace)
			}
		}
	}
	if after := snapshotTree(t, sourceDir); !reflect.DeepEqual(before, after) {
		t.Fatal("source challenge tree was modified")
	}
}

func TestShippedRBACServiceAccountMediaGuard(t *testing.T) {
	const (
		id           = "rbac-service-account"
		newNamespace = "ck-train-e2e-rbac-guard"
		expectedURL  = "http://127.0.0.1:8080/challenges/" + id
	)
	root := filepath.Join(repoRootForTest(t), "challenges")
	plan, err := planFixture(fixtureOptions{ChallengesDir: root, ChallengeID: id, Namespace: newNamespace})
	if err != nil {
		t.Fatalf("planFixture: %v", err)
	}
	prepared, err := plan.materialize(filepath.Join(t.TempDir(), "challenges"))
	if err != nil {
		t.Fatalf("materialize: %v", err)
	}
	cases, err := discoverFeatureCases(filepath.Join(repoRootForTest(t), "internal", "e2e", "features"))
	if err != nil {
		t.Fatalf("discoverFeatureCases: %v", err)
	}
	var cliCase *caseSpec
	for _, item := range cases {
		if item.ChallengeID == id && item.Channel == "CLI" {
			cliCase = item
		}
	}
	if cliCase == nil {
		t.Fatalf("missing CLI feature case for %q", id)
	}
	wantRows := []string{
		"command",
		"kubectl create role deployment-reader --verb=get,list,watch --resource=deployments.apps -n {{namespace}}",
		"kubectl create rolebinding deployment-reader-binding --role=deployment-reader --serviceaccount={{namespace}}:ci-runner -n {{namespace}}",
	}
	if !reflect.DeepEqual(cliCase.CommandRows, wantRows) {
		t.Fatalf("command rows = %v, want %v", cliCase.CommandRows, wantRows)
	}
	if !cliCase.HasBaseline || !reflect.DeepEqual(cliCase.BaselineIDs, []string{"serviceaccount-exists"}) {
		t.Fatalf("baseline = %v (hasBaseline=%v), want [serviceaccount-exists]", cliCase.BaselineIDs, cliCase.HasBaseline)
	}
	commands, err := validateCommandTable(cliCase.CommandRows, newNamespace)
	if err != nil {
		t.Fatalf("validateCommandTable: %v", err)
	}
	if len(commands) != 2 {
		t.Fatalf("commands=%d want 2", len(commands))
	}

	for _, locale := range []string{guiLocale, "en"} {
		t.Run(locale, func(t *testing.T) {
			localized := localizedGUIChallenge(prepared.Challenge, locale)
			env := channelEnv{
				ChallengeTitle:   localized.Title,
				ChallengeSummary: localized.Summary,
				Instructions:     localized.Instructions,
				HintTitles:       localized.HintTitles,
				ExpectedChecks:   localized.Checks,
				Commands:         commands,
			}
			guard := buildMediaGuard(expectedURL, env)
			guard.ObserveNavigation(expectedURL, 200)
			lines := append([]string{localized.Title, localized.Summary}, localized.Instructions...)
			lines = append(lines, localized.HintTitles...)
			for _, check := range localized.Checks {
				lines = append(lines, check.Message)
			}
			for _, verb := range []string{"get", "list", "watch"} {
				lines = append(lines, "ServiceAccount "+newNamespace+"/ci-runner darf "+verb+
					" nicht auf deployments.apps in Namespace "+newNamespace)
			}
			lines = append(lines,
				"role.rbac.authorization.k8s.io/deployment-reader created",
				"rolebinding.rbac.authorization.k8s.io/deployment-reader-binding created",
				"Role/deployment-reader fehlt",
				"RoleBinding/deployment-reader-binding fehlt",
			)
			for _, line := range lines {
				guard.ObserveVisibleLine(line)
			}
			if !guard.Eligible() {
				t.Fatalf("expected shipped RBAC text eligible: %s", guard.Reason())
			}
			rejected := buildMediaGuard(expectedURL, env)
			rejected.ObserveNavigation(expectedURL, 200)
			rejected.ObserveVisibleLine("role.rbac.authorization.k8s.io/other created")
			if rejected.Eligible() || rejected.Reason() != "sensitive_content" {
				t.Fatalf("untrusted authorization line not rejected: eligible=%v reason=%q", rejected.Eligible(), rejected.Reason())
			}
		})
	}
}

func TestShippedChallengesLearnerTextHasNoSensitiveMarkers(t *testing.T) {
	root := filepath.Join(repoRootForTest(t), "challenges")
	registry, err := challenges.LoadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range registry.List() {
		texts := map[string]challenges.LocalizedText{
			"metadata.titleI18n":            c.Metadata.TitleI18n,
			"spec.summaryI18n":              c.Spec.SummaryI18n,
			"spec.solution.explanationI18n": c.Spec.Solution.ExplanationI18n,
		}
		for i, hint := range c.Spec.Hints {
			texts[fmt.Sprintf("spec.hints[%d].titleI18n", i)] = hint.TitleI18n
			texts[fmt.Sprintf("spec.hints[%d].textI18n", i)] = hint.TextI18n
		}
		for i, check := range c.Spec.Checks {
			texts[fmt.Sprintf("spec.checks[%d].messageI18n", i)] = check.MessageI18n
		}
		for path, translations := range texts {
			for locale, text := range translations {
				if isSensitiveVisibleText(text) {
					t.Errorf("%s %s in %s contains a sensitive marker", c.Metadata.ID, path, locale)
				}
			}
		}
		for locale, steps := range c.Spec.InstructionsI18n {
			for i, step := range steps {
				if isSensitiveVisibleText(step) {
					t.Errorf("%s spec.instructionsI18n.%s[%d] contains a sensitive marker", c.Metadata.ID, locale, i)
				}
			}
		}
	}
}
