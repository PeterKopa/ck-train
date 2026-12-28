package app

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/PeterKopa/ck-train/internal/challenges"
	"github.com/PeterKopa/ck-train/internal/kube"
)

func newSecurityTestServer(t *testing.T, loadErr error) (*Server, *fakeProgressStore) {
	t.Helper()
	registry := buildResetChallengeRegistry(t, "basic-workload")
	progressStore := &fakeProgressStore{}
	templates, err := parseTemplates()
	if err != nil {
		t.Fatalf("parse templates: %v", err)
	}
	server := &Server{
		challenges:  registry,
		progress:    progressStore,
		templates:   templates,
		terminalSem: make(chan struct{}, maxConcurrentTerminals),
		loadTarget: func(context.Context) (*kube.Target, error) {
			if loadErr != nil {
				return nil, loadErr
			}
			return newFakeTarget("stable"), nil
		},
		runnerFactory:   func(string) manifestRunner { return &fakeRunner{} },
		verifierFactory: func(*kube.Target) (challengeVerifier, error) { return &fakeVerifier{}, nil },
	}
	return server, progressStore
}

func TestHTTPRequestIDsHeadersAndCachePolicy(t *testing.T) {
	server, _ := newSecurityTestServer(t, nil)
	handler := server.Routes()
	failServer, _ := newSecurityTestServer(t, errors.New("SECRET_HTTP_DIAGNOSTIC_MARKER"))
	failHandler := failServer.Routes()

	tests := []struct {
		name           string
		method         string
		path           string
		origin         string
		wantStatus     int
		wantNoStore    bool
		wantBodyMarker string
		failingTarget  bool
	}{
		{"challenges page", http.MethodGet, "/challenges", "", http.StatusOK, false, "ck-train", false},
		{"static asset unchanged", http.MethodGet, "/static/style.css", "", http.StatusOK, false, "", false},
		{"start success", http.MethodPost, "/api/challenges/basic-workload/start", "http://127.0.0.1:8080", http.StatusOK, false, "", false},
		{"start origin rejection", http.MethodPost, "/api/challenges/basic-workload/start", "", http.StatusForbidden, false, "trusted same-origin request required", false},
		{"start unknown challenge", http.MethodPost, "/api/challenges/missing/start", "http://127.0.0.1:8080", http.StatusNotFound, false, "challenge not found", false},
		{"verify target failure", http.MethodPost, "/api/challenges/basic-workload/verify", "http://127.0.0.1:8080", http.StatusBadGateway, false, "challenge verify failed", true},
		{"hint missing", http.MethodGet, "/api/challenges/basic-workload/hints/2", "http://127.0.0.1:8080", http.StatusNotFound, true, "hint not found", false},
		{"hint origin rejection", http.MethodGet, "/api/challenges/basic-workload/hints/1", "", http.StatusForbidden, true, "trusted same-origin request required", false},
		{"solution origin rejection", http.MethodGet, "/api/challenges/basic-workload/solution", "", http.StatusForbidden, true, "trusted same-origin request required", false},
		{"unknown html page", http.MethodGet, "/challenges/missing", "", http.StatusNotFound, false, "challenge not found", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "http://127.0.0.1:8080"+tc.path, nil)
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			req.Header.Set("X-Request-ID", "client-supplied-id")
			rec := httptest.NewRecorder()
			activeHandler := handler
			if tc.failingTarget {
				activeHandler = failHandler
			}
			activeHandler.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("got status %d want %d, body=%s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			id := rec.Header().Get(requestIDHeader)
			if id == "" || id == "client-supplied-id" {
				t.Fatalf("expected server-generated request ID, got %q", id)
			}
			if strings.HasPrefix(tc.path, "/api/") && rec.Code >= 400 {
				body := decodeAPIError(t, rec)
				assertRequestIDMatches(t, rec, body)
			}
			if tc.path == "/challenges/missing" {
				if !strings.Contains(rec.Body.String(), "Request ID: "+id) {
					t.Fatalf("HTML error missing request ID %q: %s", id, rec.Body.String())
				}
			}
			if tc.wantBodyMarker != "" && !strings.Contains(rec.Body.String(), tc.wantBodyMarker) {
				t.Fatalf("missing %q in body: %s", tc.wantBodyMarker, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), "SECRET_HTTP_DIAGNOSTIC_MARKER") {
				t.Fatalf("internal diagnostic leaked into response: %s", rec.Body.String())
			}
			if got := rec.Header().Get("Cache-Control"); (got == "no-store") != tc.wantNoStore {
				t.Fatalf("Cache-Control = %q, want no-store=%t", got, tc.wantNoStore)
			}
			for header, want := range map[string]string{
				"X-Content-Type-Options":       "nosniff",
				"X-Frame-Options":              "DENY",
				"Referrer-Policy":              "same-origin",
				"Cross-Origin-Opener-Policy":   "same-origin",
				"Cross-Origin-Resource-Policy": "same-origin",
			} {
				if got := rec.Header().Get(header); got != want {
					t.Fatalf("%s = %q, want %q", header, got, want)
				}
			}
			csp := rec.Header().Get("Content-Security-Policy")
			if !strings.Contains(csp, "default-src 'self'") || !strings.Contains(csp, "script-src 'self' 'nonce-") || !strings.Contains(csp, "connect-src 'self'") {
				t.Fatalf("unexpected CSP: %q", csp)
			}
		})
	}
}

