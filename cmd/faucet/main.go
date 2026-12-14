package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/mufalito/blocknetfaucet/internal/config"
	"github.com/mufalito/blocknetfaucet/internal/server"
	"github.com/mufalito/blocknetfaucet/internal/store"
)

func main() {
	log.SetFlags(log.LstdFlags | log.LUTC)

	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "faucet: %v\n", err)
		os.Exit(1)
	}

	st, err := store.Open(cfg.DBPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "faucet: open db: %v\n", err)
		os.Exit(1)
	}
	defer st.Close()

	if err := st.SeedWithOptions(cfg.AmountBNTSeed, cfg.HourlyCapBNTSeed, cfg.RequireSignedClaim); err != nil {
		fmt.Fprintf(os.Stderr, "faucet: seed db: %v\n", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Background janitor: purge expired sessions, lockouts, and geo cache hourly.
	go func() {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				if err := st.CleanupExpired(ctx, now.Unix()); err != nil && !errors.Is(err, context.Canceled) {
					log.Printf("faucet: cleanup error: %v", err)
				}
			}
		}
	}()

	srv := server.New(cfg, st)
	srv.Antibot.StartBackgroundRefresh(ctx)
	httpSrv := &http.Server{
		Addr:              fmt.Sprintf("0.0.0.0:%d", cfg.Port),
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	go func() {
		<-ctx.Done()
		log.Printf("faucet: shutting down gracefully...")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := httpSrv.Shutdown(shutdownCtx); err != nil {
			log.Printf("faucet: shutdown error: %v", err)
		}
	}()

	log.Printf("faucet: listening on http://0.0.0.0:%d (db: %s)", cfg.Port, cfg.DBPath)
	if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintf(os.Stderr, "faucet: server error: %v\n", err)
		os.Exit(1)
	}
}
