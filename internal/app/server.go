package app

import (
	"bufio"
	"context"
	"crypto/rand"
	"embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/PeterKopa/ck-train/internal/challenges"
	"github.com/PeterKopa/ck-train/internal/kube"
	"github.com/PeterKopa/ck-train/internal/progress"
)

//go:embed templates/*.html static/*
var embeddedFiles embed.FS

type Config struct {
	Address       string
	ChallengesDir string
	ProgressFile  string
}

type Server struct {
	config         Config
	templates      *template.Template
	challenges     *challenges.Registry
	progress       progressStore
	runner         manifestRunner
	clusterManager *kube.ClusterManager

	verifierMu     sync.Mutex
	cachedVerifier *kube.Verifier

	terminalSem chan struct{}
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

type challengeListPageData struct {
	Challenges []challengeListItem
	CSPNonce   string
}

type challengeListItem struct {
	Challenge challenges.Challenge
	Progress  progress.Entry
}

type challengePageData struct {
	Challenge challenges.Challenge
	Progress  progress.Entry
	CSPNonce  string
}

type contextKey string

const cspNonceContextKey contextKey = "cspNonce"

func NewServer(config Config) (*Server, error) {
	registry, err := challenges.LoadDir(config.ChallengesDir)
	if err != nil {
		return nil, err
	}

	store, err := progress.NewStore(config.ProgressFile)
	if err != nil {
		return nil, err
	}

	templates, err := template.ParseFS(embeddedFiles, "templates/*.html")
	if err != nil {
		return nil, err
	}

	return &Server{
		config:         config,
		templates:      templates,
		challenges:     registry,
		progress:       store,
		runner:         kube.NewRunner(),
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

// loggingMiddleware protokolliert jede HTTP-Anfrage mit Methode, Pfad, Status und Dauer.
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

func securityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nonce, err := generateCSPNonce()
		if err != nil {
			http.Error(w, "internal server error", http.StatusInternalServerError)
			return
		}

		r = r.WithContext(context.WithValue(r.Context(), cspNonceContextKey, nonce))

		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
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
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		level := slog.LevelInfo
		if rec.status >= 500 {
			level = slog.LevelError
		} else if rec.status >= 400 {
			level = slog.LevelWarn
		}
		slog.Log(r.Context(), level, "http",
			"method", r.Method,
			"path", r.URL.Path,
			"status", rec.status,
			"duration", time.Since(start).Round(time.Millisecond),
		)
	})
}

func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/challenges", http.StatusSeeOther)
}

func (s *Server) handleChallenges(w http.ResponseWriter, r *http.Request) {
	items := make([]challengeListItem, 0, len(s.challenges.List()))
	for _, challenge := range s.challenges.List() {
		items = append(items, challengeListItem{Challenge: challenge, Progress: s.progress.Get(challenge.Metadata.ID)})
	}

	s.render(w, "index", challengeListPageData{Challenges: items, CSPNonce: cspNonceFromRequest(r)})
}

func (s *Server) handleChallenge(w http.ResponseWriter, r *http.Request) {
	challenge, ok := s.challenges.Get(r.PathValue("id"))
	if !ok {
		http.NotFound(w, r)
		return
	}

	s.render(w, "challenge", challengePageData{Challenge: challenge, Progress: s.progress.Get(challenge.Metadata.ID), CSPNonce: cspNonceFromRequest(r)})
}

func (s *Server) handleStart(w http.ResponseWriter, r *http.Request) {
	challenge, ok := s.challenges.Get(r.PathValue("id"))
	if !ok {
		s.writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "challenge not found"})
		return
	}

	if err := s.startChallenge(r.Context(), challenge); err != nil {
		s.writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	if err := s.progress.Start(challenge.Metadata.ID); err != nil {
		s.writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	s.writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleReset(w http.ResponseWriter, r *http.Request) {
	challenge, ok := s.challenges.Get(r.PathValue("id"))
	if !ok {
		s.writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "challenge not found"})
		return
	}

	if err := s.resetChallenge(r.Context(), challenge); err != nil {
		s.writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	if err := s.progress.RecordReset(challenge.Metadata.ID); err != nil {
		s.writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	s.writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) getVerifier() (*kube.Verifier, error) {
	s.verifierMu.Lock()
	defer s.verifierMu.Unlock()
	if s.cachedVerifier != nil {
		return s.cachedVerifier, nil
	}
	v, err := kube.NewVerifier()
	if err != nil {
		return nil, err
	}
	s.cachedVerifier = v
	return v, nil
}

func (s *Server) resetVerifier() {
	s.verifierMu.Lock()
	s.cachedVerifier = nil
	s.verifierMu.Unlock()
}

func (s *Server) handleVerify(w http.ResponseWriter, r *http.Request) {
	challenge, ok := s.challenges.Get(r.PathValue("id"))
	if !ok {
		s.writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "challenge not found"})
		return
	}

	verifier, err := s.getVerifier()
	if err != nil {
		s.writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": fmt.Sprintf("cluster access failed: %v", err)})
		return
	}

	results, err := verifier.Verify(r.Context(), challenge.Spec.Checks)
	if err != nil {
		s.writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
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
		s.writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "solved": solved, "results": results})
}

func (s *Server) handleHint(w http.ResponseWriter, r *http.Request) {
	challenge, ok := s.challenges.Get(r.PathValue("id"))
	if !ok {
		s.writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "challenge not found"})
		return
	}

	level, err := strconv.Atoi(r.PathValue("level"))
	if err != nil || level < 1 {
		s.writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "hint level must be >= 1"})
		return
	}

	hint, content, err := challenge.HintContent(level - 1)
	if err != nil {
		s.writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	if err := s.progress.RecordHint(challenge.Metadata.ID, level); err != nil {
		s.writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "level": level, "title": hint.Title, "content": content})
}

func (s *Server) handleSolution(w http.ResponseWriter, r *http.Request) {
	challenge, ok := s.challenges.Get(r.PathValue("id"))
	if !ok {
		s.writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "challenge not found"})
		return
	}

	content, err := challenge.SolutionContent()
	if err != nil {
		s.writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	if err := s.progress.RecordSolution(challenge.Metadata.ID); err != nil {
		s.writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "content": content})
}

func (s *Server) startChallenge(ctx context.Context, challenge challenges.Challenge) error {
	setupPaths, err := challenge.ResolvePaths(challenge.Spec.Setup.Apply)
	if err != nil {
		return err
	}

	if err := s.runner.Apply(ctx, setupPaths); err != nil {
		return err
	}

	return nil
}

func (s *Server) resetChallenge(ctx context.Context, challenge challenges.Challenge) error {
	deletePaths, err := challenge.ResolvePaths(challenge.Spec.Reset.Delete)
	if err != nil {
		return err
	}
	if err := s.runner.Delete(ctx, deletePaths); err != nil {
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
	if err := s.runner.Apply(ctx, resolvedApplyPaths); err != nil {
		return err
	}

	return nil
}

func (s *Server) render(w http.ResponseWriter, name string, data any) {
	if err := s.templates.ExecuteTemplate(w, name, data); err != nil {
		slog.Error("template render", "template", name, "err", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func (s *Server) writeJSON(w http.ResponseWriter, status int, payload any) {
	if status >= 500 {
		slog.Error("api error", "status", status, "payload", payload)
	} else if status >= 400 {
		slog.Warn("api error", "status", status, "payload", payload)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		slog.Error("write json response", "status", status, "err", err)
	}
}
