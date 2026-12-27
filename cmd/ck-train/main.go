package main

import (
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/PeterKopa/ck-train/internal/app"
)

func main() {
	// Strukturiertes Text-Logging damit Tilt-Stream gut lesbar bleibt.
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: logLevel()})))

	config := app.Config{
		DefaultLocale: getenv("CKTRAIN_DEFAULT_LOCALE", "en"),
		Address:       getenv("CKTRAIN_ADDR", "127.0.0.1:8080"),
		ChallengesDir: getenv("CKTRAIN_CHALLENGES_DIR", "challenges"),
		ProgressFile:  getenv("CKTRAIN_PROGRESS_FILE", ".ck-train-progress.json"),
	}
	if err := validateListenAddress(config.Address); err != nil {
		log.Fatalf("invalid CKTRAIN_ADDR: %v", err)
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

func validateListenAddress(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("%q must be a valid host:port listen address: %w", addr, err)
	}
	host = strings.ToLower(strings.Trim(host, "[]"))
	if !isLoopbackHost(host) {
		return fmt.Errorf("%q must use a loopback host (localhost, 127.0.0.1, ::1)", addr)
	}
	return nil
}

func isLoopbackHost(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}
