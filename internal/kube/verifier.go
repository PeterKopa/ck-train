package kube

import (
	"context"
	"fmt"
	"reflect"
	"strconv"
	"strings"

	"github.com/PeterKopa/ck-train/internal/challenges"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
)

type Result struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Message string `json:"message"`
	Passed  bool   `json:"passed"`
	Detail  string `json:"detail,omitempty"`
}

type Verifier struct {
	dynamic dynamic.Interface
	mapper  meta.RESTMapper
}

func NewVerifier(config *rest.Config) (*Verifier, error) {
	if config == nil {
		return nil, fmt.Errorf("rest config is required")
	}

	dynamicClient, err := dynamic.NewForConfig(rest.CopyConfig(config))
	if err != nil {
		return nil, fmt.Errorf("create dynamic client: %w", err)
	}

	discoveryClient, err := discovery.NewDiscoveryClientForConfig(rest.CopyConfig(config))
	if err != nil {
		return nil, fmt.Errorf("create discovery client: %w", err)
	}

	mapper := restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(discoveryClient))
	return &Verifier{dynamic: dynamicClient, mapper: mapper}, nil
}

func NewVerifierForTarget(target *Target) (*Verifier, error) {
	config, err := target.RESTConfig()
	if err != nil {
		return nil, err
	}
	return NewVerifier(config)
}

func (v *Verifier) Verify(ctx context.Context, checks []challenges.Check) ([]Result, error) {
	results := make([]Result, 0, len(checks))

	for _, check := range checks {
		result := Result{ID: check.ID, Type: check.Type, Message: check.Message}

		passed, detail, err := v.evaluate(ctx, check)
		if err != nil {
			return nil, err
		}

		result.Passed = passed
		result.Detail = detail
		results = append(results, result)
	}

	return results, nil
}

