package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"k8s.io/apimachinery/pkg/api/validate/content"
	"k8s.io/apimachinery/pkg/util/validation"
)

const namespacePlaceholder = "{{namespace}}"

type command struct {
	ExpandedText string
	Argv         []string
}

var (
	flagNamePattern    = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	dnsSubdomainExpr   = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)
	imageExpr          = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/:@-]*$`)
	labelValueExpr     = regexp.MustCompile(`^[A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?$`)
	labelKeyExpr       = regexp.MustCompile(`^[A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?(\/[A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?)?$`)
	containerNameExpr  = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	servicePortNameExp = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
)

func validateCommandTable(rows []string, namespace string) ([]command, error) {
	if err := validateFixtureNamespace(namespace); err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, errors.New("command table is empty")
	}
	if hasControlRune(rows[0]) {
		return nil, errors.New("command table header contains a control character")
	}
	if strings.TrimSpace(rows[0]) != "command" {
		return nil, errors.New("command table header must be \"command\"")
	}
	if len(rows) < 2 {
		return nil, errors.New("command table has no commands")
	}
	commands := make([]command, 0, len(rows)-1)
	for index, row := range rows[1:] {
		if hasControlRune(row) {
			return nil, fmt.Errorf("command row %d contains a control character", index+2)
		}
		trimmed := strings.TrimSpace(row)
		if trimmed == "" {
			return nil, fmt.Errorf("command row %d is empty", index+2)
		}
		cmd, err := validateCommand(trimmed, namespace)
		if err != nil {
			return nil, fmt.Errorf("command row %d: %w", index+2, err)
		}
		commands = append(commands, cmd)
	}
	return commands, nil
}

func hasControlRune(value string) bool {
	for _, r := range value {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func validateCommand(raw, namespace string) (command, error) {
	if strings.ContainsRune(raw, 0) {
		return command{}, errors.New("command contains a control character")
	}
	tokens, err := tokenizeCommandLine(raw)
	if err != nil {
		return command{}, err
	}
	if len(tokens) < 3 {
		return command{}, errors.New("command is incomplete")
	}
	if tokens[0] != "kubectl" {
		return command{}, errors.New("command must start with kubectl")
	}

	flags := make(map[string]string)
	seenFlags := make(map[string]struct{})
	var positionals []string
	for index := 1; index < len(tokens); index++ {
		token := tokens[index]
		if token == "-" {
			return command{}, errors.New("stdin and file inputs are not supported")
		}
		if strings.HasPrefix(token, "--") {
			if token == "--" {
				return command{}, errors.New("end-of-flags marker is not supported")
			}
			nameValue := token[2:]
			name, value, hasValue := strings.Cut(nameValue, "=")
			if !flagNamePattern.MatchString(name) {
				return command{}, fmt.Errorf("unknown flag %q", token)
			}
			canonical, ok := canonicalLongFlag(name)
			if !ok {
				return command{}, fmt.Errorf("unsupported flag %q", "--"+name)
			}
			if !hasValue {
				if index+1 >= len(tokens) || strings.HasPrefix(tokens[index+1], "-") {
					return command{}, fmt.Errorf("flag --%s requires a value", name)
				}
				index++
				value = tokens[index]
			}
			if value == "" {
				return command{}, fmt.Errorf("flag --%s requires a value", name)
			}
			if err := recordFlag(flags, seenFlags, canonical, value); err != nil {
				return command{}, err
			}
			continue
		}
		if strings.HasPrefix(token, "-") {
			switch {
			case token == "-n":
				if index+1 >= len(tokens) || strings.HasPrefix(tokens[index+1], "-") {
					return command{}, errors.New("flag -n requires a value")
				}
				index++
				if err := recordFlag(flags, seenFlags, "namespace", tokens[index]); err != nil {
					return command{}, err
				}
			case strings.HasPrefix(token, "-n="):
				value := token[3:]
				if value == "" {
					return command{}, errors.New("flag -n requires a value")
				}
				if err := recordFlag(flags, seenFlags, "namespace", value); err != nil {
					return command{}, err
				}
			case token == "-p":
				if index+1 >= len(tokens) || strings.HasPrefix(tokens[index+1], "-") {
					return command{}, errors.New("flag -p requires a value")
				}
				index++
				if err := recordFlag(flags, seenFlags, "patch", tokens[index]); err != nil {
					return command{}, err
				}
			case strings.HasPrefix(token, "-p="):
				value := token[3:]
				if value == "" {
					return command{}, errors.New("flag -p requires a value")
				}
				if err := recordFlag(flags, seenFlags, "patch", value); err != nil {
					return command{}, err
				}
			default:
				return command{}, fmt.Errorf("unsupported flag %q", token)
			}
			continue
		}
		positionals = append(positionals, token)
	}

	namespaceValue, ok := flags["namespace"]
	if !ok {
		return command{}, errors.New("command requires exactly one -n/--namespace")
	}
	if namespaceValue != namespacePlaceholder {
		return command{}, errors.New("namespace value must be the approved {{namespace}} placeholder")
	}

	if err := validateCommandFamily(positionals, flags, namespace); err != nil {
		return command{}, err
	}
	if err := validateNamespacePlaceholders(raw, positionals); err != nil {
		return command{}, err
	}

	argv := make([]string, 0, len(tokens)-1)
	for _, token := range tokens[1:] {
		argv = append(argv, strings.ReplaceAll(token, namespacePlaceholder, namespace))
	}
	expanded := strings.ReplaceAll(raw, namespacePlaceholder, namespace)
	return command{ExpandedText: expanded, Argv: argv}, nil
}

func validateNamespacePlaceholders(raw string, positionals []string) error {
	if len(positionals) >= 2 && positionals[0] == "create" && positionals[1] == "rolebinding" {
		if strings.Count(raw, namespacePlaceholder) != 2 {
			return errors.New("create rolebinding must contain exactly two {{namespace}} placeholders")
		}
		return nil
	}
	if strings.Count(raw, namespacePlaceholder) != 1 {
		return errors.New("command must contain exactly one {{namespace}} placeholder")
	}
	return nil
}

func canonicalLongFlag(name string) (string, bool) {
	switch name {
	case "namespace":
		return "namespace", true
	case "image":
		return "image", true
	case "replicas":
		return "replicas", true
	case "port":
		return "port", true
	case "name":
		return "name", true
	case "target-port":
		return "target-port", true
	case "type":
		return "type", true
	case "patch":
		return "patch", true
	case "verb":
		return "verb", true
	case "resource":
		return "resource", true
	case "role":
		return "role", true
	case "serviceaccount":
		return "serviceaccount", true
	case "output":
		return "output", true
	default:
		return "", false
	}
}

func recordFlag(flags map[string]string, seen map[string]struct{}, canonical, value string) error {
	if _, duplicate := seen[canonical]; duplicate {
		return fmt.Errorf("duplicate flag %q", canonical)
	}
	seen[canonical] = struct{}{}
	flags[canonical] = value
	return nil
}

func validateCommandFamily(positionals []string, flags map[string]string, namespace string) error {
	if len(positionals) < 2 {
		return errors.New("unsupported kubectl command")
	}
	switch positionals[0] + " " + positionals[1] {
	case "create deployment":
		if len(positionals) != 3 {
			return errors.New("create deployment requires exactly one name")
		}
		if err := validateDNSSubdomain(positionals[2], "deployment name"); err != nil {
			return err
		}
		if err := requireAllowedFlags(flags, "namespace", "image", "replicas", "port"); err != nil {
			return err
		}
		image, ok := flags["image"]
		if !ok {
			return errors.New("create deployment requires --image")
		}
		if err := validateImage(image); err != nil {
			return err
		}
		if value, ok := flags["replicas"]; ok {
			if _, err := parseBoundedInt(value, 0, 1000000, "replicas"); err != nil {
				return err
			}
		}
		if value, ok := flags["port"]; ok {
			if _, err := parseBoundedInt(value, 1, 65535, "port"); err != nil {
				return err
			}
		}
		return nil
	case "patch deployment":
		if len(positionals) != 3 {
			return errors.New("patch deployment requires exactly one name")
		}
		if err := validateDNSSubdomain(positionals[2], "deployment name"); err != nil {
			return err
		}
		if err := requireAllowedFlags(flags, "namespace", "type", "patch"); err != nil {
			return err
		}
		patchType, ok := flags["type"]
		if !ok || patchType != "json" {
			return errors.New("patch deployment requires --type=json")
		}
		patchValue, ok := flags["patch"]
		if !ok {
			return errors.New("patch deployment requires -p/--patch")
		}
		if err := validateJSONPatch(patchValue, namespace, "deployment"); err != nil {
			return err
		}
		return nil
	case "patch service":
		if len(positionals) != 3 {
			return errors.New("patch service requires exactly one name")
		}
		if errs := validation.IsDNS1035Label(positionals[2]); len(errs) > 0 {
			return fmt.Errorf("service name %q is invalid", positionals[2])
		}
		if err := requireAllowedFlags(flags, "namespace", "type", "patch"); err != nil {
			return err
		}
		patchType, ok := flags["type"]
		if !ok || patchType != "json" {
			return errors.New("patch service requires --type=json")
		}
		patchValue, ok := flags["patch"]
		if !ok {
			return errors.New("patch service requires -p/--patch")
		}
		if err := validateJSONPatch(patchValue, namespace, "service"); err != nil {
			return err
		}
		return nil
	case "expose deployment":
		if len(positionals) != 3 {
			return errors.New("expose deployment requires exactly one name")
		}
		if err := validateDNSSubdomain(positionals[2], "deployment name"); err != nil {
			return err
		}
		if err := requireAllowedFlags(flags, "namespace", "name", "port", "target-port"); err != nil {
			return err
		}
		if name, ok := flags["name"]; ok {
			if err := validateDNSSubdomain(name, "service name"); err != nil {
				return err
			}
		}
		portValue, ok := flags["port"]
		if !ok {
			return errors.New("expose deployment requires --port")
		}
		if _, err := parseBoundedInt(portValue, 1, 65535, "port"); err != nil {
			return err
		}
		if targetPort, ok := flags["target-port"]; ok {
			if _, err := parseServiceTargetPort(targetPort); err != nil {
				return err
			}
		}
		return nil
	case "get deployment":
		if len(positionals) != 3 {
			return errors.New("get deployment requires exactly one name")
		}
		if err := validateDNSSubdomain(positionals[2], "deployment name"); err != nil {
			return err
		}
		if err := requireAllowedFlags(flags, "namespace", "output"); err != nil {
			return err
		}
		output, ok := flags["output"]
		if !ok {
			return errors.New("get deployment requires --output")
		}
		if output != "custom-columns=IMAGE:.spec.template.spec.containers[0].image" {
			return errors.New("get deployment --output must be custom-columns=IMAGE:.spec.template.spec.containers[0].image")
		}
		return nil
	case "create role":
		if len(positionals) != 3 {
			return errors.New("create role requires exactly one name")
		}
		if err := validateDNSSubdomain(positionals[2], "role name"); err != nil {
			return err
		}
		if err := requireAllowedFlags(flags, "namespace", "verb", "resource"); err != nil {
			return err
		}
		verbValue, ok := flags["verb"]
		if !ok {
			return errors.New("create role requires --verb")
		}
		if err := validatePolicyRuleVerbs(verbValue); err != nil {
			return err
		}
		resourceValue, ok := flags["resource"]
		if !ok {
			return errors.New("create role requires --resource")
		}
		if err := validatePolicyRuleResources(resourceValue); err != nil {
			return err
		}
		return nil
	case "create rolebinding":
		if len(positionals) != 3 {
			return errors.New("create rolebinding requires exactly one name")
		}
		if err := validateDNSSubdomain(positionals[2], "rolebinding name"); err != nil {
			return err
		}
		if err := requireAllowedFlags(flags, "namespace", "role", "serviceaccount"); err != nil {
			return err
		}
		roleValue, ok := flags["role"]
		if !ok {
			return errors.New("create rolebinding requires --role")
		}
		if err := validateDNSSubdomain(roleValue, "role name"); err != nil {
			return err
		}
		serviceAccountValue, ok := flags["serviceaccount"]
		if !ok {
			return errors.New("create rolebinding requires --serviceaccount")
		}
		serviceAccountNamespace, serviceAccountName, found := strings.Cut(serviceAccountValue, ":")
		if !found {
			return errors.New("serviceaccount must be <namespace>:<name>")
		}
		if serviceAccountNamespace != namespacePlaceholder {
			return errors.New("serviceaccount namespace must be the {{namespace}} placeholder")
		}
		if err := validateDNSSubdomain(serviceAccountName, "serviceaccount name"); err != nil {
			return err
		}
		return nil
	default:
		return fmt.Errorf("unsupported kubectl command %q %q", positionals[0], positionals[1])
	}
}

func validatePolicyRuleVerbs(value string) error {
	seen := make(map[string]struct{})
	for _, verb := range strings.Split(value, ",") {
		if verb == "" {
			return errors.New("verb list contains an empty entry")
		}
		if verb == "*" {
			return errors.New("wildcard verb is not supported")
		}
		if !isStandardPolicyVerb(verb) {
			return fmt.Errorf("verb %q is not a standard resource verb", verb)
		}
		if _, duplicate := seen[verb]; duplicate {
			return fmt.Errorf("duplicate verb %q", verb)
		}
		seen[verb] = struct{}{}
	}
	return nil
}

// isStandardPolicyVerb and isCoreResourceName are intentionally static,
// cluster-independent syntax allowlists. The core-group list is a curated
// subset; non-core resources require the explicit resource.group form.
func isStandardPolicyVerb(verb string) bool {
	switch verb {
	case "get", "delete", "list", "create", "update", "patch", "watch", "proxy", "deletecollection", "use", "bind", "escalate", "impersonate":
		return true
	default:
		return false
	}
}

func validatePolicyRuleResources(value string) error {
	seen := make(map[string]struct{})
	for _, entry := range strings.Split(value, ",") {
		if entry == "" {
			return errors.New("resource list contains an empty entry")
		}
		if entry == "*" {
			return errors.New("wildcard resource is not supported")
		}
		resource, group, hasGroup := strings.Cut(entry, ".")
		if err := validateDNSSubdomain(resource, "resource"); err != nil {
			return err
		}
		if hasGroup {
			if err := validateDNSSubdomain(group, "resource group"); err != nil {
				return err
			}
		} else if !isCoreResourceName(resource) {
			return fmt.Errorf("resource %q must include its API group", entry)
		}
		if _, duplicate := seen[entry]; duplicate {
			return fmt.Errorf("duplicate resource %q", entry)
		}
		seen[entry] = struct{}{}
	}
	return nil
}

func isCoreResourceName(name string) bool {
	switch name {
	case "pods", "services", "configmaps", "secrets", "namespaces", "serviceaccounts",
		"persistentvolumes", "persistentvolumeclaims", "nodes", "events", "endpoints":
		return true
	default:
		return false
	}
}

func requireAllowedFlags(flags map[string]string, allowed ...string) error {
	allowset := make(map[string]struct{}, len(allowed))
	for _, name := range allowed {
		allowset[name] = struct{}{}
	}
	for name := range flags {
		if _, ok := allowset[name]; !ok {
			return fmt.Errorf("unsupported flag %q for this command", name)
		}
	}
	return nil
}

func validateDNSSubdomain(value, label string) error {
	if value == "" || len(value) > 253 || !dnsSubdomainExpr.MatchString(value) {
		return fmt.Errorf("%s %q is invalid", label, value)
	}
	for _, part := range strings.Split(value, ".") {
		if len(part) > 63 {
			return fmt.Errorf("%s %q is invalid", label, value)
		}
	}
	return nil
}

func validateImage(value string) error {
	if value == "" || len(value) > 512 || !imageExpr.MatchString(value) {
		return fmt.Errorf("image %q is invalid", value)
	}
	return nil
}

func parseBoundedInt(value string, minValue, maxValue int, label string) (int, error) {
	if value == "" {
		return 0, fmt.Errorf("%s must be an integer", label)
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return 0, fmt.Errorf("%s must be a non-negative integer", label)
		}
	}
	parsed, err := strconv.Atoi(value)
	if err != nil || parsed < minValue || parsed > maxValue {
		return 0, fmt.Errorf("%s must be between %d and %d", label, minValue, maxValue)
	}
	return parsed, nil
}

func parseServiceTargetPort(value string) (int, error) {
	if parsed, err := parseBoundedInt(value, 1, 65535, "target-port"); err == nil {
		return parsed, nil
	}
	if len(value) > 15 || !servicePortNameExp.MatchString(value) {
		return 0, fmt.Errorf("target-port %q is invalid", value)
	}
	return 0, nil
}

func tokenizeCommandLine(line string) ([]string, error) {
	tokens := make([]string, 0, 8)
	var current strings.Builder
	inToken := false
	finishToken := func() error {
		if !inToken {
			return nil
		}
		token := current.String()
		if token == "" {
			return errors.New("empty quoted token is not supported")
		}
		tokens = append(tokens, token)
		current.Reset()
		inToken = false
		return nil
	}

	for index := 0; index < len(line); {
		r, size := utf8.DecodeRuneInString(line[index:])
		if r == utf8.RuneError && size == 1 {
			return nil, errors.New("command contains invalid UTF-8")
		}
		if r < 0x20 || r == 0x7f {
			return nil, errors.New("command contains a control character")
		}
		if r == ' ' {
			if err := finishToken(); err != nil {
				return nil, err
			}
			index += size
			continue
		}
		if r == '\'' {
			if inToken {
				if !strings.HasSuffix(current.String(), "=") {
					return nil, errors.New("ambiguous quoting in command")
				}
			}
			index += size
			start := index
			closed := false
			for index < len(line) {
				qr, qsize := utf8.DecodeRuneInString(line[index:])
				if qr == utf8.RuneError && qsize == 1 {
					return nil, errors.New("command contains invalid UTF-8")
				}
				if qr < 0x20 || qr == 0x7f {
					return nil, errors.New("command contains a control character")
				}
				if qr == '\'' {
					closed = true
					index += qsize
					break
				}
				if !isSafeQuotedRune(qr) {
					return nil, fmt.Errorf("unsupported character %q in quoted value", qr)
				}
				index += qsize
			}
			if !closed {
				return nil, errors.New("unterminated single-quoted value")
			}
			content := line[start : index-1]
			if content == "" {
				return nil, errors.New("empty quoted value is not supported")
			}
			if strings.Contains(content, namespacePlaceholder) {
				return nil, errors.New("namespace placeholder must be the namespace flag value")
			}
			if index < len(line) {
				next, _ := utf8.DecodeRuneInString(line[index:])
				if next != ' ' {
					return nil, errors.New("ambiguous quoting in command")
				}
			}
			if !inToken {
				inToken = true
			}
			current.WriteString(content)
			continue
		}
		if r == '"' {
			return nil, errors.New("double quotes are not supported")
		}
		if r == '\\' {
			return nil, errors.New("escapes are not supported")
		}
		if strings.HasPrefix(line[index:], namespacePlaceholder) {
			inToken = true
			current.WriteString(namespacePlaceholder)
			index += len(namespacePlaceholder)
			continue
		}
		if !isSafeUnquotedRune(r) {
			return nil, fmt.Errorf("unsupported shell character %q in command", r)
		}
		inToken = true
		current.WriteRune(r)
		index += size
	}
	if err := finishToken(); err != nil {
		return nil, err
	}
	if len(tokens) == 0 {
		return nil, errors.New("command is empty")
	}
	return tokens, nil
}

func isSafeQuotedRune(r rune) bool {
	if unicode.IsLetter(r) || unicode.IsDigit(r) {
		return true
	}
	switch r {
	case ' ', '{', '}', '[', ']', '"', ':', ',', '/', '.', '_', '-', '=', '@', '+', '~':
		return true
	default:
		return false
	}
}

func isSafeUnquotedRune(r rune) bool {
	if unicode.IsLetter(r) || unicode.IsDigit(r) {
		return true
	}
	switch r {
	case '_', '-', '.', '/', ':', '=', ',', '@', '+':
		return true
	default:
		return false
	}
}

func validateJSONPatch(patch, namespace, resource string) error {
	trimmed := strings.TrimSpace(patch)
	if trimmed == "" {
		return errors.New("JSON patch is empty")
	}
	decoder := json.NewDecoder(strings.NewReader(trimmed))
	decoder.UseNumber()
	token, err := decoder.Token()
	if err != nil {
		return errors.New("JSON patch is invalid")
	}
	delim, ok := token.(json.Delim)
	if !ok || delim != '[' {
		return errors.New("JSON patch must be an array")
	}
	count := 0
	for decoder.More() {
		count++
		if count > 32 {
			return errors.New("JSON patch has too many operations")
		}
		fields, err := decodePatchObject(decoder)
		if err != nil {
			return err
		}
		if err := validatePatchObject(fields, namespace, resource); err != nil {
			return err
		}
	}
	token, err = decoder.Token()
	if err != nil {
		return errors.New("JSON patch is invalid")
	}
	if delim, ok := token.(json.Delim); !ok || delim != ']' {
		return errors.New("JSON patch must be an array of objects")
	}
	if err := ensureJSONEOF(decoder); err != nil {
		return errors.New("JSON patch has trailing content")
	}
	if count == 0 {
		return errors.New("JSON patch must contain at least one operation")
	}
	return nil
}

func decodePatchObject(decoder *json.Decoder) (map[string]json.RawMessage, error) {
	token, err := decoder.Token()
	if err != nil {
		return nil, errors.New("JSON patch contains an invalid operation")
	}
	delim, ok := token.(json.Delim)
	if !ok || delim != '{' {
		return nil, errors.New("JSON patch operation must be an object")
	}
	fields := make(map[string]json.RawMessage, 3)
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return nil, errors.New("JSON patch operation key is invalid")
		}
		key, ok := keyToken.(string)
		if !ok {
			return nil, errors.New("JSON patch operation key must be a string")
		}
		switch key {
		case "op", "path", "value":
		default:
			return nil, fmt.Errorf("JSON patch member %q is unsupported", key)
		}
		if _, duplicate := fields[key]; duplicate {
			return nil, fmt.Errorf("JSON patch member %q is duplicated", key)
		}
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			return nil, errors.New("JSON patch operation value is invalid")
		}
		fields[key] = raw
	}
	token, err = decoder.Token()
	if err != nil {
		return nil, errors.New("JSON patch operation is invalid")
	}
	if delim, ok := token.(json.Delim); !ok || delim != '}' {
		return nil, errors.New("JSON patch operation must be an object")
	}
	return fields, nil
}

func ensureJSONEOF(decoder *json.Decoder) error {
	var extra any
	err := decoder.Decode(&extra)
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err == nil {
		return errors.New("trailing JSON value")
	}
	return err
}

type patchValueKind int

const (
	patchString patchValueKind = iota
	patchInteger
	patchEnum
	patchLabelValue
	patchContainerName
	patchImage
	patchLabelKey
)

type patchPathRule struct {
	kind       patchValueKind
	validate   func(string) error
	enum       []string
	requiredOp string
}

func validatePatchObject(fields map[string]json.RawMessage, namespace, resource string) error {
	opRaw, ok := fields["op"]
	if !ok {
		return errors.New("JSON patch operation requires op")
	}
	op, err := decodeJSONString(opRaw)
	if err != nil {
		return errors.New("JSON patch op must be a string")
	}
	if op != "replace" && op != "add" && op != "remove" {
		return fmt.Errorf("JSON patch op %q is unsupported", op)
	}
	pathRaw, ok := fields["path"]
	if !ok {
		return errors.New("JSON patch operation requires path")
	}
	path, err := decodeJSONString(pathRaw)
	if err != nil {
		return errors.New("JSON patch path must be a string")
	}
	rule, err := validatePatchPath(path, resource)
	if err != nil {
		return err
	}
	if rule.requiredOp != "" && op != rule.requiredOp {
		return fmt.Errorf("JSON patch op %q is unsupported for this path", op)
	}
	valueRaw, hasValue := fields["value"]
	if op == "remove" {
		if hasValue {
			return errors.New("JSON patch remove must not carry a value")
		}
		return nil
	}
	if !hasValue {
		return fmt.Errorf("JSON patch %s requires a value", op)
	}
	return validatePatchValue(rule, valueRaw, namespace)
}

func validatePatchPath(path, resource string) (patchPathRule, error) {
	if path == "" || !strings.HasPrefix(path, "/") {
		return patchPathRule{}, errors.New("JSON patch path must be a JSON pointer")
	}
	rawTokens := strings.Split(path[1:], "/")
	tokens := make([]string, len(rawTokens))
	for index, raw := range rawTokens {
		decoded, err := unescapeJSONPointerToken(raw)
		if err != nil || decoded == "" {
			return patchPathRule{}, errors.New("JSON patch path has an invalid pointer token")
		}
		tokens[index] = decoded
	}

	if resource == "service" {
		if len(tokens) == 3 && tokens[0] == "spec" && tokens[1] == "selector" {
			if errs := content.IsLabelKey(tokens[2]); len(errs) > 0 {
				return patchPathRule{}, fmt.Errorf("label key %q is invalid", tokens[2])
			}
			return patchPathRule{kind: patchLabelValue, requiredOp: "replace"}, nil
		}
		return patchPathRule{}, fmt.Errorf("JSON patch path %q is unsupported", path)
	}

	switch {
	case len(tokens) == 2 && tokens[0] == "spec" && tokens[1] == "replicas":
		return patchPathRule{kind: patchInteger, validate: func(value string) error {
			_, err := parseBoundedInt(value, 0, 1000000, "replicas")
			return err
		}}, nil
	case len(tokens) == 3 && tokens[0] == "metadata" && tokens[1] == "labels":
		if err := validateLabelKey(tokens[2]); err != nil {
			return patchPathRule{}, err
		}
		return patchPathRule{kind: patchLabelValue}, nil
	case len(tokens) == 4 && tokens[0] == "spec" && tokens[1] == "selector" && tokens[2] == "matchLabels":
		if err := validateLabelKey(tokens[3]); err != nil {
			return patchPathRule{}, err
		}
		return patchPathRule{kind: patchLabelValue}, nil
	case len(tokens) == 5 && tokens[0] == "spec" && tokens[1] == "template" && tokens[2] == "metadata" && tokens[3] == "labels":
		if err := validateLabelKey(tokens[4]); err != nil {
			return patchPathRule{}, err
		}
		return patchPathRule{kind: patchLabelValue}, nil
	case len(tokens) == 6 && tokens[0] == "spec" && tokens[1] == "template" && tokens[2] == "spec" && tokens[3] == "containers":
		if _, err := patchIndex(tokens[4]); err != nil {
			return patchPathRule{}, err
		}
		switch tokens[5] {
		case "name":
			return patchPathRule{kind: patchContainerName}, nil
		case "image":
			return patchPathRule{kind: patchImage}, nil
		case "imagePullPolicy":
			return patchPathRule{kind: patchEnum, enum: []string{"Always", "IfNotPresent", "Never"}}, nil
		default:
			return patchPathRule{}, fmt.Errorf("JSON patch container field %q is unsupported", tokens[5])
		}
	case len(tokens) == 8 && tokens[0] == "spec" && tokens[1] == "template" && tokens[2] == "spec" && tokens[3] == "containers" && tokens[5] == "ports":
		if _, err := patchIndex(tokens[4]); err != nil {
			return patchPathRule{}, err
		}
		if _, err := patchIndex(tokens[6]); err != nil {
			return patchPathRule{}, err
		}
		switch tokens[7] {
		case "containerPort":
			return patchPathRule{kind: patchInteger, validate: func(value string) error {
				_, err := parseBoundedInt(value, 1, 65535, "containerPort")
				return err
			}}, nil
		case "name":
			return patchPathRule{kind: patchString, validate: func(value string) error {
				if len(value) > 15 || !containerNameExpr.MatchString(value) {
					return fmt.Errorf("port name %q is invalid", value)
				}
				return nil
			}}, nil
		case "protocol":
			return patchPathRule{kind: patchEnum, enum: []string{"TCP", "UDP", "SCTP"}}, nil
		default:
			return patchPathRule{}, fmt.Errorf("JSON patch port field %q is unsupported", tokens[7])
		}
	default:
		return patchPathRule{}, fmt.Errorf("JSON patch path %q is unsupported", path)
	}
}

func unescapeJSONPointerToken(token string) (string, error) {
	var builder strings.Builder
	for index := 0; index < len(token); index++ {
		if token[index] != '~' {
			builder.WriteByte(token[index])
			continue
		}
		if index+1 >= len(token) {
			return "", errors.New("dangling escape")
		}
		index++
		switch token[index] {
		case '0':
			builder.WriteByte('~')
		case '1':
			builder.WriteByte('/')
		default:
			return "", errors.New("invalid escape")
		}
	}
	return builder.String(), nil
}

func patchIndex(token string) (int, error) {
	if token == "" {
		return 0, errors.New("JSON patch index is empty")
	}
	for _, r := range token {
		if r < '0' || r > '9' {
			return 0, fmt.Errorf("JSON patch index %q is invalid", token)
		}
	}
	value, err := strconv.Atoi(token)
	if err != nil || value > 1000 {
		return 0, fmt.Errorf("JSON patch index %q is invalid", token)
	}
	return value, nil
}

func validateLabelKey(key string) error {
	if key == "" || len(key) > 253 || !labelKeyExpr.MatchString(key) {
		return fmt.Errorf("label key %q is invalid", key)
	}
	return nil
}

func validatePatchValue(rule patchPathRule, raw json.RawMessage, namespace string) error {
	switch rule.kind {
	case patchInteger:
		var number json.Number
		decoder := json.NewDecoder(strings.NewReader(string(raw)))
		decoder.UseNumber()
		var value any
		if err := decoder.Decode(&value); err != nil {
			return errors.New("JSON patch value must be an integer")
		}
		number, ok := value.(json.Number)
		if !ok {
			return errors.New("JSON patch value must be an integer")
		}
		if strings.ContainsAny(number.String(), ".eE") {
			return errors.New("JSON patch value must be an integer")
		}
		if _, err := strconv.ParseInt(number.String(), 10, 64); err != nil {
			return errors.New("JSON patch value must be an integer")
		}
		if rule.validate != nil {
			return rule.validate(number.String())
		}
		return nil
	case patchString:
		value, err := decodeJSONString(raw)
		if err != nil {
			return errors.New("JSON patch value must be a string")
		}
		if strings.TrimSpace(value) == "" {
			return errors.New("JSON patch value must not be empty")
		}
		if strings.Contains(value, namespace) {
			return errors.New("JSON patch value must not reference the fixture namespace")
		}
		if rule.validate != nil {
			return rule.validate(value)
		}
		return nil
	case patchEnum:
		value, err := decodeJSONString(raw)
		if err != nil {
			return errors.New("JSON patch value must be a string")
		}
		for _, allowed := range rule.enum {
			if value == allowed {
				return nil
			}
		}
		return fmt.Errorf("JSON patch value %q is unsupported for this path", value)
	case patchLabelValue:
		value, err := decodeJSONString(raw)
		if err != nil {
			return errors.New("JSON patch value must be a string")
		}
		if value == "" || len(value) > 63 || !labelValueExpr.MatchString(value) {
			return fmt.Errorf("JSON patch label value %q is invalid", value)
		}
		if strings.Contains(value, namespace) {
			return errors.New("JSON patch value must not reference the fixture namespace")
		}
		return nil
	case patchContainerName:
		value, err := decodeJSONString(raw)
		if err != nil {
			return errors.New("JSON patch value must be a string")
		}
		if value == "" || len(value) > 63 || !containerNameExpr.MatchString(value) {
			return fmt.Errorf("JSON patch container name %q is invalid", value)
		}
		if strings.Contains(value, namespace) {
			return errors.New("JSON patch value must not reference the fixture namespace")
		}
		return nil
	case patchImage:
		value, err := decodeJSONString(raw)
		if err != nil {
			return errors.New("JSON patch value must be a string")
		}
		if err := validateImage(value); err != nil {
			return err
		}
		if strings.Contains(value, namespace) {
			return errors.New("JSON patch value must not reference the fixture namespace")
		}
		return nil
	default:
		return errors.New("JSON patch value path is unsupported")
	}
}

func decodeJSONString(raw json.RawMessage) (string, error) {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", err
	}
	return value, nil
}
