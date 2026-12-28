package challenges

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
)

func writeLocaleFixture(t *testing.T, content string) string {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "demo")
	writeChallengeFixture(t, dir, "demo", "exists")
	if err := os.WriteFile(filepath.Join(dir, "hint.md"), []byte("Prüfe zuerst den Namespace.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "challenge.yaml"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return root
}

const legacyYAML = `apiVersion: cktrain.dev/v1alpha1
kind: Challenge
metadata:
  id: demo
  title: Übung
spec:
  cluster: kind
  summary: Namespace prüfen
  instructions: [Prüfen, Bestätigen]
  hints:
    - title: Tipp
      file: hint.md
  solution:
    file: solution/solution.yaml
  checks:
    - id: exists
      type: resource_exists
      message: Vorhanden
      resource: {apiVersion: v1, kind: Namespace, name: default}
`

func TestLoadDirLegacyText(t *testing.T) {
	t.Parallel()
	root := writeLocaleFixture(t, legacyYAML)
	reg, err := LoadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	c, ok := reg.Get("demo")
	if !ok || c.Metadata.Title != "Übung" || c.Metadata.TitleI18n["en"] != "Übung" || len(c.Metadata.TitleI18n) != 1 {
		t.Fatalf("metadata = %+v", c.Metadata)
	}
	s := c.Spec
	if s.SummaryI18n["en"] != "Namespace prüfen" || strings.Join(s.InstructionsI18n["en"], ",") != "Prüfen,Bestätigen" {
		t.Fatalf("unexpected legacy text: %+v", s)
	}
	if s.Hints[0].TitleI18n["en"] != "Tipp" || s.Hints[0].TextI18n["en"] != "Prüfe zuerst den Namespace.\n" || s.Checks[0].MessageI18n["en"] != "Vorhanden" {
		t.Fatalf("unexpected hints or checks: %+v", s)
	}
	if s.Solution.ExplanationI18n != nil || s.Solution.File != "solution/solution.yaml" {
		t.Fatalf("solution = %+v", s.Solution)
	}
	s.InstructionsI18n["en"][0] = "Changed"
	if s.Instructions[0] != "Prüfen" {
		t.Fatal("instructions share mutable storage")
	}
}

const translatedYAML = `apiVersion: cktrain.dev/v1alpha1
kind: Challenge
metadata:
  id: demo
  titleI18n: {de: Übung, en: Exercise}
spec:
  cluster: kind
  summaryI18n: {de: Prüfe den Namespace, en: Check the namespace}
  instructionsI18n:
    de: [Prüfen, Bestätigen]
    en: [Inspect, Confirm]
  hints:
    - file: hint.md
      titleI18n: {de: Tipp, en: Hint}
      textI18n: {de: Prüfen, en: Inspect}
  solution:
    file: solution/solution.yaml
  checks:
    - id: exists
      type: resource_exists
      messageI18n: {de: Vorhanden, en: Present}
      resource: {apiVersion: v1, kind: Namespace, name: default}
`

const conflictingYAML = `apiVersion: cktrain.dev/v1alpha1
kind: Challenge
metadata:
  id: demo
  title: Legacy title
  titleI18n: {de: Übung, en: Exercise}
spec:
  cluster: kind
  summary: Legacy summary
  summaryI18n: {de: Prüfe den Namespace, en: Check the namespace}
  instructions: [Legacy, Steps]
  instructionsI18n:
    de: [Prüfen, Bestätigen]
    en: [Inspect, Confirm]
  hints:
    - file: hint.md
      title: Legacy hint
      titleI18n: {de: Tipp, en: Hint}
      textI18n: {de: Prüfen, en: Inspect}
  solution:
    file: solution/solution.yaml
  checks:
    - id: exists
      type: resource_exists
      message: Legacy message
      messageI18n: {de: Vorhanden, en: Present}
      resource: {apiVersion: v1, kind: Namespace, name: default}
`

func TestLoadDirDerivesLegacyTextFromEnglish(t *testing.T) {
	t.Parallel()
	reg, err := LoadDir(writeLocaleFixture(t, translatedYAML))
	if err != nil {
		t.Fatal(err)
	}
	c, ok := reg.Get("demo")
	if !ok {
		t.Fatal("expected demo challenge")
	}
	if c.Metadata.Title != "Exercise" || c.Metadata.TitleI18n["en"] != "Exercise" {
		t.Fatalf("metadata = %+v", c.Metadata)
	}
	if c.Spec.Summary != "Check the namespace" || c.Spec.SummaryI18n["en"] != "Check the namespace" {
		t.Fatalf("summary = %+v", c.Spec)
	}
	if got := strings.Join(c.Spec.Instructions, ","); got != "Inspect,Confirm" {
		t.Fatalf("instructions = %q", got)
	}
	if c.Spec.Hints[0].Title != "Hint" || c.Spec.Hints[0].TitleI18n["en"] != "Hint" {
		t.Fatalf("hints = %+v", c.Spec.Hints)
	}
	if c.Spec.Checks[0].Message != "Present" || c.Spec.Checks[0].MessageI18n["en"] != "Present" {
		t.Fatalf("checks = %+v", c.Spec.Checks)
	}
	c.Spec.Instructions[0] = "Changed"
	if c.Spec.InstructionsI18n["en"][0] != "Inspect" {
		t.Fatal("derived instructions share mutable storage with the translation map")
	}
}

func TestLoadDirTranslationMapOverridesLegacyText(t *testing.T) {
	t.Parallel()
	reg, err := LoadDir(writeLocaleFixture(t, conflictingYAML))
	if err != nil {
		t.Fatal(err)
	}
	c, ok := reg.Get("demo")
	if !ok {
		t.Fatal("expected demo challenge")
	}
	if c.Metadata.Title != "Exercise" {
		t.Fatalf("title = %q", c.Metadata.Title)
	}
	if c.Spec.Summary != "Check the namespace" {
		t.Fatalf("summary = %q", c.Spec.Summary)
	}
	if got := strings.Join(c.Spec.Instructions, ","); got != "Inspect,Confirm" {
		t.Fatalf("instructions = %q", got)
	}
	if c.Spec.Hints[0].Title != "Hint" {
		t.Fatalf("hint title = %q", c.Spec.Hints[0].Title)
	}
	if c.Spec.Checks[0].Message != "Present" {
		t.Fatalf("message = %q", c.Spec.Checks[0].Message)
	}
}

func TestLoadDirRequiresTranslationWhenLegacyTextRemoved(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		old  []string
		want string
	}{
		{
			name: "title",
			old:  []string{"  title: Legacy title\n", "  titleI18n: {de: Übung, en: Exercise}\n"},
			want: "metadata.titleI18n.en",
		},
		{
			name: "summary",
			old:  []string{"  summary: Legacy summary\n", "  summaryI18n: {de: Prüfe den Namespace, en: Check the namespace}\n"},
			want: "spec.summaryI18n.en",
		},
		{
			name: "instructions",
			old: []string{
				"  instructions: [Legacy, Steps]\n  instructionsI18n:\n    de: [Prüfen, Bestätigen]\n    en: [Inspect, Confirm]\n",
			},
			want: "spec.instructionsI18n.en",
		},
		{
			name: "hint title",
			old:  []string{"      title: Legacy hint\n", "      titleI18n: {de: Tipp, en: Hint}\n"},
			want: "spec.hints[0].titleI18n.en",
		},
		{
			name: "check message",
			old:  []string{"      message: Legacy message\n", "      messageI18n: {de: Vorhanden, en: Present}\n"},
			want: "spec.checks[0].messageI18n.en",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			content := conflictingYAML
			for _, old := range tc.old {
				if !strings.Contains(content, old) {
					t.Fatalf("fixture missing %q", old)
				}
				content = strings.Replace(content, old, "", 1)
			}
			_, err := LoadDir(writeLocaleFixture(t, content))
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "challenge.yaml") {
				t.Fatalf("want %s in validation error, got %v", tc.want, err)
			}
		})
	}
}

