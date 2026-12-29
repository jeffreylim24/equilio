package main

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jeffreylim24/equilio/backend/db"
)

// relayNextEvent takes the oldest event nobody has handled yet and creates a delivery for each
// URL that should hear about it. It returns false if there was no such event.
//
// It is safe to run several at once: each one skips events that another is working on.
func relayNextEvent(ctx context.Context, pool *pgxpool.Pool) (bool, error) {
	// One transaction, so a crash can't leave an event marked as processed without its
	// deliveries, or the other way round.
	tx, err := pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback(ctx)
	q := db.New(tx)

	event, err := q.LockNextUnprocessedEvent(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("lock next event: %w", err)
	}

	if err := q.CreateDeliveries(ctx, event.ID); err != nil {
		return false, fmt.Errorf("create deliveries: %w", err)
	}
	if err := q.MarkEventProcessed(ctx, event.ID); err != nil {
		return false, fmt.Errorf("mark event processed: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit: %w", err)
	}
	return true, nil
}
