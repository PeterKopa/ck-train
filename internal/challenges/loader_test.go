package challenges

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestLoadDirRejectsEscapingPaths(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	challengeDir := filepath.Join(root, "bad")
	if err := os.MkdirAll(challengeDir, 0o750); err != nil {
		t.Fatalf("mkdir challenge dir: %v", err)
	}

	outsidePath := filepath.Join(root, "outside.md")
	if err := os.WriteFile(outsidePath, []byte("secret"), 0o600); err != nil {
		t.Fatalf("write outside file: %v", err)
	}

	challengeYAML := strings.TrimSpace(`
apiVersion: cktrain.dev/v1alpha1
kind: Challenge
metadata:
  id: bad
  title: Bad Challenge
spec:
  cluster: kind
  summary: summary
  instructions:
    - step
  setup:
    apply: []
  reset:
    delete: []
  hints:
    - title: Hint
      file: ../outside.md
  solution:
    file: ../outside.md
  checks:
    - id: exists
      type: resource_exists
      message: msg
      resource:
        apiVersion: v1
        kind: Namespace
        name: default
`) + "\n"

	if err := os.WriteFile(filepath.Join(challengeDir, "challenge.yaml"), []byte(challengeYAML), 0o600); err != nil {
		t.Fatalf("write challenge yaml: %v", err)
	}

	_, err := LoadDir(root)
	if err == nil || !strings.Contains(err.Error(), "escapes the challenge directory") {
		t.Fatalf("expected path escape validation error, got %v", err)
	}
}

func TestLoadDirRejectsDuplicateChallengeIDs(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeChallengeFixture(t, filepath.Join(root, "group-a", "duplicate"), "duplicate", "check-a")
	writeChallengeFixture(t, filepath.Join(root, "group-b", "duplicate"), "duplicate", "check-b")

	_, err := LoadDir(root)
	if err == nil || !strings.Contains(err.Error(), "duplicate challenge id") {
		t.Fatalf("expected duplicate challenge id error, got %v", err)
	}
}

func TestLoadDirRejectsDuplicateCheckIDs(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	challengeDir := filepath.Join(root, "dup-check")
	if err := os.MkdirAll(filepath.Join(challengeDir, "solution"), 0o750); err != nil {
		t.Fatalf("mkdir challenge dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(challengeDir, "solution", "solution.yaml"), []byte("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: default\n"), 0o600); err != nil {
		t.Fatalf("write solution: %v", err)
	}

	challengeYAML := strings.TrimSpace(`
apiVersion: cktrain.dev/v1alpha1
kind: Challenge
metadata:
  id: dup-check
  title: Duplicate Check IDs
spec:
  cluster: kind
  summary: summary
  instructions:
    - step
  setup:
    apply: []
  reset:
    delete: []
  hints: []
  solution:
    file: solution/solution.yaml
  checks:
    - id: same
      type: resource_exists
      message: first
      resource:
        apiVersion: v1
        kind: Namespace
        name: default
    - id: same
      type: resource_exists
      message: second
      resource:
        apiVersion: v1
        kind: Namespace
        name: kube-system
`) + "\n"

	if err := os.WriteFile(filepath.Join(challengeDir, "challenge.yaml"), []byte(challengeYAML), 0o600); err != nil {
		t.Fatalf("write challenge yaml: %v", err)
	}

	_, err := LoadDir(root)
	if err == nil || !strings.Contains(err.Error(), "duplicate check id") {
		t.Fatalf("expected duplicate check id error, got %v", err)
	}
}

func TestLoadDirRejectsUnsupportedCheckType(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	challengeDir := filepath.Join(root, "bad-type")
	if err := os.MkdirAll(filepath.Join(challengeDir, "solution"), 0o750); err != nil {
		t.Fatalf("mkdir challenge dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(challengeDir, "solution", "solution.yaml"), []byte("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: default\n"), 0o600); err != nil {
		t.Fatalf("write solution: %v", err)
	}

	challengeYAML := strings.TrimSpace(`
apiVersion: cktrain.dev/v1alpha1
kind: Challenge
metadata:
  id: bad-type
  title: Bad Type
spec:
  cluster: kind
  summary: summary
  instructions:
    - step
  setup:
    apply: []
  reset:
    delete: []
  hints: []
  solution:
    file: solution/solution.yaml
  checks:
    - id: unknown
      type: totally_unknown
      message: msg
      resource:
        apiVersion: v1
        kind: Namespace
        name: default
`) + "\n"

	if err := os.WriteFile(filepath.Join(challengeDir, "challenge.yaml"), []byte(challengeYAML), 0o600); err != nil {
		t.Fatalf("write challenge yaml: %v", err)
	}

	_, err := LoadDir(root)
	if err == nil || !strings.Contains(err.Error(), "unsupported type") {
		t.Fatalf("expected unsupported type error, got %v", err)
	}
}

func TestLoadDirRejectsMissingTypeSpecificFields(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		checkBlock string
		want       string
	}{
		{
			name: "resource exists missing message",
			checkBlock: `
    - id: missing-message
      type: resource_exists
      resource:
        apiVersion: v1
        kind: Namespace
        name: default
`,
			want: "message is required",
		},
		{
			name: "resource exists whitespace message",
			checkBlock: `
    - id: whitespace-message
      type: resource_exists
      message: "   "
      resource:
        apiVersion: v1
        kind: Namespace
        name: default
`,
			want: "message is required",
		},
		{
			name: "field equals missing field",
			checkBlock: `
    - id: missing-field
      type: field_equals
      message: msg
      resource:
        apiVersion: v1
        kind: Namespace
        name: default
      value: default
`,
			want: "field is required",
		},
		{
			name: "container image missing container",
			checkBlock: `
    - id: missing-container
      type: container_image
      message: msg
      resource:
        apiVersion: apps/v1
        kind: Deployment
        namespace: default
        name: web
      value: nginx:1.27
`,
			want: "container is required",
		},
		{
			name: "deployment available missing minAvailable",
			checkBlock: `
    - id: missing-min
      type: deployment_available
      message: msg
      resource:
        apiVersion: apps/v1
        kind: Deployment
        namespace: default
        name: web
`,
			want: "minAvailable must be > 0",
		},
		{
			name: "service port missing port",
			checkBlock: `
    - id: missing-port
      type: service_port
      message: msg
      resource:
        apiVersion: v1
        kind: Service
        namespace: default
        name: web
`,
			want: "port must be > 0",
		},
		{
			name: "configmap key exists missing key",
			checkBlock: `
    - id: cm-missing-key
      type: configmap_key_exists
      message: msg
      resource:
        apiVersion: v1
        kind: ConfigMap
        namespace: default
        name: app-config
`,
			want: "check cm-missing-key: key is required for configmap_key_exists",
		},
		{
			name: "configmap key exists empty key",
			checkBlock: `
    - id: cm-empty-key
      type: configmap_key_exists
      message: msg
      resource:
        apiVersion: v1
        kind: ConfigMap
        namespace: default
        name: app-config
      key: ""
`,
			want: "check cm-empty-key: key is required for configmap_key_exists",
		},
		{
			name: "configmap key exists whitespace key",
			checkBlock: `
    - id: cm-whitespace-key
      type: configmap_key_exists
      message: msg
      resource:
        apiVersion: v1
        kind: ConfigMap
        namespace: default
        name: app-config
      key: "   "
`,
			want: "check cm-whitespace-key: key is required for configmap_key_exists",
		},
		{
			name: "secret key exists missing key",
			checkBlock: `
    - id: secret-missing-key
      type: secret_key_exists
      message: msg
      resource:
        apiVersion: v1
        kind: Secret
        namespace: default
        name: app-secret
`,
			want: "check secret-missing-key: key is required for secret_key_exists",
		},
		{
			name: "secret key exists empty key",
			checkBlock: `
    - id: secret-empty-key
      type: secret_key_exists
      message: msg
      resource:
        apiVersion: v1
        kind: Secret
        namespace: default
        name: app-secret
      key: ""
`,
			want: "check secret-empty-key: key is required for secret_key_exists",
		},
		{
			name: "secret key exists whitespace key",
			checkBlock: `
    - id: secret-whitespace-key
      type: secret_key_exists
      message: msg
      resource:
        apiVersion: v1
        kind: Secret
        namespace: default
        name: app-secret
      key: "   "
`,
			want: "check secret-whitespace-key: key is required for secret_key_exists",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			challengeDir := filepath.Join(root, "invalid-check")
			if err := os.MkdirAll(filepath.Join(challengeDir, "solution"), 0o750); err != nil {
				t.Fatalf("mkdir challenge dir: %v", err)
			}
			if err := os.WriteFile(filepath.Join(challengeDir, "solution", "solution.yaml"), []byte("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: default\n"), 0o600); err != nil {
				t.Fatalf("write solution: %v", err)
			}

			challengeYAML := strings.TrimSpace(`
apiVersion: cktrain.dev/v1alpha1
kind: Challenge
metadata:
  id: invalid-check
  title: Invalid Check
spec:
  cluster: kind
  summary: summary
  instructions:
    - step
  setup:
    apply: []
  reset:
    delete: []
  hints: []
  solution:
    file: solution/solution.yaml
  checks:
`+tt.checkBlock) + "\n"

			if err := os.WriteFile(filepath.Join(challengeDir, "challenge.yaml"), []byte(challengeYAML), 0o600); err != nil {
				t.Fatalf("write challenge yaml: %v", err)
			}

			_, err := LoadDir(root)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("expected error containing %q, got %v", tt.want, err)
			}
		})
	}
}

