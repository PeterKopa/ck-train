package yaml

import (
	"bytes"
	"io"

	yaml "go.yaml.in/yaml/v4"
	errorformat "go.yaml.in/yaml/v4/plugin/errorformat/v3"
)

type MapItem struct {
	Key, Value any
}

type MapSlice []MapItem

func Marshal(in any) ([]byte, error) {
	return yaml.Dump(in, yaml.WithV2Defaults(), yaml.WithCompactSeqIndent(true))
}

func Unmarshal(in []byte, out any) error {
	return load(in, out, false)
}

func UnmarshalStrict(in []byte, out any) error {
	return load(in, out, true)
}

func load(in []byte, out any, strict bool) error {
	opts := []yaml.Option{
		yaml.WithV2Defaults(), yaml.WithPlugin(errorformat.New()),
		yaml.WithUniqueKeys(strict), yaml.WithKnownFields(strict),
	}
	loader, err := yaml.NewLoader(bytes.NewReader(in), opts...)
	if err != nil {
		return err
	}
	var doc yaml.Node
	if err := loader.Load(&doc); err != nil {
		if err == io.EOF {
			return nil
		}
		return err
	}
	resolveScalars(&doc)
	if err := doc.Load(out, opts...); err != nil {
		return err
	}
	if value, ok := out.(*any); ok {
		*value = legacyMaps(*value)
	}
	return nil
}

func legacyMaps(value any) any {
	switch v := value.(type) {
	case map[string]any:
		m := make(map[any]any, len(v))
		for key, item := range v {
			m[key] = legacyMaps(item)
		}
		return m
	case map[any]any:
		for key, item := range v {
			v[key] = legacyMaps(item)
		}
	case []any:
		for i, item := range v {
			v[i] = legacyMaps(item)
		}
	}
	return value
}

func resolveScalars(n *yaml.Node) {
	if n.Kind == yaml.ScalarNode && n.Style == 0 {
		switch n.Value {
		case "y", "Y", "yes", "Yes", "YES", "on", "On", "ON":
			n.Tag, n.Value = "!!bool", "true"
		case "n", "N", "no", "No", "NO", "off", "Off", "OFF":
			n.Tag, n.Value = "!!bool", "false"
		}
		if n.Tag == "!!timestamp" {
			n.Tag = "!!str"
		}
	}
	for _, child := range n.Content {
		resolveScalars(child)
	}
}
