package jsonpatch

import jsonpatch "github.com/evanphx/json-patch/v5"

func DecodePatch(data []byte) (jsonpatch.Patch, error) {
	return jsonpatch.DecodePatch(data)
}

func MergePatch(doc, patch []byte) ([]byte, error) {
	return jsonpatch.MergePatch(doc, patch)
}
