package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/PeterKopa/ck-train/internal/challenges"
	"go.yaml.in/yaml/v4"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	apiVersionV1       = "v1"
	apiVersionAppsV1   = "apps/v1"
	apiVersionRBACV1   = "rbac.authorization.k8s.io/v1"
	rbacAPIGroup       = "rbac.authorization.k8s.io"
	kindDeployment     = "Deployment"
	kindService        = "Service"
	kindNamespace      = "Namespace"
	kindServiceAccount = "ServiceAccount"
	kindRole           = "Role"
	kindRoleBinding    = "RoleBinding"
)

var (
	challengeIDPattern   = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
	fixtureNamespaceExpr = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
)

type preparedFixture struct {
	Root            string
	Challenge       challenges.Challenge
	NamespaceObject *unstructured.Unstructured
	Namespace       string
}

type fixtureOptions struct {
	ChallengesDir string
	ChallengeID   string
	Namespace     string
}

type fixturePlan struct {
	challengeID     string
	namespace       string
	sourceDir       string
	rewrites        map[string][]byte
	namespaceObject map[string]any
	expectedChecks  []fixtureCheckKey
}

type fixtureCheckKey struct {
	ID   string
	Type string
}

type manifestFile struct {
	rel            string
	abs            string
	docs           []*yaml.Node
	setupApply     bool
	resetApply     bool
	resetDelete    bool
	solution       bool
	namespaceIndex int
}

type fixtureManifest struct {
	apiVersion string
	kind       string
	root       *yaml.Node
}

func validateFixtureNamespace(namespace string) error {
	if namespace == "" || len(namespace) > 63 || !fixtureNamespaceExpr.MatchString(namespace) {
		return fmt.Errorf("fixture namespace %q is not a DNS-safe label", namespace)
	}
	return nil
}

