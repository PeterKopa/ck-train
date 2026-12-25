package app

import (
	"log/slog"
	"net/http"
)

func (s *Server) handleClusterStatus(w http.ResponseWriter, r *http.Request) {
	requestID := ensureRequestID(w, r)
	status, err := s.clusterManager.Status(r.Context())
	if err != nil {
		attrs := append([]any{"operation", "cluster_status"}, safeErrorAttrs(err)...)
		writeJSONError(w, r, http.StatusBadGateway, "cluster status failed", attrs...)
		return
	}

	slog.Debug("cluster status", "requestId", requestID, "cluster", status.KindClusterName, "reachable", status.ClusterReachable)
	s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": status})
}

func (s *Server) handleKindCreate(w http.ResponseWriter, r *http.Request) {
	requestID := ensureRequestID(w, r)
	message, err := s.clusterManager.CreateKindCluster(r.Context())
	if err != nil {
		attrs := append([]any{"operation", "kind_create"}, safeErrorAttrs(err)...)
		writeJSONError(w, r, http.StatusBadGateway, "kind cluster create failed", attrs...)
		return
	}

	status, err := s.clusterManager.Status(r.Context())
	if err != nil {
		attrs := append([]any{"operation", "kind_create_status"}, safeErrorAttrs(err)...)
		writeJSONError(w, r, http.StatusBadGateway, "cluster status failed", attrs...)
		return
	}

	slog.Info("kind cluster created", "requestId", requestID, "message", message)
	s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": message, "status": status})
}

func (s *Server) handleKindDelete(w http.ResponseWriter, r *http.Request) {
	requestID := ensureRequestID(w, r)
	message, err := s.clusterManager.DeleteKindCluster(r.Context())
	if err != nil {
		attrs := append([]any{"operation", "kind_delete"}, safeErrorAttrs(err)...)
		writeJSONError(w, r, http.StatusBadGateway, "kind cluster delete failed", attrs...)
		return
	}

	status, err := s.clusterManager.Status(r.Context())
	if err != nil {
		attrs := append([]any{"operation", "kind_delete_status"}, safeErrorAttrs(err)...)
		writeJSONError(w, r, http.StatusBadGateway, "cluster status failed", attrs...)
		return
	}

	slog.Info("kind cluster deleted", "requestId", requestID, "message", message)
	s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": message, "status": status})
}
