package main

import (
	"context"
	"testing"
	"time"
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
