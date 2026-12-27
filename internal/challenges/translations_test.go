package challenges

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
		{"empty map", "{de: Übung, en: Exercise, fr: Exercice}", "{}", "metadata.titleI18n.en"},
		{"blank summary", "Prüfe den Namespace", "'  '", "spec.summaryI18n.de"},
		{"no steps", "[Inspect, Confirm]", "[]", "spec.instructionsI18n.en"},
		{"blank step", "Bestätigen", "' '", "spec.instructionsI18n.de[1]"},
		{"hint title", "en: Hint, ", "", "spec.hints[0].titleI18n.en"},
		{"hint text", ", de: Prüfen}", "}", "spec.hints[0].textI18n.de"},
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
	if _, err := LoadDirWithLocales(writeLocaleFixture(t, english), []string{"en"}); err != nil {
		t.Fatal(err)
	}
}
