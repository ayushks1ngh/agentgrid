// Package graceful stops a server without cutting off the requests it is working on.
package graceful

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// Grace is how long open requests may take to finish once the process is asked to stop. It is
// below the 30 seconds Kubernetes allows before it kills, and above a payment's longest path.
const Grace = 20 * time.Second

// Serve runs serve(srv) until the process gets SIGINT or SIGTERM, which is how containers are
// stopped. It then takes no new requests, waits for the open ones, and returns nil. Stop
// background work after it returns, not before: an open request may still need it.
func Serve(srv *http.Server, serve func(*http.Server) error) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return until(ctx, srv, serve, Grace)
}

// Plain serves clear HTTP on srv.Addr.
func Plain(srv *http.Server) error { return srv.ListenAndServe() }

func until(ctx context.Context, srv *http.Server, serve func(*http.Server) error, grace time.Duration) error {
	ended := make(chan error, 1)
	go func() { ended <- serve(srv) }()
	select {
	case err := <-ended:
		return err // it could not listen, or failed
	case <-ctx.Done():
	}
	c, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	if err := srv.Shutdown(c); err != nil {
		srv.Close()
		return err
	}
	if err := <-ended; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
