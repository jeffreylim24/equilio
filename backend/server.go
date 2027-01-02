package main

import (
	"context"
	"log"
	"net/http"
	"os/signal"
	"syscall"
	"time"
)

const (
	// Without these, slow or silent clients could hold connections open forever.
	readHeaderTimeout = 5 * time.Second
	readTimeout       = 10 * time.Second // headers and body together
	writeTimeout      = 30 * time.Second // from the end of the headers to the end of the response
	idleTimeout       = 60 * time.Second

	// shutdownTimeout is enough for a request that is still sending its headers when the signal
	// comes: after that it has writeTimeout to be answered. A handler stuck on a lock can run longer, but
	// its client no longer gets the answer.
	shutdownTimeout = readHeaderTimeout + writeTimeout
)

// newHTTPServer returns a server for h that gives up on clients that are too slow.
func newHTTPServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
	}
}

// serveUntilSignal runs srv until the process gets SIGINT or SIGTERM. Then it accepts nothing new and
// returns once the open requests are finished, or after shutdownTimeout. Its error means that srv
// could not serve at all.
func serveUntilSignal(srv *http.Server) error {
	// Requests must not get this context, or the signal would cancel the ones we want to finish.
	signaled, stopListening := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stopListening()

	failed := make(chan error, 1)
	go func() { failed <- srv.ListenAndServe() }()
	select {
	case err := <-failed:
		return err
	case <-signaled.Done():
	}

	stopListening() // so a second signal ends the process at once
	log.Print("shutting down")
	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		log.Printf("shut down with requests still open: %v", err)
	}
	return nil
}
