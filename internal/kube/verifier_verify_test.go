package kube

import (
	"errors"
	"reflect"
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
	mapper.Add(core.WithKind("ConfigMap"), meta.RESTScopeNamespace)
	mapper.Add(core.WithKind("Secret"), meta.RESTScopeNamespace)
	mapper.Add(core.WithKind("Service"), meta.RESTScopeNamespace)
	mapper.Add(core.WithKind("Pod"), meta.RESTScopeNamespace)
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

func TestShippedBrokenServiceSelectorRejectsExtraSelector(t *testing.T) {
	t.Parallel()
	registry, err := challenges.LoadDir("../../challenges/broken-service-selector")
	if err != nil {
		t.Fatal(err)
	}
	challenge, ok := registry.Get("broken-service-selector")
	if !ok {
		t.Fatal("broken-service-selector challenge missing")
	}
	checks := challenge.Spec.Checks
	wantIDs := []string{
		"deployment-exists", "service-exists", "deployment-label",
		"service-port", "service-selector", "service-selector-exact",
	}
	wantTypes := []string{
		"resource_exists", "resource_exists", "field_equals",
		"service_port", "service_selector_matches", "field_equals",
	}
	if len(checks) != len(wantIDs) {
		t.Fatalf("checks=%d want %d", len(checks), len(wantIDs))
	}
	for i, check := range checks {
		if check.ID != wantIDs[i] || check.Type != wantTypes[i] {
			t.Fatalf("checks[%d] = %q/%q, want %q/%q", i, check.ID, check.Type, wantIDs[i], wantTypes[i])
		}
	}

	for _, tc := range []struct {
		name       string
		selector   map[string]any
		wantPassed []bool
		wantDetail map[int]string
		solved     bool
	}{
		{
			name:       "broken selector",
			selector:   map[string]any{"app": "web-typo"},
			wantPassed: []bool{true, true, true, true, false, false},
			wantDetail: map[int]string{
				4: `spec.selector["app"]: erwartet "web", gefunden "web-typo"`,
				5: "erwartet map[app:web], gefunden map[app:web-typo]",
			},
			solved: false,
		},
		{
			name:       "extra selector key",
			selector:   map[string]any{"app": "web", "tier": "frontend"},
			wantPassed: []bool{true, true, true, true, true, false},
			wantDetail: map[int]string{
				5: "erwartet map[app:web], gefunden map[app:web tier:frontend]",
			},
			solved: false,
		},
		{
			name:       "exact selector",
			selector:   map[string]any{"app": "web"},
			wantPassed: []bool{true, true, true, true, true, true},
			wantDetail: map[int]string{},
			solved:     true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deployment := deploymentFixture("nginx:1.27")
			deployment.SetNamespace("exam-selector")
			deploymentSpec := deployment.Object["spec"].(map[string]any)
			deploymentSpec["replicas"] = int64(1)
			deployment.Object["status"].(map[string]any)["availableReplicas"] = int64(1)

			service := serviceFixture()
			service.SetNamespace("exam-selector")
			service.Object["spec"].(map[string]any)["selector"] = tc.selector

			v, _ := newFakeVerifier(deployment, service)
			results, err := v.Verify(t.Context(), checks)
			if err != nil {
				t.Fatal(err)
			}
			if len(results) != len(checks) {
				t.Fatalf("got %d results for %d checks", len(results), len(checks))
			}
			for i, check := range checks {
				want := Result{
					ID:      check.ID,
					Type:    check.Type,
					Message: check.Message,
					Passed:  tc.wantPassed[i],
					Detail:  tc.wantDetail[i],
				}
				if results[i] != want {
					t.Errorf("result %d (%s): got %+v, want %+v", i, check.ID, results[i], want)
				}
			}
			solved := true
			for _, result := range results {
				if !result.Passed {
					solved = false
				}
			}
			if solved != tc.solved {
				t.Errorf("solved = %v, want %v", solved, tc.solved)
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

func configMapFixture(data, binaryData map[string]any) *unstructured.Unstructured {
	object := map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": "web", "namespace": "exam-basic"},
	}
	if data != nil {
		object["data"] = data
	}
	if binaryData != nil {
		object["binaryData"] = binaryData
	}
	return &unstructured.Unstructured{Object: object}
}

func secretFixture(data, binaryData map[string]any) *unstructured.Unstructured {
	object := map[string]any{
		"apiVersion": "v1", "kind": "Secret",
		"metadata": map[string]any{"name": "web", "namespace": "exam-basic"},
	}
	if data != nil {
		object["data"] = data
	}
	if binaryData != nil {
		object["binaryData"] = binaryData
	}
	return &unstructured.Unstructured{Object: object}
}

func podFixture(conditions []any) *unstructured.Unstructured {
	status := map[string]any{"phase": "Running"}
	if conditions != nil {
		status["conditions"] = conditions
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": "web", "namespace": "exam-basic"},
		"status":   status,
	}}
}

func TestVerifyKeyPresence(t *testing.T) {
	t.Parallel()
	configMap := challenges.ResourceRef{APIVersion: "v1", Kind: "ConfigMap", Namespace: "exam-basic", Name: "web"}
	secretRef := challenges.ResourceRef{APIVersion: "v1", Kind: "Secret", Namespace: "exam-basic", Name: "web"}
	missingConfigMap := `Schlüssel "app.conf" in ConfigMap/web nicht gefunden`
	missingSecret := `Schlüssel "app.conf" in Secret/web nicht gefunden` //nolint:gosec // expected verifier detail for a missing key, not a credential.

	for _, tc := range []struct {
		name   string
		check  challenges.Check
		object *unstructured.Unstructured
		passed bool
		detail string
	}{
		{
			name:   "configmap key in data",
			check:  challenges.Check{ID: "key", Type: "configmap_key_exists", Resource: configMap, Key: "app.conf"},
			object: configMapFixture(map[string]any{"app.conf": "server_name localhost"}, nil),
			passed: true,
		},
		{
			name:   "configmap key with empty value",
			check:  challenges.Check{ID: "key", Type: "configmap_key_exists", Resource: configMap, Key: "app.conf"},
			object: configMapFixture(map[string]any{"app.conf": ""}, nil),
			passed: true,
		},
		{
			name:   "configmap missing key",
			check:  challenges.Check{ID: "key", Type: "configmap_key_exists", Resource: configMap, Key: "app.conf"},
			object: configMapFixture(map[string]any{"other": "value"}, nil),
			detail: missingConfigMap,
		},
		{
			name:   "configmap without data maps",
			check:  challenges.Check{ID: "key", Type: "configmap_key_exists", Resource: configMap, Key: "app.conf"},
			object: configMapFixture(nil, nil),
			detail: missingConfigMap,
		},
		{
			name:   "configmap key in binaryData",
			check:  challenges.Check{ID: "key", Type: "configmap_key_exists", Resource: configMap, Key: "app.conf"},
			object: configMapFixture(nil, map[string]any{"app.conf": "c2VydmVyX25hbWUgbG9jYWxob3N0"}),
			passed: true,
		},
		{
			name:   "configmap empty key in binaryData ignores value",
			check:  challenges.Check{ID: "key", Type: "configmap_key_exists", Resource: configMap, Key: "app.conf", Value: "different"},
			object: configMapFixture(nil, map[string]any{"app.conf": ""}),
			passed: true,
		},
		{
			name:   "configmap key in binaryData with unrelated data",
			check:  challenges.Check{ID: "key", Type: "configmap_key_exists", Resource: configMap, Key: "app.conf"},
			object: configMapFixture(map[string]any{"other": "value"}, map[string]any{"app.conf": "c2VydmVyX25hbWUgbG9jYWxob3N0"}),
			passed: true,
		},
		{
			name:   "configmap unrelated key in binaryData",
			check:  challenges.Check{ID: "key", Type: "configmap_key_exists", Resource: configMap, Key: "app.conf"},
			object: configMapFixture(nil, map[string]any{"other": "dmFsdWU="}),
			detail: missingConfigMap,
		},
		{
			name:   "secret key in data",
			check:  challenges.Check{ID: "key", Type: "secret_key_exists", Resource: secretRef, Key: "app.conf"},
			object: secretFixture(map[string]any{"app.conf": "c2VydmVyX25hbWUgbG9jYWxob3N0"}, nil),
			passed: true,
		},
		{
			name:   "secret key with empty value",
			check:  challenges.Check{ID: "key", Type: "secret_key_exists", Resource: secretRef, Key: "app.conf"},
			object: secretFixture(map[string]any{"app.conf": ""}, nil),
			passed: true,
		},
		{
			name:   "secret missing key",
			check:  challenges.Check{ID: "key", Type: "secret_key_exists", Resource: secretRef, Key: "app.conf"},
			object: secretFixture(map[string]any{"other": "dmFsdWU="}, nil),
			detail: missingSecret,
		},
		{
			name:   "secret without data map",
			check:  challenges.Check{ID: "key", Type: "secret_key_exists", Resource: secretRef, Key: "app.conf"},
			object: secretFixture(nil, nil),
			detail: missingSecret,
		},
		{
			name:   "secret key in binaryData ignored",
			check:  challenges.Check{ID: "key", Type: "secret_key_exists", Resource: secretRef, Key: "app.conf"},
			object: secretFixture(nil, map[string]any{"app.conf": "c2VydmVyX25hbWUgbG9jYWxob3N0"}),
			detail: missingSecret,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, _ := newFakeVerifier(tc.object)
			results, err := v.Verify(t.Context(), []challenges.Check{tc.check})
			if err != nil {
				t.Fatal(err)
			}
			want := Result{ID: tc.check.ID, Type: tc.check.Type, Passed: tc.passed, Detail: tc.detail}
			if len(results) != 1 || results[0] != want {
				t.Errorf("got %+v, want %+v", results, want)
			}
		})
	}

	for _, tc := range []struct {
		name    string
		check   challenges.Check
		objects []runtime.Object
		wantErr string
	}{
		{
			name:    "configmap check against secret",
			check:   challenges.Check{ID: "key", Type: "configmap_key_exists", Resource: secretRef, Key: "app.conf"},
			objects: []runtime.Object{secretFixture(map[string]any{"app.conf": "c2VydmVyX25hbWUgbG9jYWxob3N0"}, nil)},
			wantErr: "check key: configmap_key_exists requires resource v1/ConfigMap, got v1/Secret",
		},
		{
			name:    "secret check against configmap",
			check:   challenges.Check{ID: "key", Type: "secret_key_exists", Resource: configMap, Key: "app.conf"},
			objects: []runtime.Object{configMapFixture(map[string]any{"app.conf": "server_name localhost"}, nil)},
			wantErr: "check key: secret_key_exists requires resource v1/Secret, got v1/ConfigMap",
		},
		{
			name:    "configmap check with non-core api version",
			check:   challenges.Check{ID: "key", Type: "configmap_key_exists", Resource: challenges.ResourceRef{APIVersion: "apps/v1", Kind: "ConfigMap", Namespace: "exam-basic", Name: "web"}, Key: "app.conf"},
			wantErr: "check key: configmap_key_exists requires resource v1/ConfigMap, got apps/v1/ConfigMap",
		},
		{
			name:    "secret check with non-core api version",
			check:   challenges.Check{ID: "key", Type: "secret_key_exists", Resource: challenges.ResourceRef{APIVersion: "apps/v1", Kind: "Secret", Namespace: "exam-basic", Name: "web"}, Key: "app.conf"},
			wantErr: "check key: secret_key_exists requires resource v1/Secret, got apps/v1/Secret",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, client := newFakeVerifier(tc.objects...)
			results, err := v.Verify(t.Context(), []challenges.Check{tc.check})
			if err == nil || err.Error() != tc.wantErr || results != nil {
				t.Errorf("got %+v, %v, want no results and error %q", results, err, tc.wantErr)
			}
			if actions := client.Actions(); len(actions) != 0 {
				t.Errorf("got %d fake client actions, want none", len(actions))
			}
		})
	}
}

func TestVerifyPodReady(t *testing.T) {
	t.Parallel()
	pod := challenges.ResourceRef{APIVersion: "v1", Kind: "Pod", Namespace: "exam-basic", Name: "web"}
	check := challenges.Check{ID: "pod-ready", Type: "pod_ready", Message: "Pod ist bereit", Resource: pod}
	condition := func(condType, status string) map[string]any {
		return map[string]any{"type": condType, "status": status}
	}

	for _, tc := range []struct {
		name       string
		conditions []any
	}{
		{"ready true", []any{condition("Ready", "True")}},
		{"ready true after unrelated conditions", []any{
			condition("Initialized", "True"),
			condition("ContainersReady", "False"),
			condition("Ready", "True"),
		}},
		{"duplicate ready with later true", []any{
			condition("Ready", "False"),
			condition("Ready", "True"),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, _ := newFakeVerifier(podFixture(tc.conditions))
			results, err := v.Verify(t.Context(), []challenges.Check{check})
			if err != nil {
				t.Fatal(err)
			}
			want := Result{ID: check.ID, Type: check.Type, Message: check.Message, Passed: true}
			if len(results) != 1 || results[0] != want {
				t.Errorf("got %+v, want one passing result %+v", results, want)
			}
		})
	}

	podWithConditions := func(conditions any) *unstructured.Unstructured {
		object := podFixture(nil)
		if conditions != nil {
			object.Object["status"].(map[string]any)["conditions"] = conditions
		}
		return object
	}
	for _, tc := range []struct {
		name       string
		conditions any
		detail     string
	}{
		{"ready false", []any{condition("Ready", "False")}, "Pod/web: Ready erwartet True, gefunden False"},
		{"ready unknown", []any{condition("Ready", "Unknown")}, "Pod/web: Ready erwartet True, gefunden Unknown"},
		{"conditions absent", nil, "Pod/web: keine Statusbedingungen vorhanden"},
		{"conditions empty", []any{}, "Pod/web: keine Statusbedingungen vorhanden"},
		{"conditions not a list", "invalid", "Pod/web: keine Statusbedingungen vorhanden"},
		{"running without ready", []any{condition("ContainersReady", "True")}, "Pod/web: Bedingung Ready nicht gefunden"},
		{"ready status absent", []any{map[string]any{"type": "Ready"}}, "Pod/web: Ready-Status fehlt oder ist ungültig"},
		{"ready status empty", []any{condition("Ready", "")}, "Pod/web: Ready-Status fehlt oder ist ungültig"},
		{"ready status boolean", []any{map[string]any{"type": "Ready", "status": true}}, "Pod/web: Ready-Status fehlt oder ist ungültig"},
		{"duplicate ready without true", []any{condition("Initialized", "True"), condition("Ready", "False"), condition("Ready", "Unknown")}, "Pod/web: Ready erwartet True, gefunden False"},
		{"lowercase true status", []any{condition("Ready", "true")}, "Pod/web: Ready erwartet True, gefunden true"},
		{"lowercase ready type", []any{condition("ready", "True")}, "Pod/web: Bedingung Ready nicht gefunden"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, _ := newFakeVerifier(podWithConditions(tc.conditions))
			verifyMismatch(t, v, check, tc.detail)
		})
	}

	t.Run("other namespace", func(t *testing.T) {
		v, _ := newFakeVerifier(podFixture([]any{condition("Ready", "True")}))
		other := pod
		other.Namespace = "other"
		verifyMismatch(t, v, challenges.Check{Type: "pod_ready", Resource: other}, "Pod/web fehlt")
	})

	for _, tc := range []struct {
		name    string
		check   challenges.Check
		objects []runtime.Object
		wantErr string
	}{
		{
			name:    "pod check without namespace",
			check:   challenges.Check{ID: "key", Type: "pod_ready", Resource: challenges.ResourceRef{APIVersion: "v1", Kind: "Pod", Name: "web"}},
			objects: []runtime.Object{podFixture([]any{condition("Ready", "True")})},
			wantErr: "resource Pod/web requires a namespace",
		},
		{
			name:    "pod check against configmap",
			check:   challenges.Check{ID: "key", Type: "pod_ready", Resource: challenges.ResourceRef{APIVersion: "v1", Kind: "ConfigMap", Namespace: "exam-basic", Name: "web"}},
			objects: []runtime.Object{configMapFixture(map[string]any{"app.conf": "value"}, nil)},
			wantErr: "check key: pod_ready requires resource v1/Pod, got v1/ConfigMap",
		},
		{
			name:    "pod check with non-core api version",
			check:   challenges.Check{ID: "key", Type: "pod_ready", Resource: challenges.ResourceRef{APIVersion: "apps/v1", Kind: "Pod", Namespace: "exam-basic", Name: "web"}},
			wantErr: "check key: pod_ready requires resource v1/Pod, got apps/v1/Pod",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, client := newFakeVerifier(tc.objects...)
			results, err := v.Verify(t.Context(), []challenges.Check{tc.check})
			if err == nil || err.Error() != tc.wantErr || results != nil {
				t.Errorf("got %+v, %v, want no results and error %q", results, err, tc.wantErr)
			}
			if actions := client.Actions(); len(actions) != 0 {
				t.Errorf("got %d fake client actions, want none", len(actions))
			}
		})
	}
}

