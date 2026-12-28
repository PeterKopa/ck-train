package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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
	"github.com/cucumber/godog"
)

func TestRequestLocale(t *testing.T) {
	for _, tc := range []struct{ name, query, cookie, browser, def, want string }{
		{"explicit", "de", "en", "en", "en", "de"},
		{"cookie", "fr", "de", "en", "en", "de"},
		{"region", "", "unknown", "de-AT", "en", "de"},
		{"weights", "", "", "fr, en-US;q=0.2, de-CH;q=0.8", "en", "de"},
		{"disabled quality", "", "", "de;q=0, en", "de", "en"},
		{"default", "", "", "it-IT", "de", "de"},
		{"invalid header", "", "", "bogus;q=oops", "de", "de"},
		{"fallback", "unknown", "fr", "fr", "it", "en"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := Server{config: Config{DefaultLocale: tc.def}}
			r := httptest.NewRequest("GET", "/challenges?lang="+tc.query, nil)
			r.Header.Set("Accept-Language", tc.browser)
			if tc.cookie != "" {
				r.AddCookie(preferenceCookie(tc.cookie))
			}
			w := httptest.NewRecorder()
			got := s.requestLocale(w, r)
			if got.active != tc.want || w.Header().Get("Content-Language") != tc.want {
				t.Fatalf("got %q, want %q", got.active, tc.want)
			}
			if (w.Header().Get("Set-Cookie") != "") != (tc.name == "explicit") {
				t.Fatalf("unexpected cookie policy: %s", w.Header().Get("Set-Cookie"))
			}
		})
	}
	s := Server{config: Config{DefaultLocale: "de", EnabledLocales: []string{"en"}}}
	r := httptest.NewRequest("GET", "/challenges?lang=de", nil)
	r.Header.Set("Accept-Language", "de")
	w := httptest.NewRecorder()
	if got := s.requestLocale(w, r); got.active != "en" || w.Header().Get("Set-Cookie") != "" {
		t.Fatal("disabled language was selected")
	}
}

func localeServer(t *testing.T) *Server {
	t.Helper()
	s, err := NewServer(Config{ChallengesDir: filepath.Join("..", "..", "challenges"), ProgressFile: filepath.Join(t.TempDir(), "progress.json")})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func languageRequest(handler http.Handler, method, path, browser string, cookie *http.Cookie) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://127.0.0.1:8080"+path, nil)
	r.Header.Set("Accept-Language", browser)
	r.Header.Set("Origin", "http://127.0.0.1:8080")
	if cookie != nil {
		r.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	return w
}

func TestLanguageSwitch(t *testing.T) {
	const id = "basic-workload"
	const path = "/challenges/" + id
	s := localeServer(t)
	h := s.Routes()
	if err := s.progress.RecordVerification(id, []progress.CheckResult{{ID: "namespace-exists", Message: "Original", Passed: true}}, true); err != nil {
		t.Fatal(err)
	}
	before := s.progress.Get(id)
	calls := 0
	s.loadTarget = func(context.Context) (*kube.Target, error) {
		calls++
		return nil, fmt.Errorf("unexpected cluster access")
	}
	var output bytes.Buffer
	suite := godog.TestSuite{Options: &godog.Options{Paths: []string{"testdata/language.feature"}, Strict: true, Output: &output, Format: "progress", Concurrency: 1},
		ScenarioInitializer: func(sc *godog.ScenarioContext) {
			var page *httptest.ResponseRecorder
			var cookie *http.Cookie
			sc.Step("^a German browser opens a solved challenge$", func() error {
				page = languageRequest(h, "GET", path, "de-DE", nil)
				if !strings.Contains(page.Body.String(), "Basis-Workload mit Service") || !strings.Contains(page.Body.String(), `href="?lang=en"`) {
					return fmt.Errorf("German page or language link missing")
				}
				return nil
			})
			sc.Step("^I follow the English language link$", func() error {
				page = languageRequest(h, "GET", path+"?lang=en", "de-DE", nil)
				cookies := page.Result().Cookies()
				if len(cookies) != 1 || cookies[0].Name != languageCookie || cookies[0].Value != "en" || !cookies[0].HttpOnly || cookies[0].MaxAge <= 0 || cookies[0].Path != "/" {
					return fmt.Errorf("missing persistent choice")
				}
				cookie = cookies[0]
				return nil
			})
			sc.Step("^the same challenge and its saved results appear in English$", func() error {
				for _, expected := range []string{`<html lang="en">`, "Basic workload with a Service", "Use the exam-basic namespace.", "The exam-basic namespace exists.", "Namespace and Deployment", `href="?lang=de"`} {
					if !strings.Contains(page.Body.String(), expected) {
						return fmt.Errorf("missing %q", expected)
					}
				}
				return nil
			})
			sc.Step("^the catalogue remembers English on my next visit$", func() error {
				page = languageRequest(h, "GET", "/challenges", "de-AT", cookie)
				if !strings.Contains(page.Body.String(), "Repair a Deployment after maintenance") || !strings.Contains(page.Body.String(), "Basic workload with a Service") {
					return fmt.Errorf("English catalogue missing")
				}
				return nil
			})
			sc.Step("^no cluster action or progress change occurred$", func() error {
				if calls != 0 || !reflect.DeepEqual(before, s.progress.Get(id)) {
					return fmt.Errorf("language change affected challenge state")
				}
				return nil
			})
		}}
	if suite.Run() != 0 {
		t.Fatal(output.String())
	}
}

func TestLocalizedChallengeAPI(t *testing.T) {
	s := localeServer(t)
	s.loadTarget = func(context.Context) (*kube.Target, error) { return newFakeTarget("stable"), nil }
	s.verifierFactory = func(*kube.Target) (challengeVerifier, error) { return &fakeVerifier{}, nil }
	h := s.Routes()
	for _, locale := range []string{"en", "de", "en"} {
		for _, endpoint := range []string{"hints/1", "solution", "verify"} {
			method := "GET"
			if endpoint == "verify" {
				method = "POST"
			}
			w := languageRequest(h, method, "/api/challenges/basic-workload/"+endpoint, "de", preferenceCookie(locale))
			var payload struct {
				Title, Content, Explanation string
				Results                     []progress.CheckResult
			}
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &payload) != nil {
				t.Fatalf("%s: %s", endpoint, w.Body.String())
			}
			switch endpoint {
			case "hints/1":
				if payload.Title != translate(locale, "Namespace and Deployment", "Namespace und Deployment") || !strings.Contains(payload.Content, translate(locale, "Start with", "Namespace")) {
					t.Fatalf("hint: %s", w.Body.String())
				}
			case "solution":
				if !strings.Contains(payload.Content, "kind: Deployment") || !strings.Contains(payload.Explanation, translate(locale, "The Deployment", "Das Deployment")) {
					t.Fatalf("solution: %s", w.Body.String())
				}
			case "verify":
				if len(payload.Results) != 9 || payload.Results[0].Message != translate(locale, "The exam-basic namespace exists.", "Namespace exam-basic existiert.") {
					t.Fatalf("results: %s", w.Body.String())
				}
			}
		}
	}
}

