package yaml

import (
	"io"

	yaml "go.yaml.in/yaml/v4"
)

type Node = yaml.Node

const (
	DocumentNode = yaml.DocumentNode
	MappingNode  = yaml.MappingNode
	ScalarNode   = yaml.ScalarNode
	SequenceNode = yaml.SequenceNode
)

func Marshal(in any) ([]byte, error) {
	return yaml.Marshal(in)
}

func Unmarshal(in []byte, out any) error {
	return yaml.Unmarshal(in, out)
}

func NewEncoder(w io.Writer) *yaml.Encoder {
	return yaml.NewEncoder(w)
}
