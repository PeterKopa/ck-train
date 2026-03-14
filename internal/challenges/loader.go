package challenges

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

type Registry struct {
	items []Challenge
	byID  map[string]Challenge
}

func LoadDir(root string) (*Registry, error) {
	var items []Challenge

	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}

		if entry.IsDir() || strings.ToLower(entry.Name()) != "challenge.yaml" {
			return nil
		}

		//nolint:gosec // path comes from filepath.WalkDir under trusted local challenge root.
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}

		var challenge Challenge
		if err := yaml.Unmarshal(content, &challenge); err != nil {
			return fmt.Errorf("parse %s: %w", path, err)
		}

		challenge.BaseDir = filepath.Dir(path)
		if err := validateChallenge(challenge); err != nil {
			return fmt.Errorf("validate %s: %w", path, err)
		}

		items = append(items, challenge)
		return nil
	})
	if err != nil {
		return nil, err
	}

	sort.Slice(items, func(i, j int) bool {
		return items[i].Metadata.Title < items[j].Metadata.Title
	})

	byID := make(map[string]Challenge, len(items))
	for _, item := range items {
		byID[item.Metadata.ID] = item
	}

	return &Registry{items: items, byID: byID}, nil
}

func (r *Registry) List() []Challenge {
	items := make([]Challenge, len(r.items))
	copy(items, r.items)
	return items
}

func (r *Registry) Get(id string) (Challenge, bool) {
	challenge, ok := r.byID[id]
	return challenge, ok
}

func validateChallenge(challenge Challenge) error {
	if challenge.Metadata.ID == "" {
		return fmt.Errorf("metadata.id is required")
	}
	if challenge.Metadata.Title == "" {
		return fmt.Errorf("metadata.title is required")
	}
	if len(challenge.Spec.Checks) == 0 {
		return fmt.Errorf("spec.checks must not be empty")
	}

	for _, check := range challenge.Spec.Checks {
		if check.ID == "" {
			return fmt.Errorf("check id is required")
		}
		if check.Type == "" {
			return fmt.Errorf("check %s: type is required", check.ID)
		}
		if check.Resource.Kind == "" || check.Resource.Name == "" {
			return fmt.Errorf("check %s: resource kind and name are required", check.ID)
		}
	}

	return nil
}