func TestHintAndSolutionSuccessSetNoStore(t *testing.T) {
	server, _ := newSecurityTestServer(t, nil)
	handler := server.Routes()
	hintPath := "/api/challenges/basic-workload/hints/1"
	solutionPath := "/api/challenges/basic-workload/solution"

	germanRequest := func(path string) *httptest.ResponseRecorder {
		req := trustedRequest(http.MethodGet, "http://127.0.0.1:8080"+path)
		req.Header.Set("Accept-Language", "de")
		req.AddCookie(preferenceCookie("de"))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	records := map[string]*httptest.ResponseRecorder{}
	for _, path := range []string{hintPath, solutionPath} {
		rec := germanRequest(path)
		records[path] = rec
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: got %d want 200, body=%s", path, rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Fatalf("GET %s: Cache-Control = %q, want no-store", path, got)
		}
		if rec.Header().Get(requestIDHeader) == "" {
			t.Fatalf("GET %s: missing request ID", path)
		}
	}

	var hint struct {
		Title, Content string
	}
	if err := json.Unmarshal(records[hintPath].Body.Bytes(), &hint); err != nil {
		t.Fatalf("decode hint: %v", err)
	}
	if hint.Title != "Hint 1" || hint.Content != "test hint\n" {
		t.Fatalf("German hint through en fallback = %#v", hint)
	}

	var solution map[string]any
	if err := json.Unmarshal(records[solutionPath].Body.Bytes(), &solution); err != nil {
		t.Fatalf("decode solution: %v", err)
	}
	if _, exists := solution["explanation"]; exists {
		t.Fatalf("unexpected explanation in solution: %#v", solution)
	}
	if content, _ := solution["content"].(string); !strings.Contains(content, "kind: Namespace") {
		t.Fatalf("solution content missing manifest: %#v", solution)
	}

	challenge, ok := server.challenges.Get("basic-workload")
	if !ok {
		t.Fatal("basic-workload fixture missing")
	}
	if err := os.Remove(filepath.Join(challenge.BaseDir, "hint.md")); err != nil {
		t.Fatalf("remove hint fixture file: %v", err)
	}
	rec := germanRequest(hintPath)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s after hint file removal: got %d want 200, body=%s", hintPath, rec.Code, rec.Body.String())
	}
	hint = struct{ Title, Content string }{}
	if err := json.Unmarshal(rec.Body.Bytes(), &hint); err != nil {
		t.Fatalf("decode hint after removal: %v", err)
	}
	if hint.Title != "Hint 1" || hint.Content != "test hint\n" {
		t.Fatalf("hint after file removal = %#v", hint)
	}
}

func TestHintWhitespaceOnlySnapshot(t *testing.T) {
	const id = "whitespace-hint"
	dir := filepath.Join(t.TempDir(), id)
	writeServerFixtureFile(t, filepath.Join(dir, "solution.yaml"))
	if err := os.WriteFile(filepath.Join(dir, "hint.md"), []byte("   \n\t \n"), 0o600); err != nil {
		t.Fatalf("write whitespace hint fixture: %v", err)
	}
	challengeYAML := "apiVersion: cktrain.dev/v1alpha1\nkind: Challenge\n" +
		"metadata:\n  id: " + id + "\n  title: Test\n  difficulty: beginner\n  tags: []\n" +
		"spec:\n  cluster: kind\n  summary: test\n  instructions: [step]\n" +
		"  hints:\n    - title: Hint 1\n      file: hint.md\n" +
		"  solution:\n    file: solution.yaml\n" +
		"  checks:\n    - id: c1\n      type: resource_exists\n      message: must exist\n" +
		"      resource:\n        apiVersion: v1\n        kind: Namespace\n        name: test\n"
	if err := os.WriteFile(filepath.Join(dir, "challenge.yaml"), []byte(challengeYAML), 0o600); err != nil {
		t.Fatalf("write challenge fixture: %v", err)
	}
	registry, err := challenges.LoadDir(filepath.Dir(dir))
	if err != nil {
		t.Fatalf("load challenges: %v", err)
	}
	server, progressStore := newSecurityTestServer(t, nil)
	server.challenges = registry

	req := trustedRequest(http.MethodGet, "http://127.0.0.1:8080/api/challenges/"+id+"/hints/1")
	req.Header.Set("Accept-Language", "de")
	req.AddCookie(preferenceCookie("de"))
	rec := httptest.NewRecorder()
	server.Routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET whitespace hint: got %d want 200, body=%s", rec.Code, rec.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode hint: %v", err)
	}
	if payload["ok"] != true || payload["level"] != float64(1) || payload["title"] != "Hint 1" || payload["content"] != "" {
		t.Fatalf("whitespace hint payload = %#v", payload)
	}
	if len(progressStore.recordHintCalls) != 1 || progressStore.recordHintCalls[0] != 1 {
		t.Fatalf("hint progress calls = %v, want [1]", progressStore.recordHintCalls)
	}
}