func planFixture(opts fixtureOptions) (*fixturePlan, error) {
	if opts.ChallengesDir == "" {
		return nil, errors.New("challenges directory is required")
	}
	if !challengeIDPattern.MatchString(opts.ChallengeID) {
		return nil, fmt.Errorf("challenge id %q is unsafe", opts.ChallengeID)
	}
	if err := validateFixtureNamespace(opts.Namespace); err != nil {
		return nil, err
	}

	challengesRoot, err := filepath.Abs(opts.ChallengesDir)
	if err != nil {
		return nil, fmt.Errorf("resolve challenges directory: %w", err)
	}
	challengeDir := filepath.Join(challengesRoot, opts.ChallengeID)
	if filepath.Dir(challengeDir) != filepath.Clean(challengesRoot) {
		return nil, fmt.Errorf("challenge id %q escapes the challenges directory", opts.ChallengeID)
	}
	if err := validateSafeSourceTree(challengeDir); err != nil {
		return nil, err
	}

	registry, err := challenges.LoadDir(challengeDir)
	if err != nil {
		return nil, fmt.Errorf("load source challenge: %w", err)
	}
	if len(registry.List()) != 1 {
		return nil, errors.New("selected challenge directory must contain exactly one challenge")
	}
	sourceChallenge, ok := registry.Get(opts.ChallengeID)
	if !ok {
		return nil, fmt.Errorf("challenge %q was not found in its directory", opts.ChallengeID)
	}

	challengeYAMLPath := filepath.Join(challengeDir, "challenge.yaml")
	challengeYAML, err := os.ReadFile(challengeYAMLPath) //nolint:gosec // path validated under the selected source tree.
	if err != nil {
		return nil, errors.New("challenge.yaml could not be read")
	}
	challengeNode, err := decodeSingleYAMLDocument(challengeYAML)
	if err != nil {
		return nil, fmt.Errorf("parse challenge.yaml: %w", err)
	}

	setupPaths := sourceChallenge.Spec.Setup.Apply
	resetApplyPaths := sourceChallenge.Spec.Reset.Apply
	resetDeletePaths := sourceChallenge.Spec.Reset.Delete
	solutionPath := []string{sourceChallenge.Spec.Solution.File}

	files := make([]*manifestFile, 0)
	byAbs := make(map[string]*manifestFile)
	collectFile := func(rel string, apply func(*manifestFile)) error {
		abs, relSlash, err := safeResolveChallengeFile(challengeDir, rel)
		if err != nil {
			return err
		}
		file, exists := byAbs[abs]
		if !exists {
			file = &manifestFile{rel: relSlash, abs: abs, namespaceIndex: -1}
			byAbs[abs] = file
			files = append(files, file)
		}
		apply(file)
		return nil
	}
	for _, rel := range setupPaths {
		if err := collectFile(rel, func(f *manifestFile) { f.setupApply = true }); err != nil {
			return nil, fmt.Errorf("spec.setup.apply: %w", err)
		}
	}
	for _, rel := range resetApplyPaths {
		if err := collectFile(rel, func(f *manifestFile) { f.resetApply = true }); err != nil {
			return nil, fmt.Errorf("spec.reset.apply: %w", err)
		}
	}
	for _, rel := range resetDeletePaths {
		if err := collectFile(rel, func(f *manifestFile) { f.resetDelete = true }); err != nil {
			return nil, fmt.Errorf("spec.reset.delete: %w", err)
		}
	}
	for _, rel := range solutionPath {
		if err := collectFile(rel, func(f *manifestFile) { f.solution = true }); err != nil {
			return nil, fmt.Errorf("spec.solution.file: %w", err)
		}
	}

	for _, file := range files {
		content, err := os.ReadFile(file.abs)
		if err != nil {
			return nil, fmt.Errorf("read manifest %s: %w", file.rel, err)
		}
		docs, err := decodeYAMLDocuments(content)
		if err != nil {
			return nil, fmt.Errorf("parse manifest %s: %w", file.rel, err)
		}
		if len(docs) == 0 {
			return nil, fmt.Errorf("manifest %s has no YAML documents", file.rel)
		}
		file.docs = docs
	}

	var namespaceDoc *fixtureManifest
	var namespaceFile *manifestFile
	namespaceCount := 0
	for _, file := range files {
		for index, doc := range file.docs {
			manifest, err := inspectManifestDocument(doc)
			if err != nil {
				return nil, fmt.Errorf("%s document %d: %w", file.rel, index+1, err)
			}
			switch {
			case manifest.apiVersion == apiVersionV1 && manifest.kind == kindNamespace:
				namespaceCount++
				if namespaceCount > 1 {
					return nil, errors.New("manifests define more than one Namespace")
				}
				if !file.setupApply {
					return nil, fmt.Errorf("namespace in %s must come from a setup.apply file", file.rel)
				}
				if err := validateNamespaceManifest(manifest.root); err != nil {
					return nil, fmt.Errorf("%s Namespace: %w", file.rel, err)
				}
				namespaceDoc = manifest
				namespaceFile = file
				file.namespaceIndex = index
			case manifest.apiVersion == apiVersionAppsV1 && manifest.kind == kindDeployment:
				if err := validateDeploymentManifest(manifest.root); err != nil {
					return nil, fmt.Errorf("%s Deployment: %w", file.rel, err)
				}
			case manifest.apiVersion == apiVersionV1 && manifest.kind == kindService:
				if err := validateServiceManifest(manifest.root); err != nil {
					return nil, fmt.Errorf("%s Service: %w", file.rel, err)
				}
			case manifest.apiVersion == apiVersionV1 && manifest.kind == kindServiceAccount:
				if err := validateServiceAccountManifest(manifest.root); err != nil {
					return nil, fmt.Errorf("%s ServiceAccount: %w", file.rel, err)
				}
			case manifest.apiVersion == apiVersionRBACV1 && manifest.kind == kindRole:
				if err := validateRoleManifest(manifest.root); err != nil {
					return nil, fmt.Errorf("%s Role: %w", file.rel, err)
				}
			case manifest.apiVersion == apiVersionRBACV1 && manifest.kind == kindRoleBinding:
				if err := validateRoleBindingManifest(manifest.root); err != nil {
					return nil, fmt.Errorf("%s RoleBinding: %w", file.rel, err)
				}
			default:
				return nil, fmt.Errorf("unsupported manifest %s/%s", manifest.apiVersion, manifest.kind)
			}
		}
	}
	if namespaceDoc == nil || namespaceFile == nil {
		return nil, errors.New("manifests must define exactly one suite-owned Namespace")
	}

	oldNamespace, err := scalarStringField(namespaceDoc.root, "metadata", "name")
	if err != nil {
		return nil, fmt.Errorf("source Namespace name: %w", err)
	}
	if oldNamespace == "" {
		return nil, errors.New("source Namespace name is empty")
	}

	remappedScalars := make(map[*yaml.Node]struct{})
	namespaceNameNode, err := scalarNodeField(namespaceDoc.root, "metadata", "name")
	if err != nil {
		return nil, err
	}
	namespaceNameNode.Value = opts.Namespace
	remappedScalars[namespaceNameNode] = struct{}{}

	for _, file := range files {
		for _, doc := range file.docs {
			manifest, err := inspectManifestDocument(doc)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", file.rel, err)
			}
			if manifest.apiVersion == apiVersionV1 && manifest.kind == kindNamespace {
				continue
			}
			namespaceNode, err := scalarNodeField(manifest.root, "metadata", "namespace")
			if err != nil {
				return nil, fmt.Errorf("%s %s: %w", file.rel, manifest.kind, err)
			}
			if namespaceNode.Value != oldNamespace {
				return nil, fmt.Errorf("%s %s references namespace %q instead of the suite-owned %q",
					file.rel, manifest.kind, namespaceNode.Value, oldNamespace)
			}
			namespaceNode.Value = opts.Namespace
			remappedScalars[namespaceNode] = struct{}{}
			if manifest.apiVersion == apiVersionRBACV1 && manifest.kind == kindRoleBinding {
				if err := remapRoleBindingSubjects(file.rel, manifest.root, oldNamespace, opts.Namespace, remappedScalars); err != nil {
					return nil, err
				}
			}
		}
	}
	for _, file := range files {
		for _, doc := range file.docs {
			if err := scanNodeScalars(doc, func(scalar *yaml.Node) error {
				if _, allowed := remappedScalars[scalar]; allowed {
					return nil
				}
				if strings.Contains(scalar.Value, oldNamespace) {
					return fmt.Errorf("%s contains an unsupported namespace reference", file.rel)
				}
				return nil
			}); err != nil {
				return nil, err
			}
		}
	}

	namespaceObject, err := namespaceObjectFromNode(namespaceDoc.root, opts.Namespace)
	if err != nil {
		return nil, err
	}

	plan := &fixturePlan{
		challengeID:     opts.ChallengeID,
		namespace:       opts.Namespace,
		sourceDir:       challengeDir,
		rewrites:        make(map[string][]byte),
		namespaceObject: namespaceObject.Object,
	}
	for _, check := range sourceChallenge.Spec.Checks {
		plan.expectedChecks = append(plan.expectedChecks, fixtureCheckKey{ID: check.ID, Type: check.Type})
	}

	reservedPaths := map[string]struct{}{"challenge.yaml": {}}
	for _, file := range files {
		encoded, err := encodeYAMLDocuments(file.docs)
		if err != nil {
			return nil, fmt.Errorf("encode manifest %s: %w", file.rel, err)
		}
		plan.rewrites[file.rel] = encoded
		reservedPaths[file.rel] = struct{}{}
	}

	if err := remapChallengeDocument(challengeNode, opts, oldNamespace, remappedScalars); err != nil {
		return nil, fmt.Errorf("remap challenge.yaml: %w", err)
	}
	encodedChallenge, err := encodeYAMLDocuments([]*yaml.Node{challengeNode})
	if err != nil {
		return nil, fmt.Errorf("encode challenge.yaml: %w", err)
	}
	plan.rewrites["challenge.yaml"] = encodedChallenge

	seenHints := make(map[string]struct{})
	for index, hint := range sourceChallenge.Spec.Hints {
		if hint.File == "" {
			continue
		}
		_, relSlash, err := safeResolveChallengeFile(challengeDir, hint.File)
		if err != nil {
			return nil, fmt.Errorf("spec.hints[%d].file: %w", index, err)
		}
		if _, reserved := reservedPaths[relSlash]; reserved {
			return nil, fmt.Errorf("hint file %s overlaps a manifest or challenge.yaml", relSlash)
		}
		if _, duplicate := seenHints[relSlash]; duplicate {
			continue
		}
		seenHints[relSlash] = struct{}{}
		content, err := os.ReadFile(filepath.Join(challengeDir, filepath.FromSlash(relSlash))) //nolint:gosec // path validated under the selected source tree.
		if err != nil {
			return nil, fmt.Errorf("read hint file %s: %w", relSlash, err)
		}
		rewritten, err := replaceNamespaceTokens(string(content), oldNamespace, opts.Namespace)
		if err != nil {
			return nil, fmt.Errorf("hint file %s: %w", relSlash, err)
		}
		plan.rewrites[relSlash] = []byte(rewritten)
	}

	return plan, nil
}

