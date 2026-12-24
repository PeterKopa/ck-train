package kube

import (
	"errors"
	"strings"
	"testing"

	"github.com/PeterKopa/ck-train/internal/challenges"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/rest"
	ktesting "k8s.io/client-go/testing"
)

func TestNewVerifierRequiresRestConfig(t *testing.T) {
	t.Parallel()

	if v, err := NewVerifier(nil); err == nil || v != nil {
		t.Fatalf("expected NewVerifier(nil) to fail, got %v, %v", v, err)
	}
	if _, err := NewVerifierForTarget(nil); err == nil {
		t.Fatal("expected NewVerifierForTarget(nil) to fail")
	}
	if _, err := NewVerifier(&rest.Config{Host: "https://127.0.0.1:6443"}); err != nil {
		t.Fatalf("expected NewVerifier to accept a rest config, got %v", err)
	}
}

func newFakeVerifier(objects ...runtime.Object) (*Verifier, *fake.FakeDynamicClient) {
	core := schema.GroupVersion{Version: "v1"}
	apps := schema.GroupVersion{Group: "apps", Version: "v1"}
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{core, apps})
	mapper.Add(core.WithKind("Namespace"), meta.RESTScopeRoot)
	mapper.Add(core.WithKind("Service"), meta.RESTScopeNamespace)
	mapper.Add(apps.WithKind("Deployment"), meta.RESTScopeNamespace)

	client := fake.NewSimpleDynamicClient(runtime.NewScheme(), objects...)
	return &Verifier{dynamic: client, mapper: mapper}, client
}

func namespaceFixture() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Namespace",
		"metadata": map[string]any{"name": "exam-basic"},
	}}
}

func deploymentFixture(image string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"name": "web", "namespace": "exam-basic"},
		"spec": map[string]any{
			"replicas": int64(3),
			"template": map[string]any{
				"metadata": map[string]any{"labels": map[string]any{"app": "web"}},
				"spec": map[string]any{
					"containers": []any{map[string]any{"name": "web", "image": image}},
				},
			},
		},
		"status": map[string]any{"availableReplicas": int64(3)},
	}}
}

func serviceFixture() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Service",
		"metadata": map[string]any{"name": "web", "namespace": "exam-basic"},
		"spec": map[string]any{
			"selector": map[string]any{"app": "web"},
			"ports":    []any{map[string]any{"port": int64(80), "targetPort": int64(80)}},
		},
	}}
}

func TestVerifyBasicWorkload(t *testing.T) {
	t.Parallel()
	registry, err := challenges.LoadDir("../../challenges/basic-workload")
	if err != nil {
		t.Fatal(err)
	}
	challenge, ok := registry.Get("basic-workload")
	if !ok {
		t.Fatal("basic-workload challenge missing")
	}
	checks := challenge.Spec.Checks
	for _, tc := range []struct {
		name, image, failedID string
	}{
		{"solved", "nginx:1.27", ""},
		{"wrong image", "nginx:1.26", "container-image"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, _ := newFakeVerifier(namespaceFixture(), deploymentFixture(tc.image), serviceFixture())
			results, err := v.Verify(t.Context(), checks)
			if err != nil {
				t.Fatal(err)
			}
			if len(results) != len(checks) {
				t.Fatalf("got %d results for %d checks", len(results), len(checks))
			}
			var failedID string
			for i, check := range checks {
				if !results[i].Passed {
					failedID = results[i].ID
				}
				want := Result{ID: check.ID, Type: check.Type, Message: check.Message, Passed: true}
				if check.ID == tc.failedID {
					want.Passed = false
					want.Detail = "erwartet nginx:1.27, gefunden nginx:1.26"
				}
				if results[i] != want {
					t.Errorf("result %d: got %+v, want %+v", i, results[i], want)
				}
			}
			if failedID != tc.failedID {
				t.Errorf("failed check ID = %q, want %q", failedID, tc.failedID)
			}
		})
	}
}