type failingHintProgressStore struct {
	*fakeProgressStore
}

func (f *failingHintProgressStore) RecordHint(_ string, _ int) error {
	return errors.New("progress store offline")
}

func TestHintRouteLevelValidationAndProgressFailure(t *testing.T) {
	_ = captureSlogLogs(t)
	server, progressStore := newSecurityTestServer(t, nil)
	handler := server.Routes()
	const base = "http://127.0.0.1:8080/api/challenges/basic-workload/hints/"

	for _, level := range []string{"0", "-1", "abc"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, trustedRequest(http.MethodGet, base+level))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("GET hints/%s: got %d want 400, body=%s", level, rec.Code, rec.Body.String())
		}
		if body := decodeAPIError(t, rec); body.Error != "hint level must be >= 1" {
			t.Fatalf("GET hints/%s error = %q", level, body.Error)
		}
	}
	if len(progressStore.recordHintCalls) != 0 {
		t.Fatalf("invalid level recorded progress: %v", progressStore.recordHintCalls)
	}

	req := trustedRequest(http.MethodGet, base+"1")
	req.Header.Set("Accept-Language", "de")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET hints/1: got %d want 200, body=%s", rec.Code, rec.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode hint: %v", err)
	}
	if payload["ok"] != true || payload["level"] != float64(1) || payload["title"] != "Hint 1" || payload["content"] != "test hint\n" {
		t.Fatalf("hint payload = %#v", payload)
	}
	if len(progressStore.recordHintCalls) != 1 || progressStore.recordHintCalls[0] != 1 {
		t.Fatalf("hint progress calls = %v, want [1]", progressStore.recordHintCalls)
	}

	server.progress = &failingHintProgressStore{fakeProgressStore: progressStore}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, trustedRequest(http.MethodGet, base+"1"))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("GET hints/1 with progress failure: got %d want 500, body=%s", rec.Code, rec.Body.String())
	}
	if body := decodeAPIError(t, rec); body.Error != "progress update failed" {
		t.Fatalf("progress failure error = %q", body.Error)
	}
}

type slogRecord struct {
	Level            string `json:"level"`
	Msg              string `json:"msg"`
	RequestID        string `json:"requestId"`
	Challenge        string `json:"challenge"`
	Bytes            int    `json:"bytes"`
	Status           int    `json:"status"`
	Error            string `json:"error"`
	Operation        string `json:"operation"`
	ErrorType        string `json:"errorType"`
	ErrorCategory    string `json:"errorCategory"`
	Command          string `json:"command"`
	CommandOperation string `json:"commandOperation"`
	CommandExitCode  int    `json:"commandExitCode"`
	StderrPresent    bool   `json:"stderrPresent"`
}

type markerDiagnosticError struct{}

func (markerDiagnosticError) Error() string { return "SECRET_DIAGNOSTIC_MARKER in error text" }
func (markerDiagnosticError) ErrorCategory() string {
	return "classified_failure"
}
func (markerDiagnosticError) DiagnosticAttrs() []any {
	return []any{"diagnosticCode", "E53", "secretFree", true}
}

func findSlogRecord(t *testing.T, logs string, predicate func(slogRecord) bool) slogRecord {
	t.Helper()
	scanner := bufio.NewScanner(strings.NewReader(logs))
	for scanner.Scan() {
		var record slogRecord
		if err := json.Unmarshal(scanner.Bytes(), &record); err != nil {
			continue
		}
		if predicate(record) {
			return record
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan logs: %v", err)
	}
	return slogRecord{}
}

func TestSafeErrorAttrsAndServerDiagnosticMetadata(t *testing.T) {
	attrs := safeErrorAttrs(markerDiagnosticError{})
	joined := fmt.Sprint(attrs)
	if strings.Contains(joined, "SECRET_DIAGNOSTIC_MARKER") {
		t.Fatalf("safeErrorAttrs exposed raw error text: %s", joined)
	}
	for _, want := range []string{"errorType", "app.markerDiagnosticError", "errorCategory", "classified_failure", "diagnosticCode", "E53"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected safe diagnostic metadata %q in %s", want, joined)
		}
	}

	logs := captureSlogLogs(t)
	server, _ := newSecurityTestServer(t, errors.New("SECRET_TARGET_DIAGNOSTIC_MARKER"))
	rec := httptest.NewRecorder()
	server.Routes().ServeHTTP(rec, trustedRequest(http.MethodPost, "http://127.0.0.1:8080/api/challenges/basic-workload/start"))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502, got %d body=%s", rec.Code, rec.Body.String())
	}
	body := decodeAPIError(t, rec)
	assertRequestIDMatches(t, rec, body)
	if strings.Contains(rec.Body.String(), "SECRET_TARGET_DIAGNOSTIC_MARKER") || strings.Contains(logs.String(), "SECRET_TARGET_DIAGNOSTIC_MARKER") {
		t.Fatalf("secret marker leaked into response or logs:\nresponse=%s\nlogs=%s", rec.Body.String(), logs.String())
	}
	errorLog := findSlogRecord(t, logs.String(), func(r slogRecord) bool {
		return r.Msg == "http error" && r.RequestID == body.RequestID
	})
	if errorLog.Operation != "start_challenge" || errorLog.ErrorType == "" || errorLog.ErrorCategory != "operation_failed" {
		t.Fatalf("expected safe diagnostic metadata on error log, got %+v", errorLog)
	}
}