func TestLoadDirKeyPresenceChecks(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	challengeDir := filepath.Join(root, "key-presence")
	if err := os.MkdirAll(filepath.Join(challengeDir, "solution"), 0o750); err != nil {
		t.Fatalf("mkdir challenge dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(challengeDir, "solution", "solution.yaml"), []byte("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: default\n"), 0o600); err != nil {
		t.Fatalf("write solution: %v", err)
	}

	challengeYAML := strings.TrimSpace(`
apiVersion: cktrain.dev/v1alpha1
kind: Challenge
metadata:
  id: key-presence
  title: Key Presence
spec:
  cluster: kind
  summary: summary
  instructions:
    - step
  setup:
    apply: []
  reset:
    delete: []
  hints: []
  solution:
    file: solution/solution.yaml
  checks:
    - id: cm-key
      type: configmap_key_exists
      message: msg
      resource:
        apiVersion: v1
        kind: ConfigMap
        namespace: default
        name: app-config
      key: app.conf
    - id: secret-key
      type: secret_key_exists
      message: msg
      resource:
        apiVersion: v1
        kind: Secret
        namespace: default
        name: app-secret
      key: app.conf
    - id: secret-key-literal
      type: secret_key_exists
      message: msg
      resource:
        apiVersion: v1
        kind: Secret
        namespace: default
        name: app-secret
      key: " app.conf "
`) + "\n"

	if err := os.WriteFile(filepath.Join(challengeDir, "challenge.yaml"), []byte(challengeYAML), 0o600); err != nil {
		t.Fatalf("write challenge yaml: %v", err)
	}

	registry, err := LoadDir(root)
	if err != nil {
		t.Fatalf("load challenge: %v", err)
	}
	challenge, ok := registry.Get("key-presence")
	if !ok {
		t.Fatal("expected challenge to be loaded")
	}
	want := []struct {
		id  string
		typ string
		key string
	}{
		{id: "cm-key", typ: "configmap_key_exists", key: "app.conf"},
		{id: "secret-key", typ: "secret_key_exists", key: "app.conf"},
		{id: "secret-key-literal", typ: "secret_key_exists", key: " app.conf "},
	}
	if len(challenge.Spec.Checks) != len(want) {
		t.Fatalf("expected %d checks, got %d", len(want), len(challenge.Spec.Checks))
	}
	for i, check := range challenge.Spec.Checks {
		if check.ID != want[i].id || check.Type != want[i].typ || check.Key != want[i].key {
			t.Fatalf("check %d: expected (%q, %q, %q), got (%q, %q, %q)", i, want[i].id, want[i].typ, want[i].key, check.ID, check.Type, check.Key)
		}
	}
}

func TestLoadDirPodReady(t *testing.T) {
	t.Parallel()

	originalBlock := `    - id: c1
      type: resource_exists
      message: msg
      resource:
        apiVersion: v1
        kind: Namespace
        name: default
`

	tests := []struct {
		name         string
		check        string
		wantErr      string
		wantResource ResourceRef
	}{
		{
			name: "valid pod_ready with namespace",
			check: `    - id: c1
      type: pod_ready
      message: msg
      resource:
        apiVersion: v1
        kind: Pod
        namespace: exam-basic
        name: web
`,
			wantResource: ResourceRef{APIVersion: "v1", Kind: "Pod", Namespace: "exam-basic", Name: "web"},
		},
		{
			name: "omitted namespace accepted",
			check: `    - id: c1
      type: pod_ready
      message: msg
      resource:
        apiVersion: v1
        kind: Pod
        name: web
`,
			wantResource: ResourceRef{APIVersion: "v1", Kind: "Pod", Name: "web"},
		},
		{
			name: "wrong kind accepted",
			check: `    - id: c1
      type: pod_ready
      message: msg
      resource:
        apiVersion: v1
        kind: ConfigMap
        namespace: exam-basic
        name: web
`,
			wantResource: ResourceRef{APIVersion: "v1", Kind: "ConfigMap", Namespace: "exam-basic", Name: "web"},
		},
		{
			name: "wrong apiVersion accepted",
			check: `    - id: c1
      type: pod_ready
      message: msg
      resource:
        apiVersion: apps/v1
        kind: Pod
        namespace: exam-basic
        name: web
`,
			wantResource: ResourceRef{APIVersion: "apps/v1", Kind: "Pod", Namespace: "exam-basic", Name: "web"},
		},
		{
			name: "missing resource apiVersion rejected",
			check: `    - id: c1
      type: pod_ready
      message: msg
      resource:
        kind: Pod
        namespace: exam-basic
        name: web
`,
			wantErr: "check c1: resource apiVersion is required",
		},
		{
			name: "missing resource kind rejected",
			check: `    - id: c1
      type: pod_ready
      message: msg
      resource:
        apiVersion: v1
        namespace: exam-basic
        name: web
`,
			wantErr: "check c1: resource kind and name are required",
		},
		{
			name: "missing resource name rejected",
			check: `    - id: c1
      type: pod_ready
      message: msg
      resource:
        apiVersion: v1
        kind: Pod
        namespace: exam-basic
`,
			wantErr: "check c1: resource kind and name are required",
		},
		{
			name: "whitespace message rejected",
			check: `    - id: c1
      type: pod_ready
      message: "   "
      resource:
        apiVersion: v1
        kind: Pod
        namespace: exam-basic
        name: web
`,
			wantErr: "check c1: message is required",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			dir := filepath.Join(root, "pod-ready")
			writeChallengeFixture(t, dir, "pod-ready", "c1")
			path := filepath.Join(dir, "challenge.yaml")
			data, err := os.ReadFile(path) //nolint:gosec // path is a test-controlled temp file.
			if err != nil {
				t.Fatalf("read challenge fixture: %v", err)
			}
			if !strings.Contains(string(data), originalBlock) {
				t.Fatal("challenge fixture is missing the expected resource_exists check block")
			}
			modified := strings.Replace(string(data), originalBlock, tc.check, 1)
			if err := os.WriteFile(path, []byte(modified), 0o600); err != nil { //nolint:gosec // path is a test-controlled temp file.
				t.Fatalf("write challenge yaml: %v", err)
			}

			registry, err := LoadDir(root)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("load challenge: %v", err)
			}
			challenge, ok := registry.Get("pod-ready")
			if !ok {
				t.Fatal("expected challenge to be loaded")
			}
			if len(challenge.Spec.Checks) != 1 {
				t.Fatalf("expected 1 check, got %d", len(challenge.Spec.Checks))
			}
			check := challenge.Spec.Checks[0]
			if check.ID != "c1" || check.Type != "pod_ready" || check.Message != "msg" {
				t.Fatalf("expected (c1, pod_ready, msg), got (%q, %q, %q)", check.ID, check.Type, check.Message)
			}
			if check.Resource != tc.wantResource {
				t.Fatalf("expected resource %+v, got %+v", tc.wantResource, check.Resource)
			}
		})
	}
}