func TestVerifyMismatches(t *testing.T) {
	t.Parallel()
	deployment := challenges.ResourceRef{APIVersion: "apps/v1", Kind: "Deployment", Namespace: "exam-basic", Name: "web"}
	service := challenges.ResourceRef{APIVersion: "v1", Kind: "Service", Namespace: "exam-basic", Name: "web"}
	other := deployment
	other.Namespace = "other"

	for _, tc := range []struct {
		name   string
		check  challenges.Check
		detail string
	}{
		{
			name:   "other namespace",
			check:  challenges.Check{Type: "resource_exists", Resource: other},
			detail: "Deployment/web fehlt",
		},
		{
			name:   "wrong replicas",
			check:  challenges.Check{Type: "field_equals", Resource: deployment, Field: "spec.replicas", Value: 4},
			detail: "erwartet 4, gefunden 3",
		},
		{
			name:   "missing label",
			check:  challenges.Check{Type: "field_equals", Resource: deployment, Field: "spec.template.metadata.labels.tier", Value: "frontend"},
			detail: "Feld spec.template.metadata.labels.tier nicht gefunden",
		},
		{
			name:   "missing container",
			check:  challenges.Check{Type: "container_image", Resource: deployment, Container: "sidecar", Value: "nginx:1.27"},
			detail: "Container sidecar nicht gefunden",
		},
		{
			name:   "below minimum",
			check:  challenges.Check{Type: "deployment_available", Resource: deployment, MinAvailable: 4},
			detail: "verfuegbare Replikate: 3, erwartet mindestens 4",
		},
		{
			name:   "wrong port",
			check:  challenges.Check{Type: "service_port", Resource: service, Port: 81, TargetPort: 80},
			detail: "kein passender Service-Port 81 -> 80 gefunden",
		},
		{
			name:   "wrong target",
			check:  challenges.Check{Type: "service_port", Resource: service, Port: 80, TargetPort: 81},
			detail: "kein passender Service-Port 80 -> 81 gefunden",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, _ := newFakeVerifier(deploymentFixture("nginx:1.27"), serviceFixture())
			verifyMismatch(t, v, tc.check, tc.detail)
		})
	}

	t.Run("missing status", func(t *testing.T) {
		obj := deploymentFixture("nginx:1.27")
		delete(obj.Object, "status")
		v, _ := newFakeVerifier(obj)
		check := challenges.Check{Type: "deployment_available", Resource: deployment, MinAvailable: 3}
		verifyMismatch(t, v, check, "verfuegbare Replikate: 0, erwartet mindestens 3")
	})
}

func verifyMismatch(t *testing.T, v *Verifier, check challenges.Check, detail string) {
	t.Helper()
	results, err := v.Verify(t.Context(), []challenges.Check{check})
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].Passed || results[0].Detail != detail {
		t.Errorf("got %+v, want one failed check with detail %q", results, detail)
	}
}

func TestVerifyResourceErrors(t *testing.T) {
	t.Parallel()
	namespace := challenges.Check{
		ID: "present", Type: "resource_exists",
		Resource: challenges.ResourceRef{APIVersion: "v1", Kind: "Namespace", Name: "exam-basic"},
	}
	deployment := challenges.ResourceRef{APIVersion: "apps/v1", Kind: "Deployment", Namespace: "exam-basic", Name: "web"}
	service := challenges.ResourceRef{APIVersion: "v1", Kind: "Service", Namespace: "exam-basic", Name: "web"}
	for _, check := range []challenges.Check{
		{Type: "resource_exists", Resource: deployment},
		{Type: "field_equals", Resource: deployment, Field: "spec.replicas", Value: 3},
		{Type: "container_image", Resource: deployment, Container: "web", Value: "nginx:1.27"},
		{Type: "deployment_available", Resource: deployment, MinAvailable: 3},
		{Type: "service_port", Resource: service, Port: 80, TargetPort: 80},
	} {
		t.Run(check.Type+"/not found", func(t *testing.T) {
			v, _ := newFakeVerifier(namespaceFixture())
			results, err := v.Verify(t.Context(), []challenges.Check{check, namespace})
			if err != nil {
				t.Fatal(err)
			}
			want := Result{Type: check.Type, Detail: check.Resource.Kind + "/web fehlt"}
			if len(results) != 2 || results[0] != want || results[1].ID != namespace.ID || !results[1].Passed {
				t.Errorf("got %+v, want missing resource followed by successful namespace check", results)
			}
		})
		t.Run(check.Type+"/forbidden", func(t *testing.T) {
			v, client := newFakeVerifier(namespaceFixture())
			client.PrependReactor("get", "*", func(action ktesting.Action) (bool, runtime.Object, error) {
				if action.GetNamespace() == "" {
					return false, nil, nil
				}
				return true, nil, apierrors.NewForbidden(action.GetResource().GroupResource(), "web", errors.New("access denied"))
			})
			results, err := v.Verify(t.Context(), []challenges.Check{namespace, check})
			if !apierrors.IsForbidden(err) || results != nil {
				t.Errorf("got %+v, %v, want no results and a forbidden error", results, err)
			}
		})
	}

	for _, tc := range []struct {
		name      string
		check     challenges.Check
		wantError string
	}{
		{
			name:      "unmapped kind",
			check:     challenges.Check{Type: "resource_exists", Resource: challenges.ResourceRef{APIVersion: "v1", Kind: "Unknown", Name: "web"}},
			wantError: "resolve mapping for v1/Unknown",
		},
		{
			name:      "missing namespace",
			check:     challenges.Check{Type: "resource_exists", Resource: challenges.ResourceRef{APIVersion: "v1", Kind: "Service", Name: "web"}},
			wantError: "Service/web requires a namespace",
		},
		{
			name:      "unsupported check",
			check:     challenges.Check{Type: "unknown", Resource: service},
			wantError: `unsupported check type "unknown"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, _ := newFakeVerifier(namespaceFixture())
			results, err := v.Verify(t.Context(), []challenges.Check{namespace, tc.check})
			if err == nil || !strings.Contains(err.Error(), tc.wantError) || results != nil {
				t.Errorf("got %+v, %v, want no results and error containing %q", results, err, tc.wantError)
			}
		})
	}
}