func TestClusterCommandErrorLogsSafeDiagnosticMetadataOnly(t *testing.T) {
	logs := captureSlogLogs(t)
	binDir := t.TempDir()
	stub := "#!/bin/bash\necho 'SECRET_KIND_STDERR_MARKER=topsecret' >&2\nexit 7\n"
	if err := os.WriteFile(filepath.Join(binDir, "kind"), []byte(stub), 0o700); err != nil { //nolint:gosec // test stub must be executable.
		t.Fatalf("write kind stub: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CKTRAIN_KIND_CLUSTER", "test")

	server, _ := newSecurityTestServer(t, nil)
	server.clusterManager = kube.NewClusterManager()
	rec := httptest.NewRecorder()
	server.Routes().ServeHTTP(rec, trustedRequest(http.MethodPost, "http://127.0.0.1:8080/api/cluster/kind/create"))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502, got %d body=%s", rec.Code, rec.Body.String())
	}
	body := decodeAPIError(t, rec)
	assertRequestIDMatches(t, rec, body)
	if body.Error != "kind cluster create failed" {
		t.Fatalf("unexpected client error: %q", body.Error)
	}
	if strings.Contains(rec.Body.String(), "SECRET_KIND_STDERR_MARKER") || strings.Contains(logs.String(), "SECRET_KIND_STDERR_MARKER") || strings.Contains(logs.String(), "topsecret") {
		t.Fatalf("kind stderr leaked into response or logs:\nresponse=%s\nlogs=%s", rec.Body.String(), logs.String())
	}
	errorLog := findSlogRecord(t, logs.String(), func(r slogRecord) bool {
		return r.Msg == "http error" && r.RequestID == body.RequestID
	})
	if errorLog.ErrorType != "*kube.CommandError" || errorLog.ErrorCategory != "command_failed" ||
		errorLog.Command != "kind" || errorLog.CommandOperation != "create cluster" ||
		errorLog.CommandExitCode != 7 || !errorLog.StderrPresent || errorLog.Operation != "kind_create" {
		t.Fatalf("expected safe command diagnostic metadata, got %+v", errorLog)
	}
}

func TestHeadHintAndSolutionReturnMethodNotAllowed(t *testing.T) {
	_ = captureSlogLogs(t)
	server, progressStore := newSecurityTestServer(t, nil)
	handler := server.Routes()

	for _, path := range []string{
		"/api/challenges/basic-workload/hints/1",
		"/api/challenges/basic-workload/solution",
	} {
		for _, trusted := range []bool{true, false} {
			req := httptest.NewRequest(http.MethodHead, "http://127.0.0.1:8080"+path, nil)
			if trusted {
				req.Header.Set("Origin", "http://127.0.0.1:8080")
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusMethodNotAllowed {
				t.Fatalf("HEAD %s (trusted=%t): got %d want 405, body=%s", path, trusted, rec.Code, rec.Body.String())
			}
			body := decodeAPIError(t, rec)
			assertRequestIDMatches(t, rec, body)
			if body.Error != "method not allowed" {
				t.Fatalf("HEAD %s: unexpected error %q", path, body.Error)
			}
			if got := rec.Header().Get("Cache-Control"); got != "no-store" {
				t.Fatalf("HEAD %s: Cache-Control = %q, want no-store", path, got)
			}
		}
	}

	if len(progressStore.recordHintCalls) != 0 || len(progressStore.recordSolutionCalls) != 0 {
		t.Fatalf("HEAD must not record progress: hint=%v solution=%v", progressStore.recordHintCalls, progressStore.recordSolutionCalls)
	}

	for _, path := range []string{
		"/api/challenges/basic-workload/hints/1",
		"/api/challenges/basic-workload/solution",
	} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, trustedRequest(http.MethodGet, "http://127.0.0.1:8080"+path))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: got %d want 200, body=%s", path, rec.Code, rec.Body.String())
		}
	}
	if len(progressStore.recordHintCalls) != 1 || len(progressStore.recordSolutionCalls) != 1 {
		t.Fatalf("GET must record progress: hint=%v solution=%v", progressStore.recordHintCalls, progressStore.recordSolutionCalls)
	}
}

