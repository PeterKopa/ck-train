package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/PeterKopa/ck-train/internal/kube"
)

const challengeDir = "../../challenges/basic-workload"

func TestPrepareAndVerifyExpectations(t *testing.T) {
	t.Parallel()
	name := "ck-train-test-example"
	w, err := prepare(challengeDir, name, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if w.setup.GetName() != name || w.setup.GetNamespace() != "" || len(w.solution) != 2 {
		t.Fatalf("unexpected setup or solution: %+v", w)
	}
	for _, path := range w.solution {
		objects, err := readObjects(path)
		if err != nil {
			t.Fatal(err)
		}
		if len(objects) != 1 || objects[0].GetNamespace() != name {
			t.Errorf("solution targets wrong namespace in %s", path)
		}
	}
	var results []kube.Result
	for _, check := range w.checks {
		ns := check.ID == "namespace-exists"
		if ns && check.Resource.Name != name || !ns && check.Resource.Namespace != name {
			t.Errorf("wrong target for %s: %+v", check.ID, check.Resource)
		}
		results = append(results, kube.Result{ID: check.ID, Passed: ns, Detail: "missing workload"})
	}
	if err := checkResults(results, false); err != nil {
		t.Fatal(err)
	}
	if err := checkResults(results, true); err == nil || !strings.Contains(err.Error(), "deployment-exists") || !strings.Contains(err.Error(), "missing workload") {
		t.Fatalf("want failed check ID and detail, got %v", err)
	}
	for i := range results {
		results[i].Passed = true
	}
	if err := checkResults(results, false); err == nil {
		t.Error("setup accepted an already solved workload")
	}
	if err := checkResults(results, true); err != nil {
		t.Fatal(err)
	}
	if err := checkResults(nil, true); err == nil {
		t.Error("accepted empty results")
	}
}

func TestPrepareRejectsUnsafeTargets(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ file, old, replacement string }{
		{"setup/namespace.yaml", "exam-basic", "default"},
		{"setup/namespace.yaml", "kind: Namespace", "kind: Namespace\nitems: []"},
		{"solution/solution.yaml", "kind: Service", "kind: Service\nitems: [{apiVersion: v1, kind: Service, metadata: {name: web, namespace: default}}]"},
		{"solution/solution.yaml", "namespace: exam-basic", "namespace: default"},
		{"solution/solution.yaml", "kind: Service", "kind: Namespace"},
		{"challenge.yaml", "name: exam-basic", "name: default"},
		{"challenge.yaml", "namespace-exists", "renamed"},
	} {
		t.Run(tc.file+"/"+tc.replacement, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "basic-workload")
			if err := os.CopyFS(root, os.DirFS(challengeDir)); err != nil {
				t.Fatal(err)
			}
			copyDir, err := os.OpenRoot(root)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := copyDir.Close(); err != nil {
					t.Error(err)
				}
			}()
			before, err := copyDir.ReadFile(tc.file)
			if err != nil {
				t.Fatal(err)
			}
			after := strings.Replace(string(before), tc.old, tc.replacement, 1)
			if err := copyDir.WriteFile(tc.file, []byte(after), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := prepare(root, "ck-train-test-example", t.TempDir()); err == nil {
				t.Error("unsafe challenge accepted")
			}
		})
	}
}