func TestLoadDirTranslationErrors(t *testing.T) {
	t.Parallel()
	const hints = `  hints:
    - title: Tipp
      file: hint.md
      titleI18n: {en: Hint, de: Tipp}
      textI18n: {en: Inspect, de: Prüfen}
`
	content := strings.Replace(localizedYAML, "  solution:", hints+"  solution:", 1)
	for _, tc := range []struct{ name, old, replacement, want string }{
		{"missing German", "de: Übung, ", "", "metadata.titleI18n.de"},
		{"missing English", "en: Exercise, ", "", "metadata.titleI18n.en"},
		{"empty English title", "en: Exercise", "en: ''", "metadata.titleI18n.en"},
		{"blank English title", "en: Exercise", "en: '   '", "metadata.titleI18n.en"},
		{"empty map", "{de: Übung, en: Exercise, fr: Exercice}", "{}", "metadata.titleI18n.en"},
		{"missing English summary", "{de: Prüfe den Namespace, en: Check the namespace}", "{de: Prüfe den Namespace}", "spec.summaryI18n.en"},
		{"empty English summary", "en: Check the namespace", "en: ''", "spec.summaryI18n.en"},
		{"blank English summary", "en: Check the namespace", "en: '  '", "spec.summaryI18n.en"},
		{"blank summary", "Prüfe den Namespace", "'  '", "spec.summaryI18n.de"},
		{"empty English steps", "en: [Inspect, Confirm]", "en: []", "spec.instructionsI18n.en"},
		{"blank English step", "Inspect, Confirm", "' ', Confirm", "spec.instructionsI18n.en[0]"},
		{"blank step", "Bestätigen", "' '", "spec.instructionsI18n.de[1]"},
		{"hint title", "en: Hint, ", "", "spec.hints[0].titleI18n.en"},
		{"empty English hint title", "en: Hint", "en: ''", "spec.hints[0].titleI18n.en"},
		{"missing English hint text", "{en: Inspect, de: Prüfen}", "{de: Prüfen}", "spec.hints[0].textI18n.en"},
		{"empty English hint text", "en: Inspect", "en: ''", "spec.hints[0].textI18n.en"},
		{"hint text", ", de: Prüfen}", "}", "spec.hints[0].textI18n.de"},
		{"missing English message", "{de: Vorhanden, en: Present}", "{de: Vorhanden}", "spec.checks[0].messageI18n.en"},
		{"empty English message", "en: Present", "en: ''", "spec.checks[0].messageI18n.en"},
		{"blank English message", "en: Present", "en: '  '", "spec.checks[0].messageI18n.en"},
		{"message", "de: Vorhanden, ", "", "spec.checks[0].messageI18n.de"},
		{"explanation", "en: Done", "en: ''", "spec.solution.explanationI18n.en"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := writeLocaleFixture(t, strings.Replace(content, tc.old, tc.replacement, 1))
			if _, err := LoadDir(root); err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "challenge.yaml") {
				t.Fatalf("want %s in validation error, got %v", tc.want, err)
			}
		})
	}
}

