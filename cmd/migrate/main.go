// cmd/migrate applies the database schema and exits.
//
// The web UI in production connects as a read-only role, so it can't
// migrate; the scraper does, but only as the first step of a long scrape.
// Run this (as the schema owner) before restarting a web that needs a newer
// schema, so the web never comes up against tables it can't read:
//
//	MSO_DB_DSN="postgres://mso:password@localhost:5432/mso?sslmode=disable" go run ./cmd/migrate
//
// In the cluster, deploy/k8s/migrate-job.yaml runs it. Migrations are
// additive and idempotent, so it's safe to run any number of times.
package main

import (
	"context"
	"log"
	"os"
	"time"

	"github.com/BigRedS/mso-planner/internal/db"
)

// timeout bounds the whole run: connecting, then each schema statement
// (each of which also gives up on a table lock after a few seconds).
const timeout = 2 * time.Minute

func main() {
	log.SetFlags(log.Ltime | log.Lshortfile)

	dsn := os.Getenv("MSO_DB_DSN")
	if dsn == "" {
		log.Fatal("MSO_DB_DSN environment variable is required")
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	pool, err := db.Connect(ctx, dsn)
	if err != nil {
		log.Fatalf("Database connection failed: %v", err)
	}
	defer pool.Close()

	if err := pool.Migrate(ctx); err != nil {
		log.Fatalf("Migration failed: %v", err)
	}
	log.Println("Schema is up to date.")
}
