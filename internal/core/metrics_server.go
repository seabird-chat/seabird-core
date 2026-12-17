package core

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// metricsHeaderTimeout is how long a client has to send a request's headers.
const metricsHeaderTimeout = 5 * time.Second

// ServeMetrics serves the server's metrics over HTTP at /metrics until ctx is
// canceled or the listener fails. There is no authentication, so the listener
// shouldn't be reachable by anyone who can't see channel and token names.
func (s *Server) ServeMetrics(ctx context.Context, listener net.Listener) error {
	errorLog := slog.NewLogLogger(s.logger().Handler(), slog.LevelWarn)

	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(s.metrics().registry, promhttp.HandlerOpts{
		ErrorLog:      errorLog,
		ErrorHandling: promhttp.ContinueOnError,
	}))
	server := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: metricsHeaderTimeout,
		ErrorLog:          errorLog,
	}

	serveErr := make(chan error, 1)
	go func() { serveErr <- server.Serve(listener) }()

	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
	}

	// Scrapers keep connections open, so waiting for them would delay shutdown.
	server.Close()

	err := <-serveErr
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