func TestPreferenceCookieTransport(t *testing.T) {
	for _, origin := range []string{
		"http://127.0.0.1:8080",
		"http://localhost:8080",
		"http://[::1]:8080",
		"https://localhost",
	} {
		r := httptest.NewRequest("GET", origin+"/challenges?lang=de", nil)
		w := httptest.NewRecorder()
		s := Server{}
		s.requestLocale(w, r)
		cookies := w.Result().Cookies()
		if len(cookies) != 1 || !cookies[0].Secure || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteLaxMode {
			t.Errorf("%s missing Secure, HttpOnly or SameSite=Lax: %s", origin, w.Header().Get("Set-Cookie"))
		}
	}
}

const localeDemoID = "locale-demo"

var localeDemoTexts = map[string]struct {
	title, summary, step1, step2, hintTitle, hintBody, explanation, check1, check2 string
}{
	"en": {
		title: "English Title", summary: "English summary",
		step1: "First English step", step2: "Second English step",
		hintTitle: "English Hint Title", hintBody: "English hint body",
		explanation: "English explanation",
		check1:      "English check message", check2: "Second English check",
	},
	"de": {
		title: "Deutscher Titel", summary: "Deutsche Zusammenfassung",
		step1: "Erster deutscher Schritt", step2: "Zweiter deutscher Schritt",
		hintTitle: "Deutscher Hinweistitel", hintBody: "Deutscher Hinweistext",
		explanation: "Deutsche Erklärung",
		check1:      "Deutsche Prüfmeldung", check2: "Zweite deutsche Prüfung",
	},
}

func fullLocaleChallengeYAML(id string) string {
	return `apiVersion: cktrain.dev/v1alpha1
kind: Challenge
metadata:
  id: ` + id + `
  titleI18n: {en: English Title, de: Deutscher Titel}
  difficulty: beginner
  tags: [demo]
spec:
  cluster: kind
  summaryI18n: {en: English summary, de: Deutsche Zusammenfassung}
  instructionsI18n:
    en: [First English step, Second English step]
    de: [Erster deutscher Schritt, Zweiter deutscher Schritt]
  hints:
    - titleI18n: {en: English Hint Title, de: Deutscher Hinweistitel}
      textI18n: {en: English hint body, de: Deutscher Hinweistext}
  solution:
    file: solution.yaml
    explanationI18n: {en: English explanation, de: Deutsche Erklärung}
  checks:
    - id: check-one
      type: resource_exists
      messageI18n: {en: English check message, de: Deutsche Prüfmeldung}
      resource: {apiVersion: v1, kind: Namespace, name: default}
    - id: check-two
      type: resource_exists
      messageI18n: {en: Second English check, de: Zweite deutsche Prüfung}
      resource: {apiVersion: v1, kind: Namespace, name: other}
`
}

func sparseLocaleChallengeYAML(id string) string {
	return `apiVersion: cktrain.dev/v1alpha1
kind: Challenge
metadata:
  id: ` + id + `
  titleI18n: {en: English Title, de: '   '}
  difficulty: beginner
  tags: []
spec:
  cluster: kind
  summaryI18n: {en: English summary}
  instructionsI18n:
    en: [First English step, Second English step]
    de: []
  hints:
    - titleI18n: {en: English Hint Title, de: '   '}
      textI18n: {en: English hint body}
  solution:
    file: solution.yaml
    explanationI18n: {en: English explanation, de: '   '}
  checks:
    - id: check-one
      type: resource_exists
      messageI18n: {en: English check message}
      resource: {apiVersion: v1, kind: Namespace, name: default}
`
}

func plainLocaleChallengeYAML(id string) string {
	return `apiVersion: cktrain.dev/v1alpha1
kind: Challenge
metadata:
  id: ` + id + `
  titleI18n: {en: Plain Title, de: Schlichter Titel}
  difficulty: beginner
  tags: []
spec:
  cluster: kind
  summaryI18n: {en: Plain summary, de: Schlichte Zusammenfassung}
  instructionsI18n:
    en: [Plain step]
    de: [Schlichter Schritt]
  hints: []
  solution:
    file: solution.yaml
  checks:
    - id: check-one
      type: resource_exists
      messageI18n: {en: Plain check message, de: Schlichte Prüfmeldung}
      resource: {apiVersion: v1, kind: Namespace, name: default}
`
}

