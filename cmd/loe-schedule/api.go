package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/pprof"
	"os"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/sl4wa/loe-schedule-go-api/internal/api"
	"github.com/sl4wa/loe-schedule-go-api/internal/outages"
)

// Server timeouts. WriteTimeout must outlast the slowest handler, GET
// /outages with its OUTAGE_FETCH_TIMEOUT (20 s by default).
const (
	readHeaderTimeout = 5 * time.Second
	readTimeout       = 10 * time.Second
	writeTimeout      = 30 * time.Second
	idleTimeout       = 60 * time.Second
	// shutdownTimeout is how long requests in flight get to finish after
	// SIGINT or SIGTERM.
	shutdownTimeout = 10 * time.Second
)

func runAPI(ctx context.Context, log *slog.Logger) error {
	token, err := requireEnv("API_TOKEN")
	if err != nil {
		return err
	}
	outageURL, err := requireEnv("OUTAGE_API_URL")
	if err != nil {
		return err
	}
	outageTimeout, err := seconds("OUTAGE_FETCH_TIMEOUT", 20)
	if err != nil {
		return err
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

	client := &http.Client{Timeout: outageTimeout}
	fetch := api.OutagesFunc(func(ctx context.Context) ([]outages.Outage, error) {
		return outages.Fetch(ctx, client, outageURL)
	})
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

	// Both servers stop on SIGINT or SIGTERM, or when either fails.
	g, ctx := errgroup.WithContext(ctx)
	if pprofAddr := os.Getenv("PPROF_ADDR"); pprofAddr != "" {
		pln, err := net.Listen("tcp", pprofAddr)
		if err != nil {
			ln.Close()
			return fmt.Errorf("listen for pprof: %w", err)
		}
		plog := log.With("server", "pprof")
		g.Go(func() error { return serve(ctx, newPprofServer(plog), pln, plog) })
	}
	g.Go(func() error { return serve(ctx, srv, ln, log) })
	return g.Wait()
}

// newPprofServer serves the runtime profiles under /debug/pprof/, such as
//
//	go tool pprof http://127.0.0.1:6060/debug/pprof/profile?seconds=30
//	go tool pprof http://127.0.0.1:6060/debug/pprof/heap
//	curl http://127.0.0.1:6060/debug/pprof/goroutine?debug=1
//
// on its own mux: importing net/http/pprof also registers them on
// http.DefaultServeMux, which nothing here serves. It has no WriteTimeout,
// since a CPU profile or trace streams for as long as it was asked to.
func newPprofServer(log *slog.Logger) *http.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	return &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       idleTimeout,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
}

// serve runs srv on ln until ctx is cancelled (SIGINT or SIGTERM), then
// shuts it down: the listener closes at once, requests in flight get
// shutdownTimeout to finish.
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
