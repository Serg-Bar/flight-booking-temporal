package inventory

import (
	"context"
	"errors"
	"fmt"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/workflow"
)

const (
	// UpdateApply applies one Command to the flight's ledger.
	UpdateApply = "apply"
	// QuerySeats returns the flight's seat map.
	QuerySeats = "seats"
)

// WorkflowID returns the ID of the inventory workflow for a flight.
func WorkflowID(flightID string) string { return "flight-" + flightID }

// FlightState is the input of FlightWorkflow. On continue-as-new the whole
// ledger, including the per-order duplicate records, is passed to the next run.
type FlightState struct {
	FlightID     string  `json:"flightId"`
	Ledger       *Ledger `json:"ledger"`
	UpdateBudget int     `json:"updateBudget"`
}

// FlightWorkflow is a long-lived entity workflow holding one flight's seats.
//
// Its update handler never blocks: it only changes the in-memory ledger. Temporal
// runs handlers one at a time on a single thread, so every command is atomic
// with respect to every other command. That is what rules out double booking.
func FlightWorkflow(ctx workflow.Context, state FlightState) error {
	ledger := state.Ledger
	handled := 0

	if err := workflow.SetQueryHandler(ctx, QuerySeats, func() (map[string]Seat, error) {
		return ledger.SeatMap(), nil
	}); err != nil {
		return err
	}

	if err := workflow.SetUpdateHandlerWithOptions(ctx, UpdateApply,
		func(ctx workflow.Context, cmd Command) (Result, error) {
			handled++
			return ledger.Apply(cmd), nil
		},
		workflow.UpdateHandlerOptions{Validator: func(ctx workflow.Context, cmd Command) error {
			if cmd.OrderID == "" || cmd.Seq < 1 {
				return errors.New("command needs an order ID and a positive sequence number")
			}
			return nil
		}},
	); err != nil {
		return err
	}

	// Temporal terminates a run after 2,000 Updates, so hand the state to a fresh
	// run well before that. Handlers never block, so they are always finished here;
	// the explicit wait documents the rule that continue-as-new needs it.
	if err := workflow.Await(ctx, func() bool {
		return handled >= state.UpdateBudget || workflow.GetInfo(ctx).GetContinueAsNewSuggested()
	}); err != nil {
		return err
	}
	if err := workflow.Await(ctx, func() bool { return workflow.AllHandlersFinished(ctx) }); err != nil {
		return err
	}
	return workflow.NewContinueAsNewError(ctx, FlightWorkflow, FlightState{
		FlightID:     state.FlightID,
		Ledger:       ledger,
		UpdateBudget: state.UpdateBudget,
	})
}

// StartFlight starts the flight's inventory workflow if it is not already running.
func StartFlight(ctx context.Context, c client.Client, taskQueue, flightID string, seatIDs []string, updateBudget int) error {
	_, err := c.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID:                       WorkflowID(flightID),
		TaskQueue:                taskQueue,
		WorkflowIDConflictPolicy: enumspb.WORKFLOW_ID_CONFLICT_POLICY_USE_EXISTING,
	}, FlightWorkflow, FlightState{
		FlightID:     flightID,
		Ledger:       NewLedger(seatIDs),
		UpdateBudget: updateBudget,
	})
	if err != nil {
		return fmt.Errorf("start flight workflow %s: %w", flightID, err)
	}
	return nil
}

// Activities lets an order workflow reach a flight workflow. A workflow cannot
// send an Update to another workflow directly, so an activity does it.
type Activities struct {
	Client client.Client
}

// ApplyInventoryCommand sends cmd to the flight workflow and returns its result.
//
// Business outcomes (conflict, invalid, closed, stale) are returned as values.
// Errors are only transport problems (flight workflow busy with continue-as-new,
// worker unavailable, timeout) and are retried by the caller's retry policy.
// Retrying is safe because the ledger answers duplicates from its records.
func (a *Activities) ApplyInventoryCommand(ctx context.Context, flightID string, cmd Command) (Result, error) {
	handle, err := a.Client.UpdateWorkflow(ctx, client.UpdateWorkflowOptions{
		WorkflowID: WorkflowID(flightID),
		// Same ID for every retry of this command: Temporal also deduplicates it
		// within a run. The ledger's own records cover continue-as-new.
		UpdateID:     fmt.Sprintf("%s-%d", cmd.OrderID, cmd.Seq),
		UpdateName:   UpdateApply,
		Args:         []any{cmd},
		WaitForStage: client.WorkflowUpdateStageCompleted,
	})
	if err != nil {
		return Result{}, err
	}
	var res Result
	if err := handle.Get(ctx, &res); err != nil {
		return Result{}, err
	}
	return res, nil
}

// SeatMap queries the flight workflow for its seats.
func SeatMap(ctx context.Context, c client.Client, flightID string) (map[string]Seat, error) {
	v, err := c.QueryWorkflow(ctx, WorkflowID(flightID), "", QuerySeats)
	if err != nil {
		return nil, err
	}
	var seats map[string]Seat
	if err := v.Get(&seats); err != nil {
		return nil, err
	}
	return seats, nil
}
