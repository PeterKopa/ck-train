package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/PeterKopa/ck-train/internal/kube"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/clientcmd/api"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx)
	stop()
	if err != nil {
		log.Fatal(err)
	}
	log.Print("basic-workload passed all nine checks and cleanup completed")
}

func run(ctx context.Context) (err error) {
	dir, err := os.MkdirTemp("", "ck-train-integration-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()

	client, err := pinCluster(os.Getenv("CKTRAIN_KIND_CLUSTER"), filepath.Join(dir, "config"))
	if err != nil {
		return err
	}
	if err := checkHealth(ctx, client); err != nil {
		return err
	}
	name := "ck-train-test-" + strings.ToLower(rand.Text())
	workload, err := prepare("challenges/basic-workload", name, dir)
	if err != nil {
		return fmt.Errorf("prepare basic-workload: %w", err)
	}
	verifier, err := kube.NewVerifier()
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	namespaces := client.Resource(schema.GroupVersionResource{Version: "v1", Resource: "namespaces"})
	created, err := namespaces.Create(ctx, workload.setup, metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("create namespace %s: %w", name, err)
	}
	defer func() { err = errors.Join(err, cleanup(namespaces, name, created.GetUID())) }()
	log.Printf("created test namespace %s", name)

	results, err := verifier.Verify(ctx, workload.checks)
	if err != nil {
		return fmt.Errorf("verify setup: %w", err)
	}
	if err := checkResults(results, false); err != nil {
		return fmt.Errorf("expected empty workload after setup: %w", err)
	}
	if err := kube.NewRunner().Apply(ctx, workload.solution); err != nil {
		return fmt.Errorf("apply solution: %w", err)
	}
	var pending error
	err = wait.PollUntilContextTimeout(ctx, 2*time.Second, 2*time.Minute, true, func(ctx context.Context) (bool, error) {
		results, err := verifier.Verify(ctx, workload.checks)
		if err != nil {
			return false, err
		}
		pending = checkResults(results, true)
		return pending == nil, nil
	})
	if err != nil {
		return fmt.Errorf("verify solution: %w", errors.Join(err, pending))
	}
	return nil
}

func pinCluster(cluster, path string) (dynamic.Interface, error) {
	if cluster == "" {
		return nil, errors.New("missing kind cluster name, run make test-integration")
	}
	config, err := clientcmd.NewDefaultClientConfigLoadingRules().Load()
	if err != nil {
		return nil, fmt.Errorf("load kubeconfig: %w", err)
	}
	expected := "kind-" + cluster
	if config.CurrentContext != expected {
		return nil, fmt.Errorf("expected kind context %q, got %q", expected, config.CurrentContext)
	}
	if err := api.MinifyConfig(config); err != nil {
		return nil, err
	}
	if config.Contexts[expected].Cluster != expected {
		return nil, fmt.Errorf("context %q must reference cluster %q", expected, expected)
	}
	if err := api.FlattenConfig(config); err != nil {
		return nil, err
	}
	if err := clientcmd.WriteToFile(*config, path); err != nil {
		return nil, err
	}
	if err := os.Setenv("KUBECONFIG", path); err != nil {
		return nil, err
	}
	restConfig, err := clientcmd.BuildConfigFromFlags("", path)
	if err != nil {
		return nil, err
	}
	return dynamic.NewForConfig(restConfig)
}

func checkHealth(ctx context.Context, client dynamic.Interface) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := exec.CommandContext(ctx, "kubectl", "get", "--raw=/readyz").Run(); err != nil {
		return fmt.Errorf("API readiness check failed, run make cluster-health: %w", err)
	}
	nodes, err := client.Resource(schema.GroupVersionResource{Version: "v1", Resource: "nodes"}).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list nodes: %w", err)
	}
	return nodesReady(nodes.Items)
}

func nodesReady(nodes []unstructured.Unstructured) error {
	if len(nodes) == 0 {
		return errors.New("kind cluster has no nodes")
	}
	for _, node := range nodes {
		conditions, _, err := unstructured.NestedSlice(node.Object, "status", "conditions")
		if err != nil {
			return err
		}
		ready := false
		for _, raw := range conditions {
			condition, _ := raw.(map[string]any)
			if condition["type"] == "Ready" && condition["status"] == "True" {
				ready = true
			}
		}
		if !ready {
			return fmt.Errorf("node %s is not Ready", node.GetName())
		}
	}
	return nil
}

func cleanup(namespaces dynamic.ResourceInterface, name string, uid types.UID) error {
	if uid == "" {
		return fmt.Errorf("cannot safely delete %s without its UID", name)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	err := namespaces.Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("delete namespace %s: %w", name, err)
	}
	err = wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
		_, err := namespaces.Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, err
	})
	if err != nil {
		return fmt.Errorf("wait for deletion of namespace %s: %w", name, err)
	}
	log.Printf("removed test namespace %s", name)
	return nil
}