func TestTerminalPreSetupOriginAndUpgradeChecks(t *testing.T) {
	_ = captureSlogLogs(t)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)

	var loads atomic.Int64
	server := &Server{
		challenges:  buildResetChallengeRegistry(t, "basic-workload"),
		progress:    &fakeProgressStore{},
		terminalSem: make(chan struct{}, maxConcurrentTerminals),
		loadTarget: func(context.Context) (*kube.Target, error) {
			loads.Add(1)
			return newFakeTarget("precheck"), nil
		},
	}
	handler := server.Routes()
	path := "http://127.0.0.1:8080/api/challenges/basic-workload/terminal"

	assertNoSetupArtifacts := func() {
		t.Helper()
		if len(server.terminalSem) != 0 {
			t.Fatalf("terminal semaphore changed: %d", len(server.terminalSem))
		}
		for _, prefix := range []string{"ck-train-tools-", "ck-train-shell-", "ck-train-target-"} {
			if leftovers := tempDirEntriesWithPrefix(tmp, prefix); len(leftovers) != 0 {
				t.Fatalf("temporary %s dirs created before prechecks passed: %v", prefix, leftovers)
			}
		}
	}

	shortKey := base64.StdEncoding.EncodeToString([]byte("short"))
	validKey := "dGhlIHNhbXBsZSBub25jZQ=="
	for _, tc := range []struct {
		name       string
		origin     string
		upgrade    bool
		mutate     func(*http.Request)
		wantStatus int
		wantError  string
	}{
		{"missing origin", "", false, nil, http.StatusForbidden, "trusted same-origin request required"},
		{"untrusted origin", "http://example.com:8080", true, nil, http.StatusForbidden, "trusted same-origin request required"},
		{"trusted origin without upgrade", "http://127.0.0.1:8080", false, nil, http.StatusUpgradeRequired, "websocket upgrade required"},
		{"unsupported websocket version", "http://127.0.0.1:8080", true, func(r *http.Request) { r.Header.Set("Sec-WebSocket-Version", "12") }, http.StatusUpgradeRequired, "websocket upgrade required"},
		{"missing websocket version", "http://127.0.0.1:8080", true, func(r *http.Request) { r.Header.Del("Sec-WebSocket-Version") }, http.StatusUpgradeRequired, "websocket upgrade required"},
		{"duplicate websocket version", "http://127.0.0.1:8080", true, func(r *http.Request) { r.Header.Add("Sec-WebSocket-Version", "13") }, http.StatusUpgradeRequired, "websocket upgrade required"},
		{"invalid base64 key", "http://127.0.0.1:8080", true, func(r *http.Request) { r.Header.Set("Sec-WebSocket-Key", "not-base64!!!") }, http.StatusUpgradeRequired, "websocket upgrade required"},
		{"wrong length key", "http://127.0.0.1:8080", true, func(r *http.Request) { r.Header.Set("Sec-WebSocket-Key", shortKey) }, http.StatusUpgradeRequired, "websocket upgrade required"},
		{"missing key", "http://127.0.0.1:8080", true, func(r *http.Request) { r.Header.Del("Sec-WebSocket-Key") }, http.StatusUpgradeRequired, "websocket upgrade required"},
		{"duplicate key", "http://127.0.0.1:8080", true, func(r *http.Request) { r.Header.Add("Sec-WebSocket-Key", validKey) }, http.StatusUpgradeRequired, "websocket upgrade required"},
		{"non-ASCII whitespace version prefix", "http://127.0.0.1:8080", true, func(r *http.Request) { r.Header.Set("Sec-WebSocket-Version", "\u00a013") }, http.StatusUpgradeRequired, "websocket upgrade required"},
		{"non-ASCII whitespace version suffix", "http://127.0.0.1:8080", true, func(r *http.Request) { r.Header.Set("Sec-WebSocket-Version", "13\u00a0") }, http.StatusUpgradeRequired, "websocket upgrade required"},
		{"em space version prefix", "http://127.0.0.1:8080", true, func(r *http.Request) { r.Header.Set("Sec-WebSocket-Version", "\u200313") }, http.StatusUpgradeRequired, "websocket upgrade required"},
		{"version with internal junk", "http://127.0.0.1:8080", true, func(r *http.Request) { r.Header.Set("Sec-WebSocket-Version", "1\u00a03") }, http.StatusUpgradeRequired, "websocket upgrade required"},
		{"non-ASCII whitespace key prefix", "http://127.0.0.1:8080", true, func(r *http.Request) { r.Header.Set("Sec-WebSocket-Key", "\u00a0"+validKey) }, http.StatusUpgradeRequired, "websocket upgrade required"},
		{"non-ASCII whitespace key suffix", "http://127.0.0.1:8080", true, func(r *http.Request) { r.Header.Set("Sec-WebSocket-Key", validKey+"\u00a0") }, http.StatusUpgradeRequired, "websocket upgrade required"},
		{"space key prefix", "http://127.0.0.1:8080", true, func(r *http.Request) { r.Header.Set("Sec-WebSocket-Key", " "+validKey) }, http.StatusUpgradeRequired, "websocket upgrade required"},
		{"space key suffix", "http://127.0.0.1:8080", true, func(r *http.Request) { r.Header.Set("Sec-WebSocket-Key", validKey+" ") }, http.StatusUpgradeRequired, "websocket upgrade required"},
		{"bad token before Connection upgrade", "http://127.0.0.1:8080", true, func(r *http.Request) { r.Header.Set("Connection", "bad token, Upgrade") }, http.StatusUpgradeRequired, "websocket upgrade required"},
		{"quoted bad token before Connection upgrade", "http://127.0.0.1:8080", true, func(r *http.Request) { r.Header.Set("Connection", `"bad", Upgrade`) }, http.StatusUpgradeRequired, "websocket upgrade required"},
		{"bad token before Upgrade websocket", "http://127.0.0.1:8080", true, func(r *http.Request) { r.Header.Set("Upgrade", "bad token, websocket") }, http.StatusUpgradeRequired, "websocket upgrade required"},
		{"unterminated quote in Connection", "http://127.0.0.1:8080", true, func(r *http.Request) { r.Header.Set("Connection", `"bad, Upgrade`) }, http.StatusUpgradeRequired, "websocket upgrade required"},
		{"unterminated quote in Upgrade", "http://127.0.0.1:8080", true, func(r *http.Request) { r.Header.Set("Upgrade", `"bad, websocket`) }, http.StatusUpgradeRequired, "websocket upgrade required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if tc.upgrade {
				for key, values := range websocketUpgradeHeaders(tc.origin) {
					req.Header[key] = values
				}
			}
			if tc.mutate != nil {
				tc.mutate(req)
			}
			before := loads.Load()
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("got status %d want %d, body=%s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			body := decodeAPIError(t, rec)
			assertRequestIDMatches(t, rec, body)
			if body.Error != tc.wantError {
				t.Fatalf("got error %q want %q", body.Error, tc.wantError)
			}
			if tc.wantStatus == http.StatusUpgradeRequired {
				if got := rec.Header().Get("Upgrade"); got != "websocket" {
					t.Fatalf("expected Upgrade: websocket response header, got %q", got)
				}
			}
			if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
				t.Fatalf("X-Content-Type-Options = %q", got)
			}
			if !strings.Contains(rec.Header().Get("Content-Security-Policy"), "nonce-") {
				t.Fatalf("CSP nonce missing from precheck response: %q", rec.Header().Get("Content-Security-Policy"))
			}
			if loads.Load() != before {
				t.Fatalf("loadTarget invoked before prechecks passed: before=%d after=%d", before, loads.Load())
			}
			assertNoSetupArtifacts()
		})
	}

	// Trusted loopback alias and Referer fallback proceed past prechecks to target setup.
	server.loadTarget = func(context.Context) (*kube.Target, error) {
		loads.Add(1)
		return nil, errors.New("SECRET_PRECHECK_PROBE")
	}
	for name, mutate := range map[string]func(*http.Request){
		"loopback alias origin": func(req *http.Request) {
			for key, values := range websocketUpgradeHeaders("http://localhost:8080") {
				req.Header[key] = values
			}
		},
		"referer fallback": func(req *http.Request) {
			for key, values := range websocketUpgradeHeaders("http://127.0.0.1:8080") {
				req.Header[key] = values
			}
			req.Header.Del("Origin")
			req.Header.Set("Referer", "http://localhost:8080/challenges/basic-workload")
		},
		"HTTP space padded version": func(req *http.Request) {
			for key, values := range websocketUpgradeHeaders("http://127.0.0.1:8080") {
				req.Header[key] = values
			}
			req.Header.Set("Sec-WebSocket-Version", " 13 ")
		},
		"HTTP tab padded version": func(req *http.Request) {
			for key, values := range websocketUpgradeHeaders("http://127.0.0.1:8080") {
				req.Header[key] = values
			}
			req.Header.Set("Sec-WebSocket-Version", "\t13\t")
		},
	} {
		t.Run(name, func(t *testing.T) {
			before := loads.Load()
			req := httptest.NewRequest(http.MethodGet, path, nil)
			mutate(req)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadGateway {
				t.Fatalf("expected setup stage 502, got %d body=%s", rec.Code, rec.Body.String())
			}
			body := decodeAPIError(t, rec)
			assertRequestIDMatches(t, rec, body)
			if body.Error != "terminal setup failed" || strings.Contains(rec.Body.String(), "SECRET_PRECHECK_PROBE") {
				t.Fatalf("unexpected setup response: %s", rec.Body.String())
			}
			if loads.Load() != before+1 {
				t.Fatalf("expected target load after trusted prechecks, before=%d after=%d", before, loads.Load())
			}
			assertNoSetupArtifacts()
		})
	}
}

