package main

import (
	"log"
	"net/http"
	"os"

	"github.com/PeterKopa/ck-train/internal/app"
)

func main() {
	config := app.Config{
		Address:       getenv("CKTRAIN_ADDR", ":8080"),
		ChallengesDir: getenv("CKTRAIN_CHALLENGES_DIR", "challenges"),
		ProgressFile:  getenv("CKTRAIN_PROGRESS_FILE", ".ck-train-progress.json"),
	}

	server, err := app.NewServer(config)
	if err != nil {
		log.Fatalf("failed to initialize server: %v", err)
	}

	log.Printf("ck-train listening on %s", config.Address)
	if err := http.ListenAndServe(config.Address, server.Routes()); err != nil {
		log.Fatalf("server stopped: %v", err)
	}
}

func getenv(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}

	return fallback
}
