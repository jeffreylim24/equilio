package main

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// startRunEvery starts runEvery and returns a channel that gets one value per run. The test fails if
// runEvery doesn't stop when canceled, even in the middle of a wait.
func startRunEvery(t *testing.T, interval time.Duration) <-chan struct{} {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	runs, stopped := make(chan struct{}, 1000), make(chan struct{})
	go func() {
		runEvery(ctx, interval, func(context.Context) { runs <- struct{}{} })
		close(stopped)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-stopped:
		case <-time.After(time.Second):
			t.Error("runEvery did not stop when its context was canceled")
		}
	})
	return runs
}

func TestRunEvery(t *testing.T) {
	t.Run("repeats", func(t *testing.T) {
		runs := startRunEvery(t, 10*time.Millisecond)
		for i := range 3 {
			select {
			case <-runs:
			case <-time.After(time.Second):
				t.Fatalf("ran %d times, want 3", i)
			}
		}
	})

	t.Run("runs at once, then waits", func(t *testing.T) {
		runs := startRunEvery(t, time.Hour)
		select {
		case <-runs:
		case <-time.After(time.Second):
			t.Fatal("did not run at once")
		}
		select {
		case <-runs:
			t.Error("ran again without waiting")
		case <-time.After(50 * time.Millisecond):
		}
	})
}

const countDelivered = "SELECT count(*) FROM deliveries WHERE status = 'delivered'"

// TestPause has one event to relay and one delivery to send. Nothing may happen to them while webhooks are
// paused, and both must go on by themselves afterwards.
func TestPause(t *testing.T) {
	var paused atomic.Bool
	paused.Store(true)
	resetDB(t)
	alice := createAccount(t, "Alice")
	addEndpoint(t, alice, startMerchant(t, func(http.ResponseWriter, *http.Request) {}))
	relayDeposits(t, alice)
	seed(t, alice.ID, 100)

	startLoop(t, func(ctx context.Context, pool *pgxpool.Pool) { runRelay(ctx, pool, paused.Load) })
	startLoop(t, func(ctx context.Context, pool *pgxpool.Pool) { runWorkers(ctx, pool, testClient(), paused.Load) })

	time.Sleep(loopPause / 4) // loops that aren't paused need only a few ms
	if unprocessed, delivered := queryInt(t, countUnprocessed), queryInt(t, countDelivered); unprocessed != 1 || delivered != 0 {
		t.Errorf("%d events to relay and %d webhooks delivered, want 1 and 0", unprocessed, delivered)
	}

	paused.Store(false)
	waitFor(t, countUnprocessed, 0)
	waitFor(t, countDelivered, 2)
}

// TestPause_DuringSend begins a pause while a worker waits for the merchant's answer, with another
// delivery due. The first must be finished and recorded, and the second must wait.
func TestPause_DuringSend(t *testing.T) {
	var paused atomic.Bool
	createDeliveries(t,
		startMerchant(t, func(http.ResponseWriter, *http.Request) { paused.Store(true) }),
		startMerchant(t, func(http.ResponseWriter, *http.Request) {}))

	startLoop(t, func(ctx context.Context, pool *pgxpool.Pool) {
		runLoop(ctx, "worker", paused.Load, func(ctx context.Context) (bool, error) {
			return deliverNext(ctx, pool, testClient(), anyLane)
		})
	})

	waitFor(t, countDelivered, 1)
	time.Sleep(loopPause / 4)
	checkAttempts(t, "1 200 null")
	if n := queryInt(t, countDelivered); n != 1 {
		t.Errorf("%d webhooks delivered, want only the first", n)
	}
}

// TestRunLoop_LooksNowAndThen: a paused loop must not ask without end whether it may go on.
func TestRunLoop_LooksNowAndThen(t *testing.T) {
	var looks atomic.Int32
	startLoop(t, func(ctx context.Context, _ *pgxpool.Pool) {
		runLoop(ctx, "test", func() bool { looks.Add(1); return true }, func(context.Context) (bool, error) {
			t.Error("step was called during a pause")
			return false, nil
		})
	})

	time.Sleep(loopPause / 4)
	if n := looks.Load(); n != 1 {
		t.Errorf("loop looked %d times, want 1", n)
	}
}