func remapRoleBindingSubjects(rel string, root *yaml.Node, oldNamespace, newNamespace string, remappedScalars map[*yaml.Node]struct{}) error {
	subjects, err := mappingField(root, kindRoleBinding, "subjects")
	if err != nil {
		return fmt.Errorf("%s %s: %w", rel, kindRoleBinding, err)
	}
	for index, subject := range subjects.Content {
		path := fmt.Sprintf("subjects[%d]", index)
		entries, err := mappingEntries(subject, kindRoleBinding+"."+path)
		if err != nil {
			return fmt.Errorf("%s: %w", rel, err)
		}
		namespaceNode, ok := entries["namespace"]
		if !ok {
			return fmt.Errorf("%s %s.%s.namespace is required", rel, kindRoleBinding, path)
		}
		namespace, err := scalarString(namespaceNode, kindRoleBinding+"."+path+".namespace")
		if err != nil {
			return fmt.Errorf("%s: %w", rel, err)
		}
		if namespace != oldNamespace {
			return fmt.Errorf("%s %s %s references namespace %q instead of the suite-owned %q",
				rel, kindRoleBinding, path, namespace, oldNamespace)
		}
		namespaceNode.Value = newNamespace
		remappedScalars[namespaceNode] = struct{}{}
	}
	return nil
}

func validateSafeSourceTree(root string) error {
	info, err := os.Lstat(root)
	if err != nil {
		return fmt.Errorf("challenge directory is not accessible: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return errors.New("challenge directory must not be a symlink")
	}
	if !info.IsDir() {
		return errors.New("challenge path is not a directory")
	}
	challengeYAML := filepath.Join(root, "challenge.yaml")
	entryInfo, err := os.Lstat(challengeYAML)
	if err != nil {
		return errors.New("challenge.yaml is missing")
	}
	if entryInfo.Mode()&os.ModeSymlink != 0 || !entryInfo.Mode().IsRegular() {
		return errors.New("challenge.yaml must be a regular file")
	}
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.Type()&os.ModeSymlink != 0 {
			rel, _ := filepath.Rel(root, path)
			return fmt.Errorf("symlink is not allowed in challenge source: %s", filepath.ToSlash(rel))
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("non-regular file is not allowed in challenge source: %s", entry.Name())
		}
		rel, err := filepath.Rel(root, path)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return errors.New("challenge source path escapes the challenge directory")
		}
		return nil
	})
}

func safeResolveChallengeFile(root, relative string) (string, string, error) {
	if relative == "" {
		return "", "", errors.New("path must not be empty")
	}
	if strings.ContainsRune(relative, 0) || strings.Contains(relative, "\\") {
		return "", "", fmt.Errorf("path %q is unsafe", relative)
	}
	if filepath.IsAbs(relative) {
		return "", "", fmt.Errorf("path %q must be relative", relative)
	}
	cleaned := filepath.Clean(relative)
	if cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("path %q escapes the challenge directory", relative)
	}
	resolved := filepath.Join(root, cleaned)
	relCheck, err := filepath.Rel(root, resolved)
	if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("path %q escapes the challenge directory", relative)
	}
	current := root
	components := strings.Split(cleaned, string(filepath.Separator))
	for index, component := range components {
		if component == "" || component == "." || component == ".." {
			return "", "", fmt.Errorf("path %q has an unsafe component", relative)
		}
		current = filepath.Join(current, component)
		info, err := os.Lstat(current)
		if err != nil {
			return "", "", fmt.Errorf("path %q is not accessible", relative)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", "", fmt.Errorf("path %q traverses a symlink", relative)
		}
		if index < len(components)-1 {
			if !info.IsDir() {
				return "", "", fmt.Errorf("path %q has a non-directory component", relative)
			}
		} else if !info.Mode().IsRegular() {
			return "", "", fmt.Errorf("path %q is not a regular file", relative)
		}
	}
	return resolved, filepath.ToSlash(cleaned), nil
}

func decodeSingleYAMLDocument(content []byte) (*yaml.Node, error) {
	docs, err := decodeYAMLDocuments(content)
	if err != nil {
		return nil, err
	}
	if len(docs) != 1 {
		return nil, errors.New("expected exactly one YAML document")
	}
	return docs[0], nil
}

func decodeYAMLDocuments(content []byte) ([]*yaml.Node, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(content))
	docs := make([]*yaml.Node, 0, 1)
	for {
		var document yaml.Node
		err := decoder.Decode(&document)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if document.Kind != yaml.DocumentNode || len(document.Content) == 0 {
			return nil, errors.New("empty YAML document")
		}
		if err := checkNodeShape(&document); err != nil {
			return nil, err
		}
		docs = append(docs, &document)
	}
	return docs, nil
}

func encodeYAMLDocuments(docs []*yaml.Node) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := yaml.NewEncoder(&buffer)
	encoder.SetIndent(2)
	for _, doc := range docs {
		if err := encoder.Encode(doc); err != nil {
			_ = encoder.Close()
			return nil, err
		}
	}
	if err := encoder.Close(); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

func checkNodeShape(node *yaml.Node) error {
	if node == nil {
		return errors.New("empty YAML node")
	}
	if node.Kind == yaml.AliasNode {
		return errors.New("YAML aliases are not supported")
	}
	if node.Tag != "" && strings.HasPrefix(node.Tag, "!") && !strings.HasPrefix(node.Tag, "!!") {
		return fmt.Errorf("custom YAML tag %q is not supported", node.Tag)
	}
	switch node.Kind {
	case yaml.DocumentNode, yaml.SequenceNode:
		for _, child := range node.Content {
			if err := checkNodeShape(child); err != nil {
				return err
			}
		}
	case yaml.MappingNode:
		if len(node.Content)%2 != 0 {
			return errors.New("malformed YAML mapping")
		}
		seen := make(map[string]struct{}, len(node.Content)/2)
		for index := 0; index < len(node.Content); index += 2 {
			key := node.Content[index]
			value := node.Content[index+1]
			if key.Kind != yaml.ScalarNode || key.Tag != "!!str" {
				return errors.New("YAML mapping keys must be plain strings")
			}
			if key.Value == "<<" {
				return errors.New("YAML merge keys are not supported")
			}
			if _, duplicate := seen[key.Value]; duplicate {
				return fmt.Errorf("duplicate YAML key %q", key.Value)
			}
			seen[key.Value] = struct{}{}
			if err := checkNodeShape(key); err != nil {
				return err
			}
			if err := checkNodeShape(value); err != nil {
				return err
			}
		}
	case yaml.ScalarNode:
		switch node.Tag {
		case "", "!!str", "!!int", "!!float", "!!bool", "!!null":
		default:
			return fmt.Errorf("YAML scalar tag %q is not supported", node.Tag)
		}
	default:
		return errors.New("unsupported YAML node kind")
	}
	return nil
}

func inspectManifestDocument(doc *yaml.Node) (*fixtureManifest, error) {
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 {
		return nil, errors.New("expected one YAML document root")
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil, errors.New("manifest document must be a mapping")
	}
	apiVersion, err := scalarStringField(root, "apiVersion")
	if err != nil {
		return nil, errors.New("apiVersion is required")
	}
	kind, err := scalarStringField(root, "kind")
	if err != nil {
		return nil, errors.New("kind is required")
	}
	if apiVersion == "" || kind == "" {
		return nil, errors.New("apiVersion and kind are required")
	}
	return &fixtureManifest{apiVersion: apiVersion, kind: kind, root: root}, nil
}

