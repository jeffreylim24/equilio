package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jeffreylim24/equilio/backend/db"
)

const (
	// How many workers each lane has.
	expressWorkers  = 4
	newcomerWorkers = 3
	anyWorkers      = 3
	workerCount     = expressWorkers + newcomerWorkers + anyWorkers

	// A send that takes longer than slowAfter makes its URL count as slow for a while, whatever the answer.
	slowAfter   = time.Second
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

// A lane says which URLs its workers skip: new ones, and those that were slow lately (see
// ClaimNextDelivery). However many URLs are known to be slow, they keep only anyWorkers busy.
//
// Workers help with quicker URLs than their own lane is for, but never with slower ones, not even when
// idle. A worker that looks free would then be stuck for sendTimeout just when a quick URL needs it.
type lane struct{ skipNew, skipSlow bool }

var (
	expressLane  = lane{skipNew: true, skipSlow: true}
	newcomerLane = lane{skipSlow: true}
	anyLane      = lane{}
)

// runWorkers sends deliveries with client, up to workerCount at a time, until ctx is canceled. Each
// worker stays in one lane. While paused returns true, no new send begins.
//
// It can be stopped at any moment, even by a crash: the lease on an unfinished delivery runs out,
// and another worker sends it again. So a merchant can get the same event more than once.
func runWorkers(ctx context.Context, pool *pgxpool.Pool, client *http.Client, paused func() bool) {
	var wg sync.WaitGroup
	start := func(workers int, from lane) {
		for range workers {
			wg.Go(func() {
				runLoop(ctx, "worker", paused, func(ctx context.Context) (bool, error) {
					return deliverNext(ctx, pool, client, from)
				})
			})
		}
	}
	start(expressWorkers, expressLane)
	start(newcomerWorkers, newcomerLane)
	start(anyWorkers, anyLane)
	wg.Wait()
}

// deliverNext claims the next delivery that is due and not skipped by the lane from, sends it, and
// records the attempt. It returns false if there was none or the database failed.
//
// If sending fails it returns true and the error, with a retry scheduled unless that was the last
// attempt. If recording fails, the delivery is sent again once the lease runs out.
func deliverNext(ctx context.Context, pool *pgxpool.Pool, client *http.Client, from lane) (bool, error) {
	// No transaction around all this: it would hold a database connection for as long as the
	// merchant's server takes to answer, and slow servers could use up the pool.
	delivery, err := db.New(pool).ClaimNextDelivery(ctx, db.ClaimNextDeliveryParams{
		SkipNew:      from.skipNew,
		SkipSlow:     from.skipSlow,
		LeaseSeconds: leaseDuration.Seconds(),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("claim next delivery: %w", err)
	}

	start := time.Now()
	status, sendErr := sendWebhook(ctx, client, delivery)
	rows, err := recordResult(ctx, pool, delivery, status, sendErr, time.Since(start))
	if err != nil {
		return false, fmt.Errorf("record result of delivery %d (send error: %v): %w", delivery.ID, sendErr, err)
	}
	if rows == 0 {
		log.Printf("worker: delivery %d was claimed by another worker, or its URL switched off, before its result was recorded", delivery.ID)
	}
	if sendErr != nil {
		return true, fmt.Errorf("send delivery %d, attempt %d: %w", delivery.ID, delivery.Attempts, sendErr)
	}
	return true, nil
}

// recordResult finishes an attempt: it moves the delivery on (see finishAttempt) and adds the attempt
// to its history, and if the send took longer than slowAfter it marks the URL as slow: all or nothing.
// status is the merchant's answer, or 0 if there was none or its status couldn't be read (see
// errBadRedirect). It returns 0, and writes nothing, if another worker has claimed the delivery since
// or its URL has been switched off.
func recordResult(ctx context.Context, pool *pgxpool.Pool, delivery db.ClaimNextDeliveryRow, status int, sendErr error, took time.Duration) (int64, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback(ctx)
	q := db.New(tx)

	// This locks the URL, so it must come before the delivery is locked: claiming and switching off lock
	// them in that order too, and the other way round could deadlock.
	if took > slowAfter {
		if err := q.MarkWebhookEndpointSlow(ctx, delivery.WebhookEndpointID); err != nil {
			return 0, fmt.Errorf("mark URL as slow: %w", err)
		}
	}
	rows, err := finishAttempt(ctx, q, delivery, sendErr)
	if err != nil {
		return 0, fmt.Errorf("update delivery: %w", err)
	}
	if rows == 0 {
		return 0, nil
	}
	attempt := db.CreateDeliveryAttemptParams{
		DeliveryID: delivery.ID,
		Attempt:    delivery.Attempts,
		HttpStatus: pgtype.Int4{Int32: int32(status), Valid: status != 0},
	}
	if sendErr != nil {
		attempt.Error = pgtype.Text{String: failureReason(status, sendErr), Valid: true}
	}
	if err := q.CreateDeliveryAttempt(ctx, attempt); err != nil {
		return 0, fmt.Errorf("insert attempt: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit: %w", err)
	}
	return rows, nil
}

// finishAttempt marks a delivery as delivered, schedules a retry, or gives up after the last
// attempt. It returns how many rows that changed: 0 if the delivery has lost this lease.
func finishAttempt(ctx context.Context, q *db.Queries, delivery db.ClaimNextDeliveryRow, sendErr error) (int64, error) {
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

// failureReason sums up why a send failed, in one of the four texts that delivery_attempts allows.
// Merchants can read it, and err's own text can name an address on our network.
func failureReason(status int, err error) string {
	var netErr net.Error
	switch {
	case errors.Is(err, errPrivateAddress):
		return "address not allowed"
	case errors.As(err, &netErr) && netErr.Timeout():
		return "timeout"
	case status != 0 || errors.Is(err, errBadRedirect):
		return "bad status"
	default:
		return "connection failed"
	}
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

// errBadRedirect is an answer that Go reports as an error, without its status.
var errBadRedirect = errors.New("merchant answered with a redirect that can't be parsed")

// sendWebhook signs a delivery and POSTs it to the merchant's URL. It returns the status of the
// answer, or 0 if there was none or its status couldn't be read (see errBadRedirect). Any answer
// other than a 2xx is also an error.
func sendWebhook(ctx context.Context, client *http.Client, delivery db.ClaimNextDeliveryRow) (int, error) {
	body, err := json.Marshal(webhookBody{ID: delivery.EventID, Type: delivery.EventType, Data: delivery.Payload})
	if err != nil {
		return 0, fmt.Errorf("marshal body: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, delivery.Url, bytes.NewReader(body))
	if err != nil {
		return 0, fmt.Errorf("build request: %w", withoutURL(err))
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Equilio-Signature", signatureHeader(delivery.Secret, time.Now(), body))

	res, err := client.Do(req)
	if err != nil {
		return 0, loggableError{withoutURL(err)}
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return res.StatusCode, fmt.Errorf("merchant answered %d", res.StatusCode) // res.Status has text of the merchant's
	}
	return res.StatusCode, nil
}

// loggableError is an error whose text can repeat what a merchant's server sent, such as the names in its
// certificate. It quotes that text and cuts it short, so that no server can fill our log or write a line of
// its own into it.
type loggableError struct{ cause error }

func (e loggableError) Error() string { return fmt.Sprintf("%.200q", e.cause.Error()) }
func (e loggableError) Unwrap() error { return e.cause }

// withoutURL returns the cause inside a *url.Error, whose own text has the whole URL. A webhook
// URL's path or query can hold the merchant's secret, which must stay out of our logs.
func withoutURL(err error) error {
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		return err
	}
	// Go puts the merchant's raw Location header in this text, and it may repeat the URL. The error
	// has no type or value to match, only the text.
	if strings.HasPrefix(urlErr.Err.Error(), "failed to parse Location header") {
		return errBadRedirect
	}
	return urlErr.Err
}
