// Command backend runs the Equilio payments API: merchants create accounts and
// move money between them over HTTP. The relay, the webhook workers, an hourly check of the
// ledger and a check of the database's size every minute run in the background of the same
// process. SIGINT or SIGTERM stops it once the open requests are finished.
//
// It reads DATABASE_URL (required), PORT (default 8080), DEV_MODE and CLIENT_IP_HEADER from the
// environment. DEV_MODE=true lets merchants register http URLs and private addresses, lets webhooks go
// there, and switches the limits on requests and writes off, for local development only.
// CLIENT_IP_HEADER names the header in which a proxy in front of the server puts the client's address.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jeffreylim24/equilio/backend/db"
)

// maxConns is set because pgx's own default depends on the machine's CPUs. The hosted database
// allows 20 connections, which leaves room for migrations and psql.
const maxConns = 10

// openPool connects to the database and checks that it answers.
func openPool(ctx context.Context, databaseURL string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse DATABASE_URL: %w", err)
	}
	cfg.MaxConns = maxConns

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("create pool: %w", err)
	}
	// The pool connects lazily, so Ping is what actually proves the DB is reachable.
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("connect to Postgres: %w", err)
	}
	return pool, nil
}

func main() {
	cfg, err := loadConfig(os.Getenv)
	if err != nil {
		log.Fatal(err)
	}

	// Bounds startup only. Handlers must use r.Context(): this one expires after 5 s.
	startupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// Never closed: Close waits for every connection, so one stuck request could block the exit.
	pool, err := openPool(startupCtx, cfg.databaseURL)
	if err != nil {
		log.Fatal(err)
	}
	queries := db.New(pool)

	srv := &Server{queries: queries, pool: pool, devMode: cfg.devMode}
	if !cfg.devMode {
		srv.limits = newLimits(cfg.clientIPHeader)
	}

	// Never canceled: all four are safe to stop at any point, so they end with the process, after the
	// open requests. A webhook that was being sent is sent again once its lease runs out, as after a crash.
	background := context.Background()
	go runRelay(background, pool, srv.webhooksPaused.Load)
	go runWorkers(background, pool, newWebhookClient(cfg.devMode), srv.webhooksPaused.Load)
	go runEvery(background, reconcileInterval, func(ctx context.Context) { logReconciliation(ctx, queries) })
	go runEvery(background, databaseSizeInterval, func(ctx context.Context) {
		checkDatabaseSize(ctx, srv, maxDatabaseBytes, webhookPauseBytes)
	})

	log.Printf("listening on %v", cfg.port)
	if err := serveUntilSignal(newHTTPServer(":"+cfg.port, srv.routes())); err != nil {
		log.Fatal(err)
	}
}