func scanNodeScalars(node *yaml.Node, visit func(*yaml.Node) error) error {
	if node == nil {
		return errors.New("empty YAML node")
	}
	switch node.Kind {
	case yaml.DocumentNode, yaml.SequenceNode:
		for _, child := range node.Content {
			if err := scanNodeScalars(child, visit); err != nil {
				return err
			}
		}
	case yaml.MappingNode:
		for index := 0; index < len(node.Content); index += 2 {
			if err := scanNodeScalars(node.Content[index], visit); err != nil {
				return err
			}
			if err := scanNodeScalars(node.Content[index+1], visit); err != nil {
				return err
			}
		}
	case yaml.ScalarNode:
		return visit(node)
	default:
		return errors.New("unsupported YAML alias or node shape")
	}
	return nil
}

func mappingEntries(node *yaml.Node, path string) (map[string]*yaml.Node, error) {
	if node == nil || node.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%s must be a mapping", path)
	}
	if len(node.Content)%2 != 0 {
		return nil, fmt.Errorf("%s mapping is malformed", path)
	}
	entries := make(map[string]*yaml.Node, len(node.Content)/2)
	for index := 0; index < len(node.Content); index += 2 {
		key := node.Content[index]
		value := node.Content[index+1]
		if key.Kind != yaml.ScalarNode || key.Tag != "!!str" || key.Value == "" {
			return nil, fmt.Errorf("%s has an invalid key", path)
		}
		if _, duplicate := entries[key.Value]; duplicate {
			return nil, fmt.Errorf("%s has duplicate key %q", path, key.Value)
		}
		entries[key.Value] = value
	}
	return entries, nil
}

func mappingField(node *yaml.Node, path, key string) (*yaml.Node, error) {
	entries, err := mappingEntries(node, path)
	if err != nil {
		return nil, err
	}
	value, ok := entries[key]
	if !ok {
		return nil, fmt.Errorf("%s.%s is required", path, key)
	}
	return value, nil
}

func optionalMappingField(node *yaml.Node, path, key string) (*yaml.Node, bool, error) {
	entries, err := mappingEntries(node, path)
	if err != nil {
		return nil, false, err
	}
	value, ok := entries[key]
	if !ok {
		return nil, false, nil
	}
	return value, true, nil
}

func scalarStringField(node *yaml.Node, path ...string) (string, error) {
	current := node
	label := "root"
	for _, key := range path {
		entries, err := mappingEntries(current, label)
		if err != nil {
			return "", err
		}
		next, ok := entries[key]
		if !ok {
			return "", fmt.Errorf("%s.%s is required", label, key)
		}
		current = next
		label = label + "." + key
	}
	return scalarString(current, label)
}

func scalarNodeField(node *yaml.Node, path ...string) (*yaml.Node, error) {
	current := node
	label := "root"
	for _, key := range path {
		entries, err := mappingEntries(current, label)
		if err != nil {
			return nil, err
		}
		next, ok := entries[key]
		if !ok {
			return nil, fmt.Errorf("%s.%s is required", label, key)
		}
		current = next
		label = label + "." + key
	}
	if _, err := scalarString(current, label); err != nil {
		return nil, err
	}
	return current, nil
}

func scalarString(node *yaml.Node, path string) (string, error) {
	if node == nil || node.Kind != yaml.ScalarNode {
		return "", fmt.Errorf("%s must be a scalar string", path)
	}
	if node.Tag != "!!str" && node.Tag != "" {
		return "", fmt.Errorf("%s must be a string", path)
	}
	return node.Value, nil
}

type schemaKind int

const (
	schemaMap schemaKind = iota
	schemaList
	schemaString
	schemaInt
	schemaBool
	schemaScalar
	schemaStringMap
	schemaStringList
)

type nodeSchema struct {
	kind     schemaKind
	fields   map[string]*nodeSchema
	required []string
	item     *nodeSchema
	nonEmpty bool
	enum     []string
}

func (s *nodeSchema) validate(node *yaml.Node, path string) error {
	if node == nil {
		return fmt.Errorf("%s is missing", path)
	}
	if node.Kind == yaml.AliasNode {
		return fmt.Errorf("%s uses an unsupported YAML alias", path)
	}
	switch s.kind {
	case schemaMap:
		entries, err := mappingEntries(node, path)
		if err != nil {
			return err
		}
		for key := range entries {
			fieldSchema, allowed := s.fields[key]
			if !allowed {
				return fmt.Errorf("%s.%s is unsupported", path, key)
			}
			if err := fieldSchema.validate(entries[key], path+"."+key); err != nil {
				return err
			}
		}
		for _, key := range s.required {
			if _, ok := entries[key]; !ok {
				return fmt.Errorf("%s.%s is required", path, key)
			}
		}
		return nil
	case schemaList:
		if node.Kind != yaml.SequenceNode {
			return fmt.Errorf("%s must be a list", path)
		}
		if s.nonEmpty && len(node.Content) == 0 {
			return fmt.Errorf("%s must not be empty", path)
		}
		for index, child := range node.Content {
			if err := s.item.validate(child, fmt.Sprintf("%s[%d]", path, index)); err != nil {
				return err
			}
		}
		return nil
	case schemaString:
		value, err := scalarString(node, path)
		if err != nil {
			return err
		}
		if s.nonEmpty && strings.TrimSpace(value) == "" {
			return fmt.Errorf("%s must not be empty", path)
		}
		if len(s.enum) > 0 {
			allowed := false
			for _, candidate := range s.enum {
				if value == candidate {
					allowed = true
					break
				}
			}
			if !allowed {
				return fmt.Errorf("%s has an unsupported value", path)
			}
		}
		return nil
	case schemaInt:
		if node.Kind != yaml.ScalarNode || node.Tag != "!!int" {
			return fmt.Errorf("%s must be an integer", path)
		}
		return nil
	case schemaBool:
		if node.Kind != yaml.ScalarNode || node.Tag != "!!bool" {
			return fmt.Errorf("%s must be a boolean", path)
		}
		return nil
	case schemaScalar:
		if node.Kind != yaml.ScalarNode || (node.Tag != "!!int" && node.Tag != "!!str") {
			return fmt.Errorf("%s must be an integer or string", path)
		}
		return nil
	case schemaStringMap:
		if node.Kind != yaml.MappingNode {
			return fmt.Errorf("%s must be a string map", path)
		}
		if len(node.Content)%2 != 0 {
			return fmt.Errorf("%s mapping is malformed", path)
		}
		for index := 0; index < len(node.Content); index += 2 {
			key := node.Content[index]
			value := node.Content[index+1]
			keyText, err := scalarString(key, path+" key")
			if err != nil || strings.TrimSpace(keyText) == "" {
				return fmt.Errorf("%s must have non-empty string keys", path)
			}
			if _, err := scalarString(value, path+"."+keyText); err != nil {
				return err
			}
		}
		return nil
	case schemaStringList:
		if node.Kind != yaml.SequenceNode {
			return fmt.Errorf("%s must be a list of strings", path)
		}
		if s.nonEmpty && len(node.Content) == 0 {
			return fmt.Errorf("%s must not be empty", path)
		}
		for index, child := range node.Content {
			if _, err := scalarString(child, fmt.Sprintf("%s[%d]", path, index)); err != nil {
				return err
			}
		}
		return nil
	default:
		return fmt.Errorf("%s has an unsupported shape", path)
	}
}

