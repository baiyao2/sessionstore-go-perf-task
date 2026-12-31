// Command sessionstore runs the sessionstore HTTP microservice.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"sessionstore/internal/clock"
	"sessionstore/internal/httpapi"
	"sessionstore/internal/store"
)

func main() {
	addr := flag.String("addr", ":8080", "HTTP listen address")
	defaultTTL := flag.Duration("default-ttl", 60*time.Second, "default TTL for ttl_ms=0")
	janitorInterval := flag.Duration("janitor-interval", time.Second, "expired-session cleanup interval")
	seed := flag.Int("seed", 0, "number of demo sessions to preload (seed-000001...)")
	flag.Parse()

	clk := clock.Real{}
	st := store.New(clk, store.Options{
		DefaultTTL: *defaultTTL,
		Loader:     defaultLoader,
	})
	for i := 0; i < *seed; i++ {
		id := fmt.Sprintf("seed-%06d", i)
		val := json.RawMessage(fmt.Sprintf(`{"seed":%d,"id":%q}`, i, id))
		if _, err := st.Put(id, val, 300000); err != nil {
			log.Fatalf("seed %s: %v", id, err)
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	st.StartJanitor(ctx, *janitorInterval)

	srv := &http.Server{
		Addr:              *addr,
		Handler:           httpapi.New(st),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
	log.Printf("sessionstore listening on %s", *addr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("listen: %v", err)
	}
}

func defaultLoader(ctx context.Context, id string, loaderMS int) (json.RawMessage, error) {
	if loaderMS > 0 {
		t := time.NewTimer(time.Duration(loaderMS) * time.Millisecond)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-t.C:
		}
	}
	return json.RawMessage(fmt.Sprintf(`{"source":"loader","id":%q}`, id)), nil
}
