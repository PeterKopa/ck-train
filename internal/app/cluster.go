package app

import (
	"log/slog"
	"net/http"
)

func (s *Server) handleClusterStatus(w http.ResponseWriter, r *http.Request) {
	status, err := s.clusterManager.Status(r.Context())
	if err != nil {
		slog.Error("cluster status", "err", err)
		s.writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": status})
}

func (s *Server) handleKindCreate(w http.ResponseWriter, r *http.Request) {
	message, err := s.clusterManager.CreateKindCluster(r.Context())
	if err != nil {
		slog.Error("kind create", "err", err)
		s.writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	status, err := s.clusterManager.Status(r.Context())
	if err != nil {
		slog.Error("cluster status after create", "err", err)
		s.writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	slog.Info("kind cluster created", "message", message)
	s.resetVerifier()
	s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": message, "status": status})
}

func (s *Server) handleKindDelete(w http.ResponseWriter, r *http.Request) {
	message, err := s.clusterManager.DeleteKindCluster(r.Context())
	if err != nil {
		slog.Error("kind delete", "err", err)
		s.writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	status, err := s.clusterManager.Status(r.Context())
	if err != nil {
		slog.Error("cluster status after delete", "err", err)
		s.writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	slog.Info("kind cluster deleted", "message", message)
	s.resetVerifier()
	s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": message, "status": status})
}
