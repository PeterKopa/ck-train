package app

import (
	"context"
	"html/template"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/PeterKopa/ck-train/internal/challenges"
	"golang.org/x/net/html"
)

func TestResetChallengeUsesResetApplyWhenPresent(t *testing.T) {
	t.Parallel()

	baseDir := t.TempDir()
	writeServerFixtureFile(t, filepath.Join(baseDir, "setup.yaml"))
	writeServerFixtureFile(t, filepath.Join(baseDir, "reset-delete.yaml"))
	writeServerFixtureFile(t, filepath.Join(baseDir, "reset-apply.yaml"))

	runner := &fakeRunner{}
	server := &Server{runner: runner}
	challenge := challenges.Challenge{
		BaseDir: baseDir,
		Spec: challenges.Spec{
			Setup: challenges.ManifestAction{Apply: []string{"setup.yaml"}},
			Reset: challenges.ManifestAction{Delete: []string{"reset-delete.yaml"}, Apply: []string{"reset-apply.yaml"}},
		},
	}

	if err := server.resetChallenge(context.Background(), challenge); err != nil {
		t.Fatalf("resetChallenge failed: %v", err)
	}

	if len(runner.deletes) != 1 || !reflect.DeepEqual(runner.deletes[0], []string{filepath.Join(baseDir, "reset-delete.yaml")}) {
		t.Fatalf("unexpected delete calls: %#v", runner.deletes)
	}
	if len(runner.applies) != 1 || !reflect.DeepEqual(runner.applies[0], []string{filepath.Join(baseDir, "reset-apply.yaml")}) {
		t.Fatalf("unexpected apply calls: %#v", runner.applies)
	}
}

func TestResetChallengeFallsBackToSetupApply(t *testing.T) {
	t.Parallel()

	baseDir := t.TempDir()
	writeServerFixtureFile(t, filepath.Join(baseDir, "setup.yaml"))
	writeServerFixtureFile(t, filepath.Join(baseDir, "reset-delete.yaml"))

	runner := &fakeRunner{}
	server := &Server{runner: runner}
	challenge := challenges.Challenge{
		BaseDir: baseDir,
		Spec: challenges.Spec{
			Setup: challenges.ManifestAction{Apply: []string{"setup.yaml"}},
			Reset: challenges.ManifestAction{Delete: []string{"reset-delete.yaml"}},
		},
	}

	if err := server.resetChallenge(context.Background(), challenge); err != nil {
		t.Fatalf("resetChallenge failed: %v", err)
	}

	if len(runner.applies) != 1 || !reflect.DeepEqual(runner.applies[0], []string{filepath.Join(baseDir, "setup.yaml")}) {
		t.Fatalf("unexpected apply calls: %#v", runner.applies)
	}
}

func TestChallengeTemplateRendersHintActionsFromSpec(t *testing.T) {
	t.Parallel()

	templates, err := template.ParseFS(embeddedFiles, "templates/*.html")
	if err != nil {
		t.Fatalf("parse templates: %v", err)
	}

	server := &Server{templates: templates}
	recorder := httptest.NewRecorder()
	server.render(recorder, "challenge", challengePageData{
		Challenge: challenges.Challenge{
			Metadata: challenges.Metadata{ID: "hint-test", Title: "Hint Test"},
			Spec: challenges.Spec{
				Summary:      "summary",
				Instructions: []string{"step"},
				Hints: []challenges.Hint{
					{Title: "Erster Hinweis"},
					{Title: "Zweiter Hinweis"},
					{Title: "Dritter Hinweis"},
				},
			},
		},
	})

	body := recorder.Body.String()
	doc, err := html.Parse(strings.NewReader(body))
	if err != nil {
		t.Fatalf("parse rendered html: %v", err)
	}

	expected := map[string]string{
		"0": "Hinweis: Erster Hinweis",
		"1": "Hinweis: Zweiter Hinweis",
		"2": "Hinweis: Dritter Hinweis",
	}
	seen := make(map[string]string, len(expected))
	hintButtonCount := 0

	for _, button := range findElementsByTag(doc, "button") {
		action := attrValue(button, "data-action")
		if strings.HasPrefix(action, "hint-") {
			t.Fatalf("expected legacy hard-coded hint actions to be removed, got: %s", body)
		}
		if action != "hint" {
			continue
		}

		hintButtonCount++
		level := attrValue(button, "data-hint-level")
		if _, exists := seen[level]; exists {
			t.Fatalf("duplicate hint button rendered for level %q: %s", level, body)
		}
		seen[level] = normalizedText(button)
	}

	if hintButtonCount != len(expected) {
		t.Fatalf("unexpected number of hint buttons: got %d want %d", hintButtonCount, len(expected))
	}

	if !reflect.DeepEqual(seen, expected) {
		t.Fatalf("unexpected rendered hint buttons: got %#v want %#v", seen, expected)
	}
}

func findElementsByTag(root *html.Node, tag string) []*html.Node {
	var nodes []*html.Node
	var walk func(node *html.Node)
	walk = func(node *html.Node) {
		if node.Type == html.ElementNode && node.Data == tag {
			nodes = append(nodes, node)
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(root)
	return nodes
}

func attrValue(node *html.Node, key string) string {
	for _, attr := range node.Attr {
		if attr.Key == key {
			return attr.Val
		}
	}
	return ""
}

func normalizedText(node *html.Node) string {
	var raw strings.Builder
	var walk func(current *html.Node)
	walk = func(current *html.Node) {
		if current.Type == html.TextNode {
			raw.WriteString(current.Data)
			raw.WriteByte(' ')
		}
		for child := current.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(node)
	return strings.Join(strings.Fields(raw.String()), " ")
}

type fakeRunner struct {
	applies [][]string
	deletes [][]string
}

func (f *fakeRunner) Apply(_ context.Context, files []string) error {
	f.applies = append(f.applies, append([]string(nil), files...))
	return nil
}

func (f *fakeRunner) Delete(_ context.Context, files []string) error {
	f.deletes = append(f.deletes, append([]string(nil), files...))
	return nil
}

func writeServerFixtureFile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatalf("mkdir fixture dir: %v", err)
	}
	if err := os.WriteFile(path, []byte("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: test\n"), 0o600); err != nil {
		t.Fatalf("write fixture file: %v", err)
	}
}
