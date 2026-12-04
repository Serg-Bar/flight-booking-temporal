// Command worker runs the Temporal worker: order and flight workflows plus
// their activities. On start it makes sure every flight's inventory workflow runs.
package main

import (
	"context"
	"log/slog"
	"os"
	"time"

	"go.temporal.io/sdk/worker"

	"flightbooking/internal/app"
	"flightbooking/internal/config"
	"flightbooking/internal/payment"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("worker stopped", "error", err)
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

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := app.StartFlights(ctx, c, config.TaskQueue, cfg.FlightUpdateBudget); err != nil {
		return err
	}

	gateway := payment.NewGateway(cfg.PaymentFailureRate, cfg.PaymentAlwaysFailCode, cfg.PaymentLatency, uint64(time.Now().UnixNano()))
	log.Info("worker starting", "taskQueue", config.TaskQueue, "paymentFailureRate", cfg.PaymentFailureRate)
	return app.NewWorker(c, config.TaskQueue, gateway).Run(worker.InterruptCh())
}
