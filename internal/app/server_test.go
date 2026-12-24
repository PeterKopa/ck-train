package app

import (
	"context"
	"html/template"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/PeterKopa/ck-train/internal/challenges"
	"github.com/PeterKopa/ck-train/internal/kube"
	"github.com/PeterKopa/ck-train/internal/progress"
	"golang.org/x/net/html"
)

func TestResetChallengeUsesResetApplyWhenPresent(t *testing.T) {
	t.Parallel()

	baseDir := t.TempDir()
	writeServerFixtureFile(t, filepath.Join(baseDir, "setup.yaml"))
	writeServerFixtureFile(t, filepath.Join(baseDir, "reset-delete.yaml"))
	writeServerFixtureFile(t, filepath.Join(baseDir, "reset-apply.yaml"))

	runner := &fakeRunner{}
	server := &Server{
		loadTarget:    func(context.Context) (*kube.Target, error) { return newFakeTarget("first"), nil },
		runnerFactory: func(string) manifestRunner { return runner },
	}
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

	resolvedBaseDir, err := filepath.EvalSymlinks(baseDir)
	if err != nil {
		t.Fatalf("resolve base dir: %v", err)
	}
	if len(runner.deletes) != 1 || !reflect.DeepEqual(runner.deletes[0], []string{filepath.Join(resolvedBaseDir, "reset-delete.yaml")}) {
		t.Fatalf("unexpected delete calls: %#v", runner.deletes)
	}
	if len(runner.applies) != 1 || !reflect.DeepEqual(runner.applies[0], []string{filepath.Join(resolvedBaseDir, "reset-apply.yaml")}) {
		t.Fatalf("unexpected apply calls: %#v", runner.applies)
	}
}

func TestResetChallengeFallsBackToSetupApply(t *testing.T) {
	t.Parallel()

	baseDir := t.TempDir()
	writeServerFixtureFile(t, filepath.Join(baseDir, "setup.yaml"))
	writeServerFixtureFile(t, filepath.Join(baseDir, "reset-delete.yaml"))

	runner := &fakeRunner{}
	server := &Server{
		loadTarget:    func(context.Context) (*kube.Target, error) { return newFakeTarget("first"), nil },
		runnerFactory: func(string) manifestRunner { return runner },
	}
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

	resolvedBaseDir, err := filepath.EvalSymlinks(baseDir)
	if err != nil {
		t.Fatalf("resolve base dir: %v", err)
	}
	if len(runner.applies) != 1 || !reflect.DeepEqual(runner.applies[0], []string{filepath.Join(resolvedBaseDir, "setup.yaml")}) {
		t.Fatalf("unexpected apply calls: %#v", runner.applies)
	}
}

