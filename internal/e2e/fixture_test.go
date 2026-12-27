package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/PeterKopa/ck-train/internal/challenges"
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
	source := filepath.Join(repoRootForTest(t), "challenges", "basic-workload")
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
	if len(plan.rewrites) != 5 {
		t.Fatalf("rewritten files=%d want 5 shared/deduped files: %v", len(plan.rewrites), mapKeys(plan.rewrites))
	}
	if _, ok := plan.rewrites["setup/namespace.yaml"]; !ok {
		t.Fatalf("shared namespace file missing from rewrites: %v", mapKeys(plan.rewrites))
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
		name   string
		mutate func(t *testing.T, root string)
	}
	cases := []testCase{
		{
			name: "wrong apiVersion",
			mutate: func(t *testing.T, root string) {
				overwriteFile(t, filepath.Join(root, "basic-workload", "solution", "solution.yaml"),
					"apiVersion: apps/v1beta1\nkind: Deployment\nmetadata:\n  name: web\n  namespace: exam-basic\nspec:\n  selector: {}\n  template:\n    spec:\n      containers:\n        - name: web\n          image: busybox:1.36\n")
			},
		},
		{
			name: "unsupported second document",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, "basic-workload", "solution", "solution.yaml")
				overwriteFile(t, path, readFileString(t, path)+"---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: extra\n  namespace: exam-basic\n")
			},
		},
		{
			name: "top level List",
			mutate: func(t *testing.T, root string) {
				overwriteFile(t, filepath.Join(root, "basic-workload", "solution", "solution.yaml"),
					"apiVersion: v1\nkind: List\nitems: []\n")
			},
		},
		{
			name: "top level sequence",
			mutate: func(t *testing.T, root string) {
				overwriteFile(t, filepath.Join(root, "basic-workload", "solution", "solution.yaml"), "- a\n- b\n")
			},
		},
		{
			name: "extra namespace",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, "basic-workload", "solution", "solution.yaml")
				overwriteFile(t, path, readFileString(t, path)+"---\napiVersion: v1\nkind: Namespace\nmetadata:\n  name: other\n")
			},
		},
		{
			name: "conflicting namespace",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, "basic-workload", "solution", "solution.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path), "namespace: exam-basic", "namespace: other", 1))
			},
		},
		{
			name: "namespace scalar elsewhere",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, "basic-workload", "solution", "solution.yaml")
				old := "metadata:\n  name: web\n  namespace: exam-basic"
				replacement := "metadata:\n  name: web\n  namespace: exam-basic\n  annotations:\n    note: exam-basic-extra"
				overwriteFile(t, path, strings.Replace(readFileString(t, path), old, replacement, 1))
			},
		},
		{
			name: "unsupported field",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, "basic-workload", "solution", "solution.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path), "spec:\n  replicas: 3", "spec:\n  bogus: true\n  replicas: 3", 1))
			},
		},
		{
			name: "field_equals value encodes namespace",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, "basic-workload", "challenge.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path), "      value: 3", "      value: exam-basic", 1))
			},
		},
		{
			name: "ambiguous namespace in challenge text",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, "basic-workload", "challenge.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path), "message: Namespace exam-basic existiert.", "message: Namespace exam-basic-extra existiert.", 1))
			},
		},
		{
			name: "host namespace in pod spec",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, "basic-workload", "solution", "solution.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path), "    spec:\n      containers:", "    spec:\n      hostNetwork: true\n      containers:", 1))
			},
		},
		{
			name: "unsupported nested container field",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, "basic-workload", "solution", "solution.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path), "          ports:\n            - containerPort: 80", "          resources:\n            limits:\n              cpu: 100m\n          ports:\n            - containerPort: 80", 1))
			},
		},
		{
			name: "external NodePort service",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, "basic-workload", "solution", "solution.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path), "  type: ClusterIP", "  type: NodePort", 1))
			},
		},
		{
			name: "externalName service",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, "basic-workload", "solution", "solution.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path), "  type: ClusterIP", "  type: ClusterIP\n  externalName: example.com", 1))
			},
		},
		{
			name: "nested namespace in pod template",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, "basic-workload", "solution", "solution.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path), "    metadata:\n      labels:\n        app: web", "    metadata:\n      namespace: other\n      labels:\n        app: web", 1))
			},
		},
		{
			name: "env valueFrom unsupported",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, "basic-workload", "solution", "solution.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path), "          ports:", "          env:\n            - name: REF\n              valueFrom:\n                fieldRef:\n                  fieldPath: metadata.namespace\n          ports:", 1))
			},
		},
		{
			name: "hint overlaps manifest path",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, "basic-workload", "challenge.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path), "file: hints/level1.md", "file: setup/namespace.yaml", 1))
			},
		},
		{
			name: "hint overlaps solution path",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, "basic-workload", "challenge.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path), "file: hints/level1.md", "file: solution/solution.yaml", 1))
			},
		},
		{
			name: "ambiguous namespace in hint",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, "basic-workload", "hints", "level2.md")
				overwriteFile(t, path, readFileString(t, path)+"\nexam-basic-other\n")
			},
		},
		{
			name: "escaping path",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, "basic-workload", "challenge.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path), "- setup/namespace.yaml", "- ../outside.yaml", 1))
			},
		},
		{
			name: "absolute path",
			mutate: func(t *testing.T, root string) {
				path := filepath.Join(root, "basic-workload", "challenge.yaml")
				overwriteFile(t, path, strings.Replace(readFileString(t, path), "- setup/namespace.yaml", "- /etc/passwd", 1))
			},
		},
		{
			name: "symlink in source tree",
			mutate: func(t *testing.T, root string) {
				target := filepath.Join(root, "outside.md")
				if err := os.WriteFile(target, []byte("outside\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				link := filepath.Join(root, "basic-workload", "hints", "level1.md")
				if err := os.Remove(link); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, link); err != nil {
					t.Fatal(err)
				}
			},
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
			after := snapshotTree(t, filepath.Join(root, "basic-workload"))
			if !reflect.DeepEqual(before, after) {
				t.Fatalf("rejection modified source tree")
			}
		})
	}
}