func writeLocalePackage(t *testing.T, root, id, yaml string) {
	t.Helper()
	dir := filepath.Join(root, id)
	writeServerFixtureFile(t, filepath.Join(dir, "solution.yaml"))
	if err := os.WriteFile(filepath.Join(dir, "challenge.yaml"), []byte(yaml), 0o600); err != nil {
		t.Fatalf("write challenge fixture: %v", err)
	}
}

func newLocaleFixtureServer(t *testing.T, root string, config Config) *Server {
	t.Helper()
	registry, err := challenges.LoadDirWithLocales(root, []string{"en"})
	if err != nil {
		t.Fatal(err)
	}
	if config.ProgressFile == "" {
		config.ProgressFile = filepath.Join(t.TempDir(), "progress.json")
	}
	store, err := progress.NewStore(config.ProgressFile)
	if err != nil {
		t.Fatal(err)
	}
	templates, err := parseTemplates()
	if err != nil {
		t.Fatal(err)
	}
	return &Server{
		config:      config,
		templates:   templates,
		challenges:  registry,
		progress:    store,
		terminalSem: make(chan struct{}, maxConcurrentTerminals),
	}
}

func requireLocaleBody(t *testing.T, label string, w *httptest.ResponseRecorder, texts ...string) {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("%s: status %d: %s", label, w.Code, w.Body.String())
	}
	body := w.Body.String()
	for _, text := range texts {
		if !strings.Contains(body, text) {
			t.Fatalf("%s: missing %q in %s", label, text, body)
		}
	}
}

func decodeLocaleJSON(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode response: %v: %s", err, w.Body.String())
	}
	return payload
}

func localeResultMessages(t *testing.T, payload map[string]any) []string {
	t.Helper()
	raw, ok := payload["results"].([]any)
	if !ok {
		t.Fatalf("results missing: %#v", payload)
	}
	messages := make([]string, 0, len(raw))
	for _, item := range raw {
		result, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("unexpected result: %#v", item)
		}
		message, _ := result["message"].(string)
		messages = append(messages, message)
	}
	return messages
}

func TestLocaleSelectionAcrossRoutes(t *testing.T) {
	root := t.TempDir()
	writeLocalePackage(t, root, localeDemoID, fullLocaleChallengeYAML(localeDemoID))
	s := newLocaleFixtureServer(t, root, Config{DefaultLocale: "en"})
	s.loadTarget = func(context.Context) (*kube.Target, error) { return newFakeTarget("locale"), nil }
	s.verifierFactory = func(*kube.Target) (challengeVerifier, error) { return &fakeVerifier{}, nil }
	handler := s.Routes()

	for _, locale := range []string{"en", "de"} {
		t.Run(locale, func(t *testing.T) {
			want := localeDemoTexts[locale]
			cookie := preferenceCookie(locale)

			catalogue := languageRequest(handler, "GET", "/challenges", "fr", cookie)
			requireLocaleBody(t, "catalogue", catalogue, want.title, want.summary)

			detail := languageRequest(handler, "GET", "/challenges/"+localeDemoID, "", cookie)
			requireLocaleBody(t, "detail", detail, want.title, want.summary, want.hintTitle)
			body := detail.Body.String()
			first, second := strings.Index(body, want.step1), strings.Index(body, want.step2)
			if first < 0 || second < 0 || first > second {
				t.Fatalf("instructions missing or out of order: %s", body)
			}

			hint := decodeLocaleJSON(t, languageRequest(handler, "GET", "/api/challenges/"+localeDemoID+"/hints/1", "", cookie))
			if hint["title"] != want.hintTitle || hint["content"] != want.hintBody {
				t.Fatalf("hint = %#v", hint)
			}

			solution := decodeLocaleJSON(t, languageRequest(handler, "GET", "/api/challenges/"+localeDemoID+"/solution", "", cookie))
			if solution["explanation"] != want.explanation || !strings.Contains(fmt.Sprint(solution["content"]), "kind: Namespace") {
				t.Fatalf("solution = %#v", solution)
			}

			verify := decodeLocaleJSON(t, languageRequest(handler, "POST", "/api/challenges/"+localeDemoID+"/verify", "", cookie))
			if messages := localeResultMessages(t, verify); !reflect.DeepEqual(messages, []string{want.check1, want.check2}) {
				t.Fatalf("verify messages = %#v", messages)
			}

			saved := languageRequest(handler, "GET", "/challenges/"+localeDemoID, "", cookie)
			requireLocaleBody(t, "saved results", saved, want.check1, want.check2)
		})
	}
}

