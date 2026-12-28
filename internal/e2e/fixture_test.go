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
		"basic-workload":    "exam-basic",
		"broken-deployment": "exam-repair",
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
	for _, id := range []string{"basic-workload", "broken-deployment"} {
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
		port, targetPort, minAvailable                                      int32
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
				{id: "service-selector", typ: "field_equals", apiVersion: "v1", kind: "Service", namespace: "exam-basic", name: "web", field: "spec.selector.app", value: "web"},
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
				if check.ID != w.id || check.Type != w.typ ||
					check.Resource.APIVersion != w.apiVersion || check.Resource.Kind != w.kind ||
					check.Resource.Namespace != w.namespace || check.Resource.Name != w.name ||
					check.Field != w.field || gotValue != w.value || check.Container != w.container ||
					check.Port != w.port || check.TargetPort != w.targetPort || check.MinAvailable != w.minAvailable {
					t.Errorf("spec.checks[%d] = %+v, want %+v", i, check, w)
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
	ids := []string{"basic-workload", "broken-deployment"}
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
