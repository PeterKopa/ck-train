package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/readyz" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(server.Close)

	dir := t.TempDir()
	path := filepath.Join(dir, "current")
	config := api.Config{
		CurrentContext: "kind-test",
		Contexts:       map[string]*api.Context{"kind-test": {Cluster: "kind-test"}, "other": {Cluster: "other"}},
		Clusters:       map[string]*api.Cluster{"kind-test": {Server: server.URL}, "other": {Server: "https://localhost:1234"}},
	}
	if err := clientcmd.WriteToFile(config, path); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBECONFIG", path)
	if _, err := pinCluster(t.Context(), "unexpected"); err == nil {
		t.Fatal("accepted wrong context")
	}
	if _, err := pinCluster(t.Context(), ""); err == nil {
		t.Fatal("accepted missing cluster name")
	}

	target, err := pinCluster(t.Context(), "test")
	if err != nil {
		t.Fatal(err)
	}
	if target.KindClusterName != "test" || target.Server != server.URL {
		t.Fatalf("unexpected target identity: %+v", target)
	}
	if target.KubeconfigPath == path {
		t.Fatal("expected a private snapshot kubeconfig")
	}
	if envConfig := os.Getenv("KUBECONFIG"); envConfig != path {
		t.Fatalf("pinCluster must not overwrite ambient KUBECONFIG: got %q want %q", envConfig, path)
	}
	info, err := os.Stat(target.KubeconfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o400 {
		t.Fatalf("expected snapshot mode 0400, got %04o", perm)
	}

	pinned, err := clientcmd.LoadFromFile(target.KubeconfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if pinned.CurrentContext != "kind-test" || len(pinned.Contexts) != 1 || len(pinned.Clusters) != 1 {
		t.Error("expected only the selected context and cluster to remain")
	}
	restConfig, err := target.RESTConfig()
	if err != nil || restConfig.Host != server.URL {
		t.Fatalf("expected REST config for %q, got %+v, %v", server.URL, restConfig, err)
	}

	snapshotDir := filepath.Dir(target.KubeconfigPath)
	if err := target.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(snapshotDir); !os.IsNotExist(err) {
		t.Fatalf("expected snapshot cleanup, stat err = %v", err)
	}
	if err := target.Close(); err != nil {
		t.Fatalf("idempotent Close failed: %v", err)
	}
}

func TestCheckHealthUsesExplicitKubeconfigPath(t *testing.T) {
	binDir := t.TempDir()
	recordFile := filepath.Join(binDir, "kubectl-args")
	script := "#!/bin/bash\nprintf '%s\\n' \"$@\" > \"$CHECK_HEALTH_RECORD\"\n" +
		"printf '%s\\n' \"KUBECONFIG=${KUBECONFIG-UNSET}\" \"KUBERC=${KUBERC-UNSET}\" \"KUBECTL_KUBERC=${KUBECTL_KUBERC-UNSET}\" >> \"$CHECK_HEALTH_RECORD\"\n"
	if err := os.WriteFile(filepath.Join(binDir, "kubectl"), []byte(script), 0o700); err != nil { //nolint:gosec // test stub must be executable.
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)
	t.Setenv("CHECK_HEALTH_RECORD", recordFile)
	t.Setenv("KUBECONFIG", "/ambient/config")
	t.Setenv("KUBERNETES_MASTER", "https://ambient.invalid")
	t.Setenv("KUBERC", "/ambient/kuberc.yaml")
	t.Setenv("KUBECTL_KUBERC", "true")

	node := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Node",
		"metadata": map[string]any{"name": "kind-control-plane"},
		"status":   map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True"}}},
	}}
	client := fake.NewSimpleDynamicClient(runtime.NewScheme(), node)
	if err := checkHealth(context.Background(), client, "/approved/training-kubeconfig"); err != nil {
		t.Fatalf("checkHealth failed: %v", err)
	}

	content, err := os.ReadFile(recordFile) //nolint:gosec // path is a test-controlled temp stub record.
	if err != nil {
		t.Fatal(err)
	}
	got := string(content)
	wantArgs := strings.Join([]string{
		"--kubeconfig", "/approved/training-kubeconfig", "get", "--raw=/readyz",
		"KUBECONFIG=/approved/training-kubeconfig", "KUBERC=off", "KUBECTL_KUBERC=false",
	}, "\n") + "\n"
	if got != wantArgs {
		t.Fatalf("unexpected kubectl invocation:\ngot:\n%s\nwant:\n%s", got, wantArgs)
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
