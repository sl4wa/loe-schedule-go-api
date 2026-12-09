package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/sl4wa/loe-schedule-go-api/internal/api"
	"github.com/sl4wa/loe-schedule-go-api/internal/outages"
)

// The write timeout must cover a full outage fetch.
const (
	readHeaderTimeout = 5 * time.Second
	readTimeout       = 10 * time.Second
	writeTimeout      = 30 * time.Second
	idleTimeout       = 60 * time.Second
	shutdownTimeout   = 10 * time.Second
)

func runAPI(ctx context.Context, log *slog.Logger) error {
	token, err := requireEnv("API_TOKEN")
	if err != nil {
		return err
	}
	client, outageURL, err := outageClient()
	if err != nil {
		return err
	}
	if client.Timeout >= writeTimeout {
		return fmt.Errorf("OUTAGE_FETCH_TIMEOUT must be less than the API write timeout (%s)", writeTimeout)
	}
	addr := os.Getenv("API_ADDR")
	if addr == "" {
		addr = "127.0.0.1:8080"
	}
	st, err := openStore(ctx)
	if err != nil {
		return err
	}
	defer st.Close()

	fetch := func(ctx context.Context) ([]outages.Outage, error) {
		return outages.Fetch(ctx, client, outageURL)
	}
	srv := &http.Server{
		Addr:              addr,
		Handler:           api.New(st, fetch, token, log).Handler(),
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}

	return serve(ctx, srv, ln, log)
}

// On cancellation, stop accepting connections and let active requests finish.
func serve(ctx context.Context, srv *http.Server, ln net.Listener, log *slog.Logger) error {
	log.Info("listening", "addr", ln.Addr().String())

	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()

	select {
	case err := <-errc:
		return fmt.Errorf("serve: %w", err)
	case <-ctx.Done():
	}
	log.Info("shutting down")
	// ctx is already cancelled, so the deadline hangs off a fresh one.
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	if err := <-errc; !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve: %w", err)
	}
	return nil
}