func TestLoadDirServiceSelectorMatches(t *testing.T) {
	t.Parallel()

	const originalBlock = `    - id: c1
      type: resource_exists
      message: msg
      resource:
        apiVersion: v1
        kind: Namespace
        name: default
`

	tests := []struct {
		name         string
		check        string
		wantErr      string
		wantLabels   map[string]string
		wantResource ResourceRef
	}{
		{
			name: "valid labels",
			check: `    - id: c1
      type: service_selector_matches
      message: msg
      resource:
        apiVersion: v1
        kind: Service
        namespace: exam-basic
        name: web
      labels: {app: web}
`,
			wantLabels:   map[string]string{"app": "web"},
			wantResource: ResourceRef{APIVersion: "v1", Kind: "Service", Namespace: "exam-basic", Name: "web"},
		},
		{
			name: "valid multi-key labels including qualified key",
			check: `    - id: c1
      type: service_selector_matches
      message: msg
      resource:
        apiVersion: v1
        kind: Service
        namespace: exam-basic
        name: web
      labels:
        app: web
        "app.kubernetes.io/name": web
`,
			wantLabels:   map[string]string{"app": "web", "app.kubernetes.io/name": "web"},
			wantResource: ResourceRef{APIVersion: "v1", Kind: "Service", Namespace: "exam-basic", Name: "web"},
		},
		{
			name: "omitted labels rejected",
			check: `    - id: c1
      type: service_selector_matches
      message: msg
      resource:
        apiVersion: v1
        kind: Service
        namespace: exam-basic
        name: web
`,
			wantErr: "check c1: labels must not be empty for service_selector_matches",
		},
		{
			name: "null labels rejected",
			check: `    - id: c1
      type: service_selector_matches
      message: msg
      resource:
        apiVersion: v1
        kind: Service
        namespace: exam-basic
        name: web
      labels: null
`,
			wantErr: "check c1: labels must not be empty for service_selector_matches",
		},
		{
			name: "empty labels rejected",
			check: `    - id: c1
      type: service_selector_matches
      message: msg
      resource:
        apiVersion: v1
        kind: Service
        namespace: exam-basic
        name: web
      labels: {}
`,
			wantErr: "check c1: labels must not be empty for service_selector_matches",
		},
		{
			name: "non-map labels rejected by YAML decode",
			check: `    - id: c1
      type: service_selector_matches
      message: msg
      resource:
        apiVersion: v1
        kind: Service
        namespace: exam-basic
        name: web
      labels: app
`,
			wantErr: "cannot construct !!str `app` into map[string]string",
		},
		{
			name: "missing resource apiVersion rejected",
			check: `    - id: c1
      type: service_selector_matches
      message: msg
      resource:
        kind: Service
        namespace: exam-basic
        name: web
      labels: {app: web}
`,
			wantErr: "check c1: resource apiVersion is required",
		},
		{
			name: "missing resource kind rejected",
			check: `    - id: c1
      type: service_selector_matches
      message: msg
      resource:
        apiVersion: v1
        namespace: exam-basic
        name: web
      labels: {app: web}
`,
			wantErr: "check c1: resource kind and name are required",
		},
		{
			name: "missing resource name rejected",
			check: `    - id: c1
      type: service_selector_matches
      message: msg
      resource:
        apiVersion: v1
        kind: Service
        namespace: exam-basic
      labels: {app: web}
`,
			wantErr: "check c1: resource kind and name are required",
		},
		{
			name: "wrong kind rejected",
			check: `    - id: c1
      type: service_selector_matches
      message: msg
      resource:
        apiVersion: v1
        kind: ConfigMap
        namespace: exam-basic
        name: web
      labels: {app: web}
`,
			wantErr: "check c1: service_selector_matches requires resource v1/Service, got v1/ConfigMap",
		},
		{
			name: "wrong apiVersion rejected",
			check: `    - id: c1
      type: service_selector_matches
      message: msg
      resource:
        apiVersion: apps/v1
        kind: Service
        namespace: exam-basic
        name: web
      labels: {app: web}
`,
			wantErr: "check c1: service_selector_matches requires resource v1/Service, got apps/v1/Service",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			dir := filepath.Join(root, "selector-matches")
			writeChallengeFixture(t, dir, "selector-matches", "c1")
			path := filepath.Join(dir, "challenge.yaml")
			data, err := os.ReadFile(path) //nolint:gosec // path is a test-controlled temp file.
			if err != nil {
				t.Fatalf("read challenge fixture: %v", err)
			}
			if !strings.Contains(string(data), originalBlock) {
				t.Fatal("challenge fixture is missing the expected resource_exists check block")
			}
			modified := strings.Replace(string(data), originalBlock, tc.check, 1)
			if err := os.WriteFile(path, []byte(modified), 0o600); err != nil { //nolint:gosec // path is a test-controlled temp file.
				t.Fatalf("write challenge yaml: %v", err)
			}

			registry, err := LoadDir(root)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
				}
				if tc.name == "non-map labels rejected by YAML decode" && !strings.Contains(err.Error(), "challenge.yaml") {
					t.Fatalf("expected YAML decode error to include challenge.yaml, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("load challenge: %v", err)
			}
			challenge, ok := registry.Get("selector-matches")
			if !ok {
				t.Fatal("expected challenge to be loaded")
			}
			if len(challenge.Spec.Checks) != 1 {
				t.Fatalf("expected 1 check, got %d", len(challenge.Spec.Checks))
			}
			check := challenge.Spec.Checks[0]
			if check.ID != "c1" || check.Type != "service_selector_matches" || check.Message != "msg" {
				t.Fatalf("expected (c1, service_selector_matches, msg), got (%q, %q, %q)", check.ID, check.Type, check.Message)
			}
			if check.Resource != tc.wantResource {
				t.Fatalf("expected resource %+v, got %+v", tc.wantResource, check.Resource)
			}
			if !reflect.DeepEqual(check.Labels, tc.wantLabels) {
				t.Fatalf("expected labels %+v, got %+v", tc.wantLabels, check.Labels)
			}
		})
	}
}

