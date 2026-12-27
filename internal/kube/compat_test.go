package kube

import (
	"maps"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/yaml"
)

func TestKubernetesYAMLConversion(t *testing.T) {
	t.Parallel()

	var obj struct {
		Data map[string]string `json:"data"`
	}
	if err := yaml.UnmarshalStrict([]byte(`data:
  42: example
  size: 12
  plain: no
  quoted: "no"
  date: 2026-03-01
`), &obj); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"42": "example", "size": "12", "plain": "false", "quoted": "no", "date": "2026-03-01",
	}
	if !maps.Equal(obj.Data, want) {
		t.Fatalf("unexpected string conversion: %v", obj.Data)
	}
	if err := yaml.UnmarshalStrict([]byte("data:\n  size: a\n  size: b\n"), &obj); err == nil {
		t.Fatal("strict decoding accepted duplicate keys")
	}
}

func TestFakeClientPatches(t *testing.T) {
	t.Parallel()

	for kind, patch := range map[types.PatchType]string{
		types.JSONPatchType:  `[{"op":"add","path":"/metadata/labels","value":{"app":"web"}}]`,
		types.MergePatchType: `{"metadata":{"labels":{"app":"web"}}}`,
	} {
		ns := namespaceFixture()
		_, client := newFakeVerifier(ns)
		namespaces := client.Resource(schema.GroupVersionResource{Version: "v1", Resource: "namespaces"})
		got, err := namespaces.Patch(t.Context(), ns.GetName(), kind, []byte(patch), metav1.PatchOptions{})
		if err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		if got.GetLabels()["app"] != "web" {
			t.Errorf("%s: unexpected labels %v", kind, got.GetLabels())
		}
	}
}