func TestHTTPErrorLogLevelsIncludeRequestID(t *testing.T) {
	logs := captureSlogLogs(t)
	server, _ := newSecurityTestServer(t, nil)
	handler := server.Routes()
	failServer, _ := newSecurityTestServer(t, errors.New("SECRET_LOG_MARKER"))
	failHandler := failServer.Routes()

	cases := []struct {
		method        string
		path          string
		withOrigin    bool
		failingTarget bool
		wantStatus    int
		wantLevel     string
	}{
		{http.MethodGet, "/challenges", false, false, http.StatusOK, "INFO"},
		{http.MethodPost, "/api/challenges/basic-workload/start", false, false, http.StatusForbidden, "WARN"},
		{http.MethodPost, "/api/challenges/missing/start", true, false, http.StatusNotFound, "WARN"},
		{http.MethodPost, "/api/challenges/basic-workload/verify", true, true, http.StatusBadGateway, "ERROR"},
	}

	ids := make(map[string]string)
	for _, tc := range cases {
		req := httptest.NewRequest(tc.method, "http://127.0.0.1:8080"+tc.path, nil)
		if tc.withOrigin {
			req.Header.Set("Origin", "http://127.0.0.1:8080")
		}
		rec := httptest.NewRecorder()
		activeHandler := handler
		if tc.failingTarget {
			activeHandler = failHandler
		}
		activeHandler.ServeHTTP(rec, req)
		if rec.Code != tc.wantStatus {
			t.Fatalf("%s %s: got %d want %d", tc.method, tc.path, rec.Code, tc.wantStatus)
		}
		ids[tc.path] = rec.Header().Get(requestIDHeader)
	}

	var records []slogRecord
	scanner := bufio.NewScanner(bytes.NewBufferString(logs.String()))
	for scanner.Scan() {
		var record slogRecord
		if err := json.Unmarshal(scanner.Bytes(), &record); err != nil {
			continue
		}
		if record.RequestID != "" {
			records = append(records, record)
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan logs: %v", err)
	}
	for _, tc := range cases {
		wantID := ids[tc.path]
		wantMsg := "http"
		if tc.wantStatus >= 400 {
			wantMsg = "http error"
		}
		matched := false
		for _, record := range records {
			if record.RequestID == wantID && record.Msg == wantMsg && record.Level == tc.wantLevel && record.Status == tc.wantStatus {
				matched = true
				break
			}
		}
		if !matched {
			t.Fatalf("%s %s: missing log with requestId=%q msg=%q level=%q status=%d in %s", tc.method, tc.path, wantID, wantMsg, tc.wantLevel, tc.wantStatus, logs.String())
		}
	}
	if strings.Contains(logs.String(), "SECRET_LOG_MARKER") {
		t.Fatalf("secret marker unexpectedly present in logs: %s", logs.String())
	}
}

func TestHTMLRenderFailureReturnsClean500WithRequestID(t *testing.T) {
	_ = captureSlogLogs(t)
	registry := buildResetChallengeRegistry(t, "basic-workload")
	server := &Server{
		challenges:  registry,
		progress:    &fakeProgressStore{},
		templates:   template.New("empty"),
		terminalSem: make(chan struct{}, maxConcurrentTerminals),
	}

	rec := httptest.NewRecorder()
	server.Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/challenges", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("got status %d want 500, body=%s", rec.Code, rec.Body.String())
	}
	id := rec.Header().Get(requestIDHeader)
	if id == "" || !strings.Contains(rec.Body.String(), "Request ID: "+id) {
		t.Fatalf("missing matching request ID in HTML 500: header=%q body=%s", id, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "no such template") || strings.Contains(rec.Body.String(), "html/template") || strings.Contains(rec.Body.String(), "SECRET") {
		t.Fatalf("internal template details leaked: %s", rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/html") {
		t.Fatalf("unexpected content type: %q", got)
	}

	directRec := httptest.NewRecorder()
	directReq := httptest.NewRequest(http.MethodGet, "/challenges", nil)
	server.render(directRec, directReq, "does-not-exist", nil)
	if directRec.Code != http.StatusInternalServerError {
		t.Fatalf("direct render: got %d want 500", directRec.Code)
	}
	directID := directRec.Header().Get(requestIDHeader)
	if directID == "" || !strings.Contains(directRec.Body.String(), "Request ID: "+directID) {
		t.Fatalf("direct render missing request ID: header=%q body=%s", directID, directRec.Body.String())
	}
}

func TestClusterHandlersReturnSanitizedErrors(t *testing.T) {
	_ = captureSlogLogs(t)
	tmp := t.TempDir()
	t.Setenv("PATH", tmp)
	t.Setenv("KUBECONFIG", filepath.Join(tmp, "missing-kubeconfig"))
	t.Setenv("CKTRAIN_KIND_CLUSTER", "test")

	server, _ := newSecurityTestServer(t, nil)
	server.clusterManager = kube.NewClusterManager()
	handler := server.Routes()

	statusRec := httptest.NewRecorder()
	handler.ServeHTTP(statusRec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/cluster/status", nil))
	if statusRec.Code != http.StatusOK {
		t.Fatalf("status: got %d want 200, body=%s", statusRec.Code, statusRec.Body.String())
	}
	var statusBody struct {
		OK     bool               `json:"ok"`
		Status kube.ClusterStatus `json:"status"`
	}
	if err := json.Unmarshal(statusRec.Body.Bytes(), &statusBody); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if statusBody.Status.KindClusterName != "test" || statusBody.Status.ClusterReachable {
		t.Fatalf("unexpected status: %+v", statusBody.Status)
	}
	if statusBody.Status.Message != "kubectl nicht gefunden" {
		t.Fatalf("expected sanitized status message, got %q", statusBody.Status.Message)
	}

	for path, wantMessage := range map[string]string{
		"/api/cluster/kind/create": "kind cluster create failed",
		"/api/cluster/kind/delete": "kind cluster delete failed",
	} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, trustedRequest(http.MethodPost, "http://127.0.0.1:8080"+path))
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("POST %s: got %d want 502, body=%s", path, rec.Code, rec.Body.String())
		}
		body := decodeAPIError(t, rec)
		assertRequestIDMatches(t, rec, body)
		if body.Error != wantMessage {
			t.Fatalf("POST %s: unexpected error %q want %q", path, body.Error, wantMessage)
		}
		for _, forbidden := range []string{"executable file not found", "kind [", "no such file", "stderr"} {
			if strings.Contains(rec.Body.String(), forbidden) {
				t.Fatalf("POST %s leaked %q: %s", path, forbidden, rec.Body.String())
			}
		}
	}
}

