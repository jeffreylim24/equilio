package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"net/http"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jeffreylim24/equilio/backend/db"
)

const (
	workerCount = 10
	sendTimeout = 10 * time.Second
	// leaseDuration must be well over sendTimeout, or a second worker would send a delivery that
	// the first is still waiting on.
	leaseDuration = 30 * time.Second

	// With these waits, the last attempt is about 3 days after the first, so a merchant whose
	// server breaks on a Friday evening can still fix it on Monday.
	maxAttempts = 23
	firstWait   = 10 * time.Second
	longestWait = 6 * time.Hour
)

// runWorkers sends deliveries, up to workerCount at a time, until ctx is canceled.
//
// It can be stopped at any moment, even by a crash: the lease on an unfinished delivery runs out,
// and another worker sends it again. So a merchant can get the same event more than once.
func runWorkers(ctx context.Context, pool *pgxpool.Pool) {
	client := newWebhookClient()
	var wg sync.WaitGroup
	for range workerCount {
		wg.Go(func() {
			runLoop(ctx, "worker", func(ctx context.Context) (bool, error) {
				return deliverNext(ctx, pool, client)
			})
		})
	}
	wg.Wait()
}

// newWebhookClient returns the HTTP client for calling merchants' servers.
func newWebhookClient() *http.Client {
	return &http.Client{
		Timeout: sendTimeout,
		// Don't follow redirects: Go would turn most redirected POSTs into a GET without the
		// body, and a 200 to that would look like a delivery.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// deliverNext claims the next delivery that is due, sends it, and records the result. It returns
// false if none was due or the database failed.
//
// If sending fails it returns true and the error, with a retry scheduled unless that was the last
// attempt. If recording fails, the delivery is sent again once the lease runs out.
func deliverNext(ctx context.Context, pool *pgxpool.Pool, client *http.Client) (bool, error) {
	// No transaction around all this: it would hold a database connection for as long as the
	// merchant's server takes to answer, and slow servers could use up the pool.
	q := db.New(pool)

	delivery, err := q.ClaimNextDelivery(ctx, leaseDuration.Seconds())
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.ConstraintName == "one_send_per_endpoint" {
		return true, nil // another worker got to this endpoint first, so look again at once
	}
	if err != nil {
		return false, fmt.Errorf("claim next delivery: %w", err)
	}

	sendErr := sendWebhook(ctx, client, delivery)
	rows, err := recordResult(ctx, q, delivery, sendErr)
	if err != nil {
		return false, fmt.Errorf("record result of delivery %d (send error: %v): %w", delivery.ID, sendErr, err)
	}
	if rows == 0 {
		log.Printf("worker: delivery %d was claimed by another worker before its result was recorded", delivery.ID)
	}
	if sendErr != nil {
		return true, fmt.Errorf("send delivery %d, attempt %d of %d: %w", delivery.ID, delivery.Attempts, maxAttempts, sendErr)
	}
	return true, nil
}

// recordResult marks a delivery as delivered, schedules a retry, or gives up after the last
// attempt. It returns 0 if another worker has claimed the delivery since, and changes nothing.
func recordResult(ctx context.Context, q *db.Queries, delivery db.ClaimNextDeliveryRow, sendErr error) (int64, error) {
	if sendErr == nil {
		return q.MarkDelivered(ctx, db.MarkDeliveredParams{ID: delivery.ID, LeaseID: delivery.LeaseID})
	}
	if delivery.Attempts >= maxAttempts {
		return q.MarkFailed(ctx, db.MarkFailedParams{ID: delivery.ID, LeaseID: delivery.LeaseID})
	}
	return q.ScheduleRetry(ctx, db.ScheduleRetryParams{
		ID:          delivery.ID,
		LeaseID:     delivery.LeaseID,
		WaitSeconds: withJitter(retryWait(delivery.Attempts)).Seconds(),
	})
}

// retryWait returns how long to wait after the given failed attempt, the first being 1. It
// doubles each time, up to longestWait.
func retryWait(attempt int32) time.Duration {
	return min(firstWait<<(attempt-1), longestWait)
}

// withJitter adds up to half of wait again, at random. Without it, deliveries that failed together,
// such as when a platform hosting many merchants goes down, would all come back together too.
func withJitter(wait time.Duration) time.Duration {
	return wait + rand.N(wait/2)
}

// webhookBody is the JSON that merchants receive. ID is the same every time an event is sent, so
// they can recognize a repeat.
type webhookBody struct {
	ID   int64           `json:"id"`
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

// sendWebhook signs a delivery and POSTs it to the merchant's URL. Any answer other than a 2xx is an error.
func sendWebhook(ctx context.Context, client *http.Client, delivery db.ClaimNextDeliveryRow) error {
	body, err := json.Marshal(webhookBody{ID: delivery.EventID, Type: delivery.EventType, Data: delivery.Payload})
	if err != nil {
		return fmt.Errorf("marshal body: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, delivery.Url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Equilio-Signature", signatureHeader(delivery.Secret, time.Now(), body))

	res, err := client.Do(req)
	if err != nil {
		return err // already names the method and URL
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return fmt.Errorf("merchant answered %s", res.Status)
	}
	return nil
}
