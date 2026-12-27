package app

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/PeterKopa/ck-train/internal/challenges"
	"github.com/PeterKopa/ck-train/internal/kube"
	"github.com/PeterKopa/ck-train/internal/progress"
)

//go:embed templates/*.html static/*
var embeddedFiles embed.FS

type Config struct {
	DefaultLocale  string
	EnabledLocales []string
	Address        string
	ChallengesDir  string
	ProgressFile   string
}

type Server struct {
	config         Config
	templates      *template.Template
	challenges     *challenges.Registry
	progress       progressStore
	clusterManager *kube.ClusterManager

	terminalSem chan struct{}

	// Optional test hooks; nil selects the production implementations.
	loadTarget      func(ctx context.Context) (*kube.Target, error)
	runnerFactory   func(kubeconfigPath string) manifestRunner
	verifierFactory func(target *kube.Target) (challengeVerifier, error)
}

type progressStore interface {
	Get(id string) progress.Entry
	Start(id string) error
	RecordReset(id string) error
	RecordHint(id string, level int) error
	RecordSolution(id string) error
	RecordVerification(id string, results []progress.CheckResult, solved bool) error
}

type manifestRunner interface {
	Apply(ctx context.Context, files []string) error
	Delete(ctx context.Context, files []string) error
}

type challengeVerifier interface {
	Verify(ctx context.Context, checks []challenges.Check) ([]kube.Result, error)
}

type challengeListPageData struct {
	Locale     string
	Languages  []string
	Challenges []challengeListItem
	CSPNonce   string
}

type challengeListItem struct {
	Challenge challenges.Challenge
	Progress  progress.Entry
}

type challengePageData struct {
	Locale    string
	Languages []string
	Challenge challenges.Challenge
	Progress  progress.Entry
	CSPNonce  string
}

type contextKey string

const (
	cspNonceContextKey  contextKey = "cspNonce"
	requestIDContextKey contextKey = "requestID"
	requestIDHeader                = "X-Request-ID"
)

type apiErrorResponse struct {
	OK        bool   `json:"ok"`
	Error     string `json:"error"`
	RequestID string `json:"requestId"`
}

var fallbackRequestIDCounter atomic.Uint64

func NewServer(config Config) (*Server, error) {
	registry, err := challenges.LoadDir(config.ChallengesDir)
	if err != nil {
		return nil, err
	}

	store, err := progress.NewStore(config.ProgressFile)
	if err != nil {
		return nil, err
	}

	templates, err := parseTemplates()
	if err != nil {
		return nil, err
	}

	return &Server{
		config:         config,
		templates:      templates,
		challenges:     registry,
		progress:       store,
		clusterManager: kube.NewClusterManager(),
		terminalSem:    make(chan struct{}, maxConcurrentTerminals),
	}, nil
}

func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", s.handleRoot)
	mux.HandleFunc("GET /challenges", s.handleChallenges)
	mux.HandleFunc("GET /challenges/{id}", s.handleChallenge)
	mux.HandleFunc("POST /api/challenges/{id}/start", s.handleStart)
	mux.HandleFunc("POST /api/challenges/{id}/reset", s.handleReset)
	mux.HandleFunc("POST /api/challenges/{id}/verify", s.handleVerify)
	mux.HandleFunc("GET /api/challenges/{id}/terminal", s.handleTerminalWS)
	mux.HandleFunc("GET /api/challenges/{id}/hints/{level}", s.handleHint)
	mux.HandleFunc("GET /api/challenges/{id}/solution", s.handleSolution)
	mux.HandleFunc("GET /api/cluster/status", s.handleClusterStatus)
	mux.HandleFunc("POST /api/cluster/kind/create", s.handleKindCreate)
	mux.HandleFunc("POST /api/cluster/kind/delete", s.handleKindDelete)

	staticFS, err := fs.Sub(embeddedFiles, "static")
	if err == nil {
		mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(staticFS))))
	}

	return loggingMiddleware(securityHeadersMiddleware(sameOriginMutationMiddleware(mux)))
}

func generateRequestID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func newRequestID() string {
	id, err := generateRequestID()
	if err == nil {
		return id
	}
	slog.Error("request id generation failed")
	return fmt.Sprintf("fallback-%d-%d", time.Now().UnixNano(), fallbackRequestIDCounter.Add(1))
}