func TestLocaleFallbackNegotiationRoutes(t *testing.T) {
	root := t.TempDir()
	writeLocalePackage(t, root, localeDemoID, fullLocaleChallengeYAML(localeDemoID))

	t.Run("terminal fallback selects English", func(t *testing.T) {
		s := newLocaleFixtureServer(t, root, Config{DefaultLocale: "it"})
		handler := s.Routes()
		w := languageRequest(handler, "GET", "/challenges", "fr", preferenceCookie("xx"))
		requireLocaleBody(t, "terminal fallback", w, localeDemoTexts["en"].title, localeDemoTexts["en"].summary)
		if strings.Contains(w.Body.String(), localeDemoTexts["de"].title) {
			t.Fatalf("unexpected German text: %s", w.Body.String())
		}
	})

	t.Run("disabled German preference selects English", func(t *testing.T) {
		s := newLocaleFixtureServer(t, root, Config{DefaultLocale: "de", EnabledLocales: []string{"en"}})
		s.loadTarget = func(context.Context) (*kube.Target, error) { return newFakeTarget("disabled"), nil }
		s.verifierFactory = func(*kube.Target) (challengeVerifier, error) { return &fakeVerifier{}, nil }
		handler := s.Routes()
		want := localeDemoTexts["en"]
		cookie := preferenceCookie("de")

		catalogue := languageRequest(handler, "GET", "/challenges?lang=de", "de", cookie)
		requireLocaleBody(t, "disabled German", catalogue, want.title, want.summary)
		if catalogue.Header().Get("Content-Language") != "en" || strings.Contains(catalogue.Body.String(), localeDemoTexts["de"].title) {
			t.Fatalf("disabled German selected: header=%q body=%s", catalogue.Header().Get("Content-Language"), catalogue.Body.String())
		}

		detail := languageRequest(handler, "GET", "/challenges/"+localeDemoID, "de", cookie)
		requireLocaleBody(t, "disabled German detail", detail, want.title, want.summary, want.step1, want.hintTitle)
		if detail.Header().Get("Content-Language") != "en" || strings.Contains(detail.Body.String(), localeDemoTexts["de"].title) {
			t.Fatalf("disabled German detail: header=%q body=%s", detail.Header().Get("Content-Language"), detail.Body.String())
		}

		hint := decodeLocaleJSON(t, languageRequest(handler, "GET", "/api/challenges/"+localeDemoID+"/hints/1", "de", cookie))
		if hint["title"] != want.hintTitle || hint["content"] != want.hintBody {
			t.Fatalf("disabled German hint = %#v", hint)
		}

		solution := decodeLocaleJSON(t, languageRequest(handler, "GET", "/api/challenges/"+localeDemoID+"/solution", "de", cookie))
		if solution["explanation"] != want.explanation {
			t.Fatalf("disabled German solution = %#v", solution)
		}

		verify := decodeLocaleJSON(t, languageRequest(handler, "POST", "/api/challenges/"+localeDemoID+"/verify", "de", cookie))
		if messages := localeResultMessages(t, verify); !reflect.DeepEqual(messages, []string{want.check1, want.check2}) {
			t.Fatalf("disabled German verify messages = %#v", messages)
		}
	})

	t.Run("unsupported query yields to German cookie", func(t *testing.T) {
		s := newLocaleFixtureServer(t, root, Config{DefaultLocale: "en"})
		handler := s.Routes()
		w := languageRequest(handler, "GET", "/challenges?lang=fr", "en", preferenceCookie("de"))
		requireLocaleBody(t, "German cookie", w, localeDemoTexts["de"].title, localeDemoTexts["de"].summary)
	})

	t.Run("configured German default selected", func(t *testing.T) {
		s := newLocaleFixtureServer(t, root, Config{DefaultLocale: "de"})
		handler := s.Routes()
		w := languageRequest(handler, "GET", "/challenges", "fr", nil)
		requireLocaleBody(t, "German default", w, localeDemoTexts["de"].title, localeDemoTexts["de"].summary)
	})
}