var (
	namespaceSchema = nodeSchema{
		kind: schemaMap,
		fields: map[string]*nodeSchema{
			"apiVersion": {kind: schemaString, nonEmpty: true},
			"kind":       {kind: schemaString, nonEmpty: true},
			"metadata": {kind: schemaMap, required: []string{"name"}, fields: map[string]*nodeSchema{
				"name":        {kind: schemaString, nonEmpty: true},
				"labels":      {kind: schemaStringMap},
				"annotations": {kind: schemaStringMap},
			}},
		},
		required: []string{"apiVersion", "kind", "metadata"},
	}

	metadataSchema = nodeSchema{
		kind:     schemaMap,
		required: []string{"name", "namespace"},
		fields: map[string]*nodeSchema{
			"name":        {kind: schemaString, nonEmpty: true},
			"namespace":   {kind: schemaString, nonEmpty: true},
			"labels":      {kind: schemaStringMap},
			"annotations": {kind: schemaStringMap},
		},
	}

	deploymentSchema = nodeSchema{
		kind:     schemaMap,
		required: []string{"apiVersion", "kind", "metadata", "spec"},
		fields: map[string]*nodeSchema{
			"apiVersion": {kind: schemaString, nonEmpty: true},
			"kind":       {kind: schemaString, nonEmpty: true},
			"metadata":   &metadataSchema,
			"spec": {
				kind:     schemaMap,
				required: []string{"selector", "template"},
				fields: map[string]*nodeSchema{
					"replicas": {kind: schemaInt},
					"selector": {
						kind:     schemaMap,
						required: []string{"matchLabels"},
						fields: map[string]*nodeSchema{
							"matchLabels": {kind: schemaStringMap},
						},
					},
					"template": {
						kind:     schemaMap,
						required: []string{"spec"},
						fields: map[string]*nodeSchema{
							"metadata": {
								kind: schemaMap,
								fields: map[string]*nodeSchema{
									"labels":      {kind: schemaStringMap},
									"annotations": {kind: schemaStringMap},
								},
							},
							"spec": podSpecSchema(),
						},
					},
				},
			},
		},
	}

	serviceSchema = nodeSchema{
		kind:     schemaMap,
		required: []string{"apiVersion", "kind", "metadata", "spec"},
		fields: map[string]*nodeSchema{
			"apiVersion": {kind: schemaString, nonEmpty: true},
			"kind":       {kind: schemaString, nonEmpty: true},
			"metadata":   &metadataSchema,
			"spec": {
				kind:     schemaMap,
				required: []string{"ports"},
				fields: map[string]*nodeSchema{
					"type":     {kind: schemaString, enum: []string{"ClusterIP"}},
					"selector": {kind: schemaStringMap},
					"ports": {kind: schemaList, item: &nodeSchema{
						kind:     schemaMap,
						required: []string{"port"},
						fields: map[string]*nodeSchema{
							"name":       {kind: schemaString},
							"protocol":   {kind: schemaString, enum: []string{"TCP", "UDP", "SCTP"}},
							"port":       {kind: schemaInt},
							"targetPort": {kind: schemaScalar},
						},
					}},
				},
			},
		},
	}

	serviceAccountSchema = nodeSchema{
		kind:     schemaMap,
		required: []string{"apiVersion", "kind", "metadata"},
		fields: map[string]*nodeSchema{
			"apiVersion": {kind: schemaString, nonEmpty: true},
			"kind":       {kind: schemaString, nonEmpty: true},
			"metadata":   &metadataSchema,
		},
	}

	roleSchema = nodeSchema{
		kind:     schemaMap,
		required: []string{"apiVersion", "kind", "metadata", "rules"},
		fields: map[string]*nodeSchema{
			"apiVersion": {kind: schemaString, nonEmpty: true},
			"kind":       {kind: schemaString, nonEmpty: true},
			"metadata":   &metadataSchema,
			"rules": {kind: schemaList, nonEmpty: true, item: &nodeSchema{
				kind:     schemaMap,
				required: []string{"apiGroups", "resources", "verbs"},
				fields: map[string]*nodeSchema{
					"apiGroups":     {kind: schemaStringList, nonEmpty: true},
					"resources":     {kind: schemaStringList, nonEmpty: true},
					"verbs":         {kind: schemaStringList, nonEmpty: true},
					"resourceNames": {kind: schemaStringList},
				},
			}},
		},
	}

	roleBindingSchema = nodeSchema{
		kind:     schemaMap,
		required: []string{"apiVersion", "kind", "metadata", "roleRef", "subjects"},
		fields: map[string]*nodeSchema{
			"apiVersion": {kind: schemaString, nonEmpty: true},
			"kind":       {kind: schemaString, nonEmpty: true},
			"metadata":   &metadataSchema,
			"roleRef": {
				kind:     schemaMap,
				required: []string{"apiGroup", "kind", "name"},
				fields: map[string]*nodeSchema{
					"apiGroup": {kind: schemaString, nonEmpty: true, enum: []string{rbacAPIGroup}},
					"kind":     {kind: schemaString, nonEmpty: true, enum: []string{kindRole}},
					"name":     {kind: schemaString, nonEmpty: true},
				},
			},
			"subjects": {kind: schemaList, nonEmpty: true, item: &nodeSchema{
				kind:     schemaMap,
				required: []string{"kind", "name", "namespace"},
				fields: map[string]*nodeSchema{
					"kind":      {kind: schemaString, nonEmpty: true, enum: []string{kindServiceAccount}},
					"name":      {kind: schemaString, nonEmpty: true},
					"namespace": {kind: schemaString, nonEmpty: true},
					"apiGroup":  {kind: schemaString, enum: []string{""}},
				},
			}},
		},
	}
)

func podSpecSchema() *nodeSchema {
	return &nodeSchema{
		kind:     schemaMap,
		required: []string{"containers"},
		fields: map[string]*nodeSchema{
			"containers": {kind: schemaList, item: containerSchema()},
		},
	}
}