func ensureRequestID(w http.ResponseWriter, r *http.Request) string {
	if r != nil {
		if id, ok := r.Context().Value(requestIDContextKey).(string); ok && id != "" {
			if w != nil {
				w.Header().Set(requestIDHeader, id)
			}
			return id
		}
	}
	if w != nil {
		if id := w.Header().Get(requestIDHeader); id != "" {
			return id
		}
	}
	id := newRequestID()
	if w != nil {
		w.Header().Set(requestIDHeader, id)
	}
	return id
}

func requestIDFromRequest(r *http.Request) string {
	if r == nil {
		return ""
	}
	if id, ok := r.Context().Value(requestIDContextKey).(string); ok {
		return id
	}
	return ""
}

func logRequestFailure(r *http.Request, id string, status int, message string, attrs ...any) {
	level := slog.LevelWarn
	if status >= 500 {
		level = slog.LevelError
	}
	ctx := context.Background()
	method := ""
	path := ""
	if r != nil {
		ctx = r.Context()
		method = r.Method
		path = r.URL.Path
	}
	logAttrs := []any{
		"requestId", id,
		"status", status,
		"error", message,
		"method", method,
		"path", path,
	}
	logAttrs = append(logAttrs, attrs...)
	slog.Log(ctx, level, "http error", logAttrs...)
}

type diagnosticAttrsProvider interface {
	DiagnosticAttrs() []any
}

type errorCategoryProvider interface {
	ErrorCategory() string
}

// safeErrorAttrs returns only non-sensitive classification metadata. It never
// includes err.Error(), wrapped messages, or command output so injected and
// runtime error text cannot leak into server logs.
func safeErrorAttrs(err error) []any {
	if err == nil {
		return nil
	}

	category := "operation_failed"
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		category = "timeout"
	case errors.Is(err, context.Canceled):
		category = "canceled"
	}

	attrs := []any{"errorType", fmt.Sprintf("%T", err)}
	var diagnosticProvider diagnosticAttrsProvider
	if errors.As(err, &diagnosticProvider) {
		attrs = append(attrs, diagnosticProvider.DiagnosticAttrs()...)
	}
	var categoryProvider errorCategoryProvider
	if errors.As(err, &categoryProvider) {
		if provided := categoryProvider.ErrorCategory(); provided != "" {
			category = provided
		}
	}
	return append(attrs, "errorCategory", category)
}

func writeJSONError(w http.ResponseWriter, r *http.Request, status int, message string, attrs ...any) {
	id := ensureRequestID(w, r)
	logRequestFailure(r, id, status, message, attrs...)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	payload := apiErrorResponse{OK: false, Error: message, RequestID: id}
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		slog.Error("write json error response", "requestId", id, "err", err)
	}
}

func writeHTMLError(w http.ResponseWriter, r *http.Request, status int, message string, attrs ...any) {
	id := ensureRequestID(w, r)
	logRequestFailure(r, id, status, message, attrs...)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	escapedMessage := template.HTMLEscapeString(message)
	escapedID := template.HTMLEscapeString(id)
	_, _ = fmt.Fprintf(w,
		`<!DOCTYPE html><html lang="en"><head><meta charset="utf-8"><title>ck-train - %d</title></head><body><h1>%s</h1><p>Request ID: %s</p></body></html>`,
		status, escapedMessage, escapedID)
}

func writeRequestError(w http.ResponseWriter, r *http.Request, status int, message string, attrs ...any) {
	if r != nil && strings.HasPrefix(r.URL.Path, "/api/") {
		writeJSONError(w, r, status, message, attrs...)
		return
	}
	writeHTMLError(w, r, status, message, attrs...)
}

// statusRecorder protokolliert jede HTTP-Anfrage mit Methode, Pfad, Status und Dauer.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// Hijack wird von gorilla/websocket benoetigt um die Verbindung zu uebernehmen.
func (r *statusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := r.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, fmt.Errorf("underlying ResponseWriter does not implement http.Hijacker")
	}
	return h.Hijack()
}

func isSensitiveContentRequest(r *http.Request) bool {
	if r == nil || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		return false
	}
	if !strings.HasPrefix(r.URL.Path, "/api/challenges/") {
		return false
	}
	return strings.Contains(r.URL.Path, "/hints/") || strings.HasSuffix(r.URL.Path, "/solution")
}

func securityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "same-origin")
		w.Header().Set("Cross-Origin-Opener-Policy", "same-origin")
		w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
		if isSensitiveContentRequest(r) {
			w.Header().Set("Cache-Control", "no-store")
		}

		nonce, err := generateCSPNonce()
		if err != nil {
			slog.Error("csp nonce generation failed", "requestId", requestIDFromRequest(r))
			writeRequestError(w, r, http.StatusInternalServerError, "internal server error", "operation", "csp_nonce")
			return
		}

		r = r.WithContext(context.WithValue(r.Context(), cspNonceContextKey, nonce))

		// style-src 'unsafe-inline' remains for existing inline style attributes; keep until a
		// browser-verified nonce refactor is available.
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'nonce-"+nonce+"'; style-src 'self' 'unsafe-inline'; connect-src 'self'; base-uri 'none'; frame-ancestors 'none'")
		next.ServeHTTP(w, r)
	})
}

func generateCSPNonce() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}

	return base64.RawStdEncoding.EncodeToString(b), nil
}

func cspNonceFromRequest(r *http.Request) string {
	if nonce, ok := r.Context().Value(cspNonceContextKey).(string); ok {
		return nonce
	}

	return ""
}

func loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		requestID := newRequestID()
		w.Header().Set(requestIDHeader, requestID)
		r = r.WithContext(context.WithValue(r.Context(), requestIDContextKey, requestID))

		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		level := slog.LevelInfo
		if rec.status >= 500 {
			level = slog.LevelError
		} else if rec.status >= 400 {
			level = slog.LevelWarn
		}
		slog.Log(r.Context(), level, "http",
			"requestId", requestID,
			"method", r.Method,
			"path", r.URL.Path,
			"status", rec.status,
			"duration", time.Since(start).Round(time.Millisecond),
		)
	})
}

func (s *Server) acquireTarget(ctx context.Context) (*kube.Target, error) {
	if s != nil && s.loadTarget != nil {
		return s.loadTarget(ctx)
	}
	return kube.LoadTarget(ctx, kube.TargetOptions{})
}

func closeTarget(target *kube.Target) {
	if target == nil {
		return
	}
	if err := target.Close(); err != nil {
		slog.Debug("target snapshot cleanup failed")
	}
}

func (s *Server) runnerFor(kubeconfigPath string) manifestRunner {
	if s != nil && s.runnerFactory != nil {
		return s.runnerFactory(kubeconfigPath)
	}
	return kube.NewRunner(kubeconfigPath)
}

func (s *Server) verifierFor(target *kube.Target) (challengeVerifier, error) {
	if s != nil && s.verifierFactory != nil {
		return s.verifierFactory(target)
	}
	return kube.NewVerifierForTarget(target)
}

func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	ensureRequestID(w, r)
	s.requestLocale(w, r)
	http.Redirect(w, r, "/challenges", http.StatusSeeOther)
}

func (s *Server) handleChallenges(w http.ResponseWriter, r *http.Request) {
	ensureRequestID(w, r)
	locale := s.requestLocale(w, r)
	list := s.challenges.List()
	items := make([]challengeListItem, 0, len(list))
	for _, challenge := range list {
		items = append(items, challengeListItem{Challenge: locale.challenge(challenge), Progress: s.progress.Get(challenge.Metadata.ID)})
	}

	s.render(w, r, "index", challengeListPageData{Locale: locale.active, Languages: s.languages(), Challenges: items, CSPNonce: cspNonceFromRequest(r)})
}

func (s *Server) handleChallenge(w http.ResponseWriter, r *http.Request) {
	ensureRequestID(w, r)
	challenge, ok := s.challenges.Get(r.PathValue("id"))
	if !ok {
		writeHTMLError(w, r, http.StatusNotFound, "challenge not found", "operation", "render_challenge")
		return
	}

	locale := s.requestLocale(w, r)
	entry := s.progress.Get(challenge.Metadata.ID)
	entry.LastResults = locale.results(challenge, entry.LastResults)
	s.render(w, r, "challenge", challengePageData{Locale: locale.active, Languages: s.languages(), Challenge: locale.challenge(challenge), Progress: entry, CSPNonce: cspNonceFromRequest(r)})
}

