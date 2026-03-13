package app

import (
	"embed"
	"encoding/json"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"strconv"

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
	config     Config
	templates  *template.Template
	challenges *challenges.Registry
	progress   *progress.Store
	runner     *kube.Runner
}

type challengeListPageData struct {
	Challenges []challengeListItem
}

type challengeListItem struct {
	Challenge challenges.Challenge
	Progress  progress.Entry
}

type challengePageData struct {
	Challenge challenges.Challenge
	Progress  progress.Entry
}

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
		config:     config,
		templates:  templates,
		challenges: registry,
		progress:   store,
		runner:     kube.NewRunner(),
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
	mux.HandleFunc("GET /api/challenges/{id}/hints/{level}", s.handleHint)
	mux.HandleFunc("GET /api/challenges/{id}/solution", s.handleSolution)

	staticFS, err := fs.Sub(embeddedFiles, "static")
	if err == nil {
		mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(staticFS))))
	}

	return mux
}

func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/challenges", http.StatusSeeOther)
}

func (s *Server) handleChallenges(w http.ResponseWriter, r *http.Request) {
	items := make([]challengeListItem, 0, len(s.challenges.List()))
	for _, challenge := range s.challenges.List() {
		items = append(items, challengeListItem{Challenge: challenge, Progress: s.progress.Get(challenge.Metadata.ID)})
	}

	s.render(w, "index", challengeListPageData{Challenges: items})
}

func (s *Server) handleChallenge(w http.ResponseWriter, r *http.Request) {
	challenge, ok := s.challenges.Get(r.PathValue("id"))
	if !ok {
		http.NotFound(w, r)
		return
	}

	s.render(w, "challenge", challengePageData{Challenge: challenge, Progress: s.progress.Get(challenge.Metadata.ID)})
}

func (s *Server) handleStart(w http.ResponseWriter, r *http.Request) {
	challenge, ok := s.challenges.Get(r.PathValue("id"))
	if !ok {
		s.writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "challenge not found"})
		return
	}

	if err := s.prepareChallenge(r, challenge); err != nil {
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

	if err := s.prepareChallenge(r, challenge); err != nil {
		s.writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	if err := s.progress.Start(challenge.Metadata.ID); err != nil {
		s.writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	s.writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleVerify(w http.ResponseWriter, r *http.Request) {
	challenge, ok := s.challenges.Get(r.PathValue("id"))
	if !ok {
		s.writeJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "challenge not found"})
		return
	}

	verifier, err := kube.NewVerifier()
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

func (s *Server) prepareChallenge(r *http.Request, challenge challenges.Challenge) error {
	if err := s.runner.Delete(r.Context(), challenge.ResolvePaths(challenge.Spec.Reset.Delete)); err != nil {
		return err
	}
	if err := s.runner.Apply(r.Context(), challenge.ResolvePaths(challenge.Spec.Setup.Apply)); err != nil {
		return err
	}

	return nil
}

func (s *Server) render(w http.ResponseWriter, name string, data any) {
	if err := s.templates.ExecuteTemplate(w, name, data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func (s *Server) writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
