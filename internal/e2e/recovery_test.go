package main

import (
	"context"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestRecoveryReportRendersStructuredActionableGuidance(t *testing.T) {
	report := Report{
		Cluster: ClusterReport{
			Name:             "ck-train-kind",
			Context:          "kind-ck-train-kind",
			Ownership:        ownershipReused,
			ManualDeleteHint: "kind delete cluster --name ck-train-kind",
		},
		Examples: []ExampleReport{{
			FeatureURI:    "playability/basic-workload.feature",
			FeatureName:   "Play basic-workload",
			Channel:       "GUI",
			ChallengeID:   "basic-workload",
			Namespace:     "ck-train-e2e-recovery",
			NamespaceUID:  "11111111-2222-3333-4444-555555555555",
			DeletionState: namespaceDeletionRetained,
		}},
	}
	recovery := BuildRecoveryReport(report)
	if recovery.Cluster.Name != "ck-train-kind" || recovery.Cluster.Context != "kind-ck-train-kind" || recovery.Cluster.Ownership != ownershipReused {
		t.Fatalf("cluster metadata missing: %+v", recovery.Cluster)
	}
	if len(recovery.Examples) != 1 {
		t.Fatalf("examples=%+v", recovery.Examples)
	}
	example := recovery.Examples[0]
	if example.Namespace != "ck-train-e2e-recovery" || example.NamespaceUID != "11111111-2222-3333-4444-555555555555" || !example.Retained {
		t.Fatalf("namespace ownership missing: %+v", example)
	}
	if !strings.Contains(example.CleanupCondition, "Preconditions{UID") || !strings.Contains(example.UidCheckCommand, "11111111-2222-3333-4444-555555555555") {
		t.Fatalf("UID cleanup guidance missing: %+v", example)
	}
	if !strings.Contains(example.CleanupHelper, "CleanupRecoveryNamespace(ctx, dynamicClient") || !strings.Contains(example.CleanupHelper, "11111111-2222-3333-4444-555555555555") {
		t.Fatalf("executable UID cleanup helper missing: %+v", example)
	}
	rendered := RenderRecoveryReport(report)
	for _, wanted := range []string{
		"cluster: ck-train-kind",
		"context: kind-ck-train-kind",
		"ownership: reused",
		"manualKindDelete: kind delete cluster --name ck-train-kind",
		"freshKubeconfig:",
		"kind get kubeconfig --name ck-train-kind",
		"--kubeconfig <private-kubeconfig>",
		"namespace=ck-train-e2e-recovery",
		"uid=11111111-2222-3333-4444-555555555555",
		"reproduce:",
		"inspect:",
		"verifyUid:",
		"cleanupHelper:",
		"cleanupCondition:",
		"Preconditions{UID",
	} {
		if !strings.Contains(rendered, wanted) {
			t.Fatalf("rendered recovery missing %q:\n%s", wanted, rendered)
		}
	}
	if strings.Contains(rendered, "kubectl") && strings.Contains(rendered, "delete namespace") {
		t.Fatalf("rendered recovery emitted unguarded kubectl delete namespace:\n%s", rendered)
	}
	if strings.Contains(rendered, "SENTINEL") {
		t.Fatalf("recovery leaked sensitive content: %s", rendered)
	}
	report.Examples[0].Namespace = "bad\nnamespace"
	report.Examples[0].NamespaceUID = "bad uid"
	rendered = RenderRecoveryReport(report)
	if strings.Contains(rendered, "bad\nnamespace") {
		t.Fatalf("unsafe namespace not sanitized: %s", rendered)
	}
}

func TestRecoveryReportOmitsSuccessfulAlreadyAbsentNamespaceGuidance(t *testing.T) {
	report := Report{
		Cluster: ClusterReport{
			Name:             "ck-train-kind",
			Context:          "kind-ck-train-kind",
			Ownership:        ownershipReused,
			ManualDeleteHint: "kind delete cluster --name ck-train-kind",
		},
		Examples: []ExampleReport{{
			FeatureURI:    "playability/basic-workload.feature",
			FeatureName:   "Play basic-workload",
			Channel:       "CLI",
			ChallengeID:   "basic-workload",
			Namespace:     "ck-train-e2e-already-gone",
			NamespaceUID:  "11111111-2222-3333-4444-555555555555",
			Passed:        true,
			DeletionState: namespaceDeletionAlreadyAbsent,
		}},
	}
	recovery := BuildRecoveryReport(report)
	if len(recovery.Examples) != 0 {
		t.Fatalf("already-absent success should not produce recovery guidance: %+v", recovery.Examples)
	}
	rendered := RenderRecoveryReport(report)
	if strings.Contains(rendered, "ck-train-e2e-already-gone") || strings.Contains(rendered, "11111111-2222-3333-4444-555555555555") {
		t.Fatalf("rendered recovery included already-absent namespace:\n%s", rendered)
	}
	if !strings.Contains(rendered, "manualKindDelete: kind delete cluster --name ck-train-kind") {
		t.Fatalf("cluster-level recovery guidance missing:\n%s", rendered)
	}
	if report.Examples[0].DeletionState != namespaceDeletionAlreadyAbsent || report.Examples[0].NamespaceUID == "" {
		t.Fatalf("suite report outcome was not preserved: %+v", report.Examples[0])
	}

	report.Examples = append(report.Examples, ExampleReport{
		FeatureURI:    "playability/basic-workload.feature",
		FeatureName:   "Play basic-workload",
		Channel:       "GUI",
		ChallengeID:   "basic-workload",
		Namespace:     "ck-train-e2e-retained",
		NamespaceUID:  "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
		Passed:        false,
		DeletionState: namespaceDeletionRetained,
	})
	recovery = BuildRecoveryReport(report)
	if len(recovery.Examples) != 1 || recovery.Examples[0].Namespace != "ck-train-e2e-retained" || !recovery.Examples[0].Retained {
		t.Fatalf("retained namespace guidance missing: %+v", recovery.Examples)
	}
	if !strings.Contains(recovery.Examples[0].CleanupCondition, "Preconditions{UID") || !strings.Contains(recovery.Examples[0].UidCheckCommand, "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee") {
		t.Fatalf("retained namespace lost UID-safe guidance: %+v", recovery.Examples[0])
	}
	rendered = RenderRecoveryReport(report)
	if strings.Contains(rendered, "ck-train-e2e-already-gone") {
		t.Fatalf("rendered recovery reintroduced already-absent namespace:\n%s", rendered)
	}
	for _, wanted := range []string{
		"namespace=ck-train-e2e-retained",
		"uid=aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
		"cleanupHelper:",
	} {
		if !strings.Contains(rendered, wanted) {
			t.Fatalf("rendered recovery missing retained guidance %q:\n%s", wanted, rendered)
		}
	}
}

func TestCleanupRecoveryNamespaceUIDPreconditionBarriers(t *testing.T) {
	scheme := runtime.NewScheme()

	t.Run("uses recorded UID precondition and NotFound barrier", func(t *testing.T) {
		client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{})
		var preconditionUID types.UID
		deletes := 0
		client.PrependReactor("delete", "namespaces", func(action k8stesting.Action) (bool, runtime.Object, error) {
			deleteAction, ok := action.(k8stesting.DeleteAction)
			if !ok {
				t.Fatalf("unexpected action %T", action)
			}
			options := deleteAction.GetDeleteOptions()
			if options.Preconditions == nil || options.Preconditions.UID == nil {
				t.Fatal("cleanup delete missing UID precondition")
			}
			preconditionUID = *options.Preconditions.UID
			deletes++
			return true, nil, nil
		})
		client.PrependReactor("get", "namespaces", func(action k8stesting.Action) (bool, runtime.Object, error) {
			getAction, ok := action.(k8stesting.GetAction)
			if !ok {
				t.Fatalf("unexpected action %T", action)
			}
			return true, nil, apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, getAction.GetName())
		})
		result := CleanupRecoveryNamespace(context.Background(), client, "ck-train-e2e-recovery", "uid-recorded", time.Second)
		if preconditionUID != "uid-recorded" || deletes != 1 {
			t.Fatalf("precondition=%q deletes=%d", preconditionUID, deletes)
		}
		if result.State != namespaceDeletionConfirmed || !result.Accepted || !result.Confirmed || result.Err != nil {
			t.Fatalf("result=%+v", result)
		}
	})

	t.Run("NotFound delete is already-absent barrier", func(t *testing.T) {
		client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{})
		gets := 0
		client.PrependReactor("delete", "namespaces", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, "ck-train-e2e-recovery")
		})
		client.PrependReactor("get", "namespaces", func(k8stesting.Action) (bool, runtime.Object, error) {
			gets++
			return true, nil, nil
		})
		result := CleanupRecoveryNamespace(context.Background(), client, "ck-train-e2e-recovery", "uid-recorded", time.Second)
		if result.State != namespaceDeletionAlreadyAbsent || !result.Confirmed || result.Err != nil || gets != 0 {
			t.Fatalf("result=%+v gets=%d", result, gets)
		}
	})

	t.Run("replacement UID is rejected as conflict", func(t *testing.T) {
		client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{})
		client.PrependReactor("delete", "namespaces", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, nil
		})
		client.PrependReactor("get", "namespaces", func(k8stesting.Action) (bool, runtime.Object, error) {
			object := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "v1",
				"kind":       "Namespace",
				"metadata": map[string]any{
					"name": "ck-train-e2e-recovery",
					"uid":  "uid-replacement",
				},
			}}
			return true, object, nil
		})
		result := CleanupRecoveryNamespace(context.Background(), client, "ck-train-e2e-recovery", "uid-recorded", time.Second)
		if result.State != namespaceDeletionConflict || !result.Accepted || result.Confirmed || result.Err == nil {
			t.Fatalf("replacement UID not rejected: %+v", result)
		}
		if !strings.Contains(result.Err.Error(), "different UID") {
			t.Fatalf("replacement conflict explanation missing: %v", result.Err)
		}
	})
}

func TestCleanupRecoveryNamespaceIncompleteInputsFailClosed(t *testing.T) {
	result := CleanupRecoveryNamespace(context.Background(), nil, "ck-train-e2e-recovery", "uid-recorded", time.Millisecond)
	if result.State != namespaceDeletionRetained || result.Accepted || result.Err == nil {
		t.Fatalf("nil client result=%+v", result)
	}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{})
	result = CleanupRecoveryNamespace(context.Background(), client, "bad\nname", "uid-recorded", time.Millisecond)
	if result.State != namespaceDeletionRetained || result.Accepted || result.Err == nil {
		t.Fatalf("invalid namespace result=%+v", result)
	}
}