func TestLocaleThirdLanguageFallsBackToEnglishPerField(t *testing.T) {
	root := t.TempDir()
	writeLocalePackage(t, root, localeDemoID, fullLocaleChallengeYAML(localeDemoID))
	s := newLocaleFixtureServer(t, root, Config{DefaultLocale: "de"})
	challenge, ok := s.challenges.Get(localeDemoID)
	if !ok {
		t.Fatal("challenge fixture missing")
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/challenges?lang=fr", nil)
	choice := s.requestLocale(rec, req)
	if choice.active != "de" {
		t.Fatalf("configured default = %q, want de", choice.active)
	}
	choice.active = "fr"
	localized := choice.challenge(challenge)
	want := localeDemoTexts["en"]
	if localized.Metadata.Title != want.title || localized.Spec.Summary != want.summary {
		t.Fatalf("title/summary = %q/%q", localized.Metadata.Title, localized.Spec.Summary)
	}
	if !reflect.DeepEqual(localized.Spec.Instructions, []string{want.step1, want.step2}) {
		t.Fatalf("instructions = %#v", localized.Spec.Instructions)
	}
	if len(localized.Spec.Hints) != 1 || localized.Spec.Hints[0].Title != want.hintTitle {
		t.Fatalf("hint = %#v", localized.Spec.Hints)
	}
	if got := choice.text(challenge.Spec.Hints[0].TextI18n); got != want.hintBody {
		t.Fatalf("hint body = %q", got)
	}
	if got := choice.text(challenge.Spec.Solution.ExplanationI18n); got != want.explanation {
		t.Fatalf("explanation = %q", got)
	}
	results := choice.results(challenge, []progress.CheckResult{
		{ID: "check-one", Message: "stored"},
		{ID: "check-two", Message: "stored"},
	})
	if !reflect.DeepEqual([]string{results[0].Message, results[1].Message}, []string{want.check1, want.check2}) {
		t.Fatalf("results = %#v", results)
	}
}

func TestLocaleMissingTranslationsFallBackToEnglish(t *testing.T) {
	root := t.TempDir()
	writeLocalePackage(t, root, "sparse-locale", sparseLocaleChallengeYAML("sparse-locale"))
	writeLocalePackage(t, root, "plain-locale", plainLocaleChallengeYAML("plain-locale"))
	s := newLocaleFixtureServer(t, root, Config{DefaultLocale: "en"})
	s.loadTarget = func(context.Context) (*kube.Target, error) { return newFakeTarget("sparse"), nil }
	s.verifierFactory = func(*kube.Target) (challengeVerifier, error) { return &fakeVerifier{}, nil }
	handler := s.Routes()
	cookie := preferenceCookie("de")

	catalogue := languageRequest(handler, "GET", "/challenges", "", cookie)
	requireLocaleBody(t, "sparse catalogue", catalogue, "English Title", "English summary")

	detail := languageRequest(handler, "GET", "/challenges/sparse-locale", "", cookie)
	requireLocaleBody(t, "sparse detail", detail, "English Title", "English summary", "English Hint Title")
	body := detail.Body.String()
	first, second := strings.Index(body, "First English step"), strings.Index(body, "Second English step")
	if first < 0 || second < 0 || first > second {
		t.Fatalf("instructions missing or out of order: %s", body)
	}

	hint := decodeLocaleJSON(t, languageRequest(handler, "GET", "/api/challenges/sparse-locale/hints/1", "", cookie))
	if hint["title"] != "English Hint Title" || hint["content"] != "English hint body" {
		t.Fatalf("hint = %#v", hint)
	}

	solution := decodeLocaleJSON(t, languageRequest(handler, "GET", "/api/challenges/sparse-locale/solution", "", cookie))
	if solution["explanation"] != "English explanation" {
		t.Fatalf("solution = %#v", solution)
	}

	verify := decodeLocaleJSON(t, languageRequest(handler, "POST", "/api/challenges/sparse-locale/verify", "", cookie))
	if messages := localeResultMessages(t, verify); !reflect.DeepEqual(messages, []string{"English check message"}) {
		t.Fatalf("verify messages = %#v", messages)
	}

	plainSolution := decodeLocaleJSON(t, languageRequest(handler, "GET", "/api/challenges/plain-locale/solution", "", cookie))
	if _, exists := plainSolution["explanation"]; exists {
		t.Fatalf("unexpected explanation: %#v", plainSolution)
	}
	plainDetail := languageRequest(handler, "GET", "/challenges/plain-locale", "", cookie)
	requireLocaleBody(t, "plain detail", plainDetail, "Schlichter Titel", "Schlichte Zusammenfassung")
}

func TestProgressVerificationStoresEnglishAndRendersLocalized(t *testing.T) {
	root := t.TempDir()
	writeLocalePackage(t, root, localeDemoID, fullLocaleChallengeYAML(localeDemoID))
	progressPath := filepath.Join(t.TempDir(), "progress.json")
	s := newLocaleFixtureServer(t, root, Config{DefaultLocale: "en", ProgressFile: progressPath})
	s.loadTarget = func(context.Context) (*kube.Target, error) { return newFakeTarget("progress"), nil }
	s.verifierFactory = func(*kube.Target) (challengeVerifier, error) { return &fakeVerifier{}, nil }
	handler := s.Routes()
	challenge, ok := s.challenges.Get(localeDemoID)
	if !ok {
		t.Fatal("challenge fixture missing")
	}
	wantEnglish := []string{
		challenge.Spec.Checks[0].MessageI18n["en"],
		challenge.Spec.Checks[1].MessageI18n["en"],
	}

	for _, locale := range []string{"de", "en"} {
		want := localeDemoTexts[locale]
		verify := decodeLocaleJSON(t, languageRequest(handler, "POST", "/api/challenges/"+localeDemoID+"/verify", "", preferenceCookie(locale)))
		if messages := localeResultMessages(t, verify); !reflect.DeepEqual(messages, []string{want.check1, want.check2}) {
			t.Fatalf("%s verify response = %#v", locale, messages)
		}

		stored := s.progress.Get(localeDemoID).LastResults
		if len(stored) != 2 || stored[0].Message != wantEnglish[0] || stored[1].Message != wantEnglish[1] {
			t.Fatalf("%s stored raw results = %#v, want %q", locale, stored, wantEnglish)
		}
		raw, err := os.ReadFile(progressPath) //nolint:gosec // path is a test-controlled temporary progress file.
		if err != nil {
			t.Fatal(err)
		}
		rawText := string(raw)
		if !strings.Contains(rawText, wantEnglish[0]) || !strings.Contains(rawText, wantEnglish[1]) {
			t.Fatalf("%s raw progress file missing English messages: %s", locale, rawText)
		}
		if want.check1 != wantEnglish[0] && (strings.Contains(rawText, want.check1) || strings.Contains(rawText, want.check2)) {
			t.Fatalf("%s raw progress file stored translated messages: %s", locale, rawText)
		}

		saved := languageRequest(handler, "GET", "/challenges/"+localeDemoID, "", preferenceCookie(locale))
		requireLocaleBody(t, locale+" saved page", saved, want.check1, want.check2)
	}

	stored := s.progress.Get(localeDemoID).LastResults
	if len(stored) != 2 || stored[0].Message != wantEnglish[0] || stored[1].Message != wantEnglish[1] {
		t.Fatalf("final stored raw results = %#v", stored)
	}
	for _, locale := range []string{"de", "en"} {
		want := localeDemoTexts[locale]
		page := languageRequest(handler, "GET", "/challenges/"+localeDemoID, "", preferenceCookie(locale))
		requireLocaleBody(t, locale+" page for stored English record", page, want.check1, want.check2)
	}
}

func TestProgressSavedResultsLocalizedByCheckID(t *testing.T) {
	root := t.TempDir()
	writeLocalePackage(t, root, localeDemoID, fullLocaleChallengeYAML(localeDemoID))
	progressPath := filepath.Join(t.TempDir(), "progress.json")
	s := newLocaleFixtureServer(t, root, Config{DefaultLocale: "en", ProgressFile: progressPath})
	seeded := []progress.CheckResult{
		{ID: "check-one", Message: "Deutsche Prüfmeldung", Passed: true},
		{ID: "check-two", Message: "Zweite deutsche Prüfung", Passed: true},
		{ID: "legacy-check", Message: "Historische Meldung", Passed: false},
	}
	if err := s.progress.RecordVerification(localeDemoID, seeded, false); err != nil {
		t.Fatal(err)
	}
	before := s.progress.Get(localeDemoID)
	beforeFile, err := os.ReadFile(progressPath) //nolint:gosec // path is a test-controlled temporary progress file.
	if err != nil {
		t.Fatal(err)
	}
	handler := s.Routes()

	for _, locale := range []string{"de", "en", "de"} {
		want := localeDemoTexts[locale]
		page := languageRequest(handler, "GET", "/challenges/"+localeDemoID, "", preferenceCookie(locale))
		requireLocaleBody(t, locale+" seeded page", page, want.check1, want.check2, "Historische Meldung")
		if !reflect.DeepEqual(before, s.progress.Get(localeDemoID)) {
			t.Fatalf("%s language switch changed saved record: %#v", locale, s.progress.Get(localeDemoID))
		}
		afterFile, err := os.ReadFile(progressPath) //nolint:gosec // path is a test-controlled temporary progress file.
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(beforeFile, afterFile) {
			t.Fatalf("%s language switch changed progress file", locale)
		}
	}

	reloaded, err := progress.NewStore(progressPath)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, reloaded.Get(localeDemoID)) {
		t.Fatalf("reloaded record = %#v, want %#v", reloaded.Get(localeDemoID), before)
	}
	templates, err := parseTemplates()
	if err != nil {
		t.Fatal(err)
	}
	reloadedServer := &Server{
		config:      s.config,
		templates:   templates,
		challenges:  s.challenges,
		progress:    reloaded,
		terminalSem: make(chan struct{}, maxConcurrentTerminals),
	}
	reloadedHandler := reloadedServer.Routes()
	for _, locale := range []string{"de", "en"} {
		want := localeDemoTexts[locale]
		page := languageRequest(reloadedHandler, "GET", "/challenges/"+localeDemoID, "", preferenceCookie(locale))
		requireLocaleBody(t, locale+" reloaded page", page, want.check1, want.check2, "Historische Meldung")
	}
}