func (s *Server) handleStart(w http.ResponseWriter, r *http.Request) {
	ensureRequestID(w, r)
	challenge, ok := s.challenges.Get(r.PathValue("id"))
	if !ok {
		writeJSONError(w, r, http.StatusNotFound, "challenge not found", "operation", "start_challenge")
		return
	}

	if err := s.startChallenge(r.Context(), challenge); err != nil {
		attrs := append([]any{"operation", "start_challenge", "challenge", challenge.Metadata.ID}, safeErrorAttrs(err)...)
		writeJSONError(w, r, http.StatusBadGateway, "challenge start failed", attrs...)
		return
	}

	if err := s.progress.Start(challenge.Metadata.ID); err != nil {
		attrs := append([]any{"operation", "start_challenge", "challenge", challenge.Metadata.ID}, safeErrorAttrs(err)...)
		writeJSONError(w, r, http.StatusInternalServerError, "progress update failed", attrs...)
		return
	}

	s.writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleReset(w http.ResponseWriter, r *http.Request) {
	ensureRequestID(w, r)
	challenge, ok := s.challenges.Get(r.PathValue("id"))
	if !ok {
		writeJSONError(w, r, http.StatusNotFound, "challenge not found", "operation", "reset_challenge")
		return
	}

	if err := s.resetChallenge(r.Context(), challenge); err != nil {
		attrs := append([]any{"operation", "reset_challenge", "challenge", challenge.Metadata.ID}, safeErrorAttrs(err)...)
		writeJSONError(w, r, http.StatusBadGateway, "challenge reset failed", attrs...)
		return
	}

	if err := s.progress.RecordReset(challenge.Metadata.ID); err != nil {
		attrs := append([]any{"operation", "reset_challenge", "challenge", challenge.Metadata.ID}, safeErrorAttrs(err)...)
		writeJSONError(w, r, http.StatusInternalServerError, "progress update failed", attrs...)
		return
	}

	s.writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleVerify(w http.ResponseWriter, r *http.Request) {
	ensureRequestID(w, r)
	challenge, ok := s.challenges.Get(r.PathValue("id"))
	if !ok {
		writeJSONError(w, r, http.StatusNotFound, "challenge not found", "operation", "verify_challenge")
		return
	}

	results, err := s.verifyChallenge(r.Context(), challenge.Spec.Checks)
	if err != nil {
		attrs := append([]any{"operation", "verify_challenge", "challenge", challenge.Metadata.ID}, safeErrorAttrs(err)...)
		writeJSONError(w, r, http.StatusBadGateway, "challenge verify failed", attrs...)
		return
	}

	solved := true
	savedResults := make([]progress.CheckResult, 0, len(results))
	for _, result := range results {
		if !result.Passed {
			solved = false
		}
		savedResults = append(savedResults, progress.CheckResult(result))
	}

	if err := s.progress.RecordVerification(challenge.Metadata.ID, savedResults, solved); err != nil {
		attrs := append([]any{"operation", "verify_challenge", "challenge", challenge.Metadata.ID}, safeErrorAttrs(err)...)
		writeJSONError(w, r, http.StatusInternalServerError, "progress update failed", attrs...)
		return
	}

	locale := s.requestLocale(w, r)
	s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "solved": solved, "results": locale.results(challenge, savedResults)})
}

func (s *Server) handleHint(w http.ResponseWriter, r *http.Request) {
	ensureRequestID(w, r)
	if r.Method != http.MethodGet {
		writeJSONError(w, r, http.StatusMethodNotAllowed, "method not allowed", "operation", "hint")
		return
	}
	challenge, ok := s.challenges.Get(r.PathValue("id"))
	if !ok {
		writeJSONError(w, r, http.StatusNotFound, "challenge not found", "operation", "hint")
		return
	}

	level, err := strconv.Atoi(r.PathValue("level"))
	if err != nil || level < 1 {
		writeJSONError(w, r, http.StatusBadRequest, "hint level must be >= 1", "operation", "hint", "challenge", challenge.Metadata.ID)
		return
	}
	if level > len(challenge.Spec.Hints) {
		writeJSONError(w, r, http.StatusNotFound, "hint not found", "operation", "hint", "challenge", challenge.Metadata.ID)
		return
	}

	hint, content, err := challenge.HintContent(level - 1)
	if err != nil {
		attrs := append([]any{"operation", "hint", "challenge", challenge.Metadata.ID}, safeErrorAttrs(err)...)
		writeJSONError(w, r, http.StatusInternalServerError, "hint unavailable", attrs...)
		return
	}

	if err := s.progress.RecordHint(challenge.Metadata.ID, level); err != nil {
		attrs := append([]any{"operation", "hint", "challenge", challenge.Metadata.ID}, safeErrorAttrs(err)...)
		writeJSONError(w, r, http.StatusInternalServerError, "progress update failed", attrs...)
		return
	}

	locale := s.requestLocale(w, r)
	s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "level": level, "title": locale.text(hint.TitleI18n, hint.Title), "content": locale.text(hint.TextI18n, content)})
}

