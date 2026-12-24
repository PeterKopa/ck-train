package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/PeterKopa/ck-train/internal/challenges"
	"github.com/PeterKopa/ck-train/internal/kube"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"
)

type workload struct {
	setup    *unstructured.Unstructured
	solution []string
	checks   []challenges.Check
}

func prepare(root, name, dir string) (*workload, error) {
	registry, err := challenges.LoadDir(root)
	if err != nil {
		return nil, err
	}
	challenge, ok := registry.Get("basic-workload")
	if !ok || len(challenge.Spec.Setup.Apply) != 1 || len(challenge.Spec.Checks) != 9 {
		return nil, errors.New("expected basic-workload with one setup manifest and nine checks")
	}
	setup, err := challenge.ResolvePath(challenge.Spec.Setup.Apply[0])
	if err != nil {
		return nil, err
	}
	solution, err := challenge.ResolvePath(challenge.Spec.Solution.File)
	if err != nil {
		return nil, err
	}
	objects, err := readObjects(setup)
	if err != nil {
		return nil, err
	}
	if len(objects) != 1 || objects[0].GetKind() != "Namespace" {
		return nil, errors.New("expected a single Namespace in setup")
	}
	ns := objects[0]
	if err := remapObject(ns, name); err != nil {
		return nil, err
	}

	objects, err = readObjects(solution)
	if err != nil {
		return nil, err
	}
	remaining := map[string]bool{"Deployment": true, "Service": true}
	w := &workload{setup: ns, checks: slices.Clone(challenge.Spec.Checks)}
	hasNamespaceCheck := false
	for i := range w.checks {
		check := &w.checks[i]
		if err := remap(&check.Resource, name); err != nil {
			return nil, fmt.Errorf("check %s: %w", check.ID, err)
		}
		if check.Resource.Kind == "Namespace" {
			if check.ID != "namespace-exists" || check.Type != "resource_exists" {
				return nil, fmt.Errorf("unexpected namespace check %q", check.ID)
			}
			hasNamespaceCheck = true
		}
	}
	if !hasNamespaceCheck {
		return nil, errors.New("missing namespace-exists check")
	}
	for _, obj := range objects {
		if !remaining[obj.GetKind()] {
			return nil, fmt.Errorf("unexpected solution object %q", obj.GetKind())
		}
		delete(remaining, obj.GetKind())
		if err := remapObject(obj, name); err != nil {
			return nil, err
		}
		data, err := obj.MarshalJSON()
		if err != nil {
			return nil, err
		}
		path := filepath.Join(dir, obj.GetKind()+".json")
		if err := os.WriteFile(path, data, 0600); err != nil {
			return nil, err
		}
		w.solution = append(w.solution, path)
	}
	if len(remaining) != 0 {
		return nil, errors.New("solution must include a Deployment and a Service")
	}
	return w, nil
}

func readObjects(path string) ([]*unstructured.Unstructured, error) {
	data, err := os.ReadFile(path) //nolint:gosec // path validated by Challenge.ResolvePath
	if err != nil {
		return nil, err
	}
	decoder := yaml.NewYAMLToJSONDecoder(bytes.NewReader(data))
	var objects []*unstructured.Unstructured
	for {
		obj := &unstructured.Unstructured{}
		if err := decoder.Decode(obj); errors.Is(err, io.EOF) {
			return objects, nil
		} else if err != nil {
			return nil, fmt.Errorf("decode %s: %w", path, err)
		}
		objects = append(objects, obj)
	}
}

func remapObject(obj *unstructured.Unstructured, name string) error {
	if _, exists := obj.Object["items"]; exists {
		return fmt.Errorf("unexpected top-level items in %s manifest", obj.GetKind())
	}
	ref := challenges.ResourceRef{
		APIVersion: obj.GetAPIVersion(), Kind: obj.GetKind(),
		Namespace: obj.GetNamespace(), Name: obj.GetName(),
	}
	if err := remap(&ref, name); err != nil {
		return err
	}
	obj.SetName(ref.Name)
	obj.SetNamespace(ref.Namespace)
	return nil
}

func remap(ref *challenges.ResourceRef, name string) error {
	if !strings.HasPrefix(name, "ck-train-test-") {
		return fmt.Errorf("invalid test namespace %q", name)
	}
	switch *ref {
	case challenges.ResourceRef{APIVersion: "v1", Kind: "Namespace", Name: "exam-basic"}:
		ref.Name = name
	case challenges.ResourceRef{APIVersion: "apps/v1", Kind: "Deployment", Name: "web", Namespace: "exam-basic"},
		challenges.ResourceRef{APIVersion: "v1", Kind: "Service", Name: "web", Namespace: "exam-basic"}:
		ref.Namespace = name
	default:
		return fmt.Errorf("unexpected basic-workload target %+v", *ref)
	}
	return nil
}

func checkResults(results []kube.Result, solved bool) error {
	if len(results) != 9 {
		return fmt.Errorf("expected nine checks, got %d", len(results))
	}
	var failures []string
	for _, result := range results {
		if result.Passed != (solved || result.ID == "namespace-exists") {
			failures = append(failures, fmt.Sprintf("%s (passed=%t): %s", result.ID, result.Passed, result.Detail))
		}
	}
	if len(failures) > 0 {
		return errors.New(strings.Join(failures, "\n"))
	}
	return nil
}