func TestVerifyServiceSelectorMatches(t *testing.T) {
	t.Parallel()

	service := challenges.ResourceRef{APIVersion: "v1", Kind: "Service", Namespace: "exam-basic", Name: "web"}
	baseCheck := challenges.Check{ID: "selector", Type: "service_selector_matches", Message: "Selector stimmt", Resource: service}
	checkWith := func(labels map[string]string) challenges.Check {
		check := baseCheck
		check.Labels = labels
		return check
	}
	serviceWithSelector := func(selector any, includeSelector bool) *unstructured.Unstructured {
		obj := serviceFixture()
		spec := obj.Object["spec"].(map[string]any)
		if includeSelector {
			spec["selector"] = selector
		} else {
			delete(spec, "selector")
		}
		return obj
	}

	for _, tc := range []struct {
		name   string
		check  challenges.Check
		object *unstructured.Unstructured
		passed bool
		detail string
	}{
		{
			name:   "complete multi-key match",
			check:  checkWith(map[string]string{"app": "web", "tier": "frontend"}),
			object: serviceWithSelector(map[string]any{"app": "web", "tier": "frontend"}, true),
			passed: true,
		},
		{
			name:   "extra selector keys allowed",
			check:  checkWith(map[string]string{"app": "web", "tier": "frontend"}),
			object: serviceWithSelector(map[string]any{"app": "web", "tier": "frontend", "env": "prod"}, true),
			passed: true,
		},
		{
			name:   "one matching pair and one wrong value",
			check:  checkWith(map[string]string{"app": "web", "tier": "frontend"}),
			object: serviceWithSelector(map[string]any{"app": "web", "tier": "backend"}, true),
			detail: `spec.selector["tier"]: erwartet "frontend", gefunden "backend"`,
		},
		{
			name:   "missing expected key",
			check:  checkWith(map[string]string{"app": "web", "tier": "frontend"}),
			object: serviceWithSelector(map[string]any{"app": "web"}, true),
			detail: `spec.selector["tier"]: erwartet "frontend", Schlüssel fehlt`,
		},
		{
			name:   "multiple failing keys report first sorted value mismatch",
			check:  checkWith(map[string]string{"tier": "frontend", "app": "web"}),
			object: serviceWithSelector(map[string]any{"app": "api", "tier": "backend"}, true),
			detail: `spec.selector["app"]: erwartet "web", gefunden "api"`,
		},
		{
			name:   "multiple failing keys report first sorted missing key",
			check:  checkWith(map[string]string{"tier": "frontend", "app": "web"}),
			object: serviceWithSelector(map[string]any{"tier": "backend"}, true),
			detail: `spec.selector["app"]: erwartet "web", Schlüssel fehlt`,
		},
		{
			name:   "absent spec.selector",
			check:  checkWith(map[string]string{"app": "web", "tier": "frontend"}),
			object: serviceWithSelector(nil, false),
			detail: `spec.selector["app"]: erwartet "web", spec.selector fehlt`,
		},
		{
			name:   "null spec.selector",
			check:  checkWith(map[string]string{"app": "web", "tier": "frontend"}),
			object: serviceWithSelector(nil, true),
			detail: `spec.selector["app"]: erwartet "web", spec.selector fehlt`,
		},
		{
			name:   "empty spec.selector map",
			check:  checkWith(map[string]string{"app": "web", "tier": "frontend"}),
			object: serviceWithSelector(map[string]any{}, true),
			detail: `spec.selector["app"]: erwartet "web", spec.selector fehlt`,
		},
		{
			name:   "selector not a map",
			check:  checkWith(map[string]string{"app": "web"}),
			object: serviceWithSelector("app=web", true),
			detail: `spec.selector["app"]: erwartet "web", spec.selector ist ungültig`,
		},
		{
			name:   "non-string selector value",
			check:  checkWith(map[string]string{"app": "web"}),
			object: serviceWithSelector(map[string]any{"app": int64(80)}, true),
			detail: `spec.selector["app"]: erwartet "web", gefunden 80 (kein String)`,
		},
		{
			name:   "qualified key matches literally",
			check:  checkWith(map[string]string{"app.kubernetes.io/name": "web"}),
			object: serviceWithSelector(map[string]any{"app.kubernetes.io/name": "web"}, true),
			passed: true,
		},
		{
			name:   "qualified key mismatch reports literal key",
			check:  checkWith(map[string]string{"app.kubernetes.io/name": "web"}),
			object: serviceWithSelector(map[string]any{"app.kubernetes.io/name": "api"}, true),
			detail: `spec.selector["app.kubernetes.io/name"]: erwartet "web", gefunden "api"`,
		},
		{
			name:   "empty string value matches",
			check:  checkWith(map[string]string{"app": ""}),
			object: serviceWithSelector(map[string]any{"app": ""}, true),
			passed: true,
		},
		{
			name:   "present empty string value",
			check:  checkWith(map[string]string{"app": "web"}),
			object: serviceWithSelector(map[string]any{"app": ""}, true),
			detail: `spec.selector["app"]: erwartet "web", gefunden ""`,
		},
		{
			name:   "missing key with empty expected value",
			check:  checkWith(map[string]string{"app": "", "tier": "frontend"}),
			object: serviceWithSelector(map[string]any{"tier": "frontend"}, true),
			detail: `spec.selector["app"]: erwartet "", Schlüssel fehlt`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, _ := newFakeVerifier(tc.object)
			results, err := v.Verify(t.Context(), []challenges.Check{tc.check})
			if err != nil {
				t.Fatal(err)
			}
			want := Result{ID: tc.check.ID, Type: tc.check.Type, Message: tc.check.Message, Passed: tc.passed, Detail: tc.detail}
			if len(results) != 1 || results[0] != want {
				t.Errorf("got %+v, want %+v", results, want)
			}
		})
	}

	for _, tc := range []struct {
		name    string
		check   challenges.Check
		objects []runtime.Object
		wantErr string
	}{
		{
			name:    "nil expected labels",
			check:   checkWith(nil),
			objects: []runtime.Object{serviceFixture()},
			wantErr: "check selector: labels must not be empty for service_selector_matches",
		},
		{
			name:    "empty expected labels map",
			check:   checkWith(map[string]string{}),
			objects: []runtime.Object{serviceFixture()},
			wantErr: "check selector: labels must not be empty for service_selector_matches",
		},
		{
			name: "wrong kind",
			check: func() challenges.Check {
				check := checkWith(map[string]string{"app": "web"})
				check.Resource.Kind = "ConfigMap"
				return check
			}(),
			objects: []runtime.Object{configMapFixture(map[string]any{"app": "web"}, nil)},
			wantErr: "check selector: service_selector_matches requires resource v1/Service, got v1/ConfigMap",
		},
		{
			name: "wrong apiVersion",
			check: func() challenges.Check {
				check := checkWith(map[string]string{"app": "web"})
				check.Resource.APIVersion = "apps/v1"
				return check
			}(),
			objects: []runtime.Object{serviceFixture()},
			wantErr: "check selector: service_selector_matches requires resource v1/Service, got apps/v1/Service",
		},
		{
			name: "empty resource name rejects before fetch",
			check: func() challenges.Check {
				check := checkWith(map[string]string{"app": "web"})
				check.Resource.Name = ""
				return check
			}(),
			objects: []runtime.Object{serviceFixture()},
			wantErr: "check selector: resource kind and name are required",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, client := newFakeVerifier(tc.objects...)
			results, err := v.Verify(t.Context(), []challenges.Check{tc.check})
			if err == nil || err.Error() != tc.wantErr || results != nil {
				t.Errorf("got %+v, %v, want no results and error %q", results, err, tc.wantErr)
			}
			if actions := client.Actions(); len(actions) != 0 {
				t.Errorf("got %d fake client actions, want none", len(actions))
			}
		})
	}

	t.Run("missing namespace", func(t *testing.T) {
		v, client := newFakeVerifier(serviceFixture())
		check := checkWith(map[string]string{"app": "web"})
		check.Resource.Namespace = ""
		results, err := v.Verify(t.Context(), []challenges.Check{check})
		const wantErr = "resource Service/web requires a namespace"
		if err == nil || err.Error() != wantErr || results != nil {
			t.Errorf("got %+v, %v, want no results and error %q", results, err, wantErr)
		}
		if actions := client.Actions(); len(actions) != 0 {
			t.Errorf("got %d fake client actions, want none", len(actions))
		}
	})
}