func TestPlanFixtureAllowsDuplicateHintReferences(t *testing.T) {
	root := copyShippedChallenge(t, "basic-workload")
	challengePath := filepath.Join(root, "basic-workload", "challenge.yaml")
	content := readFileString(t, challengePath)
	content = strings.Replace(content, "file: hints/level2.md", "file: hints/level1.md", 1)
	overwriteFile(t, challengePath, content)
	plan, err := planFixture(fixtureOptions{ChallengesDir: root, ChallengeID: "basic-workload", Namespace: "ck-train-e2e-reject"})
	if err != nil {
		t.Fatalf("duplicate hint reference should be supported: %v", err)
	}
	if len(plan.rewrites) != 4 {
		t.Fatalf("rewrites=%v want 4 deduplicated files", mapKeys(plan.rewrites))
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
			const ns = "ck-train-e2e-localized"
			plan, err := planFixture(fixtureOptions{ChallengesDir: root, ChallengeID: id, Namespace: ns})
			if err != nil {
				t.Fatal(err)
			}
			prepared, err := plan.materialize(filepath.Join(t.TempDir(), "challenges"))
			if err != nil {
				t.Fatal(err)
			}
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
			checkText("title", source.Metadata.TitleI18n, c.Metadata.TitleI18n)
			checkText("summary", source.Spec.SummaryI18n, c.Spec.SummaryI18n)
			checkText("explanation", source.Spec.Solution.ExplanationI18n, c.Spec.Solution.ExplanationI18n)
			for _, locale := range []string{"de", "en"} {
				steps := strings.Join(source.Spec.InstructionsI18n[locale], "\n")
				want := strings.ReplaceAll(steps, original, ns)
				if got := strings.Join(c.Spec.InstructionsI18n[locale], "\n"); got != want || !strings.Contains(got, ns) {
					t.Errorf("instructions.%s = %q, want %q", locale, got, want)
				}
			}
			for i, hint := range source.Spec.Hints {
				checkText(hint.File+" title", hint.TitleI18n, c.Spec.Hints[i].TitleI18n)
				checkText(hint.File+" text", hint.TextI18n, c.Spec.Hints[i].TextI18n)
				if c.Spec.Hints[i].File != hint.File {
					t.Errorf("hint file changed: %q", hint.File)
				}
			}
			for i, check := range source.Spec.Checks {
				checkText(check.ID, check.MessageI18n, c.Spec.Checks[i].MessageI18n)
			}
			if c.Spec.Solution.File != source.Spec.Solution.File {
				t.Errorf("solution file changed: %q", c.Spec.Solution.File)
			}
		})
	}
}
