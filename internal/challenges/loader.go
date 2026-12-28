package challenges

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"go.yaml.in/yaml/v4"
)

type Registry struct {
	items []Challenge
	byID  map[string]Challenge
}

func LoadDir(root string) (*Registry, error) {
	return LoadDirWithLocales(root, []string{"en", "de"})
}

// LoadDirWithLocales requires the listed translations in multilingual packages.
// English is always required as the fallback language.
func LoadDirWithLocales(root string, requiredLocales []string) (*Registry, error) {
	if !slices.Contains(requiredLocales, "en") {
		return nil, fmt.Errorf("required locales must include en")
	}
	for _, locale := range requiredLocales {
		if strings.TrimSpace(locale) == "" || strings.TrimSpace(locale) != locale {
			return nil, fmt.Errorf("invalid required locale %q", locale)
		}
	}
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
		if err := yaml.Load(content, &challenge); err != nil {
			return fmt.Errorf("parse %s: %w", path, err)
		}

		challenge.BaseDir = filepath.Dir(path)
		multilingual := hasTranslations(&challenge)
		if multilingual {
			if err := prepareTranslations(&challenge, requiredLocales); err != nil {
				return fmt.Errorf("validate %s: %w", path, err)
			}
		}
		if err := validateChallenge(challenge); err != nil {
			return fmt.Errorf("validate %s: %w", path, err)
		}
		if !multilingual {
			if err := mapLegacyText(&challenge); err != nil {
				return fmt.Errorf("validate %s: %w", path, err)
			}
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
		if _, exists := byID[item.Metadata.ID]; exists {
			return nil, fmt.Errorf("duplicate challenge id %q", item.Metadata.ID)
		}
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
	const (
		supportedAPIVersion = "cktrain.dev/v1alpha1"
		supportedKind       = "Challenge"
		supportedCluster    = "kind"
	)

	if challenge.APIVersion == "" {
		return fmt.Errorf("apiVersion is required")
	}
	if challenge.APIVersion != supportedAPIVersion {
		return fmt.Errorf("apiVersion %q is unsupported (expected %q)", challenge.APIVersion, supportedAPIVersion)
	}
	if challenge.Kind == "" {
		return fmt.Errorf("kind is required")
	}
	if challenge.Kind != supportedKind {
		return fmt.Errorf("kind %q is unsupported (expected %q)", challenge.Kind, supportedKind)
	}
	if challenge.Spec.Cluster == "" {
		return fmt.Errorf("spec.cluster is required")
	}
	if challenge.Spec.Cluster != supportedCluster {
		return fmt.Errorf("spec.cluster %q is unsupported (expected %q)", challenge.Spec.Cluster, supportedCluster)
	}
	if challenge.Metadata.ID == "" {
		return fmt.Errorf("metadata.id is required")
	}
	if challenge.BaseDir != "" && challenge.Metadata.ID != filepath.Base(challenge.BaseDir) {
		return fmt.Errorf("metadata.id %q must match directory name %q", challenge.Metadata.ID, filepath.Base(challenge.BaseDir))
	}
	if challenge.Metadata.Title == "" {
		return fmt.Errorf("metadata.title is required")
	}
	if challenge.Spec.Solution.File == "" {
		return fmt.Errorf("spec.solution.file is required")
	}
	if len(challenge.Spec.Checks) == 0 {
		return fmt.Errorf("spec.checks must not be empty")
	}

	if err := validateChallengePaths(challenge); err != nil {
		return err
	}

	checkIDs := make(map[string]struct{}, len(challenge.Spec.Checks))
	for _, check := range challenge.Spec.Checks {
		if err := validateCheck(check, checkIDs); err != nil {
			return err
		}
	}

	return nil
}

func validateCheck(check Check, seenIDs map[string]struct{}) error {
	if check.ID == "" {
		return fmt.Errorf("check id is required")
	}
	if _, exists := seenIDs[check.ID]; exists {
		return fmt.Errorf("duplicate check id %q", check.ID)
	}
	seenIDs[check.ID] = struct{}{}

	if check.Type == "" {
		return fmt.Errorf("check %s: type is required", check.ID)
	}
	if strings.TrimSpace(check.Message) == "" {
		return fmt.Errorf("check %s: message is required", check.ID)
	}
	if check.Resource.APIVersion == "" {
		return fmt.Errorf("check %s: resource apiVersion is required", check.ID)
	}
	if check.Type == "rbac_can_i" {
		return check.ValidateRBACCanI()
	}
	if check.Resource.Kind == "" || check.Resource.Name == "" {
		return fmt.Errorf("check %s: resource kind and name are required", check.ID)
	}

	switch check.Type {
	case "resource_exists", "pod_ready":
		return nil
	case "field_equals":
		if check.Field == "" {
			return fmt.Errorf("check %s: field is required for field_equals", check.ID)
		}
		if check.Value == nil {
			return fmt.Errorf("check %s: value is required for field_equals", check.ID)
		}
	case "container_image":
		if check.Container == "" {
			return fmt.Errorf("check %s: container is required for container_image", check.ID)
		}
		if check.Value == nil {
			return fmt.Errorf("check %s: value is required for container_image", check.ID)
		}
	case "deployment_available":
		if check.MinAvailable <= 0 {
			return fmt.Errorf("check %s: minAvailable must be > 0 for deployment_available", check.ID)
		}
	case "service_port":
		if check.Port <= 0 {
			return fmt.Errorf("check %s: port must be > 0 for service_port", check.ID)
		}
	case "service_selector_matches":
		if len(check.Labels) == 0 {
			return fmt.Errorf("check %s: labels must not be empty for service_selector_matches", check.ID)
		}
		if check.Resource.APIVersion != "v1" || check.Resource.Kind != "Service" {
			return fmt.Errorf("check %s: service_selector_matches requires resource v1/Service, got %s/%s", check.ID, check.Resource.APIVersion, check.Resource.Kind)
		}
	case "configmap_key_exists", "secret_key_exists":
		if strings.TrimSpace(check.Key) == "" {
			return fmt.Errorf("check %s: key is required for %s", check.ID, check.Type)
		}
	default:
		return fmt.Errorf("check %s: unsupported type %q", check.ID, check.Type)
	}

	return nil
}

func validateChallengePaths(challenge Challenge) error {
	paths := []struct {
		label string
		path  string
	}{{label: "spec.solution.file", path: challenge.Spec.Solution.File}}

	for index, hint := range challenge.Spec.Hints {
		if hint.File == "" && hint.body != "" {
			continue
		}
		paths = append(paths, struct {
			label string
			path  string
		}{label: fmt.Sprintf("spec.hints[%d].file", index), path: hint.File})
	}

	for index, path := range challenge.Spec.Setup.Apply {
		paths = append(paths, struct {
			label string
			path  string
		}{label: fmt.Sprintf("spec.setup.apply[%d]", index), path: path})
	}
	for index, path := range challenge.Spec.Reset.Apply {
		paths = append(paths, struct {
			label string
			path  string
		}{label: fmt.Sprintf("spec.reset.apply[%d]", index), path: path})
	}
	for index, path := range challenge.Spec.Reset.Delete {
		paths = append(paths, struct {
			label string
			path  string
		}{label: fmt.Sprintf("spec.reset.delete[%d]", index), path: path})
	}

	for _, item := range paths {
		if _, err := challenge.ResolvePath(item.path); err != nil {
			return fmt.Errorf("%s: %w", item.label, err)
		}
	}

	return nil
}