func TestLocaleInlineHintBodyThroughHintRoute(t *testing.T) {
	const id = "locale-inline"
	root := t.TempDir()
	writeLocalePackage(t, root, id, `apiVersion: cktrain.dev/v1alpha1
kind: Challenge
metadata:
  id: locale-inline
  titleI18n: {en: Inline Title, de: Inline-Titel}
spec:
  cluster: kind
  summaryI18n: {en: Inline summary, de: Inline-Zusammenfassung}
  instructionsI18n:
    en: [Inline step]
    de: [Inline-Schritt]
  hints:
    - titleI18n: {en: Inline Hint Title, de: Inline-Hinweistitel}
      textI18n:
        en: |
          **Inspect** the namespace.
        de: |
          **Prüfe** den Namespace.
  solution:
    file: solution.yaml
  checks:
    - id: check-one
      type: resource_exists
      messageI18n: {en: English check message, de: Deutsche Prüfmeldung}
      resource: {apiVersion: v1, kind: Namespace, name: default}
`)
	s := newLocaleFixtureServer(t, root, Config{DefaultLocale: "en"})
	handler := s.Routes()
	for _, tc := range []struct {
		locale, title, content string
	}{
		{"de", "Inline-Hinweistitel", "**Prüfe** den Namespace.\n"},
		{"en", "Inline Hint Title", "**Inspect** the namespace.\n"},
	} {
		w := languageRequest(handler, "GET", "/api/challenges/"+id+"/hints/1", "", preferenceCookie(tc.locale))
		hint := decodeLocaleJSON(t, w)
		if hint["title"] != tc.title || hint["content"] != tc.content {
			t.Fatalf("%s hint = %#v, want title %q and content %q", tc.locale, hint, tc.title, tc.content)
		}
		if got := w.Header().Get("Content-Language"); got != tc.locale {
			t.Fatalf("%s Content-Language = %q", tc.locale, got)
		}
		if got := w.Header().Get("Vary"); !strings.Contains(got, "Accept-Language") || !strings.Contains(got, "Cookie") {
			t.Fatalf("%s Vary = %q", tc.locale, got)
		}
	}
}

func TestLocaleUnknownCheckMessagePreserved(t *testing.T) {
	root := t.TempDir()
	writeLocalePackage(t, root, localeDemoID, fullLocaleChallengeYAML(localeDemoID))
	progressPath := filepath.Join(t.TempDir(), "progress.json")
	s := newLocaleFixtureServer(t, root, Config{DefaultLocale: "en", ProgressFile: progressPath})
	seeded := []progress.CheckResult{
		{ID: "check-one", Message: "Deutsche Prüfmeldung", Passed: true},
		{ID: "retired-check", Message: "Historische Meldung", Passed: false},
	}
	if err := s.progress.RecordVerification(localeDemoID, seeded, false); err != nil {
		t.Fatal(err)
	}
	beforeFile, err := os.ReadFile(progressPath) //nolint:gosec // path is a test-controlled temporary progress file.
	if err != nil {
		t.Fatal(err)
	}
	handler := s.Routes()
	for _, locale := range []string{"de", "en"} {
		want := localeDemoTexts[locale]
		page := languageRequest(handler, "GET", "/challenges/"+localeDemoID, "", preferenceCookie(locale))
		requireLocaleBody(t, locale+" page", page, want.check1, "Historische Meldung")
	}
	afterFile, err := os.ReadFile(progressPath) //nolint:gosec // path is a test-controlled temporary progress file.
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(beforeFile, afterFile) {
		t.Fatalf("rendering changed progress file: %s", afterFile)
	}

	challenge, ok := s.challenges.Get(localeDemoID)
	if !ok {
		t.Fatal("challenge fixture missing")
	}
	third := (localeChoice{active: "fr"}).results(challenge, seeded)
	if len(third) != 2 || third[0].Message != localeDemoTexts["en"].check1 || third[1].Message != "Historische Meldung" {
		t.Fatalf("third-locale results = %#v", third)
	}

	withoutEntry := challenge
	withoutEntry.Spec.Checks = append([]challenges.Check(nil), challenge.Spec.Checks...)
	withoutEntry.Spec.Checks[0].MessageI18n = challenges.LocalizedText{"de": "   ", "en": ""}
	knownWithoutEntry := (localeChoice{active: "de"}).results(withoutEntry, seeded)
	if len(knownWithoutEntry) != 2 || knownWithoutEntry[0].Message != "" || knownWithoutEntry[1].Message != "Historische Meldung" {
		t.Fatalf("known check without map entry = %#v", knownWithoutEntry)
	}
}