func TestLoadDirRBACCanI(t *testing.T) {
	t.Parallel()

	const challengeTemplate = `apiVersion: cktrain.dev/v1alpha1
kind: Challenge
metadata:
  id: rbac-can-i
  title: RBAC Can I
  titleI18n:
    de: RBAC Can I
    en: RBAC Can I
spec:
  cluster: kind
  summary: summary
  summaryI18n:
    de: Zusammenfassung
    en: Summary
  instructions:
    - step
  instructionsI18n:
    de: [Schritt]
    en: [Step]
  setup:
    apply: []
  reset:
    delete: []
  hints: []
  solution:
    file: solution/solution.yaml
  checks:
`

	tests := []struct {
		name         string
		check        string
		wantErr      string
		wantVerb     string
		wantSubject  *SubjectRef
		wantResource ResourceRef
		wantMessage  string
	}{
		{
			name: "service account namespaced target without resource name",
			check: `    - id: c1
      type: rbac_can_i
      messageI18n: {de: Meldung, en: The ci-runner ServiceAccount can list Pods in exam-rbac.}
      verb: list
      subject:
        kind: ServiceAccount
        name: ci-runner
        namespace: runners
      resource:
        apiVersion: v1
        kind: Pod
        namespace: exam-rbac
`,
			wantVerb:     "list",
			wantSubject:  &SubjectRef{Kind: "ServiceAccount", Name: "ci-runner", Namespace: "runners"},
			wantResource: ResourceRef{APIVersion: "v1", Kind: "Pod", Namespace: "exam-rbac"},
			wantMessage:  "The ci-runner ServiceAccount can list Pods in exam-rbac.",
		},
		{
			name: "user without subject namespace with named deployment target",
			check: `    - id: c1
      type: rbac_can_i
      messageI18n: {de: Meldung, en: The user alice can get Deployments in exam-rbac.}
      verb: get
      subject:
        kind: User
        name: alice
      resource:
        apiVersion: apps/v1
        kind: Deployment
        namespace: exam-rbac
        name: web
`,
			wantVerb:     "get",
			wantSubject:  &SubjectRef{Kind: "User", Name: "alice"},
			wantResource: ResourceRef{APIVersion: "apps/v1", Kind: "Deployment", Namespace: "exam-rbac", Name: "web"},
			wantMessage:  "The user alice can get Deployments in exam-rbac.",
		},
		{
			name: "group with empty subject namespace and cluster scoped target",
			check: `    - id: c1
      type: rbac_can_i
      messageI18n: {de: Meldung, en: The group exam-team can get Namespaces.}
      verb: get
      subject:
        kind: Group
        name: exam-team
        namespace: ""
      resource:
        apiVersion: v1
        kind: Namespace
        name: exam-rbac
`,
			wantVerb:     "get",
			wantSubject:  &SubjectRef{Kind: "Group", Name: "exam-team"},
			wantResource: ResourceRef{APIVersion: "v1", Kind: "Namespace", Name: "exam-rbac"},
			wantMessage:  "The group exam-team can get Namespaces.",
		},
		{
			name: "blank resource apiVersion rejected",
			check: `    - id: c1
      type: rbac_can_i
      messageI18n: {de: Meldung, en: Message}
      verb: list
      subject:
        kind: ServiceAccount
        name: ci-runner
        namespace: runners
      resource:
        kind: Pod
        namespace: exam-rbac
`,
			wantErr: "check c1: resource apiVersion is required",
		},
		{
			name: "whitespace resource apiVersion rejected",
			check: `    - id: c1
      type: rbac_can_i
      messageI18n: {de: Meldung, en: Message}
      verb: list
      subject:
        kind: ServiceAccount
        name: ci-runner
        namespace: runners
      resource:
        apiVersion: "   "
        kind: Pod
        namespace: exam-rbac
`,
			wantErr: "check c1: resource apiVersion is required",
		},
		{
			name: "blank resource kind rejected",
			check: `    - id: c1
      type: rbac_can_i
      messageI18n: {de: Meldung, en: Message}
      verb: list
      subject:
        kind: ServiceAccount
        name: ci-runner
        namespace: runners
      resource:
        apiVersion: v1
        namespace: exam-rbac
`,
			wantErr: "check c1: resource kind is required for rbac_can_i",
		},
		{
			name: "whitespace resource kind rejected",
			check: `    - id: c1
      type: rbac_can_i
      messageI18n: {de: Meldung, en: Message}
      verb: list
      subject:
        kind: ServiceAccount
        name: ci-runner
        namespace: runners
      resource:
        apiVersion: v1
        kind: "   "
        namespace: exam-rbac
`,
			wantErr: "check c1: resource kind is required for rbac_can_i",
		},
		{
			name: "missing verb rejected",
			check: `    - id: c1
      type: rbac_can_i
      messageI18n: {de: Meldung, en: Message}
      subject:
        kind: ServiceAccount
        name: ci-runner
        namespace: runners
      resource:
        apiVersion: v1
        kind: Pod
        namespace: exam-rbac
`,
			wantErr: "check c1: verb is required for rbac_can_i",
		},
		{
			name: "whitespace verb rejected",
			check: `    - id: c1
      type: rbac_can_i
      messageI18n: {de: Meldung, en: Message}
      verb: "   "
      subject:
        kind: ServiceAccount
        name: ci-runner
        namespace: runners
      resource:
        apiVersion: v1
        kind: Pod
        namespace: exam-rbac
`,
			wantErr: "check c1: verb is required for rbac_can_i",
		},
		{
			name: "missing subject rejected",
			check: `    - id: c1
      type: rbac_can_i
      messageI18n: {de: Meldung, en: Message}
      verb: list
      resource:
        apiVersion: v1
        kind: Pod
        namespace: exam-rbac
`,
			wantErr: "check c1: subject is required for rbac_can_i",
		},
		{
			name: "empty subject kind rejected",
			check: `    - id: c1
      type: rbac_can_i
      messageI18n: {de: Meldung, en: Message}
      verb: list
      subject:
        kind: ""
        name: ci-runner
        namespace: runners
      resource:
        apiVersion: v1
        kind: Pod
        namespace: exam-rbac
`,
			wantErr: `check c1: rbac_can_i requires subject.kind ServiceAccount, User, or Group, got ""`,
		},
		{
			name: "wrong case subject kind rejected",
			check: `    - id: c1
      type: rbac_can_i
      messageI18n: {de: Meldung, en: Message}
      verb: list
      subject:
        kind: serviceaccount
        name: ci-runner
        namespace: runners
      resource:
        apiVersion: v1
        kind: Pod
        namespace: exam-rbac
`,
			wantErr: `check c1: rbac_can_i requires subject.kind ServiceAccount, User, or Group, got "serviceaccount"`,
		},
		{
			name: "unsupported subject kind rejected",
			check: `    - id: c1
      type: rbac_can_i
      messageI18n: {de: Meldung, en: Message}
      verb: list
      subject:
        kind: GroupAdmin
        name: exam-team
      resource:
        apiVersion: v1
        kind: Pod
        namespace: exam-rbac
`,
			wantErr: `check c1: rbac_can_i requires subject.kind ServiceAccount, User, or Group, got "GroupAdmin"`,
		},
		{
			name: "blank subject name rejected",
			check: `    - id: c1
      type: rbac_can_i
      messageI18n: {de: Meldung, en: Message}
      verb: list
      subject:
        kind: ServiceAccount
        name: ""
        namespace: runners
      resource:
        apiVersion: v1
        kind: Pod
        namespace: exam-rbac
`,
			wantErr: "check c1: subject.name is required for rbac_can_i",
		},
		{
			name: "whitespace subject name rejected",
			check: `    - id: c1
      type: rbac_can_i
      messageI18n: {de: Meldung, en: Message}
      verb: list
      subject:
        kind: ServiceAccount
        name: "   "
        namespace: runners
      resource:
        apiVersion: v1
        kind: Pod
        namespace: exam-rbac
`,
			wantErr: "check c1: subject.name is required for rbac_can_i",
		},
		{
			name: "missing service account namespace rejected",
			check: `    - id: c1
      type: rbac_can_i
      messageI18n: {de: Meldung, en: Message}
      verb: list
      subject:
        kind: ServiceAccount
        name: ci-runner
      resource:
        apiVersion: v1
        kind: Pod
        namespace: exam-rbac
`,
			wantErr: "check c1: subject.namespace is required for rbac_can_i ServiceAccount",
		},
		{
			name: "whitespace service account namespace rejected",
			check: `    - id: c1
      type: rbac_can_i
      messageI18n: {de: Meldung, en: Message}
      verb: list
      subject:
        kind: ServiceAccount
        name: ci-runner
        namespace: "   "
      resource:
        apiVersion: v1
        kind: Pod
        namespace: exam-rbac
`,
			wantErr: "check c1: subject.namespace is required for rbac_can_i ServiceAccount",
		},
		{
			name: "populated user namespace rejected",
			check: `    - id: c1
      type: rbac_can_i
      messageI18n: {de: Meldung, en: Message}
      verb: get
      subject:
        kind: User
        name: alice
        namespace: exam-rbac
      resource:
        apiVersion: apps/v1
        kind: Deployment
        namespace: exam-rbac
        name: web
`,
			wantErr: "check c1: subject.namespace must be empty for rbac_can_i User",
		},
		{
			name: "whitespace user namespace accepted",
			check: `    - id: c1
      type: rbac_can_i
      messageI18n: {de: Meldung, en: The user alice can get Deployments in exam-rbac.}
      verb: get
      subject:
        kind: User
        name: alice
        namespace: "   "
      resource:
        apiVersion: apps/v1
        kind: Deployment
        namespace: exam-rbac
        name: web
`,
			wantVerb:     "get",
			wantSubject:  &SubjectRef{Kind: "User", Name: "alice", Namespace: "   "},
			wantResource: ResourceRef{APIVersion: "apps/v1", Kind: "Deployment", Namespace: "exam-rbac", Name: "web"},
			wantMessage:  "The user alice can get Deployments in exam-rbac.",
		},
		{
			name: "populated group namespace rejected",
			check: `    - id: c1
      type: rbac_can_i
      messageI18n: {de: Meldung, en: Message}
      verb: get
      subject:
        kind: Group
        name: exam-team
        namespace: exam-rbac
      resource:
        apiVersion: v1
        kind: Namespace
        name: exam-rbac
`,
			wantErr: "check c1: subject.namespace must be empty for rbac_can_i Group",
		},
		{
			name: "whitespace group namespace accepted",
			check: `    - id: c1
      type: rbac_can_i
      messageI18n: {de: Meldung, en: The group exam-team can get Namespaces.}
      verb: get
      subject:
        kind: Group
        name: exam-team
        namespace: "   "
      resource:
        apiVersion: v1
        kind: Namespace
        name: exam-rbac
`,
			wantVerb:     "get",
			wantSubject:  &SubjectRef{Kind: "Group", Name: "exam-team", Namespace: "   "},
			wantResource: ResourceRef{APIVersion: "v1", Kind: "Namespace", Name: "exam-rbac"},
			wantMessage:  "The group exam-team can get Namespaces.",
		},
		{
			name: "other check type missing resource name rejected",
			check: `    - id: c1
      type: resource_exists
      messageI18n: {de: Meldung, en: Message}
      resource:
        apiVersion: v1
        kind: Namespace
`,
			wantErr: "check c1: resource kind and name are required",
		},
		{
			name: "unknown type rejected",
			check: `    - id: c1
      type: totally_unknown
      messageI18n: {de: Meldung, en: Message}
      resource:
        apiVersion: v1
        kind: Namespace
        name: default
`,
			wantErr: `check c1: unsupported type "totally_unknown"`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			dir := filepath.Join(root, "rbac-can-i")
			if err := os.MkdirAll(filepath.Join(dir, "solution"), 0o750); err != nil {
				t.Fatalf("mkdir challenge dir: %v", err)
			}
			if err := os.WriteFile(filepath.Join(dir, "solution", "solution.yaml"), []byte("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: default\n"), 0o600); err != nil {
				t.Fatalf("write solution: %v", err)
			}
			if err := os.WriteFile(filepath.Join(dir, "challenge.yaml"), []byte(challengeTemplate+tc.check), 0o600); err != nil {
				t.Fatalf("write challenge yaml: %v", err)
			}

			registry, err := LoadDir(root)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("load challenge: %v", err)
			}
			challenge, ok := registry.Get("rbac-can-i")
			if !ok {
				t.Fatal("expected challenge to be loaded")
			}
			if len(challenge.Spec.Checks) != 1 {
				t.Fatalf("expected 1 check, got %d", len(challenge.Spec.Checks))
			}
			check := challenge.Spec.Checks[0]
			if check.ID != "c1" || check.Type != "rbac_can_i" {
				t.Fatalf("expected (c1, rbac_can_i), got (%q, %q)", check.ID, check.Type)
			}
			if check.Verb != tc.wantVerb {
				t.Fatalf("expected verb %q, got %q", tc.wantVerb, check.Verb)
			}
			if check.Subject == nil || *check.Subject != *tc.wantSubject {
				t.Fatalf("expected subject %+v, got %+v", tc.wantSubject, check.Subject)
			}
			if check.Resource != tc.wantResource {
				t.Fatalf("expected resource %+v, got %+v", tc.wantResource, check.Resource)
			}
			if check.Message != tc.wantMessage || check.MessageI18n["en"] != tc.wantMessage {
				t.Fatalf("expected message %q, got %q (en %q)", tc.wantMessage, check.Message, check.MessageI18n["en"])
			}
		})
	}
}