func TestOriginPolicyLoopbackAliasesPrecedenceAndFallback(t *testing.T) {
	_ = captureSlogLogs(t)
	server, _ := newSecurityTestServer(t, nil)
	handler := server.Routes()

	tests := []struct {
		name       string
		requestURL string
		tls        bool
		origin     string
		referer    string
		wantStatus int
	}{
		{"exact loopback host", "http://127.0.0.1:8080/api/challenges/basic-workload/start", false, "http://127.0.0.1:8080", "", http.StatusOK},
		{"localhost alias", "http://127.0.0.1:8080/api/challenges/basic-workload/start", false, "http://localhost:8080", "", http.StatusOK},
		{"ipv6 alias", "http://127.0.0.1:8080/api/challenges/basic-workload/start", false, "http://[::1]:8080", "", http.StatusOK},
		{"reverse alias", "http://localhost:8080/api/challenges/basic-workload/start", false, "http://127.0.0.1:8080", "", http.StatusOK},
		{"default http port normalization", "http://127.0.0.1:80/api/challenges/basic-workload/start", false, "http://localhost", "", http.StatusOK},
		{"default https port normalization", "https://127.0.0.1:443/api/challenges/basic-workload/start", true, "https://localhost", "", http.StatusOK},
		{"port mismatch", "http://127.0.0.1:8080/api/challenges/basic-workload/start", false, "http://localhost:9090", "", http.StatusForbidden},
		{"scheme mismatch", "http://127.0.0.1:8080/api/challenges/basic-workload/start", false, "https://localhost:8080", "", http.StatusForbidden},
		{"non-loopback origin", "http://127.0.0.1:8080/api/challenges/basic-workload/start", false, "http://example.com:8080", "", http.StatusForbidden},
		{"null origin", "http://127.0.0.1:8080/api/challenges/basic-workload/start", false, "null", "", http.StatusForbidden},
		{"referer fallback when origin empty", "http://127.0.0.1:8080/api/challenges/basic-workload/start", false, "", "http://localhost:8080/challenges/basic-workload", http.StatusOK},
		{"referer fallback when origin absent", "http://127.0.0.1:8080/api/challenges/basic-workload/start", false, "", "http://[::1]:8080/challenges", http.StatusOK},
		{"valid referer cannot override invalid origin", "http://127.0.0.1:8080/api/challenges/basic-workload/start", false, "http://localhost:9090", "http://localhost:8080/challenges", http.StatusForbidden},
		{"valid referer cannot override null origin", "http://127.0.0.1:8080/api/challenges/basic-workload/start", false, "null", "http://localhost:8080/challenges", http.StatusForbidden},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tc.requestURL, nil)
			if tc.tls {
				req.TLS = &tls.ConnectionState{}
			}
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if tc.referer != "" {
				req.Header.Set("Referer", tc.referer)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("got %d want %d, body=%s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if tc.wantStatus == http.StatusForbidden {
				body := decodeAPIError(t, rec)
				assertRequestIDMatches(t, rec, body)
			}
		})
	}

	wsReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/challenges/basic-workload/terminal", nil)
	wsReq.Header.Set("Origin", "http://[::1]:8080")
	if !terminalUpgrader.CheckOrigin(wsReq) {
		t.Fatal("expected WebSocket upgrader to accept equivalent loopback alias")
	}
	wsReq.Header.Set("Origin", "http://localhost:9090")
	wsReq.Header.Set("Referer", "http://localhost:8080/challenges")
	if terminalUpgrader.CheckOrigin(wsReq) {
		t.Fatal("expected WebSocket upgrader to reject mismatched origin despite valid referer")
	}
}
