// Package app wires the worker together. It is shared by cmd/worker and the
// end-to-end tests so both run exactly the same registrations.
package app

import (
	"context"
	"log/slog"

	"go.temporal.io/sdk/client"
	tlog "go.temporal.io/sdk/log"
	"go.temporal.io/sdk/worker"

	"flightbooking/internal/catalog"
	"flightbooking/internal/config"
	"flightbooking/internal/inventory"
	"flightbooking/internal/order"
	"flightbooking/internal/payment"
)

// Dial connects to Temporal.
func Dial(cfg config.Config, log *slog.Logger) (client.Client, error) {
	return client.Dial(client.Options{
		HostPort:  cfg.TemporalAddress,
		Namespace: cfg.TemporalNamespace,
		Logger:    tlog.NewStructuredLogger(log),
	})
}

// NewWorker returns a worker with every workflow and activity registered.
//
// The poller behaviour is set on purpose. By default the SDK runs two workflow
// task pollers that share the worker's normal and sticky task queues and prefer
// the sticky one while it reports a backlog. Under a burst of Updates both
// pollers stayed on the sticky queue, and a flight workflow's task waited on the
// normal queue for up to a minute and a half. This behaviour gives the normal
// queue its own poller. See the README, "Stall under a burst of requests".
func NewWorker(c client.Client, taskQueue string, gateway *payment.Gateway) worker.Worker {
	w := worker.New(c, taskQueue, worker.Options{
		WorkflowTaskPollerBehavior: worker.NewPollerBehaviorAutoscaling(worker.PollerBehaviorAutoscalingOptions{}),
	})
	w.RegisterWorkflow(order.OrderWorkflow)
	w.RegisterWorkflow(inventory.FlightWorkflow)
	w.RegisterActivity(&inventory.Activities{Client: c})
	w.RegisterActivity(&order.Activities{Gateway: gateway})
	return w
}

// StartFlights makes sure every catalogue flight has a running inventory workflow.
func StartFlights(ctx context.Context, c client.Client, taskQueue string, updateBudget int) error {
	for _, f := range catalog.All() {
		if err := inventory.StartFlight(ctx, c, taskQueue, f.ID, f.SeatIDs(), updateBudget); err != nil {
			return err
		}
	}
	return nil
}
