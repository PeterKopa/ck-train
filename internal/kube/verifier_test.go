package kube

import "testing"

func TestLookupFieldSupportsMapsAndSlices(t *testing.T) {
	t.Parallel()

	obj := map[string]any{
		"spec": map[string]any{
			"template": map[string]any{
				"spec": map[string]any{
					"containers": []any{
						map[string]any{"name": "app", "image": "nginx:1.29"},
					},
				},
			},
		},
	}

	value, ok := lookupField(obj, "spec.template.spec.containers.0.image")
	if !ok {
		t.Fatalf("expected field lookup to succeed")
	}
	if value != "nginx:1.29" {
		t.Fatalf("unexpected value: %v", value)
	}
}

func TestValuesEqualNormalizesNumbers(t *testing.T) {
	t.Parallel()

	if !valuesEqual(int64(3), float64(3)) {
		t.Fatalf("expected numeric values to be equal")
	}
	if valuesEqual(int64(3), float64(4)) {
		t.Fatalf("expected different numeric values to differ")
	}
}

func TestServicePortMatchesSupportsNumericAndStringTargetPort(t *testing.T) {
	t.Parallel()

	numericTarget := map[string]any{
		"spec": map[string]any{
			"ports": []any{
				map[string]any{"port": int64(80), "targetPort": int64(8080)},
			},
		},
	}
	if !servicePortMatches(numericTarget, 80, 8080) {
		t.Fatalf("expected numeric targetPort match")
	}

	stringTarget := map[string]any{
		"spec": map[string]any{
			"ports": []any{
				map[string]any{"port": int64(80), "targetPort": "8080"},
			},
		},
	}
	if !servicePortMatches(stringTarget, 80, 8080) {
		t.Fatalf("expected string targetPort match")
	}

	if servicePortMatches(stringTarget, 81, 8080) {
		t.Fatalf("expected different service port not to match")
	}
}
