package main

import (
	"context"
	"log"
	"time"
)

// loopPause is how long a background loop waits when it found nothing to do.
const loopPause = time.Second

// runLoop calls step until ctx is canceled, logging any error under name. step returns whether it
// found something to do: if so the next call follows at once, so a backlog is cleared without
// pausing, and otherwise the loop waits a moment first.
func runLoop(ctx context.Context, name string, step func(context.Context) (bool, error)) {
	for ctx.Err() == nil {
		found, err := step(ctx)
		if err != nil {
			log.Printf("%s: %v", name, err)
		}
		if !found {
			pause(ctx, loopPause)
		}
	}
}

// runEvery calls do at once, and again each time interval has passed since the last call ended,
// until ctx is canceled.
func runEvery(ctx context.Context, interval time.Duration, do func(context.Context)) {
	for ctx.Err() == nil {
		do(ctx)
		pause(ctx, interval)
	}
}

// pause waits for d, or until ctx is canceled.
func pause(ctx context.Context, d time.Duration) {
	select {
	case <-time.After(d):
	case <-ctx.Done():
	}
}