func TestHandleStartAndResetUseExpectedProgressMethods(t *testing.T) {
	t.Parallel()

	challengesRoot := t.TempDir()
	challengeDir := filepath.Join(challengesRoot, "basic-workload")
	writeServerFixtureFile(t, filepath.Join(challengeDir, "setup.yaml"))
	writeServerFixtureFile(t, filepath.Join(challengeDir, "reset-delete.yaml"))
	writeServerFixtureFile(t, filepath.Join(challengeDir, "reset-apply.yaml"))
	writeServerFixtureFile(t, filepath.Join(challengeDir, "solution.yaml"))

	challengeYAML := `apiVersion: cktrain.dev/v1alpha1
kind: Challenge
metadata:
  id: basic-workload
  title: Basic Workload
  difficulty: beginner
  tags: [pod]
spec:
  cluster: kind
  summary: test
  instructions:
    - step
  setup:
    apply:
      - setup.yaml
  reset:
    delete:
      - reset-delete.yaml
    apply:
      - reset-apply.yaml
  hints: []
  solution:
    file: solution.yaml
  checks:
    - id: c1
      type: resource_exists
      message: must exist
      resource:
        apiVersion: v1
        kind: Namespace
        name: test
`
	if err := os.WriteFile(filepath.Join(challengeDir, "challenge.yaml"), []byte(challengeYAML), 0o600); err != nil {
		t.Fatalf("write challenge fixture: %v", err)
	}

	registry, err := challenges.LoadDir(challengesRoot)
	if err != nil {
		t.Fatalf("load challenges: %v", err)
	}

	progressRecorder := &fakeProgressStore{}
	runner := &fakeRunner{}
	server := &Server{
		challenges:    registry,
		progress:      progressRecorder,
		loadTarget:    func(context.Context) (*kube.Target, error) { return newFakeTarget("first"), nil },
		runnerFactory: func(string) manifestRunner { return runner },
	}

	startReq := httptest.NewRequest(http.MethodPost, "/api/challenges/basic-workload/start", nil)
	startReq.SetPathValue("id", "basic-workload")
	startRec := httptest.NewRecorder()
	server.handleStart(startRec, startReq)

	if startRec.Code != http.StatusOK {
		t.Fatalf("unexpected start status: got %d want %d", startRec.Code, http.StatusOK)
	}
	if !reflect.DeepEqual(progressRecorder.startCalls, []string{"basic-workload"}) {
		t.Fatalf("unexpected Start calls: %#v", progressRecorder.startCalls)
	}
	if len(progressRecorder.recordResetCalls) != 0 {
		t.Fatalf("expected no RecordReset calls after start, got %#v", progressRecorder.recordResetCalls)
	}

	resetReq := httptest.NewRequest(http.MethodPost, "/api/challenges/basic-workload/reset", nil)
	resetReq.SetPathValue("id", "basic-workload")
	resetRec := httptest.NewRecorder()
	server.handleReset(resetRec, resetReq)

	if resetRec.Code != http.StatusOK {
		t.Fatalf("unexpected reset status: got %d want %d", resetRec.Code, http.StatusOK)
	}
	if !reflect.DeepEqual(progressRecorder.recordResetCalls, []string{"basic-workload"}) {
		t.Fatalf("unexpected RecordReset calls: %#v", progressRecorder.recordResetCalls)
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
	server.render(recorder, httptest.NewRequest(http.MethodGet, "/challenges/hint-test", nil), "challenge", challengePageData{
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

func TestSameOriginMutationMiddlewareRejectsEmptyOriginForPost(t *testing.T) {
	t.Parallel()

	handler := sameOriginMutationMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/challenges/test/start", nil)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)

	if recorder.Code != http.StatusForbidden {
		t.Fatalf("unexpected status: got %d want %d", recorder.Code, http.StatusForbidden)
	}
	if !strings.Contains(recorder.Body.String(), "trusted same-origin request required") {
		t.Fatalf("unexpected body: %s", recorder.Body.String())
	}
}

func TestSameOriginMutationMiddlewareAllowsLoopbackOriginForPost(t *testing.T) {
	t.Parallel()

	handler := sameOriginMutationMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/challenges/test/start", nil)
	req.Header.Set("Origin", "http://localhost:8080")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)

	if recorder.Code != http.StatusNoContent {
		t.Fatalf("unexpected status: got %d want %d", recorder.Code, http.StatusNoContent)
	}
}

func TestSameOriginMutationMiddlewareAllowsSameOriginRefererForPost(t *testing.T) {
	t.Parallel()

	handler := sameOriginMutationMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/challenges/test/start", nil)
	req.Header.Set("Referer", "http://127.0.0.1:8080/challenges/basic-workload")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)

	if recorder.Code != http.StatusNoContent {
		t.Fatalf("unexpected status: got %d want %d", recorder.Code, http.StatusNoContent)
	}
}

func TestSameOriginMutationMiddlewareRejectsEmptyOriginForHintGet(t *testing.T) {
	t.Parallel()

	handler := sameOriginMutationMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/challenges/test/hints/1", nil)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)

	if recorder.Code != http.StatusForbidden {
		t.Fatalf("unexpected status: got %d want %d", recorder.Code, http.StatusForbidden)
	}
}

func TestSameOriginMutationMiddlewareAllowsOrdinaryGetWithoutOrigin(t *testing.T) {
	t.Parallel()

	handler := sameOriginMutationMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/challenges", nil)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)

	if recorder.Code != http.StatusNoContent {
		t.Fatalf("unexpected status: got %d want %d", recorder.Code, http.StatusNoContent)
	}
}

func TestSameOriginMutationMiddlewareRejectsDifferentScheme(t *testing.T) {
	t.Parallel()

	handler := sameOriginMutationMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/challenges/test/solution", nil)
	req.Header.Set("Origin", "https://127.0.0.1:8080")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)

	if recorder.Code != http.StatusForbidden {
		t.Fatalf("unexpected status: got %d want %d", recorder.Code, http.StatusForbidden)
	}
}

func TestSameOriginMutationMiddlewareRejectsNonLoopbackHost(t *testing.T) {
	t.Parallel()

	handler := sameOriginMutationMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	req := httptest.NewRequest(http.MethodPost, "http://example.test:8080/api/challenges/test/start", nil)
	req.Host = "example.test:8080"
	req.Header.Set("Origin", "http://example.test:8080")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)

	if recorder.Code != http.StatusForbidden {
		t.Fatalf("unexpected status: got %d want %d", recorder.Code, http.StatusForbidden)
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
	applies        [][]string
	deletes        [][]string
	kubeconfigPath string
	applyErr       error
	deleteErr      error
}

type fakeVerifier struct {
	targets []string
	checks  [][]challenges.Check
	results []kube.Result
	err     error
}

type fakeProgressStore struct {
	startCalls            []string
	recordResetCalls      []string
	recordVerificationIDs []string
	recordHintCalls       []int
	recordSolutionCalls   []string
	startErr              error
	recordResetErr        error
	recordVerificationErr error
}

func newFakeTarget(label string) *kube.Target {
	return &kube.Target{
		KindClusterName: "test",
		Server:          "https://127.0.0.1:6443",
		KubeconfigPath:  "/approved/" + label + "/kubeconfig",
	}
}

func (f *fakeProgressStore) Get(_ string) progress.Entry { return progress.Entry{} }

func (f *fakeProgressStore) Start(id string) error {
	f.startCalls = append(f.startCalls, id)
	return f.startErr
}

func (f *fakeProgressStore) RecordReset(id string) error {
	f.recordResetCalls = append(f.recordResetCalls, id)
	return f.recordResetErr
}

func (f *fakeProgressStore) RecordHint(_ string, level int) error {
	f.recordHintCalls = append(f.recordHintCalls, level)
	return nil
}

func (f *fakeProgressStore) RecordSolution(id string) error {
	f.recordSolutionCalls = append(f.recordSolutionCalls, id)
	return nil
}

func (f *fakeProgressStore) RecordVerification(id string, _ []progress.CheckResult, _ bool) error {
	f.recordVerificationIDs = append(f.recordVerificationIDs, id)
	return f.recordVerificationErr
}

func (f *fakeRunner) Apply(_ context.Context, files []string) error {
	f.applies = append(f.applies, append([]string(nil), files...))
	return f.applyErr
}

func (f *fakeRunner) Delete(_ context.Context, files []string) error {
	f.deletes = append(f.deletes, append([]string(nil), files...))
	return f.deleteErr
}

func (f *fakeVerifier) Verify(_ context.Context, checks []challenges.Check) ([]kube.Result, error) {
	f.checks = append(f.checks, append([]challenges.Check(nil), checks...))
	if f.err != nil {
		return nil, f.err
	}
	if f.results != nil {
		return append([]kube.Result(nil), f.results...), nil
	}
	results := make([]kube.Result, 0, len(checks))
	for _, check := range checks {
		results = append(results, kube.Result{ID: check.ID, Type: check.Type, Message: check.Message, Passed: true})
	}
	return results, nil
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

func buildMinimalChallengeRegistry(t *testing.T, id string) *challenges.Registry {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, id)
	writeServerFixtureFile(t, filepath.Join(dir, "setup.yaml"))
	writeServerFixtureFile(t, filepath.Join(dir, "solution.yaml"))
	challengeYAML := "apiVersion: cktrain.dev/v1alpha1\nkind: Challenge\nmetadata:\n  id: " + id + "\n  title: Test\n  difficulty: beginner\n  tags: []\nspec:\n  cluster: kind\n  summary: test\n  instructions:\n    - step\n  setup:\n    apply:\n      - setup.yaml\n  hints: []\n  solution:\n    file: solution.yaml\n  checks:\n    - id: c1\n      type: resource_exists\n      message: must exist\n      resource:\n        apiVersion: v1\n        kind: Namespace\n        name: test\n"
	if err := os.WriteFile(filepath.Join(dir, "challenge.yaml"), []byte(challengeYAML), 0o600); err != nil {
		t.Fatalf("write challenge fixture: %v", err)
	}
	registry, err := challenges.LoadDir(root)
	if err != nil {
		t.Fatalf("load challenge fixture: %v", err)
	}
	return registry
}

func TestSecurityHeadersMiddlewareSetsExpectedHeaders(t *testing.T) {
	t.Parallel()

	var capturedHeaders http.Header
	handler := securityHeadersMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedHeaders = w.Header().Clone()
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodGet, "/challenges", nil)
	handler.ServeHTTP(httptest.NewRecorder(), req)

	if got := capturedHeaders.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options: got %q want %q", got, "nosniff")
	}
	if got := capturedHeaders.Get("X-Frame-Options"); got != "DENY" {
		t.Fatalf("X-Frame-Options: got %q want %q", got, "DENY")
	}
	if got := capturedHeaders.Get("Content-Security-Policy"); !strings.Contains(got, "default-src 'self'") {
		t.Fatalf("Content-Security-Policy missing default-src 'self': %q", got)
	}
	if got := capturedHeaders.Get("Content-Security-Policy"); !strings.Contains(got, "script-src 'self' 'nonce-") {
		t.Fatalf("Content-Security-Policy missing nonce-based script-src: %q", got)
	}
	if got := capturedHeaders.Get("Content-Security-Policy"); strings.Contains(got, "script-src 'self' 'unsafe-inline'") {
		t.Fatalf("Content-Security-Policy must not allow unsafe-inline scripts: %q", got)
	}
	if got := capturedHeaders.Get("Content-Security-Policy"); !strings.Contains(got, "connect-src 'self'") {
		t.Fatalf("Content-Security-Policy missing connect-src 'self': %q", got)
	}
}

func TestHandleTerminalWSReturns503WhenSessionLimitReached(t *testing.T) {
	t.Parallel()

	registry := buildMinimalChallengeRegistry(t, "basic-workload")

	sem := make(chan struct{}, maxConcurrentTerminals)
	for i := 0; i < maxConcurrentTerminals; i++ {
		sem <- struct{}{}
	}
	server := &Server{challenges: registry, terminalSem: sem}

	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/challenges/basic-workload/terminal", nil)
	req.SetPathValue("id", "basic-workload")
	for key, values := range websocketUpgradeHeaders("http://127.0.0.1:8080") {
		req.Header[key] = values
	}
	recorder := httptest.NewRecorder()
	server.handleTerminalWS(recorder, req)

	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected %d, got %d", http.StatusServiceUnavailable, recorder.Code)
	}
	if !strings.Contains(recorder.Body.String(), "too many active terminal sessions") {
		t.Fatalf("unexpected body: %s", recorder.Body.String())
	}
}
