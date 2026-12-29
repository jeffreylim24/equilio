package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jeffreylim24/equilio/backend/db"
)

// relayPause is how long the relay waits when there is nothing to do or something went wrong.
const relayPause = time.Second

// runRelay handles events until ctx is canceled. It goes through a backlog without pausing.
//
// It can be stopped at any moment, even by a crash: an unfinished event stays unprocessed, and
// the next relay to look picks it up.
func runRelay(ctx context.Context, pool *pgxpool.Pool) {
	for ctx.Err() == nil {
		handled, err := relayNextEvent(ctx, pool)
		if err != nil {
			log.Printf("relay: %v", err)
		}
		if !handled {
			pause(ctx, relayPause)
		}
	}
}

// pause waits for d, or until ctx is canceled.
func pause(ctx context.Context, d time.Duration) {
	select {
	case <-time.After(d):
	case <-ctx.Done():
	}
}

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
