package challenges

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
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

func (c Challenge) ResolvePath(relativePath string) (string, error) {
	if relativePath == "" {
		return "", fmt.Errorf("path must not be empty")
	}
	if filepath.IsAbs(relativePath) {
		return "", fmt.Errorf("path %q must be relative to the challenge directory", relativePath)
	}

	baseDir, err := filepath.Abs(c.BaseDir)
	if err != nil {
		return "", fmt.Errorf("resolve challenge base dir: %w", err)
	}
	baseDir, err = filepath.EvalSymlinks(baseDir)
	if err != nil {
		return "", fmt.Errorf("resolve challenge base dir: %w", err)
	}

	resolved := filepath.Join(baseDir, filepath.Clean(relativePath))
	resolved, err = filepath.EvalSymlinks(resolved)
	if err != nil {
		return "", fmt.Errorf("resolve path %q: %w", relativePath, err)
	}

	rel, err := filepath.Rel(baseDir, resolved)
	if err != nil {
		return "", fmt.Errorf("validate path %q: %w", relativePath, err)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes the challenge directory", relativePath)
	}

	return resolved, nil
}

func (c Challenge) ResolvePaths(relativePaths []string) ([]string, error) {
	resolved := make([]string, 0, len(relativePaths))
	for _, path := range relativePaths {
		resolvedPath, err := c.ResolvePath(path)
		if err != nil {
			return nil, err
		}
		resolved = append(resolved, resolvedPath)
	}

	return resolved, nil
}

func (c Challenge) HintContent(index int) (Hint, string, error) {
	if index < 0 || index >= len(c.Spec.Hints) {
		return Hint{}, "", fmt.Errorf("hint level %d out of range", index)
	}

	hint := c.Spec.Hints[index]
	resolvedPath, err := c.ResolvePath(hint.File)
	if err != nil {
		return Hint{}, "", err
	}
	content, err := os.ReadFile(resolvedPath) //nolint:gosec // path validated by ResolvePath
	if err != nil {
		return Hint{}, "", err
	}

	return hint, string(content), nil
}

func (c Challenge) SolutionContent() (string, error) {
	resolvedPath, err := c.ResolvePath(c.Spec.Solution.File)
	if err != nil {
		return "", err
	}
	content, err := os.ReadFile(resolvedPath) //nolint:gosec // path validated by ResolvePath
	if err != nil {
		return "", err
	}

	return string(content), nil
}
