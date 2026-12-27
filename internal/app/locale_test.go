package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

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
	for _, tc := range []struct {
		origin string
		secure bool
	}{
		{"http://127.0.0.1:8080", false},
		{"http://localhost:8080", false},
		{"http://[::1]:8080", false},
		{"https://localhost", true},
		{"http://example.org", true},
	} {
		r := httptest.NewRequest("GET", tc.origin+"/challenges?lang=de", nil)
		w := httptest.NewRecorder()
		s := Server{}
		s.requestLocale(w, r)
		cookies := w.Result().Cookies()
		if len(cookies) != 1 || cookies[0].Secure != tc.secure || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteLaxMode {
			t.Errorf("%s unexpected cookie attributes: %s", tc.origin, w.Header().Get("Set-Cookie"))
		}
	}
}