func TestLocaleTextFallbackOrderWithPerFieldTranslation(t *testing.T) {
	root := t.TempDir()
	writeLocalePackage(t, root, localeDemoID, fullLocaleChallengeYAML(localeDemoID))
	s := newLocaleFixtureServer(t, root, Config{DefaultLocale: "de"})
	challenge, ok := s.challenges.Get(localeDemoID)
	if !ok {
		t.Fatal("challenge fixture missing")
	}
	withFrench := challenge
	withFrench.Metadata.Title = "Legacy title"
	withFrench.Metadata.TitleI18n = challenges.LocalizedText{"fr": "Titre français", "en": "English Title", "de": "Deutscher Titel"}
	withFrench.Spec.Summary = "Legacy summary"
	withFrench.Spec.InstructionsI18n = map[string][]string{
		"fr": {"Étape française"},
		"en": {localeDemoTexts["en"].step1, localeDemoTexts["en"].step2},
	}
	choice := s.requestLocale(httptest.NewRecorder(), httptest.NewRequest("GET", "/challenges?lang=fr", nil))
	if choice.active != "de" {
		t.Fatalf("configured default = %q, want de", choice.active)
	}
	choice.active = "fr"
	localized := choice.challenge(withFrench)
	if localized.Metadata.Title != "Titre français" {
		t.Fatalf("active-locale title = %q", localized.Metadata.Title)
	}
	if !reflect.DeepEqual(localized.Spec.Instructions, []string{"Étape française"}) {
		t.Fatalf("active-locale instructions = %#v", localized.Spec.Instructions)
	}
	if localized.Spec.Summary != localeDemoTexts["en"].summary || localized.Spec.Hints[0].Title != localeDemoTexts["en"].hintTitle {
		t.Fatalf("missing fr fields did not fall back to English: summary=%q hint=%q", localized.Spec.Summary, localized.Spec.Hints[0].Title)
	}

	for _, tc := range []struct {
		active string
		values challenges.LocalizedText
		want   string
	}{
		{"fr", challenges.LocalizedText{"fr": "Français", "en": "English"}, "Français"},
		{"de", challenges.LocalizedText{"fr": "Français", "en": "English"}, "English"},
		{"fr", challenges.LocalizedText{"fr": "   ", "en": "English"}, "English"},
		{"de", challenges.LocalizedText{"fr": "Français", "en": "   "}, ""},
		{"de", challenges.LocalizedText{"fr": "Français"}, ""},
	} {
		if got := (localeChoice{active: tc.active}).text(tc.values); got != tc.want {
			t.Fatalf("active %q values %#v: got %q, want %q", tc.active, tc.values, got, tc.want)
		}
	}
}

func TestLocaleChallengeInstructionSelection(t *testing.T) {
	root := t.TempDir()
	writeLocalePackage(t, root, localeDemoID, fullLocaleChallengeYAML(localeDemoID))
	s := newLocaleFixtureServer(t, root, Config{DefaultLocale: "de"})
	choice := s.requestLocale(httptest.NewRecorder(), httptest.NewRequest("GET", "/challenges?lang=de", nil))
	if choice.active != "de" {
		t.Fatalf("active locale = %q, want de", choice.active)
	}
	challenge, ok := s.challenges.Get(localeDemoID)
	if !ok {
		t.Fatal("challenge fixture missing")
	}
	original := []string{"Original step one", "Original step two"}
	english := []string{"English step one", "English step two"}
	challenge.Spec.Instructions = original
	challenge.Spec.InstructionsI18n = map[string][]string{"de": {}, "en": english}

	if got := choice.challenge(challenge).Spec.Instructions; !reflect.DeepEqual(got, english) {
		t.Fatalf("empty selected-locale list: got %#v, want %#v", got, english)
	}

	challenge.Spec.InstructionsI18n["en"] = []string{}
	challenge.Metadata.Title = "Original title"
	challenge.Metadata.TitleI18n = challenges.LocalizedText{}
	if got := choice.challenge(challenge); len(got.Spec.Instructions) != 0 || got.Metadata.Title != "" {
		t.Fatalf("no usable entries: instructions=%#v title=%q", got.Spec.Instructions, got.Metadata.Title)
	}
}

