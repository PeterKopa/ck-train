package main

import (
	"log"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/PeterKopa/ck-train/internal/app"
)

func main() {
	// Strukturiertes Text-Logging damit Tilt-Stream gut lesbar bleibt.
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: logLevel()})))

	config := app.Config{
		Address:       getenv("CKTRAIN_ADDR", "127.0.0.1:8080"),
		ChallengesDir: getenv("CKTRAIN_CHALLENGES_DIR", "challenges"),
		ProgressFile:  getenv("CKTRAIN_PROGRESS_FILE", ".ck-train-progress.json"),
	}

	server, err := app.NewServer(config)
	if err != nil {
		log.Fatalf("failed to initialize server: %v", err)
	}

	slog.Info("ck-train listening", "addr", config.Address)
	httpServer := &http.Server{
		Addr:              config.Address,
		Handler:           server.Routes(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	if err := httpServer.ListenAndServe(); err != nil {
		log.Fatalf("server stopped: %v", err)
	}
}

func getenv(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}

	return fallback
}

func logLevel() slog.Level {
	switch getenv("CKTRAIN_LOG_LEVEL", "info") {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