func (s *Server) handleSolution(w http.ResponseWriter, r *http.Request) {
	ensureRequestID(w, r)
	if r.Method != http.MethodGet {
		writeJSONError(w, r, http.StatusMethodNotAllowed, "method not allowed", "operation", "solution")
		return
	}
	challenge, ok := s.challenges.Get(r.PathValue("id"))
	if !ok {
		writeJSONError(w, r, http.StatusNotFound, "challenge not found", "operation", "solution")
		return
	}

	content, err := challenge.SolutionContent()
	if err != nil {
		attrs := append([]any{"operation", "solution", "challenge", challenge.Metadata.ID}, safeErrorAttrs(err)...)
		writeJSONError(w, r, http.StatusInternalServerError, "solution unavailable", attrs...)
		return
	}

	if err := s.progress.RecordSolution(challenge.Metadata.ID); err != nil {
		attrs := append([]any{"operation", "solution", "challenge", challenge.Metadata.ID}, safeErrorAttrs(err)...)
		writeJSONError(w, r, http.StatusInternalServerError, "progress update failed", attrs...)
		return
	}

	locale := s.requestLocale(w, r)
	response := map[string]any{"ok": true, "content": content}
	if explanation := locale.text(challenge.Spec.Solution.ExplanationI18n, ""); explanation != "" {
		response["explanation"] = explanation
	}
	s.writeJSON(w, http.StatusOK, response)
}

func (s *Server) startChallenge(ctx context.Context, challenge challenges.Challenge) error {
	setupPaths, err := challenge.ResolvePaths(challenge.Spec.Setup.Apply)
	if err != nil {
		return err
	}

	target, err := s.acquireTarget(ctx)
	if err != nil {
		return err
	}
	defer closeTarget(target)

	return s.runnerFor(target.KubeconfigPath).Apply(ctx, setupPaths)
}

func (s *Server) resetChallenge(ctx context.Context, challenge challenges.Challenge) error {
	deletePaths, err := challenge.ResolvePaths(challenge.Spec.Reset.Delete)
	if err != nil {
		return err
	}

	applyPaths := challenge.Spec.Reset.Apply
	if len(applyPaths) == 0 {
		applyPaths = challenge.Spec.Setup.Apply
	}

	resolvedApplyPaths, err := challenge.ResolvePaths(applyPaths)
	if err != nil {
		return err
	}

	target, err := s.acquireTarget(ctx)
	if err != nil {
		return err
	}
	defer closeTarget(target)

	runner := s.runnerFor(target.KubeconfigPath)
	if err := runner.Delete(ctx, deletePaths); err != nil {
		return err
	}
	if err := runner.Apply(ctx, resolvedApplyPaths); err != nil {
		return err
	}

	return nil
}

func (s *Server) verifyChallenge(ctx context.Context, checks []challenges.Check) ([]kube.Result, error) {
	target, err := s.acquireTarget(ctx)
	if err != nil {
		return nil, err
	}
	defer closeTarget(target)

	verifier, err := s.verifierFor(target)
	if err != nil {
		return nil, err
	}

	return verifier.Verify(ctx, checks)
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, name string, data any) {
	var rendered bytes.Buffer
	if err := s.templates.ExecuteTemplate(&rendered, name, data); err != nil {
		attrs := append([]any{"operation", "render_template", "template", name}, safeErrorAttrs(err)...)
		writeHTMLError(w, r, http.StatusInternalServerError, "internal server error", attrs...)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(rendered.Bytes()); err != nil {
		slog.Debug("template response write failed", "requestId", requestIDFromRequest(r), "template", name)
	}
}

func (s *Server) writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		slog.Error("write json response", "status", status, "err", err)
	}
}