func containerSchema() *nodeSchema {
	return &nodeSchema{
		kind:     schemaMap,
		required: []string{"name", "image"},
		fields: map[string]*nodeSchema{
			"name":            {kind: schemaString, nonEmpty: true},
			"image":           {kind: schemaString, nonEmpty: true},
			"imagePullPolicy": {kind: schemaString, enum: []string{"Always", "IfNotPresent", "Never"}},
			"ports":           {kind: schemaList, item: containerPortSchema()},
			"env":             {kind: schemaList, item: envVarSchema()},
			"command":         {kind: schemaStringList},
			"args":            {kind: schemaStringList},
		},
	}
}

func containerPortSchema() *nodeSchema {
	return &nodeSchema{
		kind:     schemaMap,
		required: []string{"containerPort"},
		fields: map[string]*nodeSchema{
			"name":          {kind: schemaString},
			"containerPort": {kind: schemaInt},
			"protocol":      {kind: schemaString, enum: []string{"TCP", "UDP", "SCTP"}},
		},
	}
}

func envVarSchema() *nodeSchema {
	return &nodeSchema{
		kind:     schemaMap,
		required: []string{"name", "value"},
		fields: map[string]*nodeSchema{
			"name":  {kind: schemaString, nonEmpty: true},
			"value": {kind: schemaString},
		},
	}
}

func validateNamespaceManifest(root *yaml.Node) error {
	if err := namespaceSchema.validate(root, "Namespace"); err != nil {
		return err
	}
	apiVersion, _ := scalarStringField(root, "apiVersion")
	kind, _ := scalarStringField(root, "kind")
	if apiVersion != apiVersionV1 || kind != kindNamespace {
		return fmt.Errorf("expected %s/%s", apiVersionV1, kindNamespace)
	}
	return nil
}

func validateDeploymentManifest(root *yaml.Node) error {
	if err := deploymentSchema.validate(root, "Deployment"); err != nil {
		return err
	}
	apiVersion, _ := scalarStringField(root, "apiVersion")
	kind, _ := scalarStringField(root, "kind")
	if apiVersion != apiVersionAppsV1 || kind != kindDeployment {
		return fmt.Errorf("expected %s/%s", apiVersionAppsV1, kindDeployment)
	}
	return nil
}

func validateServiceManifest(root *yaml.Node) error {
	if err := serviceSchema.validate(root, "Service"); err != nil {
		return err
	}
	apiVersion, _ := scalarStringField(root, "apiVersion")
	kind, _ := scalarStringField(root, "kind")
	if apiVersion != apiVersionV1 || kind != kindService {
		return fmt.Errorf("expected %s/%s", apiVersionV1, kindService)
	}
	return nil
}

func validateServiceAccountManifest(root *yaml.Node) error {
	if err := serviceAccountSchema.validate(root, "ServiceAccount"); err != nil {
		return err
	}
	apiVersion, _ := scalarStringField(root, "apiVersion")
	kind, _ := scalarStringField(root, "kind")
	if apiVersion != apiVersionV1 || kind != kindServiceAccount {
		return fmt.Errorf("expected %s/%s", apiVersionV1, kindServiceAccount)
	}
	return nil
}

func validateRoleManifest(root *yaml.Node) error {
	if err := roleSchema.validate(root, "Role"); err != nil {
		return err
	}
	apiVersion, _ := scalarStringField(root, "apiVersion")
	kind, _ := scalarStringField(root, "kind")
	if apiVersion != apiVersionRBACV1 || kind != kindRole {
		return fmt.Errorf("expected %s/%s", apiVersionRBACV1, kindRole)
	}
	return nil
}

func validateRoleBindingManifest(root *yaml.Node) error {
	if err := roleBindingSchema.validate(root, "RoleBinding"); err != nil {
		return err
	}
	apiVersion, _ := scalarStringField(root, "apiVersion")
	kind, _ := scalarStringField(root, "kind")
	if apiVersion != apiVersionRBACV1 || kind != kindRoleBinding {
		return fmt.Errorf("expected %s/%s", apiVersionRBACV1, kindRoleBinding)
	}
	return nil
}

func namespaceObjectFromNode(root *yaml.Node, namespace string) (*unstructured.Unstructured, error) {
	var object map[string]any
	if err := root.Decode(&object); err != nil {
		return nil, fmt.Errorf("decode Namespace object: %w", err)
	}
	metadata, ok := object["metadata"].(map[string]any)
	if !ok {
		return nil, errors.New("namespace metadata is missing")
	}
	metadata["name"] = namespace
	return &unstructured.Unstructured{Object: object}, nil
}

func remapTranslations(parent *yaml.Node, path, oldNamespace, newNamespace string, fields ...string) error {
	entries, err := mappingEntries(parent, path)
	if err != nil {
		return err
	}
	for _, field := range fields {
		node, ok := entries[field]
		if !ok {
			continue
		}
		translations, err := mappingEntries(node, path+"."+field)
		if err != nil {
			return err
		}
		for locale, text := range translations {
			location := path + "." + field + "." + locale
			if field == "instructionsI18n" {
				if text.Kind != yaml.SequenceNode {
					return fmt.Errorf("%s must be a list", location)
				}
				for i, step := range text.Content {
					if err := remapTextNode(step, fmt.Sprintf("%s[%d]", location, i), oldNamespace, newNamespace); err != nil {
						return err
					}
				}
			} else if err := remapTextNode(text, location, oldNamespace, newNamespace); err != nil {
				return err
			}
		}
	}
	return nil
}