func TestLoadDirValidatesSchemaIdentityFields(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		apiVersion  string
		kind        string
		cluster     string
		wantErrPart string
		wantValid   bool
	}{
		{name: "supported values", apiVersion: "cktrain.dev/v1alpha1", kind: "Challenge", cluster: "kind", wantValid: true},
		{name: "missing apiVersion", apiVersion: "", kind: "Challenge", cluster: "kind", wantErrPart: "apiVersion is required"},
		{name: "unsupported apiVersion", apiVersion: "ck-train/v1alpha1", kind: "Challenge", cluster: "kind", wantErrPart: "apiVersion"},
		{name: "missing kind", apiVersion: "cktrain.dev/v1alpha1", kind: "", cluster: "kind", wantErrPart: "kind is required"},
		{name: "unsupported kind", apiVersion: "cktrain.dev/v1alpha1", kind: "Task", cluster: "kind", wantErrPart: "kind"},
		{name: "missing spec.cluster", apiVersion: "cktrain.dev/v1alpha1", kind: "Challenge", cluster: "", wantErrPart: "spec.cluster is required"},
		{name: "unsupported spec.cluster", apiVersion: "cktrain.dev/v1alpha1", kind: "Challenge", cluster: "minikube", wantErrPart: "spec.cluster"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			dir := filepath.Join(root, "identity")
			if err := os.MkdirAll(filepath.Join(dir, "solution"), 0o750); err != nil {
				t.Fatalf("mkdir challenge dir: %v", err)
			}
			if err := os.WriteFile(filepath.Join(dir, "solution", "solution.yaml"), []byte("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: default\n"), 0o600); err != nil {
				t.Fatalf("write solution: %v", err)
			}

			challengeYAML := "apiVersion: " + tc.apiVersion + "\n" +
				"kind: " + tc.kind + "\n" +
				"metadata:\n  id: identity\n  title: Identity\n" +
				"spec:\n  cluster: " + tc.cluster + "\n" +
				"  summary: summary\n  instructions: [step]\n" +
				"  setup: {apply: []}\n  reset: {delete: []}\n  hints: []\n" +
				"  solution:\n    file: solution/solution.yaml\n" +
				"  checks:\n    - id: c1\n      type: resource_exists\n      message: msg\n" +
				"      resource:\n        apiVersion: v1\n        kind: Namespace\n        name: default\n"
			if err := os.WriteFile(filepath.Join(dir, "challenge.yaml"), []byte(challengeYAML), 0o600); err != nil {
				t.Fatalf("write challenge yaml: %v", err)
			}

			registry, err := LoadDir(root)
			if tc.wantValid {
				if err != nil {
					t.Fatalf("expected supported identity to pass, got %v", err)
				}
				if _, ok := registry.Get("identity"); !ok {
					t.Fatal("expected challenge to be loaded")
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErrPart) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErrPart, err)
			}
			if !strings.Contains(err.Error(), "unsupported") && !strings.Contains(err.Error(), "required") {
				t.Fatalf("expected field-specific validation error, got %v", err)
			}
		})
	}
}

func TestLoadDirLegacyValidationErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		content string
		want    string
	}{
		{
			name:    "missing title",
			content: strings.Replace(legacyYAML, "  title: Übung\n", "", 1),
			want:    "metadata.title is required",
		},
		{
			name:    "missing hint file",
			content: strings.Replace(legacyYAML, "      file: hint.md\n", "", 1),
			want:    "spec.hints[0].file: path must not be empty",
		},
		{
			name:    "nonexistent hint file",
			content: strings.Replace(legacyYAML, "      file: hint.md\n", "      file: missing.md\n", 1),
			want:    `spec.hints[0].file: resolve path "missing.md"`,
		},
		{
			name:    "missing check message",
			content: strings.Replace(legacyYAML, "      message: Vorhanden\n", "", 1),
			want:    "check exists: message is required",
		},
		{
			name: "missing title precedes missing hint file",
			content: strings.Replace(
				strings.Replace(legacyYAML, "  title: Übung\n", "", 1),
				"      file: hint.md\n", "", 1,
			),
			want: "metadata.title is required",
		},
		{
			name: "missing hint file precedes missing check message",
			content: strings.Replace(
				strings.Replace(legacyYAML, "      file: hint.md\n", "", 1),
				"      message: Vorhanden\n", "", 1,
			),
			want: "spec.hints[0].file",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := LoadDir(writeLocaleFixture(t, tc.content)); err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "challenge.yaml") {
				t.Fatalf("want %s in validation error, got %v", tc.want, err)
			}
		})
	}
}

