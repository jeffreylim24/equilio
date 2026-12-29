package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jeffreylim24/equilio/backend/db"
)

const (
	workerCount = 10
	sendTimeout = 10 * time.Second
	// leaseDuration must be well over sendTimeout, or a second worker would send a delivery that
	// the first is still waiting on.
	leaseDuration = 30 * time.Second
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

// deliverNext claims the next free delivery, sends it, and marks it as delivered. It returns
// false if none was free or the database failed.
//
// If sending fails it returns true and the error, and leaves the delivery claimed. It is free
// again when the lease runs out.
func deliverNext(ctx context.Context, pool *pgxpool.Pool, client *http.Client) (bool, error) {
	// No transaction around all this: it would hold a database connection for as long as the
	// merchant's server takes to answer, and slow servers could use up the pool.
	q := db.New(pool)

	delivery, err := q.ClaimNextDelivery(ctx, leaseDuration.Seconds())
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("claim next delivery: %w", err)
	}

	if err := sendWebhook(ctx, client, delivery); err != nil {
		return true, fmt.Errorf("send delivery %d: %w", delivery.ID, err)
	}

	rows, err := q.MarkDelivered(ctx, db.MarkDeliveredParams{ID: delivery.ID, LeaseID: delivery.LeaseID})
	if err != nil {
		return false, fmt.Errorf("mark delivery %d delivered: %w", delivery.ID, err)
	}
	if rows == 0 {
		log.Printf("worker: delivery %d was claimed by another worker before it was marked delivered", delivery.ID)
	}
	return true, nil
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