func (v *Verifier) evaluate(ctx context.Context, check challenges.Check) (bool, string, error) {
	switch check.Type {
	case "resource_exists":
		_, exists, err := v.fetch(ctx, check.Resource)
		if err != nil {
			return false, "", err
		}
		if !exists {
			return false, fmt.Sprintf("%s/%s fehlt", check.Resource.Kind, check.Resource.Name), nil
		}
		return true, "", nil
	case "field_equals":
		obj, exists, err := v.fetch(ctx, check.Resource)
		if err != nil {
			return false, "", err
		}
		if !exists {
			return false, fmt.Sprintf("%s/%s fehlt", check.Resource.Kind, check.Resource.Name), nil
		}

		actual, ok := lookupField(obj.Object, check.Field)
		if !ok {
			return false, fmt.Sprintf("Feld %s nicht gefunden", check.Field), nil
		}

		if !valuesEqual(actual, check.Value) {
			return false, fmt.Sprintf("erwartet %v, gefunden %v", check.Value, actual), nil
		}

		return true, "", nil
	case "container_image":
		obj, exists, err := v.fetch(ctx, check.Resource)
		if err != nil {
			return false, "", err
		}
		if !exists {
			return false, fmt.Sprintf("%s/%s fehlt", check.Resource.Kind, check.Resource.Name), nil
		}

		image, ok := findContainerImage(obj.Object, check.Container)
		if !ok {
			return false, fmt.Sprintf("Container %s nicht gefunden", check.Container), nil
		}

		expected := fmt.Sprint(check.Value)
		if image != expected {
			return false, fmt.Sprintf("erwartet %s, gefunden %s", expected, image), nil
		}

		return true, "", nil
	case "deployment_available":
		obj, exists, err := v.fetch(ctx, check.Resource)
		if err != nil {
			return false, "", err
		}
		if !exists {
			return false, fmt.Sprintf("%s/%s fehlt", check.Resource.Kind, check.Resource.Name), nil
		}

		available, ok := intField(obj.Object, "status.availableReplicas")
		if !ok || available < int64(check.MinAvailable) {
			return false, fmt.Sprintf("verfuegbare Replikate: %d, erwartet mindestens %d", available, check.MinAvailable), nil
		}

		return true, "", nil
	case "service_port":
		obj, exists, err := v.fetch(ctx, check.Resource)
		if err != nil {
			return false, "", err
		}
		if !exists {
			return false, fmt.Sprintf("%s/%s fehlt", check.Resource.Kind, check.Resource.Name), nil
		}

		if !servicePortMatches(obj.Object, check.Port, check.TargetPort) {
			return false, fmt.Sprintf("kein passender Service-Port %d -> %d gefunden", check.Port, check.TargetPort), nil
		}

		return true, "", nil
	case "configmap_key_exists":
		return v.evaluateDataKey(ctx, check, "ConfigMap")
	case "secret_key_exists":
		return v.evaluateDataKey(ctx, check, "Secret")
	case "pod_ready":
		if check.Resource.APIVersion != "v1" || check.Resource.Kind != "Pod" {
			return false, "", fmt.Errorf("check %s: %s requires resource v1/%s, got %s/%s", check.ID, check.Type, "Pod", check.Resource.APIVersion, check.Resource.Kind)
		}

		obj, exists, err := v.fetch(ctx, check.Resource)
		if err != nil {
			return false, "", err
		}
		if !exists {
			return false, fmt.Sprintf("%s/%s fehlt", check.Resource.Kind, check.Resource.Name), nil
		}

		rawConditions, ok := lookupField(obj.Object, "status.conditions")
		conditions, isList := rawConditions.([]any)
		if !ok || !isList || len(conditions) == 0 {
			return false, fmt.Sprintf("%s/%s: keine Statusbedingungen vorhanden", check.Resource.Kind, check.Resource.Name), nil
		}

		var firstReady map[string]any
		for _, item := range conditions {
			condition, ok := item.(map[string]any)
			if !ok || condition["type"] != "Ready" {
				continue
			}
			if firstReady == nil {
				firstReady = condition
			}
			if status, ok := condition["status"].(string); ok && status == "True" {
				return true, "", nil
			}
		}

		if firstReady == nil {
			return false, fmt.Sprintf("%s/%s: Bedingung Ready nicht gefunden", check.Resource.Kind, check.Resource.Name), nil
		}

		status, ok := firstReady["status"].(string)
		if !ok || status == "" {
			return false, fmt.Sprintf("%s/%s: Ready-Status fehlt oder ist ungültig", check.Resource.Kind, check.Resource.Name), nil
		}

		return false, fmt.Sprintf("%s/%s: Ready erwartet True, gefunden %s", check.Resource.Kind, check.Resource.Name, status), nil
	default:
		return false, "", fmt.Errorf("unsupported check type %q", check.Type)
	}
}

func (v *Verifier) evaluateDataKey(ctx context.Context, check challenges.Check, expectedKind string) (bool, string, error) {
	if check.Resource.APIVersion != "v1" || check.Resource.Kind != expectedKind {
		return false, "", fmt.Errorf("check %s: %s requires resource v1/%s, got %s/%s", check.ID, check.Type, expectedKind, check.Resource.APIVersion, check.Resource.Kind)
	}

	obj, exists, err := v.fetch(ctx, check.Resource)
	if err != nil {
		return false, "", err
	}
	if !exists {
		return false, fmt.Sprintf("%s/%s fehlt", check.Resource.Kind, check.Resource.Name), nil
	}

	present := false
	if entries, ok := obj.Object["data"].(map[string]any); ok {
		_, present = entries[check.Key]
	}
	if !present && expectedKind == "ConfigMap" {
		if entries, ok := obj.Object["binaryData"].(map[string]any); ok {
			_, present = entries[check.Key]
		}
	}
	if !present {
		return false, fmt.Sprintf("Schlüssel %q in %s/%s nicht gefunden", check.Key, check.Resource.Kind, check.Resource.Name), nil
	}

	return true, "", nil
}

