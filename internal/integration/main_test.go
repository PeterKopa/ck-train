package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"
	ktesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/clientcmd/api"
)

func TestPinCluster(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "current")
	snapshot := filepath.Join(dir, "pinned")
	config := api.Config{
		CurrentContext: "kind-test",
		Contexts:       map[string]*api.Context{"kind-test": {Cluster: "kind-test"}, "other": {Cluster: "other"}},
		Clusters:       map[string]*api.Cluster{"kind-test": {Server: "https://localhost:6443"}, "other": {Server: "https://localhost:1234"}},
	}
	if err := clientcmd.WriteToFile(config, path); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBECONFIG", path)
	if _, err := pinCluster("unexpected", snapshot); err == nil {
		t.Fatal("accepted wrong context")
	}
	if _, err := pinCluster("test", snapshot); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	pinned, err := clientcmd.NewDefaultClientConfigLoadingRules().Load()
	if err != nil {
		t.Fatal(err)
	}
	if pinned.CurrentContext != "kind-test" || len(pinned.Contexts) != 1 || len(pinned.Clusters) != 1 {
		t.Error("expected only the selected context and cluster to remain")
	}
}

func TestCleanupPrecondition(t *testing.T) {
	t.Parallel()
	ns := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Namespace"}}
	ns.SetName("ck-train-test-example")
	ns.SetUID("created")
	client := fake.NewSimpleDynamicClient(runtime.NewScheme(), ns)
	namespaces := client.Resource(schema.GroupVersionResource{Version: "v1", Resource: "namespaces"})
	client.PrependReactor("delete", "namespaces", func(action ktesting.Action) (bool, runtime.Object, error) {
		opts := action.(ktesting.DeleteAction).GetDeleteOptions()
		if opts.Preconditions == nil || opts.Preconditions.UID == nil {
			t.Fatal("missing UID precondition")
		}
		if *opts.Preconditions.UID != ns.GetUID() {
			return true, nil, apierrors.NewConflict(action.GetResource().GroupResource(), ns.GetName(), errors.New("wrong UID"))
		}
		return false, nil, nil
	})
	if err := cleanup(namespaces, ns.GetName(), "previous"); !apierrors.IsConflict(err) {
		t.Fatalf("want UID conflict, got %v", err)
	}
	if _, err := namespaces.Get(t.Context(), ns.GetName(), metav1.GetOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := cleanup(namespaces, ns.GetName(), ns.GetUID()); err != nil {
		t.Fatal(err)
	}
	if _, err := namespaces.Get(t.Context(), ns.GetName(), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected deleted namespace, got %v", err)
	}
}

func TestNodesReady(t *testing.T) {
	t.Parallel()
	node := func(status string) unstructured.Unstructured {
		return unstructured.Unstructured{Object: map[string]any{
			"status": map[string]any{
				"conditions": []any{map[string]any{"type": "Ready", "status": status}},
			},
		}}
	}
	if err := nodesReady([]unstructured.Unstructured{node("True")}); err != nil {
		t.Fatal(err)
	}
	for _, nodes := range [][]unstructured.Unstructured{nil, {{}}, {node("True"), node("False")}} {
		if err := nodesReady(nodes); err == nil {
			t.Errorf("accepted unhealthy cluster: %+v", nodes)
		}
	}
}
