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

// LocalizedText maps locale codes to translations of one display field.
type LocalizedText map[string]string

type Metadata struct {
	ID         string        `yaml:"id" json:"id"`
	Title      string        `yaml:"title" json:"title"`
	TitleI18n  LocalizedText `yaml:"titleI18n,omitempty" json:"titleI18n,omitempty"`
	Difficulty string        `yaml:"difficulty" json:"difficulty"`
	Tags       []string      `yaml:"tags" json:"tags"`
}

type Spec struct {
	Cluster          string              `yaml:"cluster" json:"cluster"`
	Summary          string              `yaml:"summary" json:"summary"`
	SummaryI18n      LocalizedText       `yaml:"summaryI18n,omitempty" json:"summaryI18n,omitempty"`
	Instructions     []string            `yaml:"instructions" json:"instructions"`
	InstructionsI18n map[string][]string `yaml:"instructionsI18n,omitempty" json:"instructionsI18n,omitempty"`
	Setup            ManifestAction      `yaml:"setup" json:"setup"`
	Reset            ManifestAction      `yaml:"reset" json:"reset"`
	Hints            []Hint              `yaml:"hints" json:"hints"`
	Solution         Solution            `yaml:"solution" json:"solution"`
	Checks           []Check             `yaml:"checks" json:"checks"`
}

type ManifestAction struct {
	Apply  []string `yaml:"apply" json:"apply"`
	Delete []string `yaml:"delete" json:"delete"`
}

type Hint struct {
	TextI18n  LocalizedText `yaml:"textI18n,omitempty" json:"textI18n,omitempty"`
	Title     string        `yaml:"title" json:"title"`
	TitleI18n LocalizedText `yaml:"titleI18n,omitempty" json:"titleI18n,omitempty"`
	File      string        `yaml:"file" json:"file"`
	body      string
}

type Solution struct {
	ExplanationI18n LocalizedText `yaml:"explanationI18n,omitempty" json:"explanationI18n,omitempty"`
	File            string        `yaml:"file" json:"file"`
}

type Check struct {
	ID           string            `yaml:"id" json:"id"`
	Type         string            `yaml:"type" json:"type"`
	Message      string            `yaml:"message" json:"message"`
	MessageI18n  LocalizedText     `yaml:"messageI18n,omitempty" json:"messageI18n,omitempty"`
	Resource     ResourceRef       `yaml:"resource" json:"resource"`
	Field        string            `yaml:"field,omitempty" json:"field,omitempty"`
	Value        any               `yaml:"value,omitempty" json:"value,omitempty"`
	Key          string            `yaml:"key,omitempty" json:"key,omitempty"`
	Container    string            `yaml:"container,omitempty" json:"container,omitempty"`
	Port         int32             `yaml:"port,omitempty" json:"port,omitempty"`
	TargetPort   int32             `yaml:"targetPort,omitempty" json:"targetPort,omitempty"`
	MinAvailable int32             `yaml:"minAvailable,omitempty" json:"minAvailable,omitempty"`
	Labels       map[string]string `yaml:"labels,omitempty" json:"labels,omitempty"`
	Verb         string            `yaml:"verb,omitempty" json:"verb,omitempty"`
	Subject      *SubjectRef       `yaml:"subject,omitempty" json:"subject,omitempty"`
}

type ResourceRef struct {
	APIVersion string `yaml:"apiVersion" json:"apiVersion"`
	Kind       string `yaml:"kind" json:"kind"`
	Namespace  string `yaml:"namespace,omitempty" json:"namespace,omitempty"`
	Name       string `yaml:"name" json:"name"`
}

type SubjectRef struct {
	Kind      string `yaml:"kind" json:"kind"`
	Name      string `yaml:"name" json:"name"`
	Namespace string `yaml:"namespace,omitempty" json:"namespace,omitempty"`
}

func (check Check) ValidateRBACCanI() error {
	if strings.TrimSpace(check.Resource.APIVersion) == "" {
		return fmt.Errorf("check %s: resource apiVersion is required", check.ID)
	}
	if strings.TrimSpace(check.Resource.Kind) == "" {
		return fmt.Errorf("check %s: resource kind is required for rbac_can_i", check.ID)
	}
	if strings.TrimSpace(check.Verb) == "" {
		return fmt.Errorf("check %s: verb is required for rbac_can_i", check.ID)
	}
	if check.Subject == nil {
		return fmt.Errorf("check %s: subject is required for rbac_can_i", check.ID)
	}
	switch check.Subject.Kind {
	case "ServiceAccount", "User", "Group":
	default:
		return fmt.Errorf("check %s: rbac_can_i requires subject.kind ServiceAccount, User, or Group, got %q", check.ID, check.Subject.Kind)
	}
	if strings.TrimSpace(check.Subject.Name) == "" {
		return fmt.Errorf("check %s: subject.name is required for rbac_can_i", check.ID)
	}
	switch check.Subject.Kind {
	case "ServiceAccount":
		if strings.TrimSpace(check.Subject.Namespace) == "" {
			return fmt.Errorf("check %s: subject.namespace is required for rbac_can_i ServiceAccount", check.ID)
		}
	case "User":
		if strings.TrimSpace(check.Subject.Namespace) != "" {
			return fmt.Errorf("check %s: subject.namespace must be empty for rbac_can_i User", check.ID)
		}
	case "Group":
		if strings.TrimSpace(check.Subject.Namespace) != "" {
			return fmt.Errorf("check %s: subject.namespace must be empty for rbac_can_i Group", check.ID)
		}
	}

	return nil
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
	if hint.body != "" {
		return hint, hint.body, nil
	}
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
