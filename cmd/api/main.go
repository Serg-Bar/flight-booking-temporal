// Command api serves the REST API. It is stateless: every order lives in Temporal.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"flightbooking/internal/api"
	"flightbooking/internal/app"
	"flightbooking/internal/config"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("api stopped", "error", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	c, err := app.Dial(cfg, log)
	if err != nil {
		return err
	}
	defer c.Close()

	svc := &api.TemporalService{Client: c, TaskQueue: config.TaskQueue, HoldDuration: cfg.HoldDuration}
	srv := &http.Server{
		Addr:              cfg.APIAddr,
		Handler:           api.NewHandler(svc, log),
		ReadHeaderTimeout: 5 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()

	log.Info("api listening", "addr", cfg.APIAddr, "holdDuration", cfg.HoldDuration)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