func TestLoadDirLegacyHintFileContent(t *testing.T) {
	t.Parallel()
	root := writeLocaleFixture(t, legacyYAML)
	reg, err := LoadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	c, ok := reg.Get("demo")
	if !ok {
		t.Fatal("expected demo challenge")
	}
	if c.Spec.Hints[0].body != "" {
		t.Fatalf("legacy hint derived body = %q", c.Spec.Hints[0].body)
	}
	hint, body, err := c.HintContent(0)
	if err != nil {
		t.Fatal(err)
	}
	if body != "Prüfe zuerst den Namespace.\n" {
		t.Fatalf("hint body = %q", body)
	}
	if hint.Title != "Tipp" || hint.TextI18n["en"] != body {
		t.Fatalf("hint = %+v", hint)
	}
	const updated = "Updated hint body.\n"
	if err := os.WriteFile(filepath.Join(root, "demo", "hint.md"), []byte(updated), 0o600); err != nil {
		t.Fatal(err)
	}
	_, body, err = c.HintContent(0)
	if err != nil {
		t.Fatal(err)
	}
	if body != updated {
		t.Fatalf("hint body after file update = %q, want %q", body, updated)
	}
}

func TestLoadDirLegacyHintInvalidPath(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		file    string
		outside bool
		want    string
	}{
		{
			name: "absolute path",
			file: "/etc/passwd",
			want: `spec.hints[0].file: path "/etc/passwd" must be relative to the challenge directory`,
		},
		{
			name:    "escaping path",
			file:    "../outside.md",
			outside: true,
			want:    `spec.hints[0].file: path "../outside.md" escapes the challenge directory`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			content := strings.Replace(legacyYAML, "file: hint.md", "file: "+tc.file, 1)
			root := writeLocaleFixture(t, content)
			if tc.outside {
				if err := os.WriteFile(filepath.Join(root, "outside.md"), []byte("secret"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := LoadDir(root); err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "challenge.yaml") {
				t.Fatalf("want %s in validation error, got %v", tc.want, err)
			}
		})
	}
}

func TestLoadDirLegacyHintEmptyFile(t *testing.T) {
	t.Parallel()
	content := strings.Replace(legacyYAML, "      file: hint.md\n", "      file: ''\n", 1)
	if content == legacyYAML {
		t.Fatal("fixture missing hint file")
	}
	_, err := LoadDir(writeLocaleFixture(t, content))
	if err == nil || !strings.Contains(err.Error(), "spec.hints[0].file: path must not be empty") || !strings.Contains(err.Error(), "challenge.yaml") {
		t.Fatalf("want spec.hints[0].file: path must not be empty in validation error, got %v", err)
	}
}

