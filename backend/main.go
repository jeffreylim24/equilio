// Command backend runs the Equilio payments API: merchants create accounts and
// move money between them over HTTP. The relay and the webhook workers run in the
// background of the same process.
//
// It reads DATABASE_URL (required), PORT (default 8080) and DEV_MODE from the environment.
// DEV_MODE=true lets merchants register http URLs and private addresses, and lets webhooks go there,
// for local development only.
package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jeffreylim24/equilio/backend/db"
)

func main() {
	cfg, err := loadConfig(os.Getenv)
	if err != nil {
		log.Fatal(err)
	}

	// Bounds startup only. Handlers must use r.Context(): this one expires after 5 s.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	pool, err := pgxpool.New(ctx, cfg.databaseURL)
	if err != nil {
		log.Fatalf("parse DATABASE_URL: %v", err)
	}
	defer pool.Close()

	// pgxpool.New connects lazily, so Ping is what actually proves the DB is reachable.
	if err := pool.Ping(ctx); err != nil {
		log.Fatalf("connect to Postgres: %v", err)
	}

	// Never canceled: both are safe to stop at any point, so they end with the process.
	go runRelay(context.Background(), pool)
	go runWorkers(context.Background(), pool, newWebhookClient(cfg.devMode))

	srv := &Server{queries: db.New(pool), pool: pool, devMode: cfg.devMode}

	log.Printf("listening on %v", cfg.port)
	log.Fatal(http.ListenAndServe(":"+cfg.port, srv.routes()))
}