func TestLoadDirNestedTranslationsRequireCompletePackage(t *testing.T) {
	t.Parallel()
	for _, field := range []string{"titleI18n", "textI18n", "messageI18n"} {
		anchor := "      file: hint.md"
		if field == "messageI18n" {
			anchor = "      message: Vorhanden"
		}
		content := strings.Replace(legacyYAML, anchor, anchor+"\n      "+field+": {}", 1)
		if _, err := LoadDir(writeLocaleFixture(t, content)); err == nil || !strings.Contains(err.Error(), "metadata.titleI18n.en") {
			t.Errorf("%s: %v", field, err)
		}
	}
}

func TestLoadDirRequiredLocales(t *testing.T) {
	t.Parallel()
	content := strings.Replace(localizedYAML, "    explanationI18n: {de: Fertig, en: Done}\n", "", 1)
	root := writeLocaleFixture(t, content)
	if _, err := LoadDir(root); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadDirWithLocales(root, []string{"de"}); err == nil {
		t.Fatal("accepted configuration without English")
	}
	if _, err := LoadDirWithLocales(root, []string{"en", " "}); err == nil {
		t.Fatal("accepted empty locale")
	}
	if _, err := LoadDirWithLocales(root, []string{"en", "de", "fr"}); err == nil || !strings.Contains(err.Error(), "summaryI18n.fr") {
		t.Fatalf("missing French summary: %v", err)
	}
	english := strings.Replace(content, "de: Übung, ", "", 1)
	reg, err := LoadDirWithLocales(writeLocaleFixture(t, english), []string{"en"})
	if err != nil {
		t.Fatal(err)
	}
	if c, ok := reg.Get("demo"); !ok || c.Metadata.Title != "Exercise" {
		t.Fatalf("challenge = %+v", c)
	}
}