func TestHintContentOutOfRange(t *testing.T) {
	t.Parallel()
	reg, err := LoadDir(writeLocaleFixture(t, legacyYAML))
	if err != nil {
		t.Fatal(err)
	}
	c, ok := reg.Get("demo")
	if !ok {
		t.Fatal("expected demo challenge")
	}
	for _, tc := range []struct {
		index int
		want  string
	}{
		{-1, "hint level -1 out of range"},
		{1, "hint level 1 out of range"},
	} {
		if _, _, err := c.HintContent(tc.index); err == nil || err.Error() != tc.want {
			t.Fatalf("index %d: got %v, want %s", tc.index, err, tc.want)
		}
	}
}

func TestLoadDirRejectsStrictYAMLDocuments(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		transform func(string) string
	}{
		{
			name:      "empty file",
			transform: func(string) string { return "" },
		},
		{
			name:      "second YAML document",
			transform: func(valid string) string { return valid + "---\napiVersion: v1\nkind: Namespace\n" },
		},
		{
			name:      "invalid trailing content after document end",
			transform: func(valid string) string { return valid + "...\n[unterminated\n" },
		},
		{
			name: "duplicate mapping key",
			transform: func(valid string) string {
				return strings.Replace(valid, "  title: Fixture\n", "  title: Fixture\n  title: Duplicate\n", 1)
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			dir := filepath.Join(root, "strict-yaml")
			writeChallengeFixture(t, dir, "strict-yaml", "c1")
			path := filepath.Join(dir, "challenge.yaml")
			valid, err := os.ReadFile(path) //nolint:gosec // path is a test-controlled temp file.
			if err != nil {
				t.Fatalf("read challenge fixture: %v", err)
			}
			if err := os.WriteFile(path, []byte(tc.transform(string(valid))), 0o600); err != nil {
				t.Fatalf("write challenge yaml: %v", err)
			}

			_, err = LoadDir(root)
			wantPrefix := "parse " + path + ": "
			if err == nil || !strings.HasPrefix(err.Error(), wantPrefix) {
				t.Fatalf("expected error starting with %q, got %v", wantPrefix, err)
			}
		})
	}
}

func TestLoadDirBundledChallenges(t *testing.T) {
	t.Parallel()

	registry, err := LoadDir(filepath.Join("..", "..", "challenges"))
	if err != nil {
		t.Fatalf("load bundled challenges: %v", err)
	}
	if _, ok := registry.Get("basic-workload"); !ok {
		t.Fatal("expected bundled challenge basic-workload to be loaded")
	}
}

func writeChallengeFixture(t *testing.T, dir string, id string, checkID string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "solution"), 0o750); err != nil {
		t.Fatalf("mkdir fixture dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "solution", "solution.yaml"), []byte("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: default\n"), 0o600); err != nil {
		t.Fatalf("write solution fixture: %v", err)
	}

	challengeYAML := strings.TrimSpace(`
apiVersion: cktrain.dev/v1alpha1
kind: Challenge
metadata:
  id: `+id+`
  title: Fixture
spec:
  cluster: kind
  summary: summary
  instructions:
    - step
  setup:
    apply: []
  reset:
    delete: []
  hints: []
  solution:
    file: solution/solution.yaml
  checks:
    - id: `+checkID+`
      type: resource_exists
      message: msg
      resource:
        apiVersion: v1
        kind: Namespace
        name: default
`) + "\n"

	if err := os.WriteFile(filepath.Join(dir, "challenge.yaml"), []byte(challengeYAML), 0o600); err != nil {
		t.Fatalf("write challenge fixture: %v", err)
	}
}

const localizedYAML = `apiVersion: cktrain.dev/v1alpha1
kind: Challenge
metadata:
  id: demo
  title: Original
  titleI18n: {de: Übung, en: Exercise, fr: Exercice}
spec:
  cluster: kind
  summary: Original summary
  summaryI18n: {de: Prüfe den Namespace, en: Check the namespace}
  instructionsI18n:
    de: [Prüfen, Bestätigen]
    en: [Inspect, Confirm]
  solution:
    file: solution/solution.yaml
    explanationI18n: {de: Fertig, en: Done}
  checks:
    - id: exists
      type: resource_exists
      message: Original message
      messageI18n: {de: Vorhanden, en: Present}
      resource: {apiVersion: v1, kind: Namespace, name: default}
`

func TestLoadDirLocalizedChallenge(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dir := filepath.Join(root, "demo")
	writeChallengeFixture(t, dir, "demo", "exists")
	const content = localizedYAML
	path := filepath.Join(dir, "challenge.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	reg, err := LoadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	c, ok := reg.Get("demo")
	if !ok || c.Metadata.Title != "Exercise" || c.Metadata.TitleI18n["de"] != "Übung" || c.Metadata.TitleI18n["en"] != "Exercise" || c.Metadata.TitleI18n["fr"] != "Exercice" {
		t.Fatalf("metadata = %+v", c.Metadata)
	}
	if c.Spec.Summary != "Check the namespace" || c.Spec.SummaryI18n["en"] != "Check the namespace" || c.Spec.Solution.ExplanationI18n["de"] != "Fertig" {
		t.Fatalf("spec = %+v", c.Spec)
	}
	if got := c.Spec.Instructions; len(got) != 2 || got[0] != "Inspect" || got[1] != "Confirm" {
		t.Fatalf("derived instructions = %v", got)
	}
	if got := c.Spec.InstructionsI18n["de"]; len(got) != 2 || got[0] != "Prüfen" || got[1] != "Bestätigen" {
		t.Fatalf("instructions = %v", got)
	}
	c.Spec.Instructions[0] = "Changed"
	if c.Spec.InstructionsI18n["en"][0] != "Inspect" {
		t.Fatal("derived instructions share mutable storage with the translation map")
	}
	check := c.Spec.Checks[0]
	if check.ID != "exists" || check.Resource.Name != "default" || check.Message != "Present" || check.MessageI18n["de"] != "Vorhanden" {
		t.Fatalf("check = %+v", check)
	}
	invalid := strings.Replace(content, "[Inspect, Confirm]", "Inspect", 1)
	if err := os.WriteFile(path, []byte(invalid), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadDir(root); err == nil {
		t.Fatal("expected a scalar instruction list to fail")
	}
}