func remapChallengeDocument(node *yaml.Node, opts fixtureOptions, oldNamespace string, remappedScalars map[*yaml.Node]struct{}) error {
	root := node
	if node.Kind == yaml.DocumentNode {
		if len(node.Content) != 1 {
			return errors.New("challenge.yaml must have one root node")
		}
		root = node.Content[0]
	}
	metadataID, err := scalarStringField(root, "metadata", "id")
	if err != nil {
		return err
	}
	if metadataID != opts.ChallengeID {
		return fmt.Errorf("metadata.id %q does not match %q", metadataID, opts.ChallengeID)
	}
	if metadataNode, err := mappingField(root, "challenge", "metadata"); err == nil {
		if err := remapTranslations(metadataNode, "metadata", oldNamespace, opts.Namespace, "titleI18n"); err != nil {
			return err
		}
		if entries, err := mappingEntries(metadataNode, "metadata"); err == nil {
			if titleNode, ok := entries["title"]; ok {
				if err := remapTextNode(titleNode, "metadata.title", oldNamespace, opts.Namespace); err != nil {
					return err
				}
			}
		}
	}

	spec, err := mappingField(root, "challenge", "spec")
	if err != nil {
		return err
	}
	if err := remapTranslations(spec, "spec", oldNamespace, opts.Namespace, "summaryI18n", "instructionsI18n"); err != nil {
		return err
	}
	summaryNode, hasSummary, err := optionalMappingField(spec, "spec", "summary")
	if err != nil {
		return err
	}
	if hasSummary {
		if err := remapTextNode(summaryNode, "spec.summary", oldNamespace, opts.Namespace); err != nil {
			return err
		}
	}

	instructionsNode, hasInstructions, err := optionalMappingField(spec, "spec", "instructions")
	if err != nil {
		return err
	}
	if hasInstructions {
		if instructionsNode.Kind != yaml.SequenceNode {
			return errors.New("spec.instructions must be a list")
		}
		for index, item := range instructionsNode.Content {
			if err := remapTextNode(item, fmt.Sprintf("spec.instructions[%d]", index), oldNamespace, opts.Namespace); err != nil {
				return err
			}
		}
	}

	hintsNode, hasHints, err := optionalMappingField(spec, "spec", "hints")
	if err != nil {
		return err
	}
	if hasHints {
		if hintsNode.Kind != yaml.SequenceNode {
			return errors.New("spec.hints must be a list")
		}
		for index, hint := range hintsNode.Content {
			if err := remapTranslations(hint, fmt.Sprintf("spec.hints[%d]", index), oldNamespace, opts.Namespace, "titleI18n", "textI18n"); err != nil {
				return err
			}
			entries, err := mappingEntries(hint, fmt.Sprintf("spec.hints[%d]", index))
			if err != nil {
				return err
			}
			if titleNode, ok := entries["title"]; ok {
				if err := remapTextNode(titleNode, fmt.Sprintf("spec.hints[%d].title", index), oldNamespace, opts.Namespace); err != nil {
					return err
				}
			}
		}
	}

	solution, err := mappingField(spec, "spec", "solution")
	if err != nil {
		return err
	}
	if err := remapTranslations(solution, "spec.solution", oldNamespace, opts.Namespace, "explanationI18n"); err != nil {
		return err
	}

	checksNode, err := mappingField(spec, "spec", "checks")
	if err != nil {
		return err
	}
	if checksNode.Kind != yaml.SequenceNode {
		return errors.New("spec.checks must be a list")
	}
	for index, check := range checksNode.Content {
		path := fmt.Sprintf("spec.checks[%d]", index)
		entries, err := mappingEntries(check, path)
		if err != nil {
			return err
		}
		if err := remapTranslations(check, path, oldNamespace, opts.Namespace, "messageI18n"); err != nil {
			return err
		}
		ignoredCheckScalars := make(map[*yaml.Node]struct{}, 2)
		if idNode, ok := entries["id"]; ok {
			ignoredCheckScalars[idNode] = struct{}{}
		}
		checkType := ""
		if typeNode, ok := entries["type"]; ok {
			ignoredCheckScalars[typeNode] = struct{}{}
			checkType, err = scalarString(typeNode, path+".type")
			if err != nil {
				return err
			}
		}
		if messageNode, ok := entries["message"]; ok {
			if err := remapTextNode(messageNode, path+".message", oldNamespace, opts.Namespace); err != nil {
				return err
			}
		}
		resourceNode, ok := entries["resource"]
		if !ok {
			return fmt.Errorf("%s.resource is required", path)
		}
		resourceEntries, err := mappingEntries(resourceNode, path+".resource")
		if err != nil {
			return err
		}
		apiVersion, err := scalarString(resourceEntries["apiVersion"], path+".resource.apiVersion")
		if err != nil {
			return err
		}
		kind, err := scalarString(resourceEntries["kind"], path+".resource.kind")
		if err != nil {
			return err
		}
		namespaceNode := resourceEntries["namespace"]
		if checkType == "rbac_can_i" {
			if apiVersion != apiVersionAppsV1 || kind != kindDeployment {
				return fmt.Errorf("%s rbac_can_i uses unsupported check resource %s/%s", path, apiVersion, kind)
			}
			if namespaceNode == nil {
				return fmt.Errorf("%s check must bind to the suite-owned namespace", path)
			}
			nsValue, err := scalarString(namespaceNode, path+".resource.namespace")
			if err != nil {
				return err
			}
			if nsValue != oldNamespace {
				return fmt.Errorf("%s check references namespace %q instead of %q", path, nsValue, oldNamespace)
			}
			namespaceNode.Value = opts.Namespace
			remappedScalars[namespaceNode] = struct{}{}
			if nameNode, ok := resourceEntries["name"]; ok {
				if _, err := scalarString(nameNode, path+".resource.name"); err != nil {
					return err
				}
			}
			verbNode, ok := entries["verb"]
			if !ok {
				return fmt.Errorf("%s.verb is required", path)
			}
			if _, err := scalarString(verbNode, path+".verb"); err != nil {
				return err
			}
			subjectNode, ok := entries["subject"]
			if !ok {
				return fmt.Errorf("%s.subject is required", path)
			}
			subjectEntries, err := mappingEntries(subjectNode, path+".subject")
			if err != nil {
				return err
			}
			subjectKind, err := scalarString(subjectEntries["kind"], path+".subject.kind")
			if err != nil {
				return err
			}
			if subjectKind != kindServiceAccount {
				return fmt.Errorf("%s rbac_can_i requires a ServiceAccount subject, got kind %q", path, subjectKind)
			}
			if _, err := scalarString(subjectEntries["name"], path+".subject.name"); err != nil {
				return err
			}
			subjectNamespaceNode := subjectEntries["namespace"]
			if subjectNamespaceNode == nil {
				return fmt.Errorf("%s subject.namespace must bind to the suite-owned namespace", path)
			}
			subjectNamespace, err := scalarString(subjectNamespaceNode, path+".subject.namespace")
			if err != nil {
				return err
			}
			if subjectNamespace != oldNamespace {
				return fmt.Errorf("%s check references namespace %q instead of %q", path, subjectNamespace, oldNamespace)
			}
			subjectNamespaceNode.Value = opts.Namespace
			remappedScalars[subjectNamespaceNode] = struct{}{}
		} else {
			nameNode, ok := resourceEntries["name"]
			if !ok {
				return fmt.Errorf("%s.resource.name is required", path)
			}
			if _, err := scalarString(nameNode, path+".resource.name"); err != nil {
				return err
			}
			switch {
			case apiVersion == apiVersionV1 && kind == kindNamespace:
				if namespaceNode != nil {
					nsValue, err := scalarString(namespaceNode, path+".resource.namespace")
					if err != nil {
						return err
					}
					if nsValue != "" {
						return fmt.Errorf("%s Namespace check must not set a namespace", path)
					}
				}
				if nameNode.Value != oldNamespace {
					return fmt.Errorf("%s Namespace check references %q instead of the suite-owned %q", path, nameNode.Value, oldNamespace)
				}
				nameNode.Value = opts.Namespace
				remappedScalars[nameNode] = struct{}{}
			case (apiVersion == apiVersionAppsV1 && kind == kindDeployment) ||
				(apiVersion == apiVersionV1 && kind == kindService) ||
				(apiVersion == apiVersionV1 && kind == kindServiceAccount) ||
				(apiVersion == apiVersionRBACV1 && kind == kindRole) ||
				(apiVersion == apiVersionRBACV1 && kind == kindRoleBinding):
				rbacResource := (apiVersion == apiVersionV1 && kind == kindServiceAccount) ||
					(apiVersion == apiVersionRBACV1 && kind == kindRole) ||
					(apiVersion == apiVersionRBACV1 && kind == kindRoleBinding)
				if rbacResource && checkType != "resource_exists" {
					return fmt.Errorf("%s check type %q must be resource_exists for resource %s/%s", path, checkType, apiVersion, kind)
				}
				if namespaceNode == nil {
					return fmt.Errorf("%s check must bind to the suite-owned namespace", path)
				}
				nsValue, err := scalarString(namespaceNode, path+".resource.namespace")
				if err != nil {
					return err
				}
				if nsValue != oldNamespace {
					return fmt.Errorf("%s check references namespace %q instead of %q", path, nsValue, oldNamespace)
				}
				namespaceNode.Value = opts.Namespace
				remappedScalars[namespaceNode] = struct{}{}
			default:
				return fmt.Errorf("%s uses unsupported check resource %s/%s", path, apiVersion, kind)
			}
		}
		if checkType == "field_equals" {
			valueNode, ok := entries["value"]
			if !ok {
				return fmt.Errorf("%s field_equals value is required", path)
			}
			if err := scanNodeScalars(valueNode, func(scalar *yaml.Node) error {
				if strings.Contains(scalar.Value, oldNamespace) {
					return fmt.Errorf("%s field_equals value references namespace without an explicit rule", path)
				}
				return nil
			}); err != nil {
				return err
			}
		}
		if err := scanNodeScalars(check, func(scalar *yaml.Node) error {
			if _, allowed := remappedScalars[scalar]; allowed {
				return nil
			}
			if _, ignored := ignoredCheckScalars[scalar]; ignored {
				return nil
			}
			if strings.Contains(scalar.Value, oldNamespace) {
				return fmt.Errorf("%s contains an ambiguous namespace reference", path)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

func remapTextNode(node *yaml.Node, path, oldNamespace, newNamespace string) error {
	if _, err := scalarString(node, path); err != nil {
		return err
	}
	rewritten, err := replaceNamespaceTokens(node.Value, oldNamespace, newNamespace)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	node.Value = rewritten
	return nil
}

func replaceNamespaceTokens(text, oldNamespace, newNamespace string) (string, error) {
	if oldNamespace == "" {
		return "", errors.New("source namespace is empty")
	}
	var builder strings.Builder
	builder.Grow(len(text))
	cursor := 0
	for {
		index := strings.Index(text[cursor:], oldNamespace)
		if index < 0 {
			builder.WriteString(text[cursor:])
			break
		}
		index += cursor
		beforeBoundary := true
		if index > 0 {
			r, _ := utf8.DecodeLastRuneInString(text[:index])
			beforeBoundary = !isNamespaceTokenRune(r)
		}
		end := index + len(oldNamespace)
		afterBoundary := true
		if end < len(text) {
			r, _ := utf8.DecodeRuneInString(text[end:])
			afterBoundary = !isNamespaceTokenRune(r)
		}
		if !beforeBoundary || !afterBoundary {
			return "", errors.New("ambiguous namespace reference in text")
		}
		builder.WriteString(text[cursor:index])
		builder.WriteString(newNamespace)
		cursor = end
	}
	return builder.String(), nil
}

func isNamespaceTokenRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-'
}

func (p *fixturePlan) materialize(root string) (*preparedFixture, error) {
	if p == nil {
		return nil, errors.New("fixture plan is required")
	}
	if strings.TrimSpace(root) == "" {
		return nil, errors.New("materialize root is required")
	}
	if err := os.MkdirAll(root, 0o750); err != nil {
		return nil, fmt.Errorf("create fixture root: %w", err)
	}
	destination := filepath.Join(root, p.challengeID)
	if err := copyChallengeTree(p.sourceDir, destination); err != nil {
		return nil, err
	}
	for rel, content := range p.rewrites {
		target, _, err := safeDestinationPath(destination, rel)
		if err != nil {
			return nil, err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
			return nil, err
		}
		if err := os.WriteFile(target, content, 0o600); err != nil {
			return nil, fmt.Errorf("write remapped file %s: %w", rel, err)
		}
	}

	registry, err := challenges.LoadDir(root)
	if err != nil {
		return nil, fmt.Errorf("reload remapped challenge: %w", err)
	}
	loaded, ok := registry.Get(p.challengeID)
	if !ok {
		return nil, fmt.Errorf("remapped challenge %q was not reloaded", p.challengeID)
	}
	if loaded.Metadata.ID != p.challengeID || filepath.Base(loaded.BaseDir) != p.challengeID {
		return nil, errors.New("reloaded challenge id or directory mismatch")
	}
	if len(loaded.Spec.Checks) != len(p.expectedChecks) {
		return nil, errors.New("reloaded challenge check count changed")
	}
	for index, expected := range p.expectedChecks {
		actual := loaded.Spec.Checks[index]
		if actual.ID != expected.ID || actual.Type != expected.Type {
			return nil, fmt.Errorf("reloaded challenge check %d changed from %s/%s to %s/%s",
				index, expected.ID, expected.Type, actual.ID, actual.Type)
		}
	}
	return &preparedFixture{
		Root:            root,
		Challenge:       loaded,
		NamespaceObject: (&unstructured.Unstructured{Object: p.namespaceObject}).DeepCopy(),
		Namespace:       p.namespace,
	}, nil
}

func copyChallengeTree(source, destination string) error {
	return filepath.WalkDir(source, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		target := filepath.Join(destination, rel)
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink is not allowed in challenge source: %s", filepath.ToSlash(rel))
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.IsDir() {
			return os.MkdirAll(target, 0o750)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("non-regular file is not allowed in challenge source: %s", filepath.ToSlash(rel))
		}
		content, err := os.ReadFile(path) //nolint:gosec // path comes from validated source tree.
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
			return err
		}
		return os.WriteFile(target, content, info.Mode().Perm()) //nolint:gosec // target is validated under the selected destination tree.
	})
}

func safeDestinationPath(root, relative string) (string, string, error) {
	if filepath.IsAbs(relative) || strings.Contains(relative, "\\") || strings.ContainsRune(relative, 0) {
		return "", "", fmt.Errorf("unsafe destination path %q", relative)
	}
	cleaned := filepath.Clean(filepath.FromSlash(relative))
	if cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("destination path %q escapes root", relative)
	}
	target := filepath.Join(root, cleaned)
	relCheck, err := filepath.Rel(root, target)
	if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("destination path %q escapes root", relative)
	}
	return target, filepath.ToSlash(cleaned), nil
}
