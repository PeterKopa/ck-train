package challenges

import (
	"fmt"
	"os"
	"path/filepath"
)

type Challenge struct {
	APIVersion string   `yaml:"apiVersion" json:"apiVersion"`
	Kind       string   `yaml:"kind" json:"kind"`
	Metadata   Metadata `yaml:"metadata" json:"metadata"`
	Spec       Spec     `yaml:"spec" json:"spec"`
	BaseDir    string   `yaml:"-" json:"-"`
}

type Metadata struct {
	ID         string   `yaml:"id" json:"id"`
	Title      string   `yaml:"title" json:"title"`
	Difficulty string   `yaml:"difficulty" json:"difficulty"`
	Tags       []string `yaml:"tags" json:"tags"`
}

type Spec struct {
	Cluster      string         `yaml:"cluster" json:"cluster"`
	Summary      string         `yaml:"summary" json:"summary"`
	Instructions []string       `yaml:"instructions" json:"instructions"`
	Setup        ManifestAction `yaml:"setup" json:"setup"`
	Reset        ManifestAction `yaml:"reset" json:"reset"`
	Hints        []Hint         `yaml:"hints" json:"hints"`
	Solution     Solution       `yaml:"solution" json:"solution"`
	Checks       []Check        `yaml:"checks" json:"checks"`
}

type ManifestAction struct {
	Apply  []string `yaml:"apply" json:"apply"`
	Delete []string `yaml:"delete" json:"delete"`
}

type Hint struct {
	Title string `yaml:"title" json:"title"`
	File  string `yaml:"file" json:"file"`
}

type Solution struct {
	File string `yaml:"file" json:"file"`
}

type Check struct {
	ID           string            `yaml:"id" json:"id"`
	Type         string            `yaml:"type" json:"type"`
	Message      string            `yaml:"message" json:"message"`
	Resource     ResourceRef       `yaml:"resource" json:"resource"`
	Field        string            `yaml:"field,omitempty" json:"field,omitempty"`
	Value        any               `yaml:"value,omitempty" json:"value,omitempty"`
	Container    string            `yaml:"container,omitempty" json:"container,omitempty"`
	Port         int32             `yaml:"port,omitempty" json:"port,omitempty"`
	TargetPort   int32             `yaml:"targetPort,omitempty" json:"targetPort,omitempty"`
	MinAvailable int32             `yaml:"minAvailable,omitempty" json:"minAvailable,omitempty"`
	Labels       map[string]string `yaml:"labels,omitempty" json:"labels,omitempty"`
}

type ResourceRef struct {
	APIVersion string `yaml:"apiVersion" json:"apiVersion"`
	Kind       string `yaml:"kind" json:"kind"`
	Namespace  string `yaml:"namespace,omitempty" json:"namespace,omitempty"`
	Name       string `yaml:"name" json:"name"`
}

func (c Challenge) ResolvePath(relativePath string) string {
	return filepath.Join(c.BaseDir, filepath.Clean(relativePath))
}

func (c Challenge) ResolvePaths(relativePaths []string) []string {
	resolved := make([]string, 0, len(relativePaths))
	for _, path := range relativePaths {
		resolved = append(resolved, c.ResolvePath(path))
	}

	return resolved
}

func (c Challenge) HintContent(index int) (Hint, string, error) {
	if index < 0 || index >= len(c.Spec.Hints) {
		return Hint{}, "", fmt.Errorf("hint level %d out of range", index)
	}

	hint := c.Spec.Hints[index]
	content, err := os.ReadFile(c.ResolvePath(hint.File))
	if err != nil {
		return Hint{}, "", err
	}

	return hint, string(content), nil
}

func (c Challenge) SolutionContent() (string, error) {
	content, err := os.ReadFile(c.ResolvePath(c.Spec.Solution.File))
	if err != nil {
		return "", err
	}

	return string(content), nil
}