func writeTranslatedTitleFixture(t *testing.T, root, id, legacyTitle, englishTitle string) {
	t.Helper()
	dir := filepath.Join(root, id)
	writeChallengeFixture(t, dir, id, "exists")
	content := `apiVersion: cktrain.dev/v1alpha1
kind: Challenge
metadata:
  id: ` + id + `
  title: ` + legacyTitle + `
  titleI18n: {de: ` + legacyTitle + `, en: ` + englishTitle + `}
spec:
  cluster: kind
  summary: summary
  summaryI18n: {de: summary, en: summary}
  instructions: [step]
  instructionsI18n:
    de: [step]
    en: [step]
  hints: []
  solution:
    file: solution/solution.yaml
  checks:
    - id: exists
      type: resource_exists
      message: msg
      messageI18n: {de: msg, en: msg}
      resource: {apiVersion: v1, kind: Namespace, name: default}
`
	if err := os.WriteFile(filepath.Join(dir, "challenge.yaml"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLoadDirSortsByDerivedEnglishTitle(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeTranslatedTitleFixture(t, root, "alpha", "Apple", "Zebra")
	writeTranslatedTitleFixture(t, root, "beta", "Zebra", "Apple")
	reg, err := LoadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	items := reg.List()
	if len(items) != 2 || items[0].Metadata.ID != "beta" || items[1].Metadata.ID != "alpha" {
		t.Fatalf("order = %+v", items)
	}
}

func TestLoadDirTranslationProbes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		old         string
		replacement string
		want        string
	}{
		{
			name:        "empty check message map overrides legacy message",
			old:         "      messageI18n: {de: Vorhanden, en: Present}",
			replacement: "      messageI18n: {}",
			want:        "spec.checks[0].messageI18n.en",
		},
		{
			name:        "empty summary map overrides legacy summary",
			old:         "  summaryI18n: {de: Prüfe den Namespace, en: Check the namespace}",
			replacement: "  summaryI18n: {}",
			want:        "spec.summaryI18n.en",
		},
		{
			name:        "hint title map without legacy title missing en",
			old:         "      title: Legacy hint\n      titleI18n: {de: Tipp, en: Hint}",
			replacement: "      titleI18n: {de: Tipp}",
			want:        "spec.hints[0].titleI18n.en",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			content := strings.Replace(conflictingYAML, tc.old, tc.replacement, 1)
			if content == conflictingYAML {
				t.Fatalf("fixture missing %q", tc.old)
			}
			_, err := LoadDir(writeLocaleFixture(t, content))
			if err == nil || !strings.HasPrefix(err.Error(), "validate ") || !strings.Contains(err.Error(), "challenge.yaml: "+tc.want) {
				t.Fatalf("want validate <path>: %s in error, got %v", tc.want, err)
			}
		})
	}
}

func TestLoadDirWhitespaceLegacyTitleIgnoredWhenMapPresent(t *testing.T) {
	t.Parallel()
	content := strings.Replace(conflictingYAML, "  title: Legacy title\n", "  title: '   '\n", 1)
	if content == conflictingYAML {
		t.Fatal("fixture missing legacy title")
	}
	reg, err := LoadDir(writeLocaleFixture(t, content))
	if err != nil {
		t.Fatal(err)
	}
	c, ok := reg.Get("demo")
	if !ok || c.Metadata.Title != "Exercise" {
		t.Fatalf("title = %+v", c.Metadata)
	}
}