func (v *Verifier) fetch(ctx context.Context, ref challenges.ResourceRef) (*unstructured.Unstructured, bool, error) {
	gk := schema.FromAPIVersionAndKind(ref.APIVersion, ref.Kind).GroupKind()
	mapping, err := v.mapper.RESTMapping(gk, schema.FromAPIVersionAndKind(ref.APIVersion, ref.Kind).Version)
	if err != nil {
		return nil, false, fmt.Errorf("resolve mapping for %s/%s: %w", ref.APIVersion, ref.Kind, err)
	}

	resourceClient := v.dynamic.Resource(mapping.Resource)
	var namespacedClient dynamic.ResourceInterface
	if mapping.Scope.Name() == meta.RESTScopeNameNamespace {
		if ref.Namespace == "" {
			return nil, false, fmt.Errorf("resource %s/%s requires a namespace", ref.Kind, ref.Name)
		}
		namespacedClient = resourceClient.Namespace(ref.Namespace)
	} else {
		namespacedClient = resourceClient
	}

	obj, err := namespacedClient.Get(ctx, ref.Name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, err
	}

	return obj, true, nil
}

func lookupField(data any, path string) (any, bool) {
	current := data
	for _, part := range strings.Split(path, ".") {
		switch typed := current.(type) {
		case map[string]any:
			value, ok := typed[part]
			if !ok {
				return nil, false
			}
			current = value
		case []any:
			index, err := strconv.Atoi(part)
			if err != nil || index < 0 || index >= len(typed) {
				return nil, false
			}
			current = typed[index]
		default:
			return nil, false
		}
	}

	return current, true
}

func valuesEqual(actual, expected any) bool {
	if normalizedActual, ok := normalizeNumber(actual); ok {
		if normalizedExpected, ok := normalizeNumber(expected); ok {
			return normalizedActual == normalizedExpected
		}
	}

	return reflect.DeepEqual(actual, expected) || fmt.Sprint(actual) == fmt.Sprint(expected)
}

func normalizeNumber(value any) (float64, bool) {
	switch typed := value.(type) {
	case int:
		return float64(typed), true
	case int32:
		return float64(typed), true
	case int64:
		return float64(typed), true
	case uint:
		return float64(typed), true
	case uint32:
		return float64(typed), true
	case uint64:
		return float64(typed), true
	case float32:
		return float64(typed), true
	case float64:
		return typed, true
	default:
		return 0, false
	}
}

func findContainerImage(obj map[string]any, containerName string) (string, bool) {
	containers, ok := lookupField(obj, "spec.template.spec.containers")
	if !ok {
		return "", false
	}

	containerList, ok := containers.([]any)
	if !ok {
		return "", false
	}

	for _, item := range containerList {
		container, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if containerName != "" && fmt.Sprint(container["name"]) != containerName {
			continue
		}

		image, exists := container["image"]
		return fmt.Sprint(image), exists
	}

	return "", false
}

func intField(obj map[string]any, path string) (int64, bool) {
	value, ok := lookupField(obj, path)
	if !ok {
		return 0, false
	}

	switch typed := value.(type) {
	case int64:
		return typed, true
	case int32:
		return int64(typed), true
	case int:
		return int64(typed), true
	case float64:
		return int64(typed), true
	default:
		return 0, false
	}
}

func servicePortMatches(obj map[string]any, port int32, targetPort int32) bool {
	value, ok := lookupField(obj, "spec.ports")
	if !ok {
		return false
	}

	ports, ok := value.([]any)
	if !ok {
		return false
	}

	for _, item := range ports {
		portMap, ok := item.(map[string]any)
		if !ok {
			continue
		}

		actualPort, ok := intField(portMap, "port")
		if !ok || actualPort != int64(port) {
			continue
		}

		if targetPort == 0 {
			return true
		}

		target, exists := portMap["targetPort"]
		if !exists {
			continue
		}

		switch typed := target.(type) {
		case int64:
			if typed == int64(targetPort) {
				return true
			}
		case int32:
			if typed == targetPort {
				return true
			}
		case int:
			if typed == int(targetPort) {
				return true
			}
		case float64:
			if int64(typed) == int64(targetPort) {
				return true
			}
		case string:
			if typed == strconv.Itoa(int(targetPort)) {
				return true
			}
		}
	}

	return false
}