func TestVerifyRBACCanI(t *testing.T) {
	t.Parallel()

	serviceAccount := challenges.Check{
		ID:       "rbac",
		Type:     "rbac_can_i",
		Verb:     "list",
		Subject:  &challenges.SubjectRef{Kind: "ServiceAccount", Name: "ci-runner", Namespace: "runners"},
		Resource: challenges.ResourceRef{APIVersion: "v1", Kind: "Pod", Namespace: "exam-rbac"},
	}
	user := challenges.Check{
		ID:       "rbac",
		Type:     "rbac_can_i",
		Verb:     "get",
		Subject:  &challenges.SubjectRef{Kind: "User", Name: "alice"},
		Resource: challenges.ResourceRef{APIVersion: "apps/v1", Kind: "Deployment", Namespace: "exam-rbac", Name: "web"},
	}
	anonymous := user
	anonymous.Subject = &challenges.SubjectRef{Kind: "User", Name: "system:anonymous"}
	group := challenges.Check{
		ID:       "rbac",
		Type:     "rbac_can_i",
		Verb:     "get",
		Subject:  &challenges.SubjectRef{Kind: "Group", Name: "exam-readers"},
		Resource: challenges.ResourceRef{APIVersion: "v1", Kind: "Namespace", Name: "exam-rbac"},
	}
	whitespaceNamespaceGroup := group
	whitespaceNamespaceGroup.Resource.Namespace = "   "
	whitespaceName := challenges.Check{
		ID:       "rbac",
		Type:     "rbac_can_i",
		Verb:     "get",
		Subject:  &challenges.SubjectRef{Kind: "User", Name: "alice"},
		Resource: challenges.ResourceRef{APIVersion: "apps/v1", Kind: "Deployment", Namespace: "exam-rbac", Name: "   "},
	}

	serviceAccountSpec := map[string]any{
		"resourceAttributes": map[string]any{
			"verb":      "list",
			"group":     "",
			"version":   "v1",
			"resource":  "pods",
			"namespace": "exam-rbac",
		},
		"user": "system:serviceaccount:runners:ci-runner",
		"groups": []any{
			"system:serviceaccounts",
			"system:serviceaccounts:runners",
			"system:authenticated",
		},
	}
	userSpec := map[string]any{
		"resourceAttributes": map[string]any{
			"verb":      "get",
			"group":     "apps",
			"version":   "v1",
			"resource":  "deployments",
			"name":      "web",
			"namespace": "exam-rbac",
		},
		"user":   "alice",
		"groups": []any{"system:authenticated"},
	}
	anonymousSpec := map[string]any{
		"resourceAttributes": map[string]any{
			"verb":      "get",
			"group":     "apps",
			"version":   "v1",
			"resource":  "deployments",
			"name":      "web",
			"namespace": "exam-rbac",
		},
		"user":   "system:anonymous",
		"groups": []any{"system:unauthenticated"},
	}
	groupSpec := map[string]any{
		"resourceAttributes": map[string]any{
			"verb":     "get",
			"group":    "",
			"version":  "v1",
			"resource": "namespaces",
			"name":     "exam-rbac",
		},
		"groups": []any{"exam-readers"},
	}
	whitespaceNameSpec := map[string]any{
		"resourceAttributes": map[string]any{
			"verb":      "get",
			"group":     "apps",
			"version":   "v1",
			"resource":  "deployments",
			"namespace": "exam-rbac",
		},
		"user":   "alice",
		"groups": []any{"system:authenticated"},
	}

	for _, tc := range []struct {
		name       string
		check      challenges.Check
		status     map[string]any
		wantPassed bool
		wantDetail string
		wantSpec   map[string]any
	}{
		{
			name:       "service account allowed",
			check:      serviceAccount,
			status:     map[string]any{"allowed": true},
			wantPassed: true,
			wantSpec:   serviceAccountSpec,
		},
		{
			name:       "service account allowed with evaluation error",
			check:      serviceAccount,
			status:     map[string]any{"allowed": true, "evaluationError": "webhook timeout"},
			wantPassed: true,
			wantSpec:   serviceAccountSpec,
		},
		{
			name:       "service account denied",
			check:      serviceAccount,
			status:     map[string]any{"allowed": false},
			wantDetail: "ServiceAccount runners/ci-runner darf list nicht auf pods in Namespace exam-rbac",
			wantSpec:   serviceAccountSpec,
		},
		{
			name:       "service account denied with reason and evaluation error",
			check:      serviceAccount,
			status:     map[string]any{"allowed": false, "reason": "denied by policy", "evaluationError": "webhook timeout"},
			wantDetail: "ServiceAccount runners/ci-runner darf list nicht auf pods in Namespace exam-rbac (denied by policy) (Auswertungsfehler: webhook timeout)",
			wantSpec:   serviceAccountSpec,
		},
		{
			name:       "user allowed",
			check:      user,
			status:     map[string]any{"allowed": true},
			wantPassed: true,
			wantSpec:   userSpec,
		},
		{
			name:       "user denied",
			check:      user,
			status:     map[string]any{"allowed": false},
			wantDetail: "User alice darf get nicht auf deployments.apps/web in Namespace exam-rbac",
			wantSpec:   userSpec,
		},
		{
			name:       "anonymous user denied",
			check:      anonymous,
			status:     map[string]any{"allowed": false},
			wantDetail: "User system:anonymous darf get nicht auf deployments.apps/web in Namespace exam-rbac",
			wantSpec:   anonymousSpec,
		},
		{
			name:       "group allowed",
			check:      group,
			status:     map[string]any{"allowed": true},
			wantPassed: true,
			wantSpec:   groupSpec,
		},
		{
			name:       "group denied",
			check:      group,
			status:     map[string]any{"allowed": false},
			wantDetail: "Gruppe exam-readers darf get nicht auf namespaces/exam-rbac",
			wantSpec:   groupSpec,
		},
		{
			name:       "cluster-scoped whitespace namespace allowed",
			check:      whitespaceNamespaceGroup,
			status:     map[string]any{"allowed": true},
			wantPassed: true,
			wantSpec:   groupSpec,
		},
		{
			name:       "whitespace resource name denied",
			check:      whitespaceName,
			status:     map[string]any{"allowed": false},
			wantDetail: "User alice darf get nicht auf deployments.apps in Namespace exam-rbac",
			wantSpec:   whitespaceNameSpec,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			v, client := newFakeVerifier()
			var created *unstructured.Unstructured
			client.PrependReactor("create", "subjectaccessreviews", func(action ktesting.Action) (bool, runtime.Object, error) {
				createAction, ok := action.(ktesting.CreateAction)
				if !ok {
					t.Errorf("got action %T, want CreateAction", action)
					return true, nil, nil
				}
				var isUnstructured bool
				created, isUnstructured = createAction.GetObject().(*unstructured.Unstructured)
				if !isUnstructured {
					t.Errorf("got object %T, want *unstructured.Unstructured", createAction.GetObject())
					return true, nil, nil
				}
				return true, &unstructured.Unstructured{Object: map[string]any{
					"apiVersion": "authorization.k8s.io/v1",
					"kind":       "SubjectAccessReview",
					"status":     tc.status,
				}}, nil
			})

			results, err := v.Verify(t.Context(), []challenges.Check{tc.check})
			if err != nil {
				t.Fatal(err)
			}
			want := Result{ID: tc.check.ID, Type: tc.check.Type, Message: tc.check.Message, Passed: tc.wantPassed, Detail: tc.wantDetail}
			if len(results) != 1 || results[0] != want {
				t.Fatalf("got %+v, want %+v", results, want)
			}

			actions := client.Actions()
			if len(actions) != 1 {
				t.Fatalf("got %d actions, want 1", len(actions))
			}
			createAction, ok := actions[0].(ktesting.CreateAction)
			if !ok {
				t.Fatalf("got action %T, want CreateAction", actions[0])
			}
			if createAction.GetNamespace() != "" {
				t.Errorf("got create namespace %q, want empty", createAction.GetNamespace())
			}
			wantResource := schema.GroupVersionResource{Group: "authorization.k8s.io", Version: "v1", Resource: "subjectaccessreviews"}
			if createAction.GetResource() != wantResource {
				t.Errorf("got resource %+v, want %+v", createAction.GetResource(), wantResource)
			}
			if created == nil {
				t.Fatal("no SubjectAccessReview captured")
			}
			if created.Object["apiVersion"] != "authorization.k8s.io/v1" || created.Object["kind"] != "SubjectAccessReview" {
				t.Errorf("got apiVersion %v kind %v, want authorization.k8s.io/v1 SubjectAccessReview", created.Object["apiVersion"], created.Object["kind"])
			}
			if !reflect.DeepEqual(created.Object["spec"], tc.wantSpec) {
				t.Errorf("got spec %#v, want %#v", created.Object["spec"], tc.wantSpec)
			}
		})
	}

	for _, tc := range []struct {
		name   string
		status map[string]any
	}{
		{"missing status", nil},
		{"missing allowed", map[string]any{"reason": "missing"}},
		{"non-boolean allowed", map[string]any{"allowed": "true"}},
		{"numeric allowed", map[string]any{"allowed": 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			v, client := newFakeVerifier()
			client.PrependReactor("create", "subjectaccessreviews", func(action ktesting.Action) (bool, runtime.Object, error) {
				response := map[string]any{
					"apiVersion": "authorization.k8s.io/v1",
					"kind":       "SubjectAccessReview",
				}
				if tc.status != nil {
					response["status"] = tc.status
				}
				return true, &unstructured.Unstructured{Object: response}, nil
			})

			results, err := v.Verify(t.Context(), []challenges.Check{serviceAccount})
			const wantErr = "check rbac: SubjectAccessReview status.allowed is missing or invalid"
			if err == nil || err.Error() != wantErr || results != nil {
				t.Errorf("got %+v, %v, want no results and error %q", results, err, wantErr)
			}
			if actions := client.Actions(); len(actions) != 1 {
				t.Errorf("got %d actions, want 1", len(actions))
			}
		})
	}

	t.Run("forbidden create", func(t *testing.T) {
		t.Parallel()

		v, client := newFakeVerifier()
		client.PrependReactor("create", "subjectaccessreviews", func(action ktesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "authorization.k8s.io", Resource: "subjectaccessreviews"}, "", errors.New("access denied"))
		})
		results, err := v.Verify(t.Context(), []challenges.Check{serviceAccount})
		if err == nil || !apierrors.IsForbidden(err) || results != nil {
			t.Fatalf("got %+v, %v, want no results and a forbidden error", results, err)
		}
		const wantErr = "check rbac: create SubjectAccessReview: subjectaccessreviews.authorization.k8s.io is forbidden: access denied"
		if err.Error() != wantErr {
			t.Errorf("got error %q, want %q", err, wantErr)
		}
		if actions := client.Actions(); len(actions) != 1 {
			t.Errorf("got %d actions, want 1", len(actions))
		}
	})

	t.Run("unmapped kind", func(t *testing.T) {
		t.Parallel()

		v, client := newFakeVerifier()
		check := challenges.Check{
			ID:       "rbac",
			Type:     "rbac_can_i",
			Verb:     "list",
			Subject:  &challenges.SubjectRef{Kind: "ServiceAccount", Name: "ci-runner", Namespace: "runners"},
			Resource: challenges.ResourceRef{APIVersion: "v1", Kind: "Unknown", Namespace: "exam-rbac"},
		}
		results, err := v.Verify(t.Context(), []challenges.Check{check})
		if err == nil || !strings.Contains(err.Error(), "check rbac: resolve mapping for v1/Unknown: ") || results != nil {
			t.Errorf("got %+v, %v, want no results and mapping error", results, err)
		}
		if actions := client.Actions(); len(actions) != 0 {
			t.Errorf("got %d fake client actions, want none", len(actions))
		}
	})

	for _, tc := range []struct {
		name    string
		check   challenges.Check
		wantErr string
	}{
		{
			name: "configuration error missing verb",
			check: challenges.Check{
				ID:       "rbac",
				Type:     "rbac_can_i",
				Subject:  &challenges.SubjectRef{Kind: "ServiceAccount", Name: "ci-runner", Namespace: "runners"},
				Resource: challenges.ResourceRef{APIVersion: "v1", Kind: "Pod", Namespace: "exam-rbac"},
			},
			wantErr: "check rbac: verb is required for rbac_can_i",
		},
		{
			name: "invalid apiVersion empty version",
			check: challenges.Check{
				ID:       "rbac",
				Type:     "rbac_can_i",
				Verb:     "list",
				Subject:  &challenges.SubjectRef{Kind: "ServiceAccount", Name: "ci-runner", Namespace: "runners"},
				Resource: challenges.ResourceRef{APIVersion: "apps/", Kind: "Deployment", Namespace: "exam-rbac"},
			},
			wantErr: `check rbac: invalid resource apiVersion "apps/" for rbac_can_i`,
		},
		{
			name: "invalid apiVersion parse error",
			check: challenges.Check{
				ID:       "rbac",
				Type:     "rbac_can_i",
				Verb:     "list",
				Subject:  &challenges.SubjectRef{Kind: "ServiceAccount", Name: "ci-runner", Namespace: "runners"},
				Resource: challenges.ResourceRef{APIVersion: "apps/v1/extra", Kind: "Deployment", Namespace: "exam-rbac"},
			},
			wantErr: `check rbac: invalid resource apiVersion "apps/v1/extra" for rbac_can_i`,
		},
		{
			name: "namespaced kind without target namespace",
			check: challenges.Check{
				ID:       "rbac",
				Type:     "rbac_can_i",
				Verb:     "list",
				Subject:  &challenges.SubjectRef{Kind: "ServiceAccount", Name: "ci-runner", Namespace: "runners"},
				Resource: challenges.ResourceRef{APIVersion: "v1", Kind: "Pod"},
			},
			wantErr: "check rbac: rbac_can_i requires resource.namespace for namespaced resource v1/Pod",
		},
		{
			name: "namespaced kind with whitespace target namespace",
			check: challenges.Check{
				ID:       "rbac",
				Type:     "rbac_can_i",
				Verb:     "list",
				Subject:  &challenges.SubjectRef{Kind: "ServiceAccount", Name: "ci-runner", Namespace: "runners"},
				Resource: challenges.ResourceRef{APIVersion: "v1", Kind: "Pod", Namespace: "   "},
			},
			wantErr: "check rbac: rbac_can_i requires resource.namespace for namespaced resource v1/Pod",
		},
		{
			name: "cluster-scoped kind with target namespace",
			check: challenges.Check{
				ID:       "rbac",
				Type:     "rbac_can_i",
				Verb:     "get",
				Subject:  &challenges.SubjectRef{Kind: "ServiceAccount", Name: "ci-runner", Namespace: "runners"},
				Resource: challenges.ResourceRef{APIVersion: "v1", Kind: "Namespace", Namespace: "exam-rbac", Name: "exam-rbac"},
			},
			wantErr: "check rbac: rbac_can_i requires resource.namespace to be empty for cluster-scoped resource v1/Namespace",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			v, client := newFakeVerifier()
			results, err := v.Verify(t.Context(), []challenges.Check{tc.check})
			if err == nil || err.Error() != tc.wantErr || results != nil {
				t.Errorf("got %+v, %v, want no results and error %q", results, err, tc.wantErr)
			}
			if actions := client.Actions(); len(actions) != 0 {
				t.Errorf("got %d fake client actions, want none", len(actions))
			}
		})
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
	configMap := challenges.ResourceRef{APIVersion: "v1", Kind: "ConfigMap", Namespace: "exam-basic", Name: "web"}
	secretRef := challenges.ResourceRef{APIVersion: "v1", Kind: "Secret", Namespace: "exam-basic", Name: "web"}
	pod := challenges.ResourceRef{APIVersion: "v1", Kind: "Pod", Namespace: "exam-basic", Name: "web"}
	for _, check := range []challenges.Check{
		{Type: "resource_exists", Resource: deployment},
		{Type: "field_equals", Resource: deployment, Field: "spec.replicas", Value: 3},
		{Type: "container_image", Resource: deployment, Container: "web", Value: "nginx:1.27"},
		{Type: "deployment_available", Resource: deployment, MinAvailable: 3},
		{Type: "service_port", Resource: service, Port: 80, TargetPort: 80},
		{Type: "service_selector_matches", Resource: service, Labels: map[string]string{"app": "web"}},
		{Type: "configmap_key_exists", Resource: configMap, Key: "app.conf"},
		{Type: "secret_key_exists", Resource: secretRef, Key: "app.conf"},
		{Type: "pod_ready", Resource: pod},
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