const inlineHintYAML = `apiVersion: cktrain.dev/v1alpha1
kind: Challenge
metadata:
  id: demo
  titleI18n: {de: Übung, en: Exercise}
spec:
  cluster: kind
  summaryI18n: {de: Prüfe den Namespace, en: Check the namespace}
  instructionsI18n:
    de: [Prüfen, Bestätigen]
    en: [Inspect, Confirm]
  hints:
    - titleI18n: {de: Tipp, en: Hint}
      textI18n:
        de: Prüfe zuerst den Namespace.
        en: |
          **Inspect** the namespace.

          Run ` + "`kubectl get ns`" + `.
  solution:
    file: solution/solution.yaml
  checks:
    - id: exists
      type: resource_exists
      messageI18n: {de: Vorhanden, en: Present}
      resource: {apiVersion: v1, kind: Namespace, name: default}
`

func TestLoadDirInlineHintBodyWithoutFile(t *testing.T) {
	t.Parallel()
	root := writeLocaleFixture(t, inlineHintYAML)
	if err := os.Remove(filepath.Join(root, "demo", "hint.md")); err != nil {
		t.Fatal(err)
	}
	reg, err := LoadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	c, ok := reg.Get("demo")
	if !ok {
		t.Fatal("expected demo challenge")
	}
	const wantBody = "**Inspect** the namespace.\n\nRun `kubectl get ns`.\n"
	hint := c.Spec.Hints[0]
	if hint.File != "" {
		t.Fatalf("hint file = %q", hint.File)
	}
	if got := hint.TextI18n["de"]; got != "Prüfe zuerst den Namespace." {
		t.Fatalf("German hint body = %q", got)
	}
	gotHint, body, err := c.HintContent(0)
	if err != nil {
		t.Fatal(err)
	}
	if body != wantBody {
		t.Fatalf("hint body = %q, want %q", body, wantBody)
	}
	if gotHint.Title != "Hint" || gotHint.TitleI18n["de"] != "Tipp" {
		t.Fatalf("hint = %+v", gotHint)
	}
}

func TestLoadDirInlineHintBodyWithFile(t *testing.T) {
	t.Parallel()
	root := writeLocaleFixture(t, translatedYAML)
	reg, err := LoadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	c, ok := reg.Get("demo")
	if !ok {
		t.Fatal("expected demo challenge")
	}
	if c.Spec.Hints[0].File != "hint.md" {
		t.Fatalf("hint file = %q", c.Spec.Hints[0].File)
	}
	onDisk, err := os.ReadFile(filepath.Join(root, "demo", "hint.md")) //nolint:gosec // path is a test-controlled fixture file.
	if err != nil {
		t.Fatal(err)
	}
	hint, body, err := c.HintContent(0)
	if err != nil {
		t.Fatal(err)
	}
	if body != "Inspect" || body == string(onDisk) || hint.TextI18n["de"] != "Prüfen" {
		t.Fatalf("hint = %+v, body = %q, file = %q", hint, body, onDisk)
	}
	if err := os.Remove(filepath.Join(root, "demo", "hint.md")); err != nil {
		t.Fatal(err)
	}
	_, body, err = c.HintContent(0)
	if err != nil {
		t.Fatal(err)
	}
	if body != "Inspect" {
		t.Fatalf("hint body after file removal = %q, want %q", body, "Inspect")
	}
}

func TestLoadDirInlineHintRejectsBlankEnglishBodyWithoutFile(t *testing.T) {
	t.Parallel()
	const hintBlock = "    - file: hint.md\n      titleI18n: {de: Tipp, en: Hint}\n      textI18n: {de: Prüfen, en: Inspect}\n"
	if !strings.Contains(translatedYAML, hintBlock) {
		t.Fatal("fixture missing hint block")
	}
	content := strings.Replace(translatedYAML, hintBlock, "    - titleI18n: {de: Tipp, en: Hint}\n      textI18n: {de: Prüfen, en: '   '}\n", 1)
	root := writeLocaleFixture(t, content)
	if err := os.Remove(filepath.Join(root, "demo", "hint.md")); err != nil {
		t.Fatal(err)
	}
	_, err := LoadDir(root)
	if err == nil || !strings.Contains(err.Error(), "spec.hints[0].textI18n.en") || !strings.Contains(err.Error(), "challenge.yaml") {
		t.Fatalf("want spec.hints[0].textI18n.en in validation error, got %v", err)
	}
}

