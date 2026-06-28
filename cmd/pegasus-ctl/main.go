// Command pegasus-ctl is the pegasus-control HTTP server: a single-node,
// SQLite-backed control plane that stores load-test scenarios, triggers runs of
// the pegasus CLI, and serves run history over a small JSON API.
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/lodgvideon/pegasus-control/internal/api"
	"github.com/lodgvideon/pegasus-control/internal/auth"
	"github.com/lodgvideon/pegasus-control/internal/store"
)

func main() {
	addr := flag.String("addr", ":8080", "listen address")
	dbPath := flag.String("db", "pegasus-control.db", "sqlite database path")
	pegasusBin := flag.String("pegasus-bin", "pegasus", "pegasus CLI binary")
	token := flag.String("token", "", "HMAC bearer token (required)")
	runTimeout := flag.Duration("run-timeout", 30*time.Minute, "max wall-clock duration per run")
	flag.Parse()

	if *token == "" {
		log.Fatal("pegasus-ctl: -token is required (set a strong shared secret)")
	}

	st, err := store.New(context.Background(), *dbPath)
	if err != nil {
		log.Fatalf("pegasus-ctl: open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	handler := api.New(st, *pegasusBin, *runTimeout).Handler(auth.RequireToken(*token))

	srv := &http.Server{
		Addr:    *addr,
		Handler: handler,
		// Bound the time spent reading request headers to blunt Slowloris-style
		// connection-holding attacks.
		ReadHeaderTimeout: 10 * time.Second,
	}

	// Run the server in the background so main can wait for a shutdown signal.
	go func() {
		log.Printf("pegasus-ctl: listening on %s (db=%s, pegasus=%s, run-timeout=%s)",
			*addr, *dbPath, *pegasusBin, *runTimeout)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("pegasus-ctl: serve: %v", err)
		}
	}()

	// Block until SIGINT/SIGTERM, then drain in-flight requests gracefully.
	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	<-sigCtx.Done()

	log.Println("pegasus-ctl: shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("pegasus-ctl: graceful shutdown failed: %v", err)
	}
}