func TestLocaleEmptyUsableEntriesRenderPagesWithoutSteps(t *testing.T) {
	root := t.TempDir()
	writeLocalePackage(t, root, localeDemoID, fullLocaleChallengeYAML(localeDemoID))
	s := newLocaleFixtureServer(t, root, Config{DefaultLocale: "en"})
	challenge, ok := s.challenges.Get(localeDemoID)
	if !ok {
		t.Fatal("challenge fixture missing")
	}
	challenge.Metadata.Title = "Canonical Title"
	challenge.Metadata.TitleI18n = challenges.LocalizedText{"de": "   ", "en": ""}
	challenge.Spec.Summary = "Canonical Summary"
	challenge.Spec.SummaryI18n = challenges.LocalizedText{"de": "", "en": " "}
	challenge.Spec.Instructions = []string{"Canonical step"}
	challenge.Spec.InstructionsI18n = map[string][]string{"de": {}, "en": {}}
	challenge.Spec.Hints = append([]challenges.Hint(nil), challenge.Spec.Hints...)
	challenge.Spec.Hints[0].Title = "Canonical Hint"
	challenge.Spec.Hints[0].TitleI18n = challenges.LocalizedText{"de": " ", "en": ""}

	locale := localeChoice{active: "de"}
	localized := locale.challenge(challenge)
	if localized.Metadata.Title != "" || localized.Spec.Summary != "" ||
		len(localized.Spec.Instructions) != 0 || localized.Spec.Hints[0].Title != "" {
		t.Fatalf("no usable map entries: title=%q summary=%q instructions=%#v hints=%#v",
			localized.Metadata.Title, localized.Spec.Summary, localized.Spec.Instructions, localized.Spec.Hints)
	}
	if got := locale.results(localized, nil); len(got) != 0 {
		t.Fatalf("nil results = %#v", got)
	}
	if got := locale.results(localized, []progress.CheckResult{}); len(got) != 0 {
		t.Fatalf("empty results = %#v", got)
	}

	for _, name := range []string{"index", "challenge"} {
		var data any
		if name == "index" {
			data = challengeListPageData{Locale: "de", Languages: s.languages(), Challenges: []challengeListItem{{Challenge: localized}}}
		} else {
			data = challengePageData{Locale: "de", Languages: s.languages(), Challenge: localized}
		}
		w := httptest.NewRecorder()
		s.render(w, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/challenges/"+localeDemoID, nil), name, data)
		if w.Code != http.StatusOK {
			t.Fatalf("render %s: status %d: %s", name, w.Code, w.Body.String())
		}
		body := w.Body.String()
		for _, canonical := range []string{"Canonical Title", "Canonical Summary", "Canonical step", "Canonical Hint"} {
			if strings.Contains(body, canonical) {
				t.Fatalf("render %s leaked canonical text %q", name, canonical)
			}
		}
		if name == "challenge" {
			start, end := strings.Index(body, "<ol>"), strings.Index(body, "</ol>")
			if start < 0 || end <= start || strings.Contains(body[start:end], "<li>") {
				t.Fatalf("detail rendered steps: %s", body)
			}
		}
	}
}

func TestLocaleLocalizationLeavesRegistryChallengeUntouched(t *testing.T) {
	root := t.TempDir()
	writeLocalePackage(t, root, localeDemoID, fullLocaleChallengeYAML(localeDemoID))
	s := newLocaleFixtureServer(t, root, Config{DefaultLocale: "en"})
	s.loadTarget = func(context.Context) (*kube.Target, error) { return newFakeTarget("immutable"), nil }
	s.verifierFactory = func(*kube.Target) (challengeVerifier, error) { return &fakeVerifier{}, nil }
	handler := s.Routes()
	before, ok := s.challenges.Get(localeDemoID)
	if !ok {
		t.Fatal("challenge fixture missing")
	}
	wantTitle := "English Title"
	wantSummary := "English summary"
	wantInstructions := []string{"First English step", "Second English step"}
	wantHintTitle := "English Hint Title"
	beforeChecks := append([]challenges.Check(nil), before.Spec.Checks...)

	for _, locale := range []string{"de", "en"} {
		cookie := preferenceCookie(locale)
		for _, path := range []string{
			"/challenges",
			"/challenges/" + localeDemoID,
			"/api/challenges/" + localeDemoID + "/hints/1",
			"/api/challenges/" + localeDemoID + "/solution",
		} {
			w := languageRequest(handler, http.MethodGet, path, "", cookie)
			if w.Code != http.StatusOK {
				t.Fatalf("GET %s: status %d: %s", path, w.Code, w.Body.String())
			}
		}
		w := languageRequest(handler, http.MethodPost, "/api/challenges/"+localeDemoID+"/verify", "", cookie)
		if w.Code != http.StatusOK {
			t.Fatalf("POST verify: status %d: %s", w.Code, w.Body.String())
		}
	}

	thirdCopy := before
	localized := (localeChoice{active: "fr"}).challenge(thirdCopy)
	if localized.Metadata.Title != wantTitle {
		t.Fatalf("third-locale title = %q", localized.Metadata.Title)
	}
	localized.Spec.Instructions[0] = "MUTATED instruction"
	localized.Spec.Hints[0].Title = "MUTATED hint title"

	after, ok := s.challenges.Get(localeDemoID)
	if !ok {
		t.Fatal("challenge fixture missing after requests")
	}
	for label, c := range map[string]challenges.Challenge{"registry": after, "caller copy": thirdCopy} {
		if c.Metadata.Title != wantTitle || c.Metadata.TitleI18n["en"] != wantTitle ||
			c.Spec.Summary != wantSummary || c.Spec.SummaryI18n["en"] != wantSummary ||
			!reflect.DeepEqual(c.Spec.Instructions, wantInstructions) ||
			!reflect.DeepEqual(c.Spec.InstructionsI18n["en"], wantInstructions) ||
			len(c.Spec.Hints) != 1 || c.Spec.Hints[0].Title != wantHintTitle ||
			c.Spec.Hints[0].TitleI18n["en"] != wantHintTitle {
			t.Fatalf("%s challenge changed after localized mutation: title=%q titleI18n=%q summary=%q instructions=%#v instructionsI18n=%#v hints=%#v",
				label, c.Metadata.Title, c.Metadata.TitleI18n["en"], c.Spec.Summary, c.Spec.Instructions, c.Spec.InstructionsI18n["en"], c.Spec.Hints)
		}
	}
	if !reflect.DeepEqual(after.Spec.Checks, beforeChecks) {
		t.Fatalf("registry checks changed: %#v", after.Spec.Checks)
	}
}