func TestHintDerivedBodyNotSerialized(t *testing.T) {
	t.Parallel()
	root := writeLocaleFixture(t, inlineHintYAML)
	if err := os.Remove(filepath.Join(root, "demo", "hint.md")); err != nil {
		t.Fatal(err)
	}
	reg, err := LoadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	c, ok := reg.Get("demo")
	if !ok {
		t.Fatal("expected demo challenge")
	}
	if c.Spec.Hints[0].body == "" {
		t.Fatal("expected derived body on loaded hint")
	}
	yamlOut, err := yaml.Marshal(c.Spec.Hints[0])
	if err != nil {
		t.Fatal(err)
	}
	jsonOut, err := json.Marshal(c.Spec.Hints[0])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ToLower(string(yamlOut)), "body:") || strings.Contains(strings.ToLower(string(jsonOut)), `"body"`) {
		t.Fatalf("derived body leaked into serialized hint: yaml=%s json=%s", yamlOut, jsonOut)
	}
	var decoded Hint
	if err := yaml.Load(yamlOut, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.body != "" {
		t.Fatalf("decoded hint body = %q", decoded.body)
	}
	roundTripped := Challenge{BaseDir: c.BaseDir, Spec: Spec{Hints: []Hint{decoded}}}
	if _, _, err := roundTripped.HintContent(0); err == nil || err.Error() != "path must not be empty" {
		t.Fatalf("want path must not be empty for round-tripped hint, got %v", err)
	}
}

func TestLoadDirInlineHintValidatesSuppliedFile(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		file    string
		outside bool
		link    bool
		want    string
	}{
		{
			name:    "escaping path",
			file:    "../outside.md",
			outside: true,
			want:    `spec.hints[0].file: path "../outside.md" escapes the challenge directory`,
		},
		{
			name:    "escaping symlink",
			file:    "link.md",
			outside: true,
			link:    true,
			want:    `spec.hints[0].file: path "link.md" escapes the challenge directory`,
		},
		{
			name: "missing path",
			file: "missing.md",
			want: `spec.hints[0].file: resolve path "missing.md"`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			content := strings.Replace(translatedYAML, "file: hint.md", "file: "+tc.file, 1)
			root := writeLocaleFixture(t, content)
			if tc.outside {
				if err := os.WriteFile(filepath.Join(root, "outside.md"), []byte("secret"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.link {
				if err := os.Symlink(filepath.Join(root, "outside.md"), filepath.Join(root, "demo", tc.file)); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := LoadDir(root); err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "challenge.yaml") {
				t.Fatalf("want %s in validation error, got %v", tc.want, err)
			}
		})
	}
}

func TestLoadDirMultilingualHintWithoutTextI18n(t *testing.T) {
	t.Parallel()
	const hintBlock = "    - file: hint.md\n      titleI18n: {de: Tipp, en: Hint}\n      textI18n: {de: Prüfen, en: Inspect}\n"
	if !strings.Contains(translatedYAML, hintBlock) {
		t.Fatal("fixture missing hint block")
	}
	tests := []struct {
		name        string
		replacement string
	}{
		{
			name:        "neither file nor text",
			replacement: "    - titleI18n: {de: Tipp, en: Hint}\n",
		},
		{
			name:        "file without text",
			replacement: "    - file: hint.md\n      titleI18n: {de: Tipp, en: Hint}\n",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			content := strings.Replace(translatedYAML, hintBlock, tc.replacement, 1)
			_, err := LoadDir(writeLocaleFixture(t, content))
			if err == nil || !strings.Contains(err.Error(), "spec.hints[0].textI18n.en") || !strings.Contains(err.Error(), "challenge.yaml") {
				t.Fatalf("want spec.hints[0].textI18n.en in validation error, got %v", err)
			}
		})
	}
}
